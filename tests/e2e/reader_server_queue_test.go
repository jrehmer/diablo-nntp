package e2e

// dreaderd: how the requests of the clients get to the spool ('s') and post ('o') servers of
// dserver.hosts and what the client gets when a server does not take one, has no room, or stops
// answering (dreaderd/server.c, spool.c and post.c).

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// statusIn reads the next status line of c, which must have the code want within d.
func statusIn(t *testing.T, c *client.Conn, d time.Duration, want int, what string) {
	t.Helper()
	old := c.Deadline
	c.Deadline = d
	defer func() { c.Deadline = old }()
	if code, line, err := c.ReadStatus(); err != nil || code != want {
		t.Fatalf("%s: %q (%v), want %d within %v", what, line, err, want, d)
	}
	if want == 220 {
		c.ReadDotLines()
	}
}

// serverSite is a reader site with the given dserver.hosts and 40 reader threads.
func serverSite(t *testing.T, spool *fakeserver.Server, hosts string) *Site {
	t.Helper()
	return NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerthreads": "40"},
		Files: map[string]string{"dserver.hosts": hosts}})
}

// TestReaderRequestNoServerMayTake: a request that no server of dserver.hosts may take is
// answered at once, and one that waits for a server that is down does not hold up the others.
func TestReaderRequestNoServerMayTake(t *testing.T) {
	const atOnce = 5 * time.Second
	// two articles in e2e.test, and client a, which sends ARTICLE 1
	start := func(t *testing.T, hosts func(port int) string) (s *Site, spool *fakeserver.Server, a *client.Conn, ids [2]string) {
		st, spool := spoolStore(t)
		s = serverSite(t, spool, hosts(spool.Port()))
		ids = [2]string{msgID(t), msgID(t)}
		for _, id := range ids {
			feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "request", "body"))
		}
		a = s.Reader(t)
		waitCount(t, a, "e2e.test", 2)
		a.MustSend("ARTICLE 1\r\n")
		return
	}
	t.Run("article", func(t *testing.T) {
		s, _, a, ids := start(t, func(port int) string {
			return fmt.Sprintf("127.0.0.1\ts1p%d groups=no.such.*\n", port)
		})
		// by Message-ID there is no group to compare: the server is asked
		b := s.Reader(t)
		b.MustSend("ARTICLE " + ids[1] + "\r\n")
		statusIn(t, b, atOnce, 220, "ARTICLE by Message-ID behind the request no server may take")
		statusIn(t, a, atOnce, 423, "ARTICLE 1 in a group outside groups=")
		a.ExpectCmd(111, "DATE")
	})
	// one line for both kinds of server: the post server gets the whole list too
	for list, want := range map[string]int{"no.such": 441, "no.such,own": 240} {
		t.Run(fmt.Sprintf("post %d", want), func(t *testing.T) {
			sink, post := newPostSink(t, nil)
			s := NewReaderSite(t, ReaderOptions{Spool: post, Access: "groupdef own\n    group *\nend\n" + accessWith("groups own"),
				Files: map[string]string{"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1o1p%d groupdef=%s\n", post.Port(), list)}})
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(requeuePostHead(msgID(t), "groupdef") + "body\r\n.\r\n")
			statusIn(t, c, atOnce, want, "POST of a client with groupdef own")
			c.ExpectCmd(111, "DATE")
			if n := len(sink.got()); (n > 0) != (want == 240) {
				t.Errorf("the post server got %d article(s)", n)
			}
		})
	}
	t.Run("server down", func(t *testing.T) {
		rp := reservePort(t, "127.0.0.2")
		s, spool, a, ids := start(t, func(port int) string {
			return fmt.Sprintf("127.0.0.1\ts1p%d groups=e2e.other\n127.0.0.2\ts1p%d groups=e2e.test\n", port, rp.port)
		})
		waitQueuedFirst(t, s, ids[0])
		b := s.Reader(t)
		b.MustSend("ARTICLE " + ids[1] + "\r\n")
		statusIn(t, b, atOnce, 220, "ARTICLE for the server that is up, behind one for the server that is down")
		defer keepBusy(t, s)()
		rp.up(t, spool.Addr())
		statusIn(t, a, 150*time.Second, 220, "ARTICLE 1 once its server is up")
	})
}

// TestReaderSpoolLineTooLong: an article whose first body line is longer than dreaderd takes
// from a spool server (1 MiB) is fetched once, and the reply ends.
func TestReaderSpoolLineTooLong(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	id, good := msgID(t), msgID(t)
	art := newArticle(id, "e2e.test", "long line", "short")
	fed := fakeserver.NewStore() // the reader is fed the headers; the spool has the long line
	fed.AddGroup("e2e.test", "x")
	feedReader(t, s, fed, "e2e.test", art)
	head, _ := splitArticle(art)
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: []string{strings.Repeat("L", 1<<20+4096), "last"}})
	feedReader(t, s, st, "e2e.test", newArticle(good, "e2e.test", "good", "body"))

	defer keepBusy(t, s)()
	c := s.Reader(t)
	waitCount(t, c, "e2e.test", 2)
	c.Deadline = 20 * time.Second
	c.ExpectCmd(220, "ARTICLE 1")
	if l := c.ReadDotLines(); tailOfLines(l) != "(article not available)" {
		t.Errorf("ARTICLE 1 ends with %.80q, want (article not available)", tailOfLines(l))
	}
	// by Message-ID nothing may have gone out yet: then it is a 430
	if code, line := c.Cmd("ARTICLE %s", id); code == 220 {
		c.ReadDotLines()
	} else if code != 430 {
		t.Errorf("ARTICLE by Message-ID: %q, want 430, or 220 and an end", line)
	}
	if n := spool.Count("ARTICLE"); n != 2 {
		t.Errorf("the spool server got %d ARTICLE commands for the two requests, want 2", n)
	}
	c.MustSend("ARTICLE " + good + "\r\n")
	statusIn(t, c, 60*time.Second, 220, "the next article")
}

// prioServer is a spool server that has every article (or none); before runs before the answer
// to each ARTICLE.
func prioServer(t *testing.T, ip string, has bool, before func()) *fakeserver.Server {
	t.Helper()
	return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 90 * time.Second,
		Handler: fakeserver.LineHandler(func(_ *fakeserver.Conn, line string) ([]string, bool) {
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "article") {
				return []string{"500 unknown command"}, false
			}
			before()
			if !has || strings.Contains(f[1], "missing") {
				return []string{"430 no such article"}, false
			}
			return []string{"220 0 article " + f[1], "Path: a!b", "Newsgroups: e2e.test", "Message-ID: " + f[1], "", "body", "."}, false
		})})
}

// TestReaderBusyServerOfBetterPriority: 20 clients of one reader process ask for articles only
// the priority 1 server has. It is slow, and dreaderd gives a server no more than 16 requests:
// the rest go to the priority 2 server, which has none of them. Every client gets its article.
func TestReaderBusyServerOfBetterPriority(t *testing.T) {
	var once sync.Once
	a := prioServer(t, "127.0.0.1", true, func() { once.Do(func() { time.Sleep(3 * time.Second) }) })
	b := prioServer(t, "127.0.0.2", false, func() {})
	s := serverSite(t, a, fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.2\ts2p%d\n", a.Port(), b.Port()))
	testkit.WaitFor(t, 30*time.Second, "both spool servers to be connected", func() bool {
		return a.Count("MODE") > 0 && b.Count("MODE") > 0
	})
	time.Sleep(500 * time.Millisecond) // their replies to MODE
	conns := make([]*client.Conn, 20)
	for i := range conns {
		conns[i] = s.Reader(t)
	}
	for _, c := range conns {
		c.MustSend("ARTICLE " + msgID(t) + "\r\n")
	}
	for i, c := range conns {
		statusIn(t, c, 30*time.Second, 220, fmt.Sprintf("client %d", i+1))
	}
	if b.Count("ARTICLE") == 0 {
		t.Fatalf("no request went to the priority 2 server: the test has lost its trigger")
	}
	// an article nobody has: each server is asked once
	na, nb := a.Count("ARTICLE"), b.Count("ARTICLE")
	conns[0].ExpectCmd(430, "ARTICLE <missing.%d@example.com>", time.Now().UnixNano())
	if na, nb = a.Count("ARTICLE")-na, b.Count("ARTICLE")-nb; na != 1 || nb != 1 {
		t.Errorf("an article no server has: %d and %d ARTICLE commands, want 1 and 1", na, nb)
	}
}

// TestReaderServerTimeoutAfterOutage: the T flag of dserver.hosts limits the time a server
// takes for an answer. Clients that waited longer than T for a server that was down get their
// articles over the first connection it accepts again.
func TestReaderServerTimeoutAfterOutage(t *testing.T) {
	rp := reservePort(t, "127.0.0.1")
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: rp.addr, Config: map[string]string{"readerthreads": "10"},
		Files: map[string]string{"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1T10p%d\n", rp.port)}})
	defer keepBusy(t, s)()
	conns := make([]*client.Conn, 3)
	for i := range conns {
		conns[i] = s.Reader(t)
		conns[i].MustSend("ARTICLE " + msgID(t) + "\r\n")
	}
	time.Sleep(13 * time.Second) // the outage, longer than T
	back := prioServer(t, "127.0.0.1", true, func() {})
	rp.up(t, back.Addr())
	for i, c := range conns {
		statusIn(t, c, 150*time.Second, 220, fmt.Sprintf("client %d after the outage", i+1))
	}
	if n := strings.Count(generalLog(s), "Timeout elapsed"); n > 0 || back.Accepted() != 1 {
		t.Errorf("%d timeouts logged and %d connections for a server that answers at once, want 0 and 1", n, back.Accepted())
	}
}

// TestReaderPostServerStopsAnswering: the first connection to the post server hangs, after its
// banner (limit 60 s for the whole start of a connection), after IHAVE or after the article (T
// of dserver.hosts): it is closed and the post goes out over a new one. Control: a server that
// takes longer than T to read a large article gets it over one connection.
func TestReaderPostServerStopsAnswering(t *testing.T) {
	const size = 400 // KiB of the slow article
	for _, where := range []string{"banner", "ihave", "article", "slow"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			post := fakeserver.New(t, fakeserver.Options{Deadline: 5 * time.Minute, Handler: func(c *fakeserver.Conn) {
				hang := func(at string) bool {
					if c.ID() != 1 || where != at {
						return false
					}
					for { // connected, but no answer any more
						if _, err := c.ReadLine(); err != nil {
							return true
						}
					}
				}
				if where == "slow" {
					_ = c.Raw().(*net.TCPConn).SetReadBuffer(8192)
				}
				if hang("banner") {
					return
				}
				for {
					line, err := c.ReadLine()
					if err != nil {
						return
					}
					if !strings.HasPrefix(strings.ToUpper(line), "IHAVE ") {
						_ = c.WriteLines("500 unknown command")
						continue
					}
					if hang("ihave") {
						return
					}
					_ = c.WriteLines("335 send it")
					for n := 1; where == "slow" && line != "."; n++ {
						if line, err = c.ReadLine(); err != nil {
							return
						}
						if n%(size/8) == 0 { // 8 parts, 5 s apart
							time.Sleep(5 * time.Second)
						}
					}
					if where != "slow" {
						if _, err := c.ReadDotBlock(); err != nil || hang("article") {
							return
						}
					}
					_ = c.WriteLines("235 ok")
				}
			}})
			_, spool := spoolStore(t)
			s := serverSite(t, spool, fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.1\to1T10p%d txbufsize=8192\n", spool.Port(), post.Port()))
			defer keepBusy(t, s)()
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			lines := 1
			if where == "slow" {
				lines = size
			}
			c.MustSend(requeuePostHead(msgID(t), "post "+where) + strings.Repeat(strings.Repeat("x", 1022)+"\r\n", lines) + ".\r\n")
			statusIn(t, c, 150*time.Second, 240, "POST")
			want := 2
			if where == "slow" {
				want = 1
			}
			if n := post.Accepted(); n != want {
				t.Errorf("%d connections to the post server, want %d", n, want)
			}
		})
	}
}
