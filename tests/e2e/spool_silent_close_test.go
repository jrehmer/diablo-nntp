package e2e

// dreaderd/spool.c, spoolReplyEnded(): a spool server that closes the connection after the request
// for an article, without any reply, each time (D-611).

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// silentArticle is the article id of replylessServer.
func silentArticle(id string) []string {
	return newArticle(id, "e2e.test", "silent", "body of "+id)
}

// wantSilentArticle reads the reply to ARTICLE id within d.
func wantSilentArticle(t *testing.T, c *client.Conn, d time.Duration, id, what string) {
	t.Helper()
	old := c.Deadline
	c.Deadline = d
	defer func() { c.Deadline = old }()
	if code, line, err := c.ReadStatus(); err != nil || code != 220 {
		t.Fatalf("%s: %q (%v), want 220 within %v", what, line, err, d)
	}
	head, body := splitArticle(c.ReadDotLines())
	if got := headerValue(head, "Message-ID"); got != id || !slices.Equal(body, []string{"body of " + id}) {
		t.Errorf("%s: article %s with the body %q, want %s", what, got, body, id)
	}
}

// silentTries is silentMax in spoolReplyEnded().
const silentTries = 5

// replylessServer is a spool server that closes the connection without a reply when it is asked for
// the article bad, the first closes times. It has every article (silentArticle), and counts the
// commands for bad in asked, a WHEREIS and the ARTICLE after it as two. It does not know WHEREIS, so
// dreaderd asks with ARTICLE then. With bad "" it closes at every article. before, if not nil, is called with the count ahead of each
// close, mode ahead of the reply to "mode reader".
func replylessServer(t *testing.T, ip, bad string, closes int32, asked *atomic.Int32, before func(c *fakeserver.Conn, n int32), mode func()) *fakeserver.Server {
	t.Helper()
	return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 3 * time.Minute, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if strings.EqualFold(line, "mode reader") {
				if mode != nil {
					mode()
				}
				_ = c.WriteLines("200 reader mode")
				continue
			}
			if len(f) < 2 || !slices.Contains([]string{"article", "head", "whereis"}, strings.ToLower(f[0])) {
				_ = c.WriteLines("500 unknown command")
				continue
			}
			head, body := splitArticle(silentArticle(f[1]))
			if f[1] == bad || bad == "" {
				if n := asked.Add(1); n <= closes {
					if before != nil {
						before(c, n)
					}
					return
				}
			}
			switch strings.ToLower(f[0]) {
			case "article":
				_ = c.WriteLines(slices.Concat([]string{"220 0 article"}, head, []string{""}, body, []string{"."})...)
			case "head":
				_ = c.WriteLines(slices.Concat([]string{"221 0 head"}, head, []string{"."})...)
			default:
				_ = c.WriteLines("500 unknown command")
			}
		}
	}})
}

// TestReaderSpoolAlwaysClosesSilently (D-611): the client gets its 430, or 423 by number, after the
// fifth close, and is in step. The log names the server and the article. A client whose request
// stands behind it at the same server gets its article then. With two such servers the closes of
// both count, and the other one is asked once more when it is in service at the fifth.
func TestReaderSpoolAlwaysClosesSilently(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		want      int
		option    string // of dserver.hosts
		servers   int
	}{
		{"article", "ARTICLE %s", 430, "", 1},
		{"body", "BODY %s", 430, "", 1},
		{"hdr", "HDR Subject %s", 430, "", 1},
		{"whereis", "ARTICLE %s", 430, "\tlocalspool=/nonexistent", 1},
		{"number", "ARTICLE 1", 423, "", 1},
		{"two servers", "ARTICLE %s", 430, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			asked := &atomic.Int32{}
			var first *fakeserver.Server
			hosts := ""
			var ips []string
			for i := range tc.servers {
				ip := fmt.Sprintf("127.0.0.%d", i+1)
				srv := replylessServer(t, ip, id, 1<<30, asked, nil, nil)
				if first == nil {
					first = srv
				}
				hosts += fmt.Sprintf("%s\ts1p%dM%s\n", ip, srv.Port(), tc.option)
				ips = append(ips, ip)
			}
			s := NewReaderSite(t, ReaderOptions{Spool: first, Config: map[string]string{"readercache": "on"},
				Files: map[string]string{"dserver.hosts": hosts}})
			defer keepBusy(t, s)() // a closed connection to the spool server is soon made again
			c, other := s.Reader(t), s.Reader(t)
			cmd := tc.cmd
			if tc.want == 423 {
				fed := fakeserver.NewStore()
				fed.AddGroup("e2e.test", "x")
				feedReader(t, s, fed, "e2e.test", silentArticle(id))
				waitCount(t, c, "e2e.test", 1)
			} else {
				cmd = fmt.Sprintf(cmd, id)
			}
			waitSpoolConnects(t, s, ips...)
			c.Deadline, other.Deadline = 90*time.Second, 90*time.Second
			c.MustSend(cmd + "\r\n")
			testkit.WaitFor(t, 30*time.Second, "the request at the spool server", func() bool { return asked.Load() > 0 })
			otherID := "<other." + id[1:]
			other.MustSend("ARTICLE " + otherID + "\r\n")
			if code, line, err := c.ReadStatus(); err != nil || code != tc.want {
				t.Fatalf("%s: %q %v after %d commands at the spool server, want %d", cmd, line, err, asked.Load(), tc.want)
			}
			c.ExpectCmd(111, "DATE")
			wantSilentArticle(t, other, 60*time.Second, otherID, "the client behind it")
			// the other one of two can be in service again at the fifth close, and is asked once then
			if n := int(asked.Load()); n < silentTries || n >= silentTries+tc.servers {
				t.Errorf("%d commands for the article at the spool server, want %d, and up to %d more", n, silentTries, tc.servers-1)
			}
			line := fmt.Sprintf("connection closed without a reply to %s (failed try %d), not asked again", id, silentTries)
			testkit.WaitFor(t, 15*time.Second, "the log line", func() bool { return strings.Contains(generalLog(s), line) })
		})
	}
}

// TestReaderSpoolClosesSilentlyThenAnswer (D-611), two controls: a server that closes four times,
// as one that is restarted, and then has the article still serves it; and after the fifth close
// another server that is in service by then gets the request.
func TestReaderSpoolClosesSilentlyThenAnswer(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		id := msgID(t)
		asked := &atomic.Int32{}
		srv := replylessServer(t, "127.0.0.1", id, silentTries-1, asked, nil, nil)
		s := NewReaderSite(t, ReaderOptions{Spool: srv})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		c.MustSend("ARTICLE " + id + "\r\n")
		wantSilentArticle(t, c, 90*time.Second, id, "ARTICLE")
		if n := asked.Load(); n != silentTries {
			t.Errorf("%d commands for the article at the spool server, want %d", n, silentTries)
		}
	})
	t.Run("other server", func(t *testing.T) {
		t.Parallel()
		id := msgID(t)
		start, ready := make(chan struct{}), make(chan struct{})
		wait := func(c <-chan struct{}) {
			select {
			case <-c:
			case <-time.After(90 * time.Second):
			}
		}
		asked, good := &atomic.Int32{}, &atomic.Int32{}
		bad := replylessServer(t, "127.0.0.1", id, 1<<30, asked, func(_ *fakeserver.Conn, n int32) {
			if n == silentTries {
				wait(ready)
			}
		}, nil)
		srv := replylessServer(t, "127.0.0.2", id, 0, good, nil, func() { wait(start) }) // not in service before
		s := NewReaderSite(t, ReaderOptions{Spool: bad, Files: map[string]string{
			"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%dM\n127.0.0.2\ts2p%dM\n", bad.Port(), srv.Port())}})
		defer keepBusy(t, s)()
		waitSpoolConnects(t, s, "127.0.0.1")
		c := s.Reader(t)
		c.MustSend("ARTICLE " + id + "\r\n")
		testkit.WaitFor(t, 90*time.Second, "the last request at the first server", func() bool { return asked.Load() == silentTries })
		close(start)
		waitSpoolConnects(t, s, "127.0.0.2")
		close(ready)
		wantSilentArticle(t, c, 30*time.Second, id, "ARTICLE")
		if n, m := asked.Load(), good.Load(); n != silentTries || m != 1 {
			t.Errorf("%d and %d commands for the article at the servers, want %d and 1", n, m, silentTries)
		}
	})
}

// TestReaderSpoolClosesAfterWhereis (D-611): with localspool=, a server that answers WHEREIS and
// then closes, before or after the ARTICLE that follows, has not closed without a reply: after four
// such closes and one of these the request is still asked again and gets its article. When it does
// this each time it counts as a reply that was cut, and the second one is the last (D-582).
func TestReaderSpoolClosesAfterWhereis(t *testing.T) {
	for _, tc := range []struct {
		name    string
		article bool  // closes when the ARTICLE is there, not at once
		silent  int32 // closes without a reply, before those after the reply to WHEREIS
		closes  int32 // all of them
		want    int
		asked   int32 // without the ARTICLE before such a close
	}{
		{"once, at once", false, silentTries - 1, silentTries, 220, silentTries + 2}, // WHEREIS and ARTICLE at the end
		{"once, at the article", true, silentTries - 1, silentTries, 220, silentTries + 2},
		{"each time, at once", false, 0, 1 << 30, 430, 2},
		{"each time, at the article", true, 0, 1 << 30, 430, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			asked := &atomic.Int32{}
			srv := replylessServer(t, "127.0.0.1", id, tc.closes, asked, func(c *fakeserver.Conn, n int32) {
				if n > tc.silent {
					_ = c.WriteLines("500 unknown command")
					if tc.article {
						_, _ = c.ReadLine()
					}
				}
			}, nil)
			s := NewReaderSite(t, ReaderOptions{Spool: srv, Files: map[string]string{
				"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%dM\tlocalspool=/nonexistent\n", srv.Port())}})
			defer keepBusy(t, s)()
			c := s.Reader(t)
			c.MustSend("ARTICLE " + id + "\r\n")
			if tc.want == 220 {
				wantSilentArticle(t, c, 90*time.Second, id, "ARTICLE")
			} else {
				statusIn(t, c, 90*time.Second, tc.want, "ARTICLE")
			}
			c.ExpectCmd(111, "DATE")
			if n := asked.Load(); n != tc.asked {
				t.Errorf("%d commands for the article at the spool server, want %d", n, tc.asked)
			}
		})
	}
}

// TestReaderSpoolClosesSilentlyOtherGoes (D-611): after the fifth close the request waits at
// another server, which is busy with an article and goes away before it asks for this one. Like
// every request of a lost connection this one starts over then, so the first server can get it
// again, but one more close ends it there: the client has its 430 after six commands.
func TestReaderSpoolClosesSilentlyOtherGoes(t *testing.T) {
	id := msgID(t)
	start, ready, leave, end := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(end)
	wait := func(c <-chan struct{}) {
		select {
		case <-c:
		case <-time.After(90 * time.Second):
		}
	}
	slowID := "<slow." + id[1:]
	asked, slow, modes := &atomic.Int32{}, &atomic.Int32{}, &atomic.Int32{}
	bad := replylessServer(t, "127.0.0.1", id, 1<<30, asked, func(_ *fakeserver.Conn, n int32) {
		if n == silentTries {
			wait(ready)
		}
	}, nil)
	srv := replylessServer(t, "127.0.0.2", slowID, 1, slow, func(*fakeserver.Conn, int32) { wait(leave) }, func() {
		if wait(start); modes.Add(1) > 1 {
			wait(end) // does not come back
		}
	})
	s := NewReaderSite(t, ReaderOptions{Spool: bad, Files: map[string]string{
		"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%dM\n127.0.0.2\ts1p%dM\n", bad.Port(), srv.Port())}})
	defer keepBusy(t, s)()
	waitSpoolConnects(t, s, "127.0.0.1")
	c := s.Reader(t)
	c.MustSend("ARTICLE " + id + "\r\n")
	testkit.WaitFor(t, 90*time.Second, "the fifth request at the first server", func() bool { return asked.Load() == silentTries })
	close(start)
	waitSpoolConnects(t, s, "127.0.0.2")
	other := s.Reader(t) // only now: a client has 10 seconds for its first command
	other.MustSend("ARTICLE " + slowID + "\r\n")
	testkit.WaitFor(t, 30*time.Second, "the other article at the other server", func() bool { return slow.Load() == 1 })
	close(ready)
	line := fmt.Sprintf("connection closed without a reply to %s (failed try %d), not asked again", id, silentTries)
	testkit.WaitFor(t, 30*time.Second, "the fifth close", func() bool { return strings.Contains(generalLog(s), line) })
	close(leave)
	statusIn(t, c, 30*time.Second, 430, "ARTICLE")
	c.ExpectCmd(111, "DATE")
	wantSilentArticle(t, other, 60*time.Second, slowID, "the other client")
	if n := asked.Load(); n != silentTries+1 {
		t.Errorf("%d commands for the article at the first server, want %d", n, silentTries+1)
	}
}

// TestReaderSpoolClosesSilentlyOtherGoesEachTime (D-611): the same, but the other server is back
// each time and goes away each time with the request in its queue, as it closes at the articles of
// other clients. The request is over after ten closes at the latest.
func TestReaderSpoolClosesSilentlyOtherGoesEachTime(t *testing.T) {
	const most = 10 // endedMax in spoolReplyEnded()
	id := msgID(t)
	var site atomic.Pointer[Site]
	tries := func() int { // the closes from the fifth on
		return strings.Count(generalLog(site.Load()), "connection closed without a reply to "+id)
	}
	until := func(d time.Duration, ok func() bool) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if ok() {
				return true
			}
		}
		return false
	}
	start := make(chan struct{})
	round := make(chan struct{}, 100) // the first server has the request again
	var holds atomic.Bool             // the other server has an article to answer
	asked, others, lost := &atomic.Int32{}, &atomic.Int32{}, &atomic.Int32{}
	bad := replylessServer(t, "127.0.0.1", id, 1<<30, asked, func(_ *fakeserver.Conn, n int32) {
		if n >= silentTries {
			round <- struct{}{}
			until(5*time.Second, holds.Load)
		}
	}, nil)
	srv := replylessServer(t, "127.0.0.2", "", 1<<30, others, func(*fakeserver.Conn, int32) {
		n := tries()
		holds.Store(true)
		if until(2*time.Second, func() bool { return tries() > n }) {
			lost.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
		holds.Store(false)
	}, func() {
		select {
		case <-start:
		case <-time.After(60 * time.Second):
		}
	})
	s := NewReaderSite(t, ReaderOptions{Spool: bad, Access: accessWith("maxconnperhost 0"), Config: map[string]string{"readerthreads": "40"}, Files: map[string]string{
		"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%dM\n127.0.0.2\ts1p%dM\n", bad.Port(), srv.Port())}})
	site.Store(s)
	defer keepBusy(t, s)()
	waitSpoolConnects(t, s, "127.0.0.1")
	var clients []*client.Conn // of other articles, one for each round
	for range 2 * most {
		o := s.Reader(t)
		o.ExpectCmd(111, "DATE")
		clients = append(clients, o)
	}
	c := s.Reader(t)
	c.Deadline = 90 * time.Second
	c.MustSend("ARTICLE " + id + "\r\n")
	testkit.WaitFor(t, 60*time.Second, "the fifth request at the first server", func() bool { return asked.Load() == silentTries })
	close(start)
	waitSpoolConnects(t, s, "127.0.0.2")
	reply := make(chan string, 1)
	go func() {
		_, line, err := c.ReadStatus()
		reply <- fmt.Sprintf("%s %v", line, err)
	}()
	for got := ""; got == ""; {
		select {
		case got = <-reply:
			if !strings.HasPrefix(got, "430 ") {
				t.Errorf("ARTICLE: %q after %d commands at the first server, want 430", got, asked.Load())
			}
		case <-round:
			time.Sleep(200 * time.Millisecond) // the other server is in service too
			if len(clients) > 0 {
				clients[0].MustSend("ARTICLE <other" + fmt.Sprint(len(clients)) + "." + id[1:] + "\r\n")
				clients = clients[1:]
			}
		}
	}
	t.Logf("%d commands for the article at the first server, lost %d times by the other one", asked.Load(), lost.Load())
	if n := asked.Load(); n > most || lost.Load() < 2 {
		t.Errorf("%d commands for the article at the first server, want at most %d; the other one lost it %d times, want 2 or more", n, most, lost.Load())
	}
	c.ExpectCmd(111, "DATE")
}
