package e2e

// A realtime dnewslink (-r) without connlife: what it does when its peer has closed the
// connection while the feed was quiet (D-489), when the number of queue files dspoolout gave
// it is used up (D-485), and with the spool files it has open (D-522); and one with connlife
// while a file that dnewsfeeds includes is missing (D-536).

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// idlePeer is a transit peer that takes every article. It closes a connection without a word
// when nothing came for idle (0: never), and at the first offer if atOffer is set. It answers
// no offer before hold is closed (nil: at once), and the first one with "try again later"
// (431, 436) if later is set.
type idlePeer struct {
	port    int
	idle    time.Duration
	atOffer bool
	stream  bool // takes MODE STREAM
	hold    chan struct{}
	later   bool
	reject  chan struct{} // answer 503, then leave QUIT unanswered

	mu     sync.Mutex
	conns  int // accepted
	closed int // for idleness
	taken  []string
}

func newIdlePeer(t *testing.T, p *idlePeer) *idlePeer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p.port = ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns++
			p.mu.Unlock()
			go p.serve(c)
		}
	}()
	return p
}

func (p *idlePeer) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	line := func() (string, bool) {
		if p.idle > 0 {
			_ = c.SetReadDeadline(time.Now().Add(p.idle))
		}
		l, err := r.ReadString('\n')
		return strings.TrimRight(l, "\r\n"), err == nil
	}
	take := func(id string) bool {
		for {
			l, ok := line()
			if !ok {
				return false
			}
			if l == "." {
				break
			}
		}
		p.mu.Lock()
		p.taken = append(p.taken, id)
		p.mu.Unlock()
		return true
	}
	fmt.Fprint(c, "200 idle peer\r\n")
	for {
		l, ok := line()
		if !ok {
			p.mu.Lock()
			p.closed++
			p.mu.Unlock()
			return
		}
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		cmd := strings.ToUpper(f[0])
		if cmd == "CHECK" || cmd == "IHAVE" {
			if p.hold != nil {
				<-p.hold
			}
			if p.atOffer {
				return
			}
			if p.reject != nil {
				fmt.Fprint(c, "503 unavailable\r\n")
				select {
				case p.reject <- struct{}{}:
				default:
				}
				continue
			}
		}
		later := false
		if cmd == "CHECK" || cmd == "IHAVE" {
			p.mu.Lock()
			later, p.later = p.later, false
			p.mu.Unlock()
		}
		switch {
		case later && cmd == "CHECK":
			fmt.Fprintf(c, "431 %s\r\n", f[1])
		case later:
			fmt.Fprint(c, "436 try again later\r\n")
		case cmd == "MODE" && p.stream:
			fmt.Fprint(c, "203 streaming\r\n")
		case cmd == "CHECK":
			fmt.Fprintf(c, "238 %s\r\n", f[1])
		case cmd == "TAKETHIS":
			if !take(f[1]) {
				return
			}
			fmt.Fprintf(c, "239 %s\r\n", f[1])
		case cmd == "IHAVE":
			fmt.Fprint(c, "335 send it\r\n")
			if !take(f[1]) {
				return
			}
			fmt.Fprint(c, "235 ok\r\n")
		case cmd == "QUIT":
			if p.reject != nil {
				continue
			}
			fmt.Fprint(c, "205 bye\r\n")
			return
		default:
			fmt.Fprint(c, "500 what\r\n")
		}
	}
}

// count returns the connections so far, those closed for idleness, and the articles taken.
func (p *idlePeer) count() (int, int, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns, p.closed, slices.Clone(p.taken)
}

func (p *idlePeer) has(id string) func() bool {
	return func() bool { _, _, ids := p.count(); return slices.Contains(ids, id) }
}

// rtLink starts a realtime dnewslink for dqueue/rt, as dspoolout does for a label rt.
func rtLink(t *testing.T, s *Site, port int, env []string, args ...string) (*outBuffer, chan struct{}) {
	t.Helper()
	_, out, done := startDnewslink(t, s, env, append([]string{"-d", "-h", "127.0.0.1", "-b", "rt",
		"-P", strconv.Itoa(port), "-r-1", "-w", "1"}, args...)...)
	return out, done
}

// TestDnewslinkIdleConnectionClosed (D-489): the peer closes a connection that was idle for 3
// seconds, then an article comes: dnewslink connects again and sends it, over TAKETHIS and
// IHAVE. "new connection": nothing was offered on it before. "kept connection": with -K 600
// the connection has sent an article from the queue file before; dnewslink ended there too.
// "deferred": the peer answered its only offer with 431 or 436; that article is sent once more,
// at the rotation.
func TestDnewslinkIdleConnectionClosed(t *testing.T) {
	for _, c := range []struct {
		name                   string
		stream, kept, deferred bool
	}{
		{"new connection, streaming", true, false, false},
		{"new connection, IHAVE", false, false, false},
		{"kept connection, streaming", true, true, false},
		{"kept connection, IHAVE", false, true, false},
		{"deferred, streaming", true, false, true},
		{"deferred, IHAVE", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := NewSite(t, SiteOptions{NoStart: true})
			q := newRtQueue(t, s)
			p := newIdlePeer(t, &idlePeer{idle: 3 * time.Second, stream: c.stream, later: c.deferred})
			args := []string{"-N", "100"}
			if c.kept {
				args = append(args, "-K", "600")
			}
			out, _ := rtLink(t, s, p.port, nil, args...)
			testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { n, _, _ := p.count(); return n == 1 })
			if c.kept {
				testkit.WaitFor(t, 10*time.Second, "the first article", p.has(q.add("B.0001")))
				q.rotate()
				testkit.WaitFor(t, 10*time.Second, "the next queue file", func() bool {
					return !exists(filepath.Join(q.dir, "rt.S00000"))
				})
			}
			waiting := 0 // deferred, not taken yet
			if c.deferred {
				q.add("B.0001")
				waiting = 1
			}
			testkit.WaitFor(t, 10*time.Second, "the peer to close the idle connection", func() bool { _, n, _ := p.count(); return n == 1 })
			if n, _, _ := p.count(); n != 1 {
				t.Fatalf("setup: %d connections before the article, want 1", n)
			}

			first := q.add("B.0001")
			second := q.add("B.0001")
			if !outqWithin(15*time.Second, func() bool { return p.has(first)() && p.has(second)() }) {
				n, _, ids := p.count()
				t.Fatalf("two articles came after the peer had closed the idle connection: the peer has %q of %q after 15 s, %d connections\n%s", ids, []string{first, second}, n, out.String())
			}
			if n, _, ids := p.count(); n != 2 || len(ids) != q.n-waiting {
				t.Errorf("%d connections and the articles %q, want 2 connections and each of the %d articles once", n, ids, q.n-waiting)
			}
			if c.deferred {
				q.rotate()
				ok := outqWithin(20*time.Second, p.has("<rt1@e2e.test>"))
				if _, _, ids := p.count(); !ok || len(ids) != q.n {
					t.Errorf("after the rotation the peer has %q, want each of the %d articles once, also the deferred one\n%s", ids, q.n, out.String())
				}
			}
		})
	}
}

// TestDnewslinkIncludeMissing (D-536): dnewsfeeds changes while the included file with the label
// of a realtime dnewslink with connlife is missing. dnewslink goes on; when that file is back
// without the label, dnewslink sees it within a minute, although dnewsfeeds is as it was, and
// ends.
func TestDnewslinkIncludeMissing(t *testing.T) {
	const include = "%include \"@home@/more.feeds\"\n"
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: GlobalLabel + include,
		Files: map[string]string{"more.feeds": "label rt\n    hostname 127.0.0.1\n    realtime\n    addgroup *\nend\n"}})
	newRtQueue(t, s)
	p := newIdlePeer(t, &idlePeer{stream: true})
	out, done := rtLink(t, s, p.port, nil, "-N", "100", "-K", "600")
	testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { n, _, _ := p.count(); return n == 1 })
	time.Sleep(1500 * time.Millisecond) // it has seen dnewsfeeds, and a new modification time
	if err := os.Remove(filepath.Join(s.Dir, "more.feeds")); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "dnewsfeeds", s.expand(GlobalLabel+include+"# changed\n"))
	testkit.WaitFor(t, 10*time.Second, "dnewslink to look at the changed dnewsfeeds", func() bool {
		return strings.Contains(generalLog(s), "error fopening %include")
	})
	select {
	case <-done:
		t.Fatalf("dnewslink ended while the file with its label was missing\n%s", out.String())
	case <-time.After(2 * time.Second):
	}
	s.WriteFile(t, "more.feeds", "# no label\n")
	select {
	case <-done:
		if log := generalLog(s) + out.String(); !strings.Contains(log, "label rt no longer a realtime feed in dnewsfeeds; retiring") {
			t.Errorf("dnewslink ended, but not because its label is gone:\n%s", log)
		}
	case <-time.After(70 * time.Second):
		t.Errorf("dnewslink still runs 70 s after the file is back without its label\n%s", out.String())
	}
}

// TestDnewslinkPeerClosesAtOffer: a peer that closes every connection at the first offer, also
// after an idle time, gets at most one more connection for it. dnewslink then gives up: it ends
// at once, so that the next dspoolout run finds the queue file free (D-699), keeps the file with the
// article, and starts no replacement, even at the end of its -N. "rotated": dspoolout has
// renamed the queue file before dnewslink gives up. Fails on main but for "rotated": it waited for
// the next article or rotation.
func TestDnewslinkPeerClosesAtOffer(t *testing.T) {
	requireProcessInspection(t, false)
	for _, c := range []struct {
		name            string
		stream, rotated bool
	}{{"streaming", true, false}, {"IHAVE", false, false}, {"streaming, rotated", true, true}, {"IHAVE, rotated", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			hold := make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			defer release()
			p := newIdlePeer(t, &idlePeer{atOffer: true, stream: c.stream, hold: hold})
			s := NewSite(t, SiteOptions{NoStart: true, Setup: linkBin, Newsfeeds: strings.ReplaceAll(
				d425Feeds(p.port, "", "    realtime on\n"), "label "+OutLabel, "label rt")})
			q := newRtQueue(t, s)
			out, done := rtLink(t, s, p.port, nil, "-N", "1")
			outqKillLinks(t, s) // before rtLink's cleanup, which waits for all that write to out
			testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { n, _, _ := p.count(); return n == 1 })
			time.Sleep(4 * time.Second) // idle
			id := q.add("B.0001")
			if c.rotated {
				q.rotate()
			}
			release()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatalf("dnewslink has not ended after it gave up on its peer\n%s", out.String())
			}
			if !c.rotated {
				q.rotate()
			}
			time.Sleep(time.Second)
			if n, _, _ := p.count(); n > 2 {
				t.Errorf("%d connections in all, want 2 at most\n%s", n, out.String())
			}
			if pids := append(sitePids(t, s, "dnewslink"), sitePids(t, s, "dspoolout")...); len(pids) != 0 {
				t.Errorf("dnewslink gave up on its peer and started a replacement: %v", pids)
			}
			if b := dnlQueue(t, s, "rt.S00000"); b != "D.00000001/B.0001 "+id+" 100,99\n" {
				t.Errorf("the rotated queue file does not have the article that was not sent: %q\n%s", b, out.String())
			}
		})
	}
}

// TestDspooloutNobatchNextArticle (D-699): a realtime feed with nobatch and no dnewslink that sends:
// none has run yet, or the one before gave up on its peer ("gave up", as above; "503": the peer
// answers the offer with 503, stays connected and does not answer QUIT). dspoolout runs, and
// then an article comes. The realtime dnewslink of that run has to send it.
//
// Fails on main: dspoolout started none ("none yet"), or found the queue file still locked ("gave up").
// The next run renamed the queue file with the article, and with nobatch nothing sent it.
func TestDspooloutNobatchNextArticle(t *testing.T) {
	for _, name := range []string{"none yet", "gave up", "503 streaming", "503 IHAVE"} {
		t.Run(name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s, _ := d425Site(t, peer, "    realtime on\n    nobatch on\n")
			q := newRtQueue(t, s, OutLabel)
			if name != "none yet" {
				p := &idlePeer{atOffer: name == "gave up", stream: name != "503 IHAVE"}
				if !p.atOffer {
					p.reject = make(chan struct{}, 1)
				}
				newIdlePeer(t, p)
				_, _, done := startDnewslink(t, s, nil, "-h", "127.0.0.1", "-b", OutLabel,
					"-P", strconv.Itoa(p.port), "-r-1", "-w", "1", "-N", "100")
				testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { n, _, _ := p.count(); return n == 1 })
				first := q.add("B.0001")
				if p.reject != nil {
					select {
					case <-p.reject:
					case <-time.After(10 * time.Second):
						t.Fatal("peer did not receive the offer")
					}
				}
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("dnewslink did not exit after giving up on the peer")
				}
				if b := dnlQueue(t, s, OutLabel); b != "D.00000001/B.0001 "+first+" 100,99\n" {
					t.Errorf("want the unsent queue entry unchanged, got %q", b)
				}
			}
			out := s.Run(t, "dspoolout")
			id := q.add("B.0001")
			sent := func() bool { return outqTaken(got, id) }
			if outqWithin(15*time.Second, sent) {
				return
			}
			out += s.Run(t, "dspoolout")
			t.Errorf("the article was not sent; after the next dspoolout run, sent: %v, in the queue files %q\n%s",
				outqWithin(5*time.Second, sent), outqFilesWith(t, s, id), out)
		})
	}
}

// TestDnewslinkRealtimeCountUsedUp (D-485): a realtime feed with nobatch and no connlife. The
// realtime dnewslink may take two queue files here (-N 2; dspoolout gives it 100) and rotates
// with dspoolout. After the second it ends, and a new realtime dnewslink goes on with the
// active queue file at once: the article there reaches the peer without another dspoolout
// run, the one after the next run too, and there is one dnewslink all the time.
//
// Before, nothing read the active queue file until that next run, which renamed it, and with
// nobatch nothing sent the renamed file.
func TestDnewslinkRealtimeCountUsedUp(t *testing.T) {
	requireProcessInspection(t, false)
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s := NewSite(t, SiteOptions{Setup: linkBin, Newsfeeds: outqFeeds(peer.Port(), "",
		"    realtime on\n    rtflush\n    nobatch on\n    startdelay -1\n", "")})
	outqKillLinks(t, s)
	// Its output goes to a file: the new dnewslink inherits it, and a pipe would not end.
	outName := filepath.Join(t.TempDir(), "dnewslink.out")
	outFile, err := os.Create(outName)
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()
	cmd := exec.Command(filepath.Join(s.Bin, "dnewslink"), "-d", "-h", "127.0.0.1", "-b", OutLabel,
		"-P", strconv.Itoa(peer.Port()), "-r-1", "-N", "2")
	cmd.Dir = filepath.Join(s.Dir, "dqueue")
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	output := func() string {
		b, _ := os.ReadFile(outName)
		return string(b)
	}
	testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { return peer.Accepted() > 0 })

	var ids []string
	article := func(what string) {
		t.Helper()
		ids = append(ids, s.Inject(t, "e2e.test", 1)...)
		if !outqWithin(15*time.Second, func() bool { return outqTaken(got, ids...) }) {
			t.Errorf("%s: article %d is not at the peer after 15 s; dnewslinks: %v", what, len(ids), sitePids(t, s, "dnewslink"))
		}
	}
	article("first queue file")
	s.Run(t, "dspoolout")
	article("second queue file")
	s.Run(t, "dspoolout")
	article("after the last queue file of the first dnewslink")
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("setup: dnewslink -N 2 has not ended after two rotations\n%s", output())
	}
	if pids := sitePids(t, s, "dnewslink"); len(pids) != 1 {
		t.Errorf("dnewslinks after the first one has ended: %v, want 1", pids)
	}
	for range 2 {
		s.Run(t, "dspoolout")
		article("with the new dnewslink")
	}
	if pids := sitePids(t, s, "dnewslink"); len(pids) != 1 {
		t.Errorf("dnewslinks at the end: %v, want 1", pids)
	}
	outqCheck(t, s, got, "at the end", ids)
	if t.Failed() {
		t.Logf("queue files %v; the first dnewslink:\n%s", d425Queue(t, filepath.Join(s.Dir, "dqueue")), output())
	}
}

// TestDspooloutLabelLikeOption (D-485): dspoolout and dnewslink pass a label that starts with -C
// on as a label, and not as the diablo.config to read: its queue is sent, by a batch dnewslink
// and by a realtime one that diablo notifies.
func TestDspooloutLabelLikeOption(t *testing.T) {
	requireProcessInspection(t, false)
	const label = "-Cwest"
	for _, c := range []struct{ name, opts string }{{"batch", ""}, {"realtime", "    realtime notify\n"}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{Setup: linkBin, Newsfeeds: strings.ReplaceAll(
				outqFeeds(peer.Port(), "", c.opts, ""), "label "+OutLabel, "label "+label)})
			outqKillLinks(t, s)
			var ids []string
			for i := range 2 {
				ids = append(ids, s.Inject(t, "e2e.test", 1)...)
				if !outqWithin(15*time.Second, func() bool {
					// as cron does; the second article goes to the realtime dnewslink without it
					if !outqTaken(got, ids...) && (i == 0 || c.name == "batch") {
						s.Run(t, "dspoolout")
						time.Sleep(500 * time.Millisecond)
					}
					return outqTaken(got, ids...)
				}) {
					t.Fatalf("article %d is not at the peer after 15 s; queue files with it: %q\n%s", i+1, outqFilesWith(t, s, ids[i]), generalLog(s))
				}
			}
			outqCheck(t, s, got, "at the end", ids)
		})
	}
}

// TestDnewslinkReplacementOptions (D-485): dspoolout runs with -B and with -f, for a label with
// a priority. Its realtime dnewslink ends after one queue file (a script adds -N 1 to its
// command line) or by connlife, and so does the next one: each has the command line of the
// first and no higher nice value. The default dnewsfeeds has the label too, with another
// maxstream. For the third one it has lost the label, which does not matter, and the file of -f
// has a startdelay, which is not for a replacement. A label that dspoolout -J cannot start is
// named in the general log.
//
// Before, a replacement had no -B, was looked up in the default dnewsfeeds, waited startdelay
// seconds, and its nice value was the priority higher each time.
func TestDnewslinkReplacementOptions(t *testing.T) {
	requireProcessInspection(t, false)
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skipf("reads the nice value with ps: %v", err)
	}
	for _, c := range []struct{ name, label, opts, args string }{
		{"end of -N", "-west", "", "-N 1"},
		{"connlife", "rt", "    connlife 1\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := newIdlePeer(t, &idlePeer{stream: true})
			feeds := func(maxstream string) string {
				return strings.ReplaceAll(d425Feeds(p.port, "", "    realtime on\n    nobatch on\n    priority 3\n    maxstream "+maxstream+"\n"+c.opts),
					"label "+OutLabel, "label "+c.label)
			}
			var starts string
			s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: feeds("7"), Setup: func(tb testing.TB, s *Site) {
				starts = filepath.Join(s.Dir, "starts")
				outqScript(tb, s, "dnewslink", fmt.Sprintf("echo \"nice $(ps -o nice= -p $$) $*\" >> '%s'\nexec '%s/dnewslink' \"$@\" %s", starts, s.Bin, c.args))
			}})
			s.WriteFile(t, "other.feeds", feeds("8"))
			outqKillLinks(t, s)
			q := newRtQueue(t, s, c.label)

			q.add("B.0001") // dspoolout starts nothing for a label without a queue file
			var first string
			var nice, firstNice int
			for i := range 3 {
				s.Run(t, "dspoolout", "-B", "127.0.0.1", "-f", filepath.Join(s.Dir, "other.feeds"))
				id := q.add("B.0001")
				var lines []string
				if !outqWithin(15*time.Second, func() bool {
					b, _ := os.ReadFile(starts)
					lines = strings.SplitAfter(string(b), "\n")
					return len(lines) > i+1
				}) {
					t.Fatalf("dnewslink %d was not started; those before:\n%s", i+1, strings.Join(lines, ""))
				}
				if _, err := fmt.Sscanf(lines[i], "nice %d", &nice); err != nil {
					t.Fatalf("setup: %v: %q", err, lines[i])
				}
				_, args, _ := strings.Cut(lines[i], " -h ")
				if i == 0 {
					first, firstNice = args, nice
				}
				if args != first || nice > firstNice || !strings.Contains(args, " -B127.0.0.1 ") || !strings.Contains(args, " -M8 ") {
					t.Errorf("dnewslink %d, started with\n%snot with the options and the nice value of the first one:\n%s", i+1, lines[i], lines[0])
				}
				testkit.WaitFor(t, 15*time.Second, "the next article", p.has(id))
				time.Sleep(1100 * time.Millisecond) // connlife
				if i == 1 {
					// Renamed: in a file written in place a dnewslink can find no label, and ends.
					s.WriteFile(t, "other.feeds.new", feeds("8\n    startdelay 60"))
					if err := os.Rename(filepath.Join(s.Dir, "other.feeds.new"), filepath.Join(s.Dir, "other.feeds")); err != nil {
						t.Fatal(err)
					}
					s.WriteFile(t, "dnewsfeeds", GlobalLabel)
					time.Sleep(1100 * time.Millisecond) // dnewslink looks once a second
				}
			}

			s.Run(t, "dspoolout", "-J", "none")
			if want := "label none: no new realtime dnewslink started: "; !strings.Contains(generalLog(s), want) {
				t.Errorf("no %q in the general log", want)
			}
		})
	}
}

// fastTimeSource is an LD_PRELOAD shim: time() runs 60 times as fast, a minute per second.
const fastTimeSource = `#include <time.h>

time_t
time(time_t *p)
{
    static struct timespec start;
    struct timespec now;
    time_t t;

    clock_gettime(CLOCK_REALTIME, &now);
    if (start.tv_sec == 0)
	start = now;
    t = start.tv_sec + (now.tv_sec - start.tv_sec) * 60 +
	(now.tv_nsec - start.tv_nsec) / 16666667;
    if (p != 0)
	*p = t;
    return(t);
}
`

// TestDnewslinkClosesOldSpoolFiles (D-522, Linux): a realtime dnewslink that is never idle and
// whose queue file is rotated once a minute. The spool file of the first article is removed
// after that article was sent, as dexpire does. dnewslink closes a spool file about 5 minutes
// after it opened it, so the removed one must be closed within a few minutes more. dnewslink's
// clock runs 60 times as fast here: a rotation each second, and 40 seconds for all of it.
//
// Before, the timer of that check began again with each queue file and never got to its 100
// seconds, so the removed file stayed open, and its disk space in use.
func TestDnewslinkClosesOldSpoolFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the open files of dnewslink from /proc/<pid>/fd")
	}
	so := preloadShim(t, "fasttime", fastTimeSource)
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s := NewSite(t, SiteOptions{NoStart: true})
	q := newRtQueue(t, s)
	old := filepath.Join(s.Dir, "spool", "news", "D.00000001", "B.0001")
	if err := os.WriteFile(filepath.Join(filepath.Dir(old), "B.0002"), dnlArticles(), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, out, _ := startDnewslink(t, s, []string{lockFaultEnv(so)}, "-d", "-h", "127.0.0.1", "-b", "rt",
		"-P", strconv.Itoa(peer.Port()), "-r-1", "-N", "100")
	open := func() bool {
		dir := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("dnewslink has ended: %v\n%s", err, out.String())
		}
		return slices.ContainsFunc(fds, func(fd os.DirEntry) bool {
			l, _ := os.Readlink(filepath.Join(dir, fd.Name()))
			return strings.HasPrefix(l, old)
		})
	}
	first := q.add("B.0001")
	testkit.WaitFor(t, 10*time.Second, "the first article", func() bool { return outqTaken(got, first) })
	if !open() {
		t.Fatal("setup: dnewslink does not have the spool file of the first article open")
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	start, rotated := time.Now(), time.Now()
	for open() {
		if time.Since(start) > 40*time.Second {
			t.Fatalf("dnewslink still has the removed spool file open after %d queue files, 40 minutes on its clock", q.seq)
		}
		q.add("B.0002")
		if time.Since(rotated) >= time.Second {
			q.rotate()
			rotated = time.Now()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("closed after %.0f minutes on dnewslink's clock and %d queue files", time.Since(start).Seconds(), q.seq)
}
