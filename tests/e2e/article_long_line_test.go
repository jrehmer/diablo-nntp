package e2e

// dreaderd: a line of an article can be as long as the largest article of the site
// (readermaxartsize for a post; for an article from a feed or a spool server feedermaxartsize
// too, the limit of the feeder that stored it). What the feeder has stored is served byte for
// byte. A line without an end is still limited, and so is a command line (1 MiB).

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// allNewsfeeds lets PeerIP and 127.0.0.1 (dreaderd) feed, and dreaderd ask for articles.
const allNewsfeeds = GlobalLabel + "label peer\n    inhost " + PeerIP + "\n    addgroup *\nend\n" +
	"label rdr\n    inhost 127.0.0.1\n    addgroup *\nend\n"

// numberedLine is a line of n bytes (the line end not counted) that differs all along, so a
// part that is missing, doubled or in the wrong place shows.
func numberedLine(n int) string {
	var b strings.Builder
	b.Grow(n + 16)
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%08d,", i)
	}
	return b.String()[:n]
}

// longLineBody is a body with a line of n bytes, and dots at the start of lines around it.
func longLineBody(n int) []string {
	return []string{"first", ".one dot", "." + numberedLine(n-1), "..", numberedLine(n / 2), "last"}
}

// feedHeaders feeds the header of article a to the reader s as a header-only feed does.
func feedHeaders(t *testing.T, s *Site, a []string) {
	t.Helper()
	head, body := splitArticle(a)
	id := headerValue(head, "Message-ID")
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(250, "MODE HEADFEED")
	p.ExpectCmd(335, "IHAVE %s", id)
	size := len(strings.Join(a, "\r\n")) + 2
	p.MustSend(client.Stuff(append(head, fmt.Sprintf("Bytes: %d %d", size, len(body)), "")))
	p.ExpectStatus(235, "IHAVE of the header")
	p.ExpectCmd(205, "QUIT")
}

// sameBody reports where the body of a raw reply block differs from body.
func sameBody(t *testing.T, what string, raw []byte, body []string) {
	t.Helper()
	want := []byte(client.Stuff(body))
	if bytes.Equal(raw, want) {
		return
	}
	i := 0
	for i < len(raw) && i < len(want) && raw[i] == want[i] {
		i++
	}
	t.Errorf("%s: %d bytes, want %d; they differ at byte %d: %.60q, want %.60q", what, len(raw), len(want), i, raw[i:], want[i:])
}

// TestReaderArticleLongLine: an article with a body line of 3 MiB and a header line of 100 kB
// that a real feeder has stored comes back through dreaderd as it was sent, by Message-ID and by
// number, from the spool server and from the cache, whatever the feeder's spool format.
func TestReaderArticleLongLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		so   SiteOptions
	}{
		{"text spool", SiteOptions{Config: map[string]string{}}},
		{"wireformat", SiteOptions{Config: map[string]string{"wireformat": "on"}}},
		{"compressed spool", SiteOptions{Config: map[string]string{}, SpoolCtl: compressedSpoolCtl}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.so.Config["feedermaxartsize"] = "10m"
			tc.so.Config["feedermaxheadersize"] = "1m"
			tc.so.Newsfeeds = allNewsfeeds
			f := NewSite(t, tc.so)
			body := longLineBody(3 << 20)
			a := newArticle(msgID(t), "e2e.test", "long line", body...)
			long := "X-Long: " + numberedLine(100000)
			a = append([]string{long}, a...)
			id := lsStore(t, f, a)[0]
			for _, cache := range []string{"off", "on"} {
				t.Run("readercache "+cache, func(t *testing.T) {
					s, px := lsReader(t, f, "", map[string]string{"readercache": cache}, "")
					feedHeaders(t, s, a)
					c := s.Reader(t)
					c.MaxLine = -1
					waitCount(t, c, "e2e.test", 1)
					cmds := []string{"ARTICLE " + id, "BODY " + id, "ARTICLE 1", "BODY 1"}
					for _, cmd := range cmds {
						code, line := c.Cmd("%s", cmd)
						if code != 220 && code != 222 {
							t.Errorf("%s: %q, want the article", cmd, line)
							continue
						}
						raw := c.RawUntilDot()
						if code == 220 {
							head, rest, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
							if !bytes.Contains(append(head, "\r\n"...), []byte(long+"\r\n")) {
								t.Errorf("%s: the long header line is not in the %d bytes of the header", cmd, len(head))
							}
							raw = rest
						}
						sameBody(t, cmd, raw, body)
					}
					c.ExpectCmd(205, "QUIT")
					want := len(cmds)
					if cache == "on" {
						want = 1
					}
					if n := px.count("article"); n != want {
						t.Errorf("dreaderd asked the feeder %d times, want %d", n, want)
					}
				})
			}
		})
	}
}

// TestReaderPathXrefSeveralMegabytes: a Path line of 3 MiB and an Xref line of 4 MiB, with other
// header lines before and between them that are each a little longer than the last, come whole by
// Message-ID with the cluster name in them, from the spool server and from the cache.
func TestReaderPathXrefSeveralMegabytes(t *testing.T) {
	const pathEnd, xrefEnd = "!path.end!not-for-mail", " e2e.last:12345"
	path := countedLine("Path: ", "p%07d.example!", 3<<20, pathEnd)
	xref := countedLine("Xref: spool.example.test e2e.test:1", " e2e.x%07d:77", 4<<20, xrefEnd)
	long := func(i int) string { return fmt.Sprintf("X-Long-%d: ", i) + numberedLine(1<<20+4096*i) }
	for _, cache := range []string{"off", "on"} {
		t.Run("readercache "+cache, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercache": cache}})
			id := msgID(t)
			rest, _ := splitArticle(newArticle(id, "e2e.test", "long Path and Xref"))
			article := func(path, xref string) []string {
				return slices.Concat([]string{long(1), long(2), path, long(3)}, rest[1:], []string{xref, "X-After: 1"})
			}
			st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: article(path, xref), Body: []string{"body", ".dot"}})
			want := article("Path: "+PathHost+"!"+path[len("Path: "):], "Xref: "+PathHost+xref[len("Xref: spool.example.test"):])
			c := s.Reader(t)
			c.MaxLine = -1
			for range 2 {
				c.ExpectCmd(220, "ARTICLE %s", id)
				sameLines(t, "ARTICLE", c.ReadDotLines(), slices.Concat(want, []string{"", "body", ".dot"}))
				c.ExpectCmd(221, "HEAD %s", id)
				sameLines(t, "HEAD", c.ReadDotLines(), want)
			}
			n := map[string]int{"off": 4, "on": 1}[cache]
			if got := spool.Count("ARTICLE"); got != n {
				t.Errorf("the reader asked the spool server %d times, want %d", got, n)
			}
			c.ExpectCmd(205, "QUIT")
		})
	}
}

// TestReaderPostArticleLongLine: a post with a line of 3 MiB goes through dreaderd to a real
// feeder as it was posted, the command behind it in the same write is answered, and a post over
// readermaxartsize is refused: with one line longer than that, or with two that are too long
// together.
func TestReaderPostArticleLongLine(t *testing.T) {
	const max = 10 << 20 // readermaxartsize; the feeder takes more: only dreaderd refuses
	f := NewSite(t, SiteOptions{Newsfeeds: allNewsfeeds, Config: map[string]string{"feedermaxartsize": "20m"}})
	port := f.Addr[strings.LastIndex(f.Addr, ":")+1:]
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: f.Addr, Config: map[string]string{"readermaxartsize": fmt.Sprint(max)},
		Files: map[string]string{"dserver.hosts": "127.0.0.1\ts1p" + port + "\n127.0.0.1\to1p" + port + "\n"}})
	c := s.Reader(t)
	c.MaxLine = -1
	post := func(id string, want int, body ...string) {
		t.Helper()
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(id, "long line") + client.Stuff(body) + "DATE\r\n")
		if code, line, err := c.ReadStatus(); err != nil || code != want {
			t.Fatalf("POST: %q (%v), want %d", line, err, want)
		}
		c.ExpectStatus(111, "DATE behind the article")
	}

	id, body := msgID(t), longLineBody(3<<20)
	post(id, 240, body...)
	c.ExpectCmd(222, "BODY %s", id)
	sameBody(t, "the posted article through dreaderd", c.RawUntilDot(), body)
	p := f.Peer(t)
	p.MaxLine = -1
	p.ExpectCmd(222, "BODY %s", id)
	sameBody(t, "the posted article at the feeder", p.RawUntilDot(), body)

	post(msgID(t), 441, numberedLine(6<<20), numberedLine(6<<20))
	if strings.Contains(generalLog(s), "a line longer than") {
		t.Errorf("two lines under the limit are logged as too long:\n%s", generalLog(s))
	}
	post(msgID(t), 441, "before", numberedLine(max+1), "after")
	// the line over the limit is the whole body, or the first header line
	for _, art := range []string{
		requeuePostHead(msgID(t), "long line") + client.Stuff([]string{numberedLine(max + 1)}),
		"X-Long: " + numberedLine(max+1) + "\r\n" + requeuePostHead(msgID(t), "long line") + "body\r\n.\r\n",
	} {
		c.ExpectCmd(340, "POST")
		c.MustSend(art)
		if _, line, err := c.ReadStatus(); !strings.HasPrefix(line, "441 Article too big") {
			t.Errorf("POST with a line over the limit (%.20q...): %q (%v), want 441 Article too big", art, line, err)
		}
	}
	if want := fmt.Sprintf("a line longer than %d bytes (limit set by readermaxartsize in diablo.config)", max); !strings.Contains(generalLog(s), want) {
		t.Errorf("no log line with %q:\n%s", want, generalLog(s))
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderFeedArticleLongLine: a feed that sends whole articles gets one with a line of 3 MiB
// taken, by IHAVE and TAKETHIS, also with the next article and command right behind it. A command
// line behind an article has the limit for commands again.
func TestReaderFeedArticleLongLine(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	art := func(size int) (string, string) {
		id := msgID(t)
		return id, client.Stuff(newArticle(id, "e2e.test", "long line", longLineBody(size)...))
	}
	p := s.dialFrom(t, PeerIP)
	id, a := art(3 << 20)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(a)
	p.ExpectStatus(235, "IHAVE of an article with a long line")
	id1, a1 := art(3 << 20)
	id2, a2 := art(100)
	id3, a3 := art(3 << 20)
	p.ExpectCmd(203, "MODE STREAM")
	p.MustSend("TAKETHIS " + id1 + "\r\n" + a1 + "TAKETHIS " + id2 + "\r\n" + a2 + "TAKETHIS " + id3 + "\r\n" + a3 + "DATE\r\n")
	p.ExpectStatus(239, "TAKETHIS 1")
	p.ExpectStatus(239, "TAKETHIS 2")
	p.ExpectStatus(239, "TAKETHIS 3")
	p.ExpectStatus(111, "DATE behind the articles")

	// a client may lose the replies when dreaderd closes while it still sends: read the log
	id4, a4 := art(3 << 20)
	_ = p.Send("TAKETHIS " + id4 + "\r\n" + a4 + "X" + strings.Repeat("a", 2*clientMaxLine) + "\r\nDATE\r\n")
	testkit.WaitFor(t, 20*time.Second, "the command line over 1 MiB to be refused", func() bool {
		return strings.Contains(generalLog(s), fmt.Sprintf("line longer than %d bytes", clientMaxLine))
	})
	for {
		code, _, err := p.ReadStatus()
		if err != nil {
			break
		}
		if code == 111 {
			t.Fatal("DATE behind a command line over 1 MiB is answered")
		}
	}
}

// longLineServer answers ARTICLE with a header and one body line of n bytes; with end false the
// line has no end, and the server goes on sending until the connection is closed.
func longLineServer(t *testing.T, n int, end bool) *fakeserver.Server {
	t.Helper()
	chunk := bytes.Repeat([]byte("L"), 1<<16)
	return fakeserver.New(t, fakeserver.Options{Deadline: 120 * time.Second, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "article") {
				_ = c.WriteLines("500 unknown command")
				continue
			}
			w := c.Raw()
			_ = w.SetWriteDeadline(time.Now().Add(60 * time.Second))
			_, err = io.WriteString(w, "220 0 article "+f[1]+"\r\nPath: a!b\r\nNewsgroups: e2e.test\r\nMessage-ID: "+f[1]+"\r\n\r\n")
			for left := n; left > 0 && err == nil; left -= len(chunk) {
				_, err = w.Write(chunk[:min(left, len(chunk))])
			}
			if end && err == nil {
				_, err = io.WriteString(w, "\r\n.\r\n")
			}
			if err != nil {
				return
			}
		}
	}})
}

// memoryBack waits until the memory of dreaderd and its forks is at most limit kB over r0.
func memoryBack(t *testing.T, s *Site, what string, r0, limit int64) {
	t.Helper()
	var d int64
	for range 50 {
		if d = feedTreeAnonKB(t, s.Proc.Pid()) - r0; d <= limit || asanBuild() { // ASan keeps freed memory
			t.Logf("%s: RssAnon of dreaderd and its forks: %+d kB", what, d)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("%s: the memory of dreaderd and its forks grew by %d kB, want at most %d", what, d, limit)
}

// TestReaderFeedLongLineWriteError: when the overview cannot be written, the feed gets a 400 and the
// connection ends, also after an article with a long line.
func TestReaderFeedLongLineWriteError(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	groups := filepath.Join(s.Dir, "spool/group") // a file in its place: no overview can be opened
	if err := os.RemoveAll(groups); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "spool/group", "")
	p := s.dialFrom(t, PeerIP)
	id := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "long line", numberedLine(1<<20))))
	p.ExpectStatus(400, "IHAVE without an overview")
	p.Deadline = 10 * time.Second
	if code, line, err := p.TryCmd("DATE"); err == nil {
		t.Errorf("DATE after the 400: %d %q, want the connection closed", code, line)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Error("the connection is still open after the 400")
	}
}

// TestReaderFeedLargeHeaders: the overview takes a record of up to 512 KiB. An article with larger
// headers is refused, not accepted and then listed nowhere; one just below is listed.
func TestReaderFeedLargeHeaders(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readermaxartsize": "10m"}})
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(203, "MODE STREAM")
	listed := 0
	for _, tc := range []struct {
		size  int // of the long header line
		taken bool
	}{{500000, true}, {523000, true}, {524288, false}, {700000, false}, {3 << 20, false}} {
		id := msgID(t)
		a := append([]string{"X-Long: " + numberedLine(tc.size)}, newArticle(id, "e2e.test", "large headers", "body")...)
		ihave, takethis := 437, 439
		if tc.taken {
			ihave, takethis = 235, 239
			listed += 2
		}
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(a))
		p.ExpectStatus(ihave, fmt.Sprintf("IHAVE with a header line of %d bytes", tc.size))
		id2 := msgID(t)
		p.MustSend("TAKETHIS " + id2 + "\r\n" + strings.Replace(client.Stuff(a), id, id2, 1))
		p.ExpectStatus(takethis, fmt.Sprintf("TAKETHIS with a header line of %d bytes", tc.size))
	}
	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(224, "OVER 1-")
	if n := len(c.ReadDotLines()); n != listed {
		t.Errorf("OVER lists %d articles, want the %d accepted ones", n, listed)
	}
	if !strings.Contains(generalLog(s), "its headers are too large for the overview") {
		t.Error("no log line says why the articles were refused")
	}
}

// TestReaderFeedLargeHeadersTrackonly: with readerxover trackonly no headers are stored, so an
// article with headers of 600 KiB is numbered as any other, and keeps its record in dexpireover -R.
func TestReaderFeedLargeHeadersTrackonly(t *testing.T) {
	st, spool := spoolStore(t)
	cfg := trackonlyConfig(t)
	cfg["readermaxartsize"] = "2m"
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: cfg})
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "small", "body"))
	feedReader(t, s, st, "e2e.test", append([]string{"X-Long: " + numberedLine(600<<10)}, newArticle(msgID(t), "e2e.test", "large headers", "body")...))
	waitGroup(t, s, "211 2 1 2")
	checkSlots(t, s, "before dexpireover", 2, allTrackonly)
	s.Proc.Stop()
	expireOver(t, s, "-a", "-R", "-v")
	checkSlots(t, s, "after dexpireover -a -R", 2, allTrackonly)
	restartReader(t, s)
	waitGroup(t, s, "211 2 1 2")
}

// TestReaderFeedLargeHeadersCrosspost: only the groups that get a number go into the Xref line of
// the overview record: the many groups of a crosspost that the reader does not have do not
// make headers too large that fit without them, nor does one group that is named many times.
// Groups that it has do count.
func TestReaderFeedLargeHeadersCrosspost(t *testing.T) {
	groups := func(n int) string {
		var b strings.Builder
		b.WriteString("e2e.test")
		for i := range n {
			fmt.Fprintf(&b, ",e2e.crosspost.%03d", i)
		}
		return b.String()
	}
	const limit = 512 << 10
	for _, tc := range []struct {
		name       string
		newsgroups string
		has        []string
		code       int
	}{
		{"the reader has one", groups(300), []string{"e2e.test"}, 235},
		{"the reader has all", groups(300), strings.Split(groups(300), ","), 437},
		{"one named 300 times", "e2e.test" + strings.Repeat(",e2e.test", 299), []string{"e2e.test"}, 235},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: tc.has, Config: map[string]string{"readermaxartsize": "2m"}})
			id := msgID(t)
			a := newArticle(id, tc.newsgroups, "crosspost", "body")
			head, _ := splitArticle(a)
			fill := limit - 4096 - len(strings.Join(head, "\r\n")) // the headers end 4 KiB below the limit
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(append([]string{"X-Long: " + numberedLine(fill)}, a...)))
			p.ExpectStatus(tc.code, "IHAVE")
			if tc.code == 235 {
				c := s.Reader(t)
				waitCount(t, c, "e2e.test", 1)
				c.ExpectCmd(224, "OVER 1")
				if l := c.ReadDotLines(); len(l) != 1 || !strings.Contains(l[0], id) {
					t.Errorf("OVER 1: %d lines, want the article", len(l))
				}
			}
		})
	}
}

// TestReaderFeedLargeHeadersGroupAdded: a group of a crosspost is added to the active file while
// dreaderd is about to number the article: the record, which names that group too now, would be
// too long. The article is refused and listed nowhere.
func TestReaderFeedLargeHeadersGroupAdded(t *testing.T) {
	// the shim of newCreateRace, but it stops at the first lock on a record instead of the append
	// lock: dreaderd looks for e2e.test, the first group
	src := strings.Replace(groupCreatePauseSource, "fl->l_start != 4", "fl->l_start == 4", 1)
	r := newCreateRaceFrom(t, "groupnumber", src)
	added := "e2e." + strings.Repeat("a", 76)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, Env: r.env,
		Config: map[string]string{"readermaxartsize": "2m"}})
	id := msgID(t)
	a := newArticle(id, "e2e.test,"+added, "crosspost", "body")
	head, _ := splitArticle(a)
	fill := 512<<10 - 64 - len(strings.Join(head, "\r\n")) - 2 - len("X-Long: \r\n") // 64 octets below the limit
	p := s.dialFrom(t, PeerIP)
	r.arm(t)
	errc := r.between(func() error { out, err := s.TryRun("dgrpctl", "newgroup", added, "y"); return errorWith(err, out) })
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(append([]string{"X-Long: " + numberedLine(fill)}, a...)))
	code, line, err := p.ReadStatus()
	if werr := <-errc; werr != nil {
		t.Fatalf("the second creator: %v", werr)
	}
	if err != nil || code != 437 {
		t.Errorf("IHAVE: %q (%v), want 437", line, err)
	}
	c := s.Reader(t)
	for _, g := range []string{"e2e.test", added} {
		c.ExpectCmd(211, "GROUP %s", g)
		if code, line := c.Cmd("OVER 1-"); code == 224 {
			if l := c.ReadDotLines(); len(l) != 0 {
				t.Errorf("OVER 1- in %.20s: %d lines, want none", g, len(l))
			}
		} else if code != 420 && code != 423 {
			t.Errorf("OVER 1- in %.20s: %s", g, line)
		}
	}
	// the next article is numbered as usual
	id = msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test,"+added, "small", "body")))
	p.ExpectStatus(235, "IHAVE of a small article")
}

// errorWith is err with the output of the program that gave it.
func errorWith(err error, out string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %s", err, out)
}

// TestReaderFeedControlLongLine: a control message with a body line of over 1 MiB is taken and
// executed. Its overview record holds its body too, and one of that size is not read: OVER does
// not list the message in its control group, as with a body of that size in short lines.
func TestReaderFeedControlLongLine(t *testing.T) {
	short := strings.Split(strings.Repeat(strings.Repeat("s", 126)+"\n", 1<<20/126), "\n")
	for _, tc := range []struct {
		name string
		body []string
		n    int // articles that OVER lists
	}{
		{"small", []string{"body"}, 1},
		{"long line", []string{numberedLine(1<<20 + 4096)}, 0},
		{"short lines", short, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "control.newgroup"},
				Config: map[string]string{"readermaxartsize": "2m"}, Files: map[string]string{"dcontrol.ctl": "newgroup:*:*:doit\n"}})
			a := controlArticle(t, "newgroup e2e.fresh", tc.body...)
			id := headerValue(a, "Message-ID")
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(a))
			p.ExpectStatus(235, "IHAVE of the control message")
			testkit.WaitFor(t, 10*time.Second, "the new group e2e.fresh", func() bool { return kpFields(t, s, "e2e.fresh") != nil })
			c := s.Reader(t)
			waitCount(t, c, "control.newgroup", 1)
			n := 0
			if code, _ := c.Cmd("OVER 1"); code == 224 {
				n = len(c.ReadDotLines())
			}
			if n != tc.n {
				t.Errorf("OVER 1 in control.newgroup lists %d articles, want %d", n, tc.n)
			}
		})
	}
}

// TestReaderFeedControlLargeHeaders: a control message goes to its one control group, so that group
// counts for the size of its overview record, and not those of its Newsgroups line: however many
// the reader has of them, a newgroup whose headers end 1 KiB below the limit is taken, executed
// and listed; and when it has none, one whose record would be too long with the control group in
// its Xref line is refused and not executed. When the reader does not have the control group no record is made, and
// the size of the headers does not count, also in xref slave mode with a number for that group in
// the message's own Xref line.
func TestReaderFeedControlLargeHeaders(t *testing.T) {
	var carried []string
	for i := range 100 {
		carried = append(carried, fmt.Sprintf("e2e.carried.%03d", i))
	}
	for _, tc := range []struct {
		name       string
		control    string // the group of the reader for the message
		newsgroups []string
		below      int // octets from the end of the headers to the limit
		slave      bool
		code       int
	}{
		{"many groups of the reader", "control.newgroup", carried, 1024, false, 235},
		{"no group of the reader", "control.newgroup", []string{"e2e.absent"}, 20, false, 437},
		{"no control group", "control.cancel", carried, 20, false, 235},
		{"no control group, over the limit", "control.cancel", carried, -100000, false, 235},
		{"slave", "control.newgroup", carried, -100000, true, 437},
		{"slave, no control group", "control.cancel", carried, -100000, true, 235},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			cfg := map[string]string{"readermaxartsize": "2m"}
			a := controlArticle(t, "newgroup e2e.fresh", "body")
			if tc.slave {
				cfg["readerxrefslavehost"] = "upstream.example.com"
				a = append([]string{"Xref: upstream.example.com control.newgroup:1"}, a...)
			}
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{tc.control}, carried...),
				Config: cfg, Files: map[string]string{"dcontrol.ctl": "newgroup:*:*:doit\n"}})
			for i := range a {
				if strings.HasPrefix(a[i], "Newsgroups: ") {
					a[i] = "Newsgroups: " + strings.Join(tc.newsgroups, ",")
				}
			}
			id := headerValue(a, "Message-ID")
			head, _ := splitArticle(a)
			size := len(strings.Join(head, "\r\n")) + 2
			a = append([]string{"X-Long: " + numberedLine(512<<10-tc.below-size-len("X-Long: \r\n"))}, a...)
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(a))
			p.ExpectStatus(tc.code, "IHAVE of the newgroup")
			if tc.code != 235 {
				time.Sleep(time.Second)
				if kpFields(t, s, "e2e.fresh") != nil {
					t.Error("the refused newgroup was executed: e2e.fresh is there")
				}
				return
			}
			testkit.WaitFor(t, 10*time.Second, "the new group e2e.fresh", func() bool { return kpFields(t, s, "e2e.fresh") != nil })
			c := s.Reader(t)
			if tc.control != "control.newgroup" {
				c.ExpectCmd(411, "GROUP control.newgroup")
				return
			}
			waitCount(t, c, "control.newgroup", 1)
			c.ExpectCmd(224, "OVER 1")
			if l := c.ReadDotLines(); len(l) != 1 || !strings.Contains(l[0], id) {
				t.Errorf("OVER 1 in control.newgroup: %d lines, want the message", len(l))
			}
		})
	}
}

// TestReaderLongLineLimitNamed: the log names the limit in force and the option that sets it: the
// larger one for a feed and for a spool server. The post log has the Message-ID of a refused post
// only when that header came before the line that was too long.
func TestReaderLongLineLimitNamed(t *testing.T) {
	for _, tc := range []struct{ reader, feeder, name string }{
		{"4m", "2m", "readermaxartsize"},
		{"2m", "4m", "feedermaxartsize"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{Spool: longLineServer(t, 5<<20, true),
				Config: map[string]string{"readermaxartsize": tc.reader, "feedermaxartsize": tc.feeder}})
			p, id := s.dialFrom(t, PeerIP), msgID(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(newArticle(id, "e2e.test", "long line", numberedLine(5<<20))))
			p.ExpectStatus(437, "IHAVE with a line of 5 MiB")
			c := s.Reader(t)
			if code, _ := c.Cmd("ARTICLE %s", msgID(t)); code == 220 {
				c.ReadDotLines()
			}
			log := generalLog(s)
			for _, want := range []string{"a line longer than 4194304 bytes (limit set by " + tc.name + " in diablo.config)",
				"a line longer than 4194304 bytes, closing it (limit set by " + tc.name + " in diablo.config)"} {
				if !strings.Contains(log, want) {
					t.Errorf("no log line with %q", want)
				}
			}
		})
	}
	t.Run("below 1 MiB", func(t *testing.T) { // the limit is 1 MiB all the same
		long := numberedLine(2 << 20)
		spool := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.LineHandler(func(_ *fakeserver.Conn, line string) ([]string, bool) {
			f := strings.Fields(line)
			switch {
			case len(f) < 2 || !strings.EqualFold(f[0], "article"):
				return []string{"500 unknown command"}, false
			case strings.Contains(f[1], "status"):
				return []string{"220 0 " + long}, false
			}
			return []string{"220 0 article " + f[1], "Path: a!b", "Newsgroups: e2e.test", "Message-ID: " + f[1], "", long, "."}, false
		})})
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readermaxartsize": "512k", "feedermaxartsize": "512k"}})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(msgID(t), "long line") + long + "\r\n.\r\n")
		c.ExpectStatus(441, "POST with a line of 2 MiB")
		p, id := s.dialFrom(t, PeerIP), msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "long line", long)))
		p.ExpectStatus(437, "IHAVE with a line of 2 MiB")
		c.Deadline = 40 * time.Second
		for _, id := range []string{"<status@example.com>", "<article@example.com>"} {
			if code, _ := c.Cmd("ARTICLE %s", id); code == 220 {
				c.ReadDotLines()
			}
		}
		log := generalLog(s)
		for _, want := range []string{
			"post refused: a line longer than 1048576 bytes (the minimum, a larger readermaxartsize in diablo.config raises it)",
			id + " refused: a line longer than 1048576 bytes (the minimum, a larger feedermaxartsize in diablo.config raises it)",
			"<status@example.com> has a line longer than 1048576 bytes, closing it (limit for a line before the article)",
			"<article@example.com> has a line longer than 1048576 bytes, closing it (the minimum, a larger feedermaxartsize in diablo.config raises it)",
		} {
			if !strings.Contains(log, want) {
				t.Errorf("no log line with %q", want)
			}
		}
	})
	t.Run("post log", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readermaxartsize": "2m"}})
		c := s.Reader(t)
		long := "X-Long: " + numberedLine(2<<20) + "\r\n"
		for _, first := range []bool{true, false} {
			id := msgID(t)
			c.ExpectCmd(340, "POST")
			if first { // the Message-ID, then the long line
				c.MustSend("Message-ID: " + id + "\r\n" + long + "\r\nbody\r\n.\r\n")
			} else {
				c.MustSend(long + "Message-ID: " + id + "\r\n\r\nbody\r\n.\r\n")
			}
			c.ExpectStatus(441, "POST with a long header line")
			if got := strings.Contains(generalLog(s), "post refused "+id); got != first {
				t.Errorf("Message-ID before the long line: %v; in the post log: %v", first, got)
			}
		}
	})
}

// TestReaderLineNeverEnds: a client or a spool server that sends a line without an end gets as far
// as the largest article, not further, and a spool connection does not keep the memory of the long
// lines it has read.
func TestReaderLineNeverEnds(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	const limit = 4 << 20
	limits := map[string]string{"readermaxartsize": fmt.Sprint(limit), "feedermaxartsize": fmt.Sprint(limit)}
	chunk := strings.Repeat("A", 1<<20)
	t.Run("post", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: limits})
		c := s.Reader(t)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(msgID(t), "no end"))
		for range 40 {
			c.MustSend(chunk)
		}
		memoryBack(t, s, "40 MiB of a line posted", r0, 2*limit>>10)
		c.MustSend("\r\n.\r\n")
		c.ExpectStatus(441, "POST with a line of 40 MiB")
		c.ExpectCmd(111, "DATE")
	})
	t.Run("spool server", func(t *testing.T) {
		spool := longLineServer(t, 1<<30, false)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: limits})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		c.MustSend("ARTICLE " + msgID(t) + "\r\n")
		c.Deadline = 30 * time.Second
		if code, line, err := c.ReadStatus(); err != nil || (code != 430 && code != 220) {
			t.Fatalf("ARTICLE: %q (%v), want 430, or 220 and an end", line, err)
		} else if code == 220 {
			c.ReadDotLines()
		}
		memoryBack(t, s, "a line without an end from a spool server", r0, 2*limit>>10)
		if want := fmt.Sprintf("has a line longer than %d bytes, closing it (limit set by feedermaxartsize in diablo.config)", limit); !strings.Contains(generalLog(s), want) {
			t.Errorf("no log line with %q:\n%s", want, generalLog(s))
		}
		c.ExpectCmd(111, "DATE")
	})
	t.Run("memory of the spool connection", func(t *testing.T) {
		s := NewReaderSite(t, ReaderOptions{Spool: longLineServer(t, 9<<20, true)})
		defer keepBusy(t, s)()
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		for range 3 {
			c := s.Reader(t)
			c.MaxLine = -1
			c.ExpectCmd(222, "BODY %s", msgID(t))
			if n := len(c.RawUntilDot()); n != 9<<20+5 {
				t.Errorf("BODY: %d bytes, want %d", n, 9<<20+5)
			}
			c.ExpectCmd(205, "QUIT")
		}
		memoryBack(t, s, "three articles with a line of 9 MiB", r0, 4<<10)
	})
	// the memory while the lines of one article come, each a little longer than the last
	bounded := func(t *testing.T, s *Site, r0 int64) {
		t.Helper()
		var peak int64
		for range 20 {
			peak = max(peak, feedTreeAnonKB(t, s.Proc.Pid())-r0)
			time.Sleep(100 * time.Millisecond)
		}
		t.Logf("RssAnon of dreaderd and its forks: at most %+d kB", peak)
		if peak > 32<<10 && !asanBuild() {
			t.Errorf("the memory of dreaderd and its forks grew by %d kB, want at most %d", peak, 32<<10)
		}
	}
	growing := make([]string, 80)
	for i := range growing {
		growing[i] = strings.Repeat("G", 1<<20+4096*i) + "\r\n"
	}
	t.Run("longer and longer lines, takethis", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool})
		p := s.dialFrom(t, PeerIP)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		id := msgID(t)
		p.MustSend("TAKETHIS " + id + "\r\n" + strings.TrimSuffix(client.Stuff(newArticle(id, "e2e.test", "growing", "body")), ".\r\n"))
		for _, l := range growing {
			p.MustSend(l)
		}
		bounded(t, s, r0)
		p.MustSend(".\r\n")
		p.ExpectStatus(239, "TAKETHIS")
	})
	t.Run("longer and longer lines, post", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readermaxartsize": "10000000"}})
		c := s.Reader(t)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(msgID(t), "growing"))
		for _, l := range growing {
			c.MustSend(l)
		}
		bounded(t, s, r0)
		c.MustSend(".\r\n")
		c.ExpectStatus(441, "POST over readermaxartsize")
	})
	t.Run("longer and longer lines, spool server", func(t *testing.T) {
		end := make(chan struct{})
		spool := fakeserver.New(t, fakeserver.Options{Deadline: 120 * time.Second, Handler: fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "article") {
				return []string{"500 unknown command"}, false
			}
			_, _ = io.WriteString(c.Raw(), "220 0 article "+f[1]+"\r\nPath: a!b\r\nNewsgroups: e2e.test\r\nMessage-ID: "+f[1]+"\r\n\r\n")
			for _, l := range growing {
				_, _ = io.WriteString(c.Raw(), l)
			}
			<-end
			return []string{"."}, false
		})})
		s := NewReaderSite(t, ReaderOptions{Spool: spool})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		c.MustSend("HEAD " + msgID(t) + "\r\n") // dreaderd reads the body too, the client gets the header
		bounded(t, s, r0)
		close(end)
		c.ExpectStatus(221, "HEAD")
		c.ReadDotLines()
	})
	t.Run("memory of a feed", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool})
		p := s.dialFrom(t, PeerIP)
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		for range 3 {
			id := msgID(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(newArticle(id, "e2e.test", "long line", numberedLine(9<<20))))
			p.ExpectStatus(235, "IHAVE")
		}
		memoryBack(t, s, "three articles with a line of 9 MiB from a feed that stays connected", r0, 4<<10)
		// the start of the next command in the same write: the memory goes back once it is whole
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "long line", numberedLine(9<<20))) + "DA")
		p.ExpectStatus(235, "IHAVE with the start of a command behind it")
		p.MustSend("TE\r\n")
		p.ExpectStatus(111, "DATE that came in two parts")
		memoryBack(t, s, "an article with the start of the next command behind it", r0, 4<<10)
		p.ExpectCmd(205, "QUIT")
	})
	t.Run("memory of large header fields", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readermaxartsize": "10m"},
			Groups: []string{"e2e.test", "control." + strings.Repeat("v", 63)}}) // the group of the Control below
		p := s.dialFrom(t, PeerIP)
		p.ExpectCmd(203, "MODE STREAM")
		r0 := feedTreeAnonKB(t, s.Proc.Pid())
		for i := range 4 { // each larger than the last
			value := strings.Repeat("v", 2<<20+i<<19)
			art := func(name string) (string, string) {
				id := msgID(t)
				if name == "Subject" {
					return id, client.Stuff(newArticle(id, "e2e.test", value, "body"))
				}
				return id, client.Stuff(append([]string{name + ": " + value}, newArticle(id, "e2e.test", "long "+name, "body")...))
			}
			for _, name := range []string{"Subject", "Supersedes", "Control"} {
				id, a := art(name)
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(a)
				p.ExpectStatus(437, "IHAVE with a long "+name)
				id, a = art(name)
				p.MustSend("TAKETHIS " + id + "\r\n" + a)
				p.ExpectStatus(439, "TAKETHIS with a long "+name)
			}
		}
		memoryBack(t, s, "articles with a Subject, Supersedes or Control of 2 MiB and more", r0, 1<<10)
		// a refused post with a long folded list of groups, and no command after it
		c := s.Reader(t)
		r0 = feedTreeAnonKB(t, s.Proc.Pid())
		list := strings.Repeat("e2e.absent.with.a.name.of.some.length.0123456789,\r\n ", 5<<20/53) + "e2e.absent"
		c.ExpectCmd(340, "POST")
		c.MustSend("From: a <a@example.invalid>\r\nSubject: x\r\nNewsgroups: " + list + "\r\n\r\nbody\r\n.\r\n")
		c.ExpectStatus(441, "POST to groups that the reader does not have")
		memoryBack(t, s, "a refused post with a Newsgroups line of 5 MiB", r0, 2<<10)
		p.ExpectCmd(111, "DATE")
		p.ExpectCmd(205, "QUIT")
	})
}

// TestLocalspoolLongLine: the limit is for what comes from a spool server over NNTP. An article with
// a line over it that dreaderd reads from the spool file itself (localspool=) is served whole.
func TestLocalspoolLongLine(t *testing.T) {
	f, dir := lsFeeder(t, SiteOptions{Config: map[string]string{"feedermaxartsize": "10m"}})
	body := longLineBody(3 << 20)
	id := lsStore(t, f, newArticle(msgID(t), "e2e.test", "long line", body...))[0]
	cfg := map[string]string{"readermaxartsize": "2m", "feedermaxartsize": "2m"}
	wire, _ := lsReader(t, f, "", cfg, "")
	local, px := lsReader(t, f, dir, cfg, "")
	c := local.Reader(t)
	c.MaxLine = -1
	c.ExpectCmd(222, "BODY %s", id)
	sameBody(t, "BODY with localspool", c.RawUntilDot(), body)
	if n := px.count("article"); n != 0 {
		t.Errorf("dreaderd fetched the article %d times over NNTP, want 0", n)
	}
	c = wire.Reader(t)
	if code, _ := c.Cmd("BODY %s", id); code == 222 {
		if l := c.ReadDotLines(); len(l) == len(body) {
			t.Error("BODY over NNTP is whole, want it cut off at the limit")
		}
	}
	if want := "a line longer than 2097152 bytes, closing it"; !strings.Contains(generalLog(wire), want) {
		t.Errorf("no log line with %q", want)
	}
}

// TestReaderLongLineServerAddress: the name of the spool server leads to an address that refuses
// and then to the one of the server, which dreaderd has remembered. An article with a line over the
// limit closes the connection; it is the same at every address, so the next connection begins with
// the remembered one. After a status line without an end it begins with the first address again: that
// server is out of order. Either way the client gets one answer, the article is asked for once, and
// the next client gets its article. Fails when the address is forgotten for the long line: the
// first address is tried again, which takes 10 seconds more when it does not answer at all.
func TestReaderLongLineServerAddress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tries int // of the first address, after the long line
	}{{"article", 0}, {"status", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			longID := "<" + tc.name + ".long@example.com>"
			var asked atomic.Int32
			spool := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.LineHandler(func(_ *fakeserver.Conn, line string) ([]string, bool) {
				f := strings.Fields(line)
				if len(f) < 2 || !strings.EqualFold(f[0], "article") {
					return []string{"500 unknown command"}, false
				}
				status, body := "220 0 article "+f[1], "body of "+f[1]
				if f[1] == longID {
					asked.Add(1)
					if tc.name == "status" {
						status += strings.Repeat("s", 2<<20)
					} else {
						body = strings.Repeat("b", 12<<20) // the limit is feedermaxartsize, 10000000
					}
				}
				return []string{status, "Path: a!b", "Newsgroups: e2e.test", "Message-ID: " + f[1], "Subject: x", "", body, "."}, false
			})})
			free6(t, spool.Port())
			s, id := nextAddrReader(t, fakeserver.NewStore(), spool.Port(), "", "::1", "127.0.0.1")
			articleWithin(t, s, id, 40*time.Second)
			provenAddress(t, s, id)
			tries := countLog(s, "[::1]")
			c := s.Reader(t)
			c.Deadline = 30 * time.Second
			if code, line := c.Cmd("ARTICLE %s", longID); code == 220 && tc.name == "article" {
				for _, l := range c.ReadDotLines() {
					if len(l) >= 12<<20 {
						t.Error("the line over the limit came whole")
					}
				}
			} else if code != 430 {
				t.Errorf("ARTICLE with a long line: %.80q", line)
			}
			t.Logf("the next article after %v", articleWithin(t, s, id, 40*time.Second))
			if n := asked.Load(); n != 1 {
				t.Errorf("the server was asked %d times for the article with the long line, want once", n)
			}
			if n := countLog(s, "[::1]") - tries; n != tc.tries {
				t.Errorf("the first address was tried %d times after the long line, want %d:\n%s", n, tc.tries, strings.Join(serverLog(s), "\n"))
			}
		})
	}
}
