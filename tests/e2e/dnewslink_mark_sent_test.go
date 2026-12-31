package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-757: a realtime dnewslink (-r) that is started again reads its queue file from the
// beginning. It marks the line of an article with a # over its first byte once the peer has
// given its final answer, and skips the marked lines.

// markPeer is a peer without a history, like dreaderd: it takes an article as often as it is
// sent. It answers CHECK 238, TAKETHIS 239, IHAVE 335 and the article after that 235, unless
// answer gives another code. "close" closes the connection, "none" gives no answer.
type markPeer struct {
	*fakeserver.Server
	ihave  bool                              // no MODE STREAM
	answer func(cmd string, i, n int) string // to the n-th cmd (from 1) for article i; cmd "article": the article after a 335
	gather map[string]int                    // the first so many cmd are answered together, the last one first

	mu    sync.Mutex
	conn  *fakeserver.Conn // the newest connection
	seen  map[string]int   // "cmd i": how often
	taken map[int]int      // copies taken of each article
	held  map[string][]string
	got   collector // the Message-IDs of all copies taken
	since []int     // the articles offered since the last call of offers
}

func newMarkPeer(t *testing.T, p *markPeer) *markPeer {
	p.seen, p.taken, p.held = map[string]int{}, map[int]int{}, map[string][]string{}
	h := fakeserver.LineHandler(p.line)
	p.Server = fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
		p.mu.Lock()
		p.conn = c
		p.mu.Unlock()
		h(c)
	}})
	return p
}

func (p *markPeer) line(c *fakeserver.Conn, line string) ([]string, bool) {
	f := strings.Fields(line)
	if len(f) == 0 {
		return nil, false
	}
	cmd, id, i := strings.ToLower(f[0]), "", 0
	if len(f) > 1 {
		id = f[1]
		fmt.Sscanf(id, "<rt%d@", &i)
	}
	switch cmd {
	case "mode":
		if p.ihave {
			return []string{"501 no streaming"}, false
		}
		return []string{"203 ok"}, false
	case "quit":
		return []string{"205 bye"}, true
	case "check", "ihave", "takethis":
	default:
		return []string{"500 what"}, false
	}
	if cmd == "takethis" {
		if _, err := c.ReadDotBlock(); err != nil {
			return nil, true
		}
	}
	code := p.code(cmd, i, id)
	if code == "335" {
		if c.WriteLines("335 send it") != nil {
			return nil, true
		}
		if _, err := c.ReadDotBlock(); err != nil {
			return nil, true
		}
		code = p.code("article", i, id)
	}
	switch code {
	case "close":
		return nil, true
	case "none":
		return nil, false
	}
	reply := []string{code + " " + id}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := p.gather[cmd]; len(p.held[cmd]) < n {
		p.held[cmd] = append(reply, p.held[cmd]...)
		if len(p.held[cmd]) < n {
			return nil, false
		}
		reply = p.held[cmd]
	}
	return reply, false
}

func (p *markPeer) code(cmd string, i int, id string) string {
	p.mu.Lock()
	key := cmd + " " + strconv.Itoa(i)
	p.seen[key]++
	n := p.seen[key]
	if cmd != "article" && !slices.Contains(p.since, i) {
		p.since = append(p.since, i)
	}
	p.mu.Unlock()
	code := ""
	if p.answer != nil {
		code = p.answer(cmd, i, n)
	}
	if code == "" {
		code = map[string]string{"check": "238", "takethis": "239", "ihave": "335", "article": "235"}[cmd]
	}
	if code == "239" || code == "235" {
		p.mu.Lock()
		p.taken[i]++
		p.mu.Unlock()
		p.got.add(id, nil)
	}
	return code
}

// has returns how many of the articles from..to were taken.
func (p *markPeer) has(from, to int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for i := from; i <= to; i++ {
		if p.taken[i] > 0 {
			n++
		}
	}
	return n
}

// offers returns the articles that were offered since the last call.
func (p *markPeer) offers() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.since
	p.since = nil
	slices.Sort(l)
	return l
}

// once fails the test unless the articles from..to were taken once each.
func (p *markPeer) once(t *testing.T, from, to int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var twice, missing []int
	for i := from; i <= to; i++ {
		switch n := p.taken[i]; {
		case n == 0:
			missing = append(missing, i)
		case n > 1:
			twice = append(twice, i)
		}
	}
	if len(twice)+len(missing) > 0 {
		t.Errorf("of the articles %d to %d the peer got %d more than once: %v, and %d not at all: %v",
			from, to, len(twice), twice, len(missing), missing)
	}
}

// markStart starts a realtime dnewslink for dqueue/rt.
func markStart(t *testing.T, s *Site, p *markPeer, env []string, args ...string) (*exec.Cmd, *outBuffer, chan struct{}) {
	t.Helper()
	return startDnewslink(t, s, env, append([]string{"-d", "-Aall", "-r", "-b", "rt", "-h", "127.0.0.1",
		"-P", strconv.Itoa(p.Port()), "-N", "100", "-t", "30", "-w", "1"}, args...)...)
}

// markStop ends dnewslink with sig and waits for its end.
func markStop(t *testing.T, cmd *exec.Cmd, done chan struct{}, sig syscall.Signal) {
	t.Helper()
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("dnewslink has not ended after %v", sig)
	}
}

// marks compares the queue file name with the lines orig it had at first. Only the first byte
// of a line may have changed, into a #. It returns a # for each of those lines and a . for the
// others.
func marks(t *testing.T, s *Site, name, orig string) string {
	t.Helper()
	have, r := dnlQueue(t, s, name), []byte{}
	if len(have) < len(orig) {
		t.Fatalf("dqueue/%s is shorter now:\n%s\nwas\n%s", name, have, orig)
	}
	have = have[:len(orig)]
	for at, l := range strings.SplitAfter(orig, "\n") {
		if l == "" {
			break
		}
		h := have[:len(l)]
		have = have[len(l):]
		switch {
		case h == l:
			r = append(r, '.')
		case h == "#"+l[1:]:
			r = append(r, '#')
		default:
			t.Fatalf("line %d of dqueue/%s is %q, was %q", at+1, name, h, l)
		}
	}
	return string(r)
}

// waitMarks waits until the lines of the queue file have the marks want, and fails the test
// (which goes on) if they do not get them.
func waitMarks(t *testing.T, s *Site, name, orig, want string) {
	t.Helper()
	var have string
	if !outqWithin(5*time.Second, func() bool { have = marks(t, s, name, orig); return have == want }) {
		t.Errorf("the marked lines of dqueue/%s are %s, want %s", name, have, want)
	}
}

// markWait waits for ok; dnewslink's output is in the message if it does not come.
func markWait(t *testing.T, out *outBuffer, what string, ok func() bool) {
	t.Helper()
	if !outqWithin(30*time.Second, ok) {
		t.Fatalf("not within 30 seconds: %s\n%s", what, out.String())
	}
}

// TestDnewslinkMarkRestart (D-757): 40 articles reach the peer, the feed is idle, and dnewslink
// is ended by SIGTERM or SIGKILL and started again. Then one more article comes. Over CHECK and
// TAKETHIS, over TAKETHIS alone (-I) and over IHAVE; "idle": every article is taken once;
// "no answer": the peer has not answered the last article when dnewslink ends (over CHECK also
// not the offer of the one before): those go out again, and only those.
//
// Fails on main: the 40 articles are taken twice.
func TestDnewslinkMarkRestart(t *testing.T) {
	const total = 40
	for _, mode := range []string{"check", "takethis", "ihave"} {
		for _, noAnswer := range []bool{false, true} {
			for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
				name := mode + ", idle"
				if noAnswer {
					name = mode + ", no answer"
				}
				t.Run(name+", "+map[syscall.Signal]string{syscall.SIGTERM: "TERM", syscall.SIGKILL: "KILL"}[sig], func(t *testing.T) {
					t.Parallel()
					p := newMarkPeer(t, &markPeer{ihave: mode == "ihave", answer: func(cmd string, i, n int) string {
						if noAnswer && n == 1 && (i == total && (cmd == "takethis" || cmd == "article") || i == total-1 && cmd == "check") {
							return "none"
						}
						return ""
					}})
					s := NewSite(t, SiteOptions{NoStart: true})
					q := newRtQueue(t, s)
					for range total {
						q.add("B.0001")
					}
					orig := dnlQueue(t, s, "rt")
					var args []string
					if mode == "takethis" {
						args = []string{"-I"}
					}
					again, want := []int{total + 1}, strings.Repeat("#", total)
					if noAnswer {
						again, want = []int{total, total + 1}, strings.Repeat("#", total-1)+"."
						if mode == "check" {
							again, want = []int{total - 1, total, total + 1}, strings.Repeat("#", total-2)+".."
						}
					}

					cmd, out, done := markStart(t, s, p, nil, args...)
					markWait(t, out, "the articles at the peer", func() bool {
						p.mu.Lock()
						defer p.mu.Unlock()
						// Wait for the body. The peer may still be sending 335 after IHAVE.
						return p.seen["takethis "+strconv.Itoa(total)]+p.seen["article "+strconv.Itoa(total)] > 0 &&
							len(p.taken) == total+1-len(again)
					})
					waitMarks(t, s, "rt", orig, want)
					markStop(t, cmd, done, sig)
					p.offers()

					cmd, out, done = markStart(t, s, p, nil, args...)
					q.add("B.0001")
					markWait(t, out, "the new article at the peer", func() bool { return p.has(1, total+1) == total+1 })
					p.once(t, 1, total+1)
					if o := p.offers(); !slices.Equal(o, again) {
						t.Errorf("offered after the restart: %v, want %v", o, again)
					}
					markStop(t, cmd, done, sig)
				})
			}
		}
	}
}

// TestDnewslinkMarkAnswers (D-757): only the line of an article with a final answer is marked,
// and it is the line of that article. Eight lines:
//
//	            over CHECK and TAKETHIS             over IHAVE                    marked
//	1           438                                 435                           yes
//	2           239                                 235                           yes
//	3           439                                 437 to the offer              yes
//	4           437 to TAKETHIS (old servers)       437 to the article            yes
//	5           238, but the entry is corrupt       335, the same                 no
//	6           431 to CHECK                        436 to the offer              no, see below
//	7           431 to TAKETHIS, always             436 to the article, always    no
//	8           article 2 again, still in the       article 2 again, 435          no / yes
//	            stream: no answer of its own
//
// The peer answers the CHECKs and the TAKETHIS in another order than they came, the last one
// first. Then the file is rotated, so dnewslink offers 6 and 7 again. The connection is lost at
// that offer of 6; on the next one it is taken, and its line in the rotated file is marked. The
// file is kept for 7. A batch run of it, as dspoolout starts it, offers only the lines without
// a mark, and the file is gone.
//
// Fails on main: no line is marked, and the batch run offers all.
func TestDnewslinkMarkAnswers(t *testing.T) {
	for _, c := range []struct {
		name    string
		peer    *markPeer
		answers map[string]string // "cmd article"
		again   string            // the command of the second offer of 6 that ends the connection
		first   string            // the marks before the rotation
		last    string            // and after it
		batch   []int             // what the batch run offers
	}{
		{"streaming", &markPeer{gather: map[string]int{"check": 7, "takethis": 4}},
			map[string]string{"check 1": "438", "takethis 3": "439", "takethis 4": "437", "check 6": "431", "takethis 7": "431"},
			"check", "####....", "####.#..", []int{2, 5, 7}},
		{"IHAVE", &markPeer{ihave: true},
			map[string]string{"ihave 1": "435", "ihave 3": "437", "article 4": "437", "article 5": "437", "ihave 6": "436", "article 7": "436"},
			"ihave", "####...#", "####.#.#", []int{5, 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			batch := false
			c.peer.answer = func(cmd string, i, n int) string {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case batch:
					return ""
				case i == 6 && cmd == c.again && n == 2:
					return "close"
				case i == 2 && cmd == "ihave" && n == 2:
					return "435"
				case i == 6 && n > 2:
					return ""
				}
				return c.answers[cmd+" "+strconv.Itoa(i)]
			}
			p := newMarkPeer(t, c.peer)
			s := NewSite(t, SiteOptions{NoStart: true})
			q := newRtQueue(t, s)
			var orig string
			for _, i := range []int{1, 2, 3, 4, 5, 6, 7, 2} {
				off := i * 100
				if i == 5 {
					off = 2 << 20 // behind the end of the spool file
				}
				orig += fmt.Sprintf("D.00000001/B.0001 <rt%d@e2e.test> %d,99\n", i, off)
			}
			if err := os.WriteFile(filepath.Join(q.dir, "rt"), []byte(orig), 0o644); err != nil {
				t.Fatal(err)
			}

			cmd, out, done := markStart(t, s, p, nil)
			markWait(t, out, "the first answers for all articles", func() bool {
				l := rcuFeedlog(s)
				return strings.Count(l, " deferred ") == 2 && strings.Contains(l, "<rt5@e2e.test> bad") && p.has(2, 2) == 1
			})
			waitMarks(t, s, "rt", orig, c.first)

			q.rotate()
			markWait(t, out, "the end of the rotated file", func() bool { return strings.Contains(out.String(), "rotated queue file kept: ") })
			if want := "rotated queue file kept: 1 entries not sent"; !strings.Contains(out.String(), want) {
				t.Errorf("the log has no %q", want)
			}
			if !strings.Contains(out.String(), "attempting to reconnect") {
				t.Error("setup: the connection was not lost at the second offer of article 6")
			}
			waitMarks(t, s, "rt.S00000", orig, c.last)
			// The log comes before QUIT and close. Wait for the lock to be released.
			markStop(t, cmd, done, syscall.SIGTERM)

			mu.Lock()
			batch = true
			mu.Unlock()
			p.offers()
			bout, err := s.TryRun("dnewslink", "-D", "-S", "0", "-N", "1", "-b", "rt.S%05d", "-h", "127.0.0.1",
				"-P", strconv.Itoa(p.Port()), "-t", "5", "-w", "1")
			if o := p.offers(); !slices.Equal(o, c.batch) {
				t.Errorf("the batch run offered %v, want %v", o, c.batch)
			}
			if left := dnlQueue(t, s, "rt.S00000"); !strings.HasPrefix(left, "<missing") {
				t.Errorf("rt.S00000 is still there after the batch run:\n%s", left)
			}
			if p.once(t, 6, 7); t.Failed() {
				t.Logf("realtime dnewslink:\n%s\nbatch run: %v\n%s", out.String(), err, bout)
			}
		})
	}
}

// TestDnewslinkMarkReconnect (D-757): the connection is lost with entries in the stream, and
// dnewslink offers them again on a new one. Twelve articles. On the first connection 1 gets
// 239, 2 gets 439, 5 gets 438, 4 is deferred with 431, and the others have no answer. On the
// second one 9 has no answer again, the others are taken: every line but those of 4 and 9 is
// marked. dnewslink is killed and started again, and offers only those two.
//
// Fails on main: no line is marked, and the restart offers all twelve.
func TestDnewslinkMarkReconnect(t *testing.T) {
	const total = 12
	p := newMarkPeer(t, &markPeer{answer: func(cmd string, i, n int) string {
		switch {
		case i == 2 && cmd == "takethis":
			return "439"
		case i == 5:
			return "438"
		case i == 4 && n == 1 && cmd == "check":
			return "431"
		case n == 1 && (cmd == "takethis" && (i == 3 || i == 6) || cmd == "check" && i > 6):
			return "none"
		case n == 1 && i == 9 && cmd == "takethis":
			return "none"
		}
		return ""
	}})
	s := NewSite(t, SiteOptions{NoStart: true})
	q := newRtQueue(t, s)
	for range total {
		q.add("B.0001")
	}
	orig := dnlQueue(t, s, "rt")
	cmd, out, done := markStart(t, s, p, nil)
	markWait(t, out, "all offers at the peer, and its answers for 1, 2, 4 and 5", func() bool {
		l := rcuFeedlog(s)
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.seen["takethis 3"] == 1 && p.seen["takethis 6"] == 1 && p.seen["check 12"] == 1 &&
			strings.Contains(l, "<rt1@e2e.test> accepted") && strings.Contains(l, "<rt2@e2e.test> rejected") &&
			strings.Contains(l, "<rt4@e2e.test> deferred") && strings.Contains(l, "<rt5@e2e.test> refused")
	})
	waitMarks(t, s, "rt", orig, "##..#.......")
	p.mu.Lock()
	c := p.conn
	p.mu.Unlock()
	if c == nil {
		t.Fatalf("no connection\n%s", out.String())
	}
	_ = c.Raw().Close()
	markWait(t, out, "the articles on the second connection", func() bool { return p.has(1, total) == total-4 })
	waitMarks(t, s, "rt", orig, "###.####.###")
	markStop(t, cmd, done, syscall.SIGKILL)
	p.offers()

	_, out, _ = markStart(t, s, p, nil)
	markWait(t, out, "the rest after the restart", func() bool { return p.has(1, total) == total-2 })
	waitMarks(t, s, "rt", orig, strings.Repeat("#", total))
	if o := p.offers(); !slices.Equal(o, []int{4, 9}) {
		t.Errorf("offered after the restart: %v, want [4 9]", o)
	}
	p.once(t, 1, 1)
	p.once(t, 3, 4)
	p.once(t, 6, total)
	if n := p.Accepted(); n != 3 {
		t.Errorf("%d connections, want 3", n)
	}
}

// TestDnewslinkMarkSpoolAway (D-757): the spool directory of three of six articles is missing
// at the start, as with a spool that is not mounted yet. dnewslink takes them for expired and
// goes on, but does not mark them. The directory comes back, dnewslink is started again, and
// the three articles are sent.
//
// Fails on main: the other three are sent twice.
func TestDnewslinkMarkSpoolAway(t *testing.T) {
	p := newMarkPeer(t, &markPeer{})
	s := NewSite(t, SiteOptions{NoStart: true})
	q := newRtQueue(t, s)
	for i := range 6 {
		q.add([]string{"B.0001", "../D.00000002/B.0001"}[i%2])
	}
	orig := dnlQueue(t, s, "rt")
	cmd, out, done := markStart(t, s, p, nil)
	markWait(t, out, "all six entries", func() bool {
		return strings.Count(rcuFeedlog(s), " gone ") == 3 && p.has(1, 6) == 3
	})
	waitMarks(t, s, "rt", orig, "#.#.#.")
	if o := p.offers(); !slices.Equal(o, []int{1, 3, 5}) {
		t.Errorf("offered without the directory: %v, want [1 3 5]", o)
	}
	markStop(t, cmd, done, syscall.SIGTERM)

	dir := filepath.Join(s.Dir, "spool", "news", "D.00000002")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "B.0001"), dnlArticles(), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out, _ = markStart(t, s, p, nil)
	markWait(t, out, "the articles of the directory", func() bool { return p.has(1, 6) == 6 })
	waitMarks(t, s, "rt", orig, "######")
	p.once(t, 1, 6)
}

// TestDnewslinkMarkWhileAppending (D-757): diablo appends to the queue file of a realtime label
// while dnewslink marks lines in it. Ten times dnewslink is started, 30 articles come in, and
// it is killed at once. Every line stays whole, and no article is lost. Each kill may cost the
// articles whose answer had not come, 16 at most (the window), and when all is sent, one more
// restart sends nothing again.
//
// Fails on main: each start sends all articles again.
func TestDnewslinkMarkWhileAppending(t *testing.T) {
	const rounds, each = 10, 30
	p := newMarkPeer(t, &markPeer{})
	got := &p.got
	s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(p.Port(), "", "    realtime flush\n", "")})
	start := func() (*exec.Cmd, chan struct{}) {
		cmd, _, done := startDnewslink(t, s, nil, "-r", "-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(p.Port()), "-I", "-N", "100", "-w", "1")
		return cmd, done
	}
	var ids []string
	for range rounds {
		cmd, done := start()
		ids = append(ids, s.Inject(t, "e2e.test", each)...)
		markStop(t, cmd, done, syscall.SIGKILL)
	}
	cmd, done := start()
	marked := func() int { return strings.Count("\n"+dnlQueue(t, s, OutLabel), "\n#") }
	if !outqWithin(10*time.Second, func() bool { return outqTaken(got, ids...) && marked() == len(ids) }) {
		t.Errorf("%d of %d lines are marked, all articles at the peer: %v", marked(), len(ids), outqTaken(got, ids...))
	}
	markStop(t, cmd, done, syscall.SIGKILL)
	lines := strings.Split(strings.TrimSuffix(dnlQueue(t, s, OutLabel), "\n"), "\n")
	if len(lines) != len(ids) {
		t.Errorf("the queue file has %d lines for %d articles", len(lines), len(ids))
	}
	for i, l := range lines {
		if f := strings.Fields(l); len(f) < 3 || !strings.HasPrefix(f[0][1:], ".") || !strings.Contains(f[0], "/B.") ||
			!slices.Contains(ids, f[1]) || !strings.Contains(f[2], ",") {
			t.Errorf("line %d is damaged: %q", i+1, l)
		}
	}
	n := len(got.list())
	t.Logf("%d articles, %d copies sent", len(ids), n)
	if most := len(ids) + rounds*16; n > most {
		t.Errorf("the peer got %d copies of %d articles, want %d at most", n, len(ids), most)
	}

	start()
	last := s.Inject(t, "e2e.test", 1)
	if !outqWithin(10*time.Second, func() bool { return outqTaken(got, last...) }) {
		t.Fatal("the last article did not come")
	}
	if more := len(got.list()) - n; more != 1 {
		t.Errorf("the last start sent %d articles, want 1", more)
	}
}

// TestDnewslinkMarkLineChanged (D-757): on a full disk diablo and drequeue cut off again what a
// short write has put into the queue file, and other lines can follow there. The peer holds its
// answer to article 2 until its line is cut off ("cut off"), and article 3 stands in its place
// ("another line"). The answer must leave the file as it is: the cut file must not grow, and
// the other line must not get the mark. After a restart article 3 is sent, and 1 is not.
//
// Fails on main: article 1 is sent twice.
func TestDnewslinkMarkLineChanged(t *testing.T) {
	for _, c := range []string{"cut off", "another line"} {
		t.Run(c, func(t *testing.T) {
			hold := make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			defer release()
			p := newMarkPeer(t, &markPeer{answer: func(cmd string, i, n int) string {
				if i == 2 && cmd == "takethis" {
					<-hold
				}
				return ""
			}})
			s := NewSite(t, SiteOptions{NoStart: true})
			q := newRtQueue(t, s)
			q.add("B.0001")
			first := dnlQueue(t, s, "rt")
			q.add("B.0001")
			cmd, out, done := markStart(t, s, p, nil)
			markWait(t, out, "article 2 at the peer", func() bool {
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.seen["takethis 2"] == 1
			})
			waitMarks(t, s, "rt", first, "#")
			file := filepath.Join(q.dir, "rt")
			if err := os.Truncate(file, int64(len(first))); err != nil {
				t.Fatal(err)
			}
			if c == "another line" {
				q.add("B.0001")
			}
			want := dnlQueue(t, s, "rt")
			release()
			markWait(t, out, "the answer for article 2", func() bool { return strings.Contains(rcuFeedlog(s), "<rt2@e2e.test> accepted") })
			if have := dnlQueue(t, s, "rt"); have != want {
				t.Errorf("the queue file is %q, want %q", have, want)
			}
			markStop(t, cmd, done, syscall.SIGTERM)
			if c == "cut off" {
				q.add("B.0001")
			}
			_, out, _ = markStart(t, s, p, nil)
			markWait(t, out, "article 3 at the peer", func() bool { return p.has(3, 3) == 1 })
			p.once(t, 1, 3)
		})
	}
}

// markFailSource makes every pwrite() to a file whose path holds MARKFAIL_FILE fail with ENOSPC.
const markFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
ssize_t
pwrite(int fd, const void *buf, size_t n, off_t off)
{
    static ssize_t (*real)(int, const void *, size_t, off_t);
    const char *only = getenv("MARKFAIL_FILE");
    char path[4096];

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t, off_t))dlsym(RTLD_NEXT, "pwrite");
    path[0] = 0;
    fdpath(fd, path, sizeof(path));
    if (only != NULL && strstr(path, only) != NULL) {
	errno = ENOSPC;
	return -1;
    }
    return real(fd, buf, n, off);
}

#ifdef __GLIBC__	/* the name pwrite() has with _FILE_OFFSET_BITS=64 */
ssize_t
pwrite64(int fd, const void *buf, size_t n, off64_t off)
{
    return pwrite(fd, buf, n, (off_t)off);
}
#endif
`

// TestDnewslinkMarkFails (D-757): the marks cannot be written. The feed goes on, and the log has
// one line for each queue file, not one for each article: three articles, a rotation, and three
// more. The rotated file is removed as always, since all of it was sent.
//
// Fails on main: nothing is logged, since it does not try to mark anything.
func TestDnewslinkMarkFails(t *testing.T) {
	so := preloadShim(t, "markfail", markFailSource)
	p := newMarkPeer(t, &markPeer{})
	s := NewSite(t, SiteOptions{NoStart: true})
	q := newRtQueue(t, s)
	_, out, _ := markStart(t, s, p, []string{lockFaultEnv(so), "MARKFAIL_FILE=/dqueue/rt"})
	for file := 1; file <= 2; file++ {
		for range 3 {
			q.add("B.0001")
		}
		markWait(t, out, "the articles at the peer", func() bool { return p.has(1, file*3) == file*3 })
		const line = "Cannot mark sent articles in the queue file (inode "
		if !outqWithin(5*time.Second, func() bool { return strings.Count(out.String(), line) == file }) {
			t.Errorf("%d lines in the log about the marks of %d queue files, want one each\n%s", strings.Count(out.String(), line), file, out.String())
		}
		if have := dnlQueue(t, s, "rt"); strings.Contains(have, "#") {
			t.Errorf("setup: a line is marked:\n%s", have)
		}
		if file == 1 {
			q.rotate()
			markWait(t, out, "the end of the rotated file", func() bool { return !exists(filepath.Join(q.dir, "rt.S00000")) })
		}
	}
	p.once(t, 1, 6)
}

// TestDnewslinkMarkRealtimeOnly (D-757): what is not a realtime queue file is not changed: a
// batch file, and a file that comes in on standard input (-p, here with -r). dnewslink has sent
// four articles of five and is killed. A control: passes on main too.
func TestDnewslinkMarkRealtimeOnly(t *testing.T) {
	for _, args := range [][]string{{"-S", "0", "-N", "1", "-b", "rt.S%05d"}, {"-p", "-r", "-b", "spill"}} {
		t.Run(args[0], func(t *testing.T) {
			p := newMarkPeer(t, &markPeer{answer: func(cmd string, i, n int) string {
				if i == 5 && cmd == "takethis" {
					return "none"
				}
				return ""
			}})
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			var orig bytes.Buffer
			for i := 1; i <= 5; i++ {
				fmt.Fprintf(&orig, "D.00000001/B.0001 <rt%d@e2e.test> %d,99\n", i, i*100)
			}
			file := filepath.Join(s.Dir, "dqueue", "rt.S00000")
			if err := os.WriteFile(file, orig.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			in, err := os.OpenFile(file, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			cmd := exec.Command(filepath.Join(s.Bin, "dnewslink"), append(args, "-Aall", "-h", "127.0.0.1", "-P", strconv.Itoa(p.Port()))...)
			cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
			if args[0] == "-p" {
				cmd.Stdin = in
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			testkit.WaitFor(t, 30*time.Second, "four articles accepted", func() bool {
				return strings.Count(rcuFeedlog(s), " accepted ") == 4
			})
			if have := dnlQueue(t, s, "rt.S00000"); have != orig.String() {
				t.Errorf("the file has changed:\n%s", have)
			}
		})
	}
}
