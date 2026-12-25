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
		if want := fmt.Sprintf("has a line longer than %d bytes, closing it (in an article the limit is set by feedermaxartsize in diablo.config)", limit); !strings.Contains(generalLog(s), want) {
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
		p.ExpectCmd(205, "QUIT")
	})
}
