package e2e

// dreaderd: how the requests of the clients get to the spool ('s') and post ('o') servers of
// dserver.hosts and what the client gets when a server does not take one, has no room, or stops
// answering (dreaderd/server.c, spool.c and post.c).

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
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
			c.ExpectCmd(205, "QUIT")
			if n := len(sink.got()); (n > 0) != (want == 240) {
				t.Errorf("the post server got %d article(s)", n)
			}
			// the summary of the session counts the refused post once
			failed := map[int]string{240: "postfail=0 ", 441: "postfail=1 "}[want]
			testkit.WaitFor(t, 10*time.Second, "posts=1 and "+failed+"in the log", func() bool {
				for _, l := range strings.Split(generalLog(s), "\n") {
					if strings.Contains(l, " posts=1 ") && strings.Contains(l, failed) {
						return true
					}
				}
				return false
			})
		})
	}
	// held has the 16 requests of a server that does not answer yet, and more that wait; other
	// is a client in e2e.other, where dreaderd has the overview of an article
	held := func(t *testing.T, s *Site, clients int) (conns []*client.Conn, other *client.Conn) {
		t.Helper()
		fed := fakeserver.NewStore()
		fed.AddGroup("e2e.other", "x")
		feedReader(t, s, fed, "e2e.other", newArticle(msgID(t), "e2e.other", "not on this server", "body"))
		other = s.Reader(t)
		waitCount(t, other, "e2e.other", 1)
		for range clients {
			c := s.Reader(t)
			c.MustSend("ARTICLE " + msgID(t) + "\r\n")
			conns = append(conns, c)
		}
		return
	}
	// holding is a spool server that has every article and answers once free is called
	holding := func(t *testing.T, ip string) (srv *fakeserver.Server, free func()) {
		release := make(chan struct{})
		free = sync.OnceFunc(func() { close(release) })
		srv = prioServer(t, ip, true, func() { <-release })
		t.Cleanup(free) // before the server is stopped, also when the test fails
		return
	}
	site := func(t *testing.T, addr, hosts string) *Site {
		return NewReaderSite(t, ReaderOptions{SpoolAddr: addr, Access: accessWith("maxconnperhost 0"),
			Config: map[string]string{"readerthreads": "40"}, Files: map[string]string{"dserver.hosts": hosts}})
	}
	served := func(t *testing.T, conns []*client.Conn) {
		t.Helper()
		for i, c := range conns {
			statusIn(t, c, 30*time.Second, 220, fmt.Sprintf("client %d once the server answers", i+1))
		}
	}
	// the refusals below come while the server is full and others wait for it
	t.Run("server full", func(t *testing.T) {
		spool, free := holding(t, "127.0.0.1")
		s := site(t, spool.Addr(), fmt.Sprintf("127.0.0.1\ts1p%d groups=e2e.test\n", spool.Port()))
		conns, other := held(t, s, 17)
		testkit.WaitFor(t, 20*time.Second, "a request that waits", func() bool {
			return strings.Contains(generalLog(s), "Unable to find any spools")
		})
		other.MustSend("ARTICLE 1\r\n")
		statusIn(t, other, atOnce, 423, "ARTICLE 1 in a group outside groups=")
		free()
		served(t, conns)
	})
	t.Run("server back", func(t *testing.T) {
		rp := reservePort(t, "127.0.0.1")
		s := site(t, rp.addr, fmt.Sprintf("127.0.0.1\ts1p%d groups=e2e.test\n", rp.port))
		conns, other := held(t, s, 30)
		other.MustSend("ARTICLE 1\r\n")
		time.Sleep(time.Second)
		defer keepBusy(t, s)()
		spool, free := holding(t, "127.0.0.1")
		rp.up(t, spool.Addr())
		statusIn(t, other, 60*time.Second, 423, "ARTICLE 1 in a group outside groups=, sent while the server was down")
		testkit.WaitFor(t, 150*time.Second, "the server to be connected", func() bool { return spool.Count("ARTICLE") > 0 })
		free()
		served(t, conns)
	})
	t.Run("server removed", func(t *testing.T) {
		spool, free := holding(t, "127.0.0.1")
		second, _ := holding(t, "127.0.0.2")
		one := fmt.Sprintf("127.0.0.1\ts1p%d groups=e2e.test\n", spool.Port())
		s := site(t, spool.Addr(), one+fmt.Sprintf("127.0.0.2\ts2p%d groups=e2e.other\n", second.Port()))
		testkit.WaitFor(t, 30*time.Second, "both servers to be connected", func() bool {
			return spool.Count("MODE") > 0 && second.Count("MODE") > 0
		})
		conns, other := held(t, s, 17) // the last one goes to the second server
		testkit.WaitFor(t, 20*time.Second, "a request at the second server", func() bool { return second.Count("ARTICLE") > 0 })
		other.MustSend("ARTICLE 1\r\n")
		time.Sleep(time.Second)
		defer keepBusy(t, s)()
		s.WriteFile(t, "dserver.hosts", one)
		statusIn(t, other, 60*time.Second, 423, "ARTICLE 1 when its server is taken out of dserver.hosts")
		free()
		served(t, conns)
	})
	t.Run("waiting post", func(t *testing.T) {
		_, post := newPostSink(t, nil)
		rp := reservePort(t, "127.0.0.2")
		s := NewReaderSite(t, ReaderOptions{Spool: post, Access: "groupdef own\n    group *\nend\n" + accessWith("groups own"),
			Files: map[string]string{"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1o1p%d groupdef=no.such\n127.0.0.2\ts1o1p%d groupdef=own\n", post.Port(), rp.port)}})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(msgID(t), "waits") + "body\r\n.\r\n")
		time.Sleep(12 * time.Second) // dreaderd reads dserver.hosts and tries to connect again
		rp.up(t, post.Addr())
		statusIn(t, c, 150*time.Second, 240, "POST once its server is up")
	})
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
// from a spool server (the largest article, 2 MiB here) is fetched once, and the reply ends.
func TestReaderSpoolLineTooLong(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"feedermaxartsize": "2m"}})
	id, good := msgID(t), msgID(t)
	art := newArticle(id, "e2e.test", "long line", "short")
	fed := fakeserver.NewStore() // the reader is fed the headers; the spool has the long line
	fed.AddGroup("e2e.test", "x")
	feedReader(t, s, fed, "e2e.test", art)
	head, _ := splitArticle(art)
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: []string{strings.Repeat("L", 2<<20+4096), "last"}})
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

// TestReaderBusySpoolServerIsAsked: only one of the spool servers has the articles, and it is
// slow. The clients of one reader process that ask at once all get theirs, however many
// requests that server has: dreaderd gives a server up to 16 before it uses the next priority,
// and gave one that another server had refused only to servers with fewer than 32.
func TestReaderBusySpoolServerIsAsked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pri     []int // of each server
		has     int   // the one with the articles
		clients int
	}{
		{"better priority", []int{1, 2}, 0, 20},
		{"worse priority", []int{1, 2}, 1, 40},
		{"same priority", []int{1, 1, 1}, 1, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var once sync.Once
			var srv []*fakeserver.Server
			hosts := ""
			for i, pri := range tc.pri {
				before := func() {}
				if i == tc.has {
					before = func() { once.Do(func() { time.Sleep(3 * time.Second) }) }
				}
				ip := fmt.Sprintf("127.0.0.%d", i+1)
				srv = append(srv, prioServer(t, ip, i == tc.has, before))
				hosts += fmt.Sprintf("%s\ts%dp%d\n", ip, pri, srv[i].Port())
			}
			s := NewReaderSite(t, ReaderOptions{Spool: srv[0], Access: accessWith("maxconnperhost 0"),
				Config: map[string]string{"readerthreads": "50"}, Files: map[string]string{"dserver.hosts": hosts}})
			testkit.WaitFor(t, 30*time.Second, "the spool servers to be connected", func() bool {
				for _, f := range srv {
					if f.Count("MODE") == 0 {
						return false
					}
				}
				return true
			})
			time.Sleep(500 * time.Millisecond) // their replies to MODE
			conns := make([]*client.Conn, tc.clients)
			for i := range conns {
				conns[i] = s.Reader(t)
			}
			for _, c := range conns {
				c.MustSend("ARTICLE " + msgID(t) + "\r\n")
				time.Sleep(10 * time.Millisecond) // in this order
			}
			for i, c := range conns {
				statusIn(t, c, 30*time.Second, 220, fmt.Sprintf("client %d", i+1))
			}
			// an article nobody has: each server is asked once
			var before, asked []int
			for _, f := range srv {
				before = append(before, f.Count("ARTICLE"))
			}
			conns[0].ExpectCmd(430, "ARTICLE <missing.%d@example.com>", time.Now().UnixNano())
			for i, f := range srv {
				asked = append(asked, f.Count("ARTICLE")-before[i])
				if before[i] == 0 || asked[i] != 1 {
					t.Errorf("server %d got %d requests, and %d for an article no server has; want some, and 1", i+1, before[i], asked[i])
				}
			}
		})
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
// banner (it has 60 s from there to be ready), after IHAVE, after its 335 without
// reading, or after the article (T of dserver.hosts): it is closed and the post goes out over a
// new one. A server that reads on later does not find the whole
// article (400 KiB, with small socket buffers). Control: a server
// that takes longer than T to read a large article gets it over one connection. A server whose
// banner takes more than 60 s, but comes before dreaderd gives up, is used.
func TestReaderPostServerStopsAnswering(t *testing.T) {
	const size = 400 // KiB of the article for "noread" and "slow"
	for _, where := range []string{"banner", "ihave", "noread", "article", "slow"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			answered, cut := make(chan struct{}), make(chan error, 1)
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
				if where == "slow" || where == "noread" {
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
					if where == "noread" && c.ID() == 1 {
						<-answered
						_, err := c.ReadDotBlock()
						cut <- err
						return
					}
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
			if where == "slow" || where == "noread" {
				lines = size
			}
			c.MustSend(requeuePostHead(msgID(t), "post "+where) + strings.Repeat(strings.Repeat("x", 1022)+"\r\n", lines) + ".\r\n")
			func() {
				defer close(answered)
				statusIn(t, c, 150*time.Second, 240, "POST")
			}()
			if where == "noread" {
				if err := <-cut; err == nil {
					t.Errorf("the first connection got the whole article too")
				}
			}
			want := 2
			if where == "slow" {
				want = 1
			}
			if n := post.Accepted(); n != want {
				t.Errorf("%d connections to the post server, want %d", n, want)
			}
		})
	}
	// The banner of the second connection takes 64 s. dreaderd looks at its connections every 30 s
	// or so and closes one without a banner after 60 s: the second connection starts soon after
	// such a pass (it ended the idle client), so the banner is there before the third one from then.
	t.Run("late banner", func(t *testing.T) {
		t.Parallel()
		end := make(chan struct{})
		first := make(chan net.Conn, 1)
		spool := fakeserver.New(t, fakeserver.Options{Deadline: 5 * time.Minute, NoGreeting: true, Handler: func(c *fakeserver.Conn) {
			if c.ID() == 1 {
				first <- c.Raw()
			} else {
				select {
				case <-end:
					return
				case <-time.After(64 * time.Second):
				}
			}
			err := c.WriteLines("200 ready")
			for err == nil {
				var line string
				if line, err = c.ReadLine(); err != nil {
					return
				}
				if f := strings.Fields(line); len(f) == 2 && strings.EqualFold(f[0], "article") {
					err = c.WriteLines("220 0 article "+f[1], "Path: a!b", "Message-ID: "+f[1], "", "body", ".")
				} else {
					err = c.WriteLines("500 unknown command")
				}
			}
		}})
		t.Cleanup(func() { close(end) })
		s := NewReaderSite(t, ReaderOptions{Spool: spool,
			Access: DefaultReaderAccess + "readerdef idle\n    read yes\n    idletimeout 1\nend\naccess 127.0.0.3 idle\n"})
		defer keepBusy(t, s)()
		idle := s.dialFrom(t, "127.0.0.3")
		idle.ExpectCmd(111, "DATE")
		testkit.WaitFor(t, 60*time.Second, "the idle client to be closed", func() bool {
			return strings.Contains(generalLog(s), "timeout idle")
		})
		(<-first).Close()
		c := s.Reader(t)
		c.MustSend("ARTICLE " + msgID(t) + "\r\n")
		statusIn(t, c, 100*time.Second, 220, "ARTICLE from a server whose banner took 64 s")
		if n := spool.Accepted(); n != 2 {
			t.Errorf("%d connections to the spool server, want 2", n)
		}
	})
}

// TestReaderExitRefusesNothing: "drcmd exit" sends SIGHUP to the reader processes, and a process
// that ends deletes its spool connections before its clients. Clients whose ARTICLE has come in,
// but was not read yet, get no 430 then: their connection is closed. The process is stopped
// while the commands and the signal are sent, so that it finds both when it goes on.
func TestReaderExitRefusesNothing(t *testing.T) {
	spool := prioServer(t, "127.0.0.1", true, func() {})
	s := serverSite(t, spool, fmt.Sprintf("127.0.0.1\ts1p%d\n", spool.Port()))
	conns := make([]*client.Conn, 10)
	for i := range conns {
		conns[i] = s.Reader(t)
		conns[i].ExpectCmd(220, "ARTICLE %s", msgID(t)) // the spool server is connected
		conns[i].ReadDotLines()
	}
	reader := readerPids(t, s, 1)[0]
	signalReader(t, s, reader, syscall.SIGSTOP)
	for _, c := range conns {
		c.MustSend("ARTICLE " + msgID(t) + "\r\n")
	}
	signalReader(t, s, reader, syscall.SIGHUP)
	signalReader(t, s, reader, syscall.SIGCONT)
	for i, c := range conns {
		if code, line, err := c.ReadStatus(); err == nil && code != 220 {
			t.Errorf("client %d: %q while the reader process ends, want the article or no reply", i+1, line)
		} else if isTimeout(err) {
			t.Errorf("client %d: the connection was not closed: %v", i+1, err)
		}
	}
}

// halfServer is a spool server that answers ARTICLE with the status line and, with half, the
// header and the first body line, then waits: send sends the next part of the reply; after the
// end of the reply, or an empty part (nothing is sent), it reads commands again.
func halfServer(t *testing.T, half bool) (*fakeserver.Server, func(part string)) {
	t.Helper()
	parts := make(chan string, 4)
	srv := fakeserver.New(t, fakeserver.Options{Deadline: 90 * time.Second, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "article") {
				io.WriteString(c.Raw(), "500 unknown command\r\n")
				continue
			}
			io.WriteString(c.Raw(), "220 0 article "+f[1]+"\r\n")
			rest := "Path: a!b\r\nNewsgroups: e2e.test\r\nMessage-ID: " + f[1] + "\r\n\r\nfirst half\r\n"
			if half {
				io.WriteString(c.Raw(), rest)
				rest = ""
			}
			for part := range parts {
				if part == "" {
					break
				}
				io.WriteString(c.Raw(), rest+part)
				rest = ""
				if strings.HasSuffix(part, "\r\n.\r\n") {
					break
				}
			}
		}
	}})
	t.Cleanup(func() { close(parts) }) // before the server is stopped
	return srv, func(part string) { parts <- part }
}

// changeHosts writes dserver.hosts with a time of at least age seconds ago: old enough to be read,
// and another second than that of the file as loaded.
func changeHosts(t *testing.T, s *Site, age int, lines string) {
	t.Helper()
	file := filepath.Join(s.Dir, "dserver.hosts")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "dserver.hosts", lines)
	mtime := time.Now().Add(-time.Duration(age) * time.Second)
	if mtime.Unix() == before.ModTime().Unix() {
		mtime = mtime.Add(-time.Second)
	}
	if err := os.Chtimes(file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// TestReaderSpoolServerRemovedMidArticle (D-719): a server taken out of dserver.hosts while an
// article came from it was closed at once, and the client got a part of the article with the
// "spool server died" line, or, by number, its header and "(article not available)". The client
// must get the whole article, the request that waited behind it and the next one must go to the
// other server at once, and the connection to the removed one must be closed after the article.
// ARTICLE by number in a group that only the removed server had is refused at once meanwhile.
// A server that is put back with another port meanwhile is used again after the article; when it
// was the only one, the other requests wait for it.
// A removed server that does not go on with the article is closed all the same: the test puts
// the clock of dreaderd past the 60 seconds it has. By number, with nothing of the body out,
// the other server is asked then.
func TestReaderSpoolServerRemovedMidArticle(t *testing.T) {
	full := []string{"first half", "second half"}
	for _, tc := range []struct {
		name     string
		number   bool   // ARTICLE 1, not by Message-ID
		half     bool   // the header and a half of the body came before the server is removed
		arg      string // further argument of dreaderd
		groups   string // groups= of the other server
		hangs    bool
		putBack  bool
		only     bool // no other spool server, only post servers
		wantBody []string
	}{
		{name: "article ends", half: true, putBack: true, wantBody: full},
		{name: "only server", half: true, putBack: true, only: true, wantBody: full},
		{name: "server hangs", half: true, hangs: true,
			wantBody: []string{"first half", "(spool server died prior to completion of the article dump)"}},
		{name: "by number", number: true, groups: "e2e.other", wantBody: full},
		{name: "by number without fast copy", number: true, half: true, arg: "-f0", groups: "e2e.other", wantBody: full},
		{name: "by number, server hangs", number: true, hangs: true, wantBody: []string{"body"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, set := filterShim(t)
			old, send := halfServer(t, tc.half)
			next := prioServer(t, "127.0.0.2", true, func() {})
			s := NewReaderSite(t, ReaderOptions{Spool: old, Env: env, NoStart: tc.arg != ""})
			if tc.arg != "" {
				startReaderArgs(t, s, tc.arg)
				if g := waitGreeting(s.Addr, 30*time.Second); !strings.HasPrefix(g, "200") {
					t.Fatalf("dreaderd %s: greeting %q", tc.arg, g)
				}
			}
			c := s.Reader(t)
			what := msgID(t)
			if tc.number {
				fed := fakeserver.NewStore()
				fed.AddGroup("e2e.test", "x")
				feedReader(t, s, fed, "e2e.test", newArticle(what, "e2e.test", "by number", "not this body"))
				waitCount(t, c, "e2e.test", 1)
				what = "1"
			}
			c.ExpectCmd(220, "ARTICLE %s", what) // the reply has begun
			queued := s.Reader(t)
			queued.MustSend("ARTICLE " + msgID(t) + "\r\n") // waits behind it

			connected := func(srv *fakeserver.Server, what string) {
				testkit.WaitFor(t, 40*time.Second, what+" to be connected", func() bool { return srv.Count("MODE") > 0 })
			}
			nextLine := fmt.Sprintf("127.0.0.2\ts1p%d", next.Port())
			if tc.only {
				nextLine = fmt.Sprintf("127.0.0.2\to1p%d", next.Port())
			} else if tc.groups != "" {
				nextLine += " groups=" + tc.groups
			}
			changeHosts(t, s, 20, nextLine+"\n")
			defer keepBusy(t, s)()
			connected(next, "the new server") // the pass over the changed file is over

			if !tc.only {
				statusIn(t, queued, 10*time.Second, 220, "the ARTICLE that waited behind the one the removed server sends")
			}
			other := s.Reader(t)
			if tc.groups != "" {
				other.ExpectCmd(211, "GROUP e2e.test")
				other.MustSend("ARTICLE 1\r\n")
				statusIn(t, other, 10*time.Second, 423, "ARTICLE 1 in a group that only the removed server had")
			}
			other.MustSend("ARTICLE " + msgID(t) + "\r\n")
			if !tc.only {
				statusIn(t, other, 10*time.Second, 220, "the next ARTICLE, while the removed server still sends")
			}

			var back *fakeserver.Server
			if tc.putBack {
				back = prioServer(t, "127.0.0.1", true, func() {})
				third := prioServer(t, "127.0.0.3", true, func() {})
				changeHosts(t, s, 10, fmt.Sprintf("%s\n127.0.0.1\ts1p%d\n127.0.0.3\to1p%d\n", nextLine, back.Port(), third.Port()))
				connected(third, "the third server")
				if back.Count("MODE") != 0 {
					t.Error("the server that was put back is connected before the article has ended")
				}
			}
			asked := next.Count("ARTICLE")
			if tc.hangs {
				set("wall", 120)
			} else {
				send("second half\r\n.\r\n")
			}
			got := c.ReadDotLines()
			if i := slices.Index(got, ""); i < 0 || !slices.Equal(got[i+1:], tc.wantBody) {
				t.Errorf("ARTICLE from the removed server: %q, want the body %q", got, tc.wantBody)
			}
			if tc.hangs && tc.number && (asked != 2 || next.Count("ARTICLE") != 3) {
				t.Errorf("the other server was asked %d times before the timeout and %d in all, want 2 and 3", asked, next.Count("ARTICLE"))
			}
			if tc.hangs {
				send("") // the server sees the end of the connection when it reads
			}
			old.WaitClosed(t, 1, 10*time.Second)
			c.ExpectCmd(111, "DATE")
			if tc.putBack {
				connected(back, "the server that was put back")
			}
			if tc.only {
				statusIn(t, queued, 10*time.Second, 220, "the ARTICLE that waited for the only server")
				statusIn(t, other, 10*time.Second, 220, "the next ARTICLE, which waited for the only server")
			}
		})
	}
}

// TestReaderPostServerRemovedAfterArticle (D-719): a client has read an article by number and posts.
// Its post server does not answer the IHAVE and is taken out of dserver.hosts: no article comes from
// it, so it is closed at once and the next post server gets the post, once.
func TestReaderPostServerRemovedAfterArticle(t *testing.T) {
	st, spool := spoolStore(t)
	old := fakeserver.New(t, fakeserver.Options{Deadline: 90 * time.Second,
		Handler: fakeserver.LineHandler(func(_ *fakeserver.Conn, line string) ([]string, bool) {
			return map[bool][]string{false: {"500 unknown command"}}[strings.HasPrefix(strings.ToUpper(line), "IHAVE")], false
		})})
	sink := &postSink{}
	next := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.2:0", Deadline: 90 * time.Second, Handler: sink.handler})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: old})
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "by number", "body"))
	c := s.Reader(t)
	waitCount(t, c, "e2e.test", 1)
	c.ExpectCmd(220, "ARTICLE 1")
	c.ReadDotLines()
	c.ExpectCmd(340, "POST")
	id := msgID(t)
	c.MustSend(requeuePostHead(id, "post") + "body\r\n.\r\n")
	testkit.WaitFor(t, 20*time.Second, "the IHAVE", func() bool { return old.Count("IHAVE") == 1 })
	changeHosts(t, s, 10, fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.2\to1p%d\n", spool.Port(), next.Port()))
	defer keepBusy(t, s)()
	statusIn(t, c, 40*time.Second, 240, "POST when its server was removed")
	c.ExpectCmd(111, "DATE")
	checkWhole(t, sink.got(), id, []string{"body"})
	old.WaitClosed(t, 1, 10*time.Second) // it sees the end when it reads
	if n := old.Count("IHAVE"); n != 1 || old.Closed() != 1 {
		t.Errorf("the removed server got %d IHAVE, %d connections closed, want 1 and 1", n, old.Closed())
	}
}
