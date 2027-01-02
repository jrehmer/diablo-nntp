package e2e

// dreaderd/spool.c, spoolReplyEnded(), and dreaderd/post.c, postNoAnswer(): a server of
// dserver.hosts that does not answer a request, each time.

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// hang reads until dreaderd closes the connection.
func hang(c *fakeserver.Conn) {
	for {
		if _, err := c.ReadLine(); err != nil {
			return
		}
	}
}

// TestReaderSpoolNeverAnswers (D-807): a spool server with the flag T keeps the connection open and does
// not answer the request for one article, or stops inside the reply. The second time is the last:
// the client gets its 430, or 423 by number, and is in step, or the article when another server is
// in service by then. Controls: a server that does it once, and one that closes four times and
// then does it once, have the request again and give the article.
func TestReaderSpoolNeverAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		part      []string // what comes before it stops
		option    string   // of dserver.hosts
		silent    int32    // closes without a reply before that
		times     int32    // all of them
		want      int
		asked     int32
	}{
		{"article", "ARTICLE %s", nil, "", 0, 1 << 30, 430, 2},
		{"hdr", "HDR Subject %s", nil, "", 0, 1 << 30, 430, 2},
		{"hdr, inside the reply", "HDR Subject %s", []string{"221 0 head", "Subject: x"}, "", 0, 1 << 30, 430, 2},
		{"number", "ARTICLE 1", nil, "", 0, 1 << 30, 423, 2},
		{"inside the header", "ARTICLE %s", []string{"220 0 article", "Subject: x"}, "", 0, 1 << 30, 430, 2},
		{"whereis", "ARTICLE %s", nil, "\tlocalspool=/nonexistent", 0, 1 << 30, 430, 2},
		{"after whereis", "ARTICLE %s", []string{"500 unknown command"}, "\tlocalspool=/nonexistent", 0, 1 << 30, 430, 2},
		{"other server", "ARTICLE %s", nil, "", 0, 1 << 30, 220, 2},
		{"once", "ARTICLE %s", nil, "", 0, 1, 220, 2},
		{"closes, then once", "ARTICLE %s", nil, "", silentTries - 1, silentTries, 220, silentTries + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			asked := &atomic.Int32{}
			srv := replylessServer(t, "127.0.0.1", id, tc.times, asked, func(c *fakeserver.Conn, n int32) {
				if n > tc.silent {
					if tc.part != nil {
						_ = c.WriteLines(tc.part...)
					}
					hang(c)
				}
			}, nil)
			hosts := fmt.Sprintf("127.0.0.1\ts1p%dMT10%s\n", srv.Port(), tc.option)
			start := make(chan struct{})
			other := tc.name == "other server"
			if other {
				good := replylessServer(t, "127.0.0.2", id, 0, &atomic.Int32{}, nil, func() { waitClosed(start) })
				hosts += fmt.Sprintf("127.0.0.2\ts1p%dM\n", good.Port())
			}
			s := NewReaderSite(t, ReaderOptions{Spool: srv, Files: map[string]string{"dserver.hosts": hosts}})
			defer keepBusy(t, s)() // a closed connection to the spool server is soon made again
			c := s.Reader(t)
			cmd := tc.cmd
			if tc.want == 423 {
				fed := fakeserver.NewStore()
				fed.AddGroup("e2e.test", "x")
				feedReader(t, s, fed, "e2e.test", silentArticle(id))
				waitCount(t, c, "e2e.test", 1)
			} else {
				cmd = fmt.Sprintf(cmd, id)
			}
			waitSpoolConnects(t, s, "127.0.0.1")
			c.MustSend(cmd + "\r\n")
			if other {
				testkit.WaitFor(t, 60*time.Second, "the second request", func() bool { return asked.Load() == 2 })
				close(start)
				waitSpoolConnects(t, s, "127.0.0.2")
			}
			if tc.want == 220 {
				wantSilentArticle(t, c, 150*time.Second, id, cmd)
			} else {
				c.Deadline = 150 * time.Second
				if code, line, err := c.ReadStatus(); err != nil || code != tc.want {
					t.Fatalf("%s: %q %v after %d commands at the spool server, want %d", cmd, line, err, asked.Load(), tc.want)
				}
			}
			c.ExpectCmd(111, "DATE")
			if n := asked.Load(); n != tc.asked {
				t.Errorf("%d commands for the article at the spool server, want %d", n, tc.asked)
			}
			line := "spool server 127.0.0.1: no whole reply in time to " + id + ", not asked again"
			if last := tc.want != 220 || other; last {
				testkit.WaitFor(t, 15*time.Second, "the log line", func() bool { return strings.Contains(generalLog(s), line) })
			} else if strings.Contains(generalLog(s), line) {
				t.Errorf("%q in the log", line)
			}
		})
	}
}

// TestPostServerNeverAnswersIhave (D-807): the post server closes the connection after the IHAVE
// without any reply, or keeps it open until its time (T10) is over, each time. After the fifth
// close, or the second time without an answer, the client gets a 441, which is in the post log
// too, and is in step; or another post server that is in service by then gets the post.
// Controls: four closes, as of a server that is restarted, and one time without an answer.
func TestPostServerNeverAnswersIhave(t *testing.T) {
	const refused = "441 No answer from the post server to this article"
	for _, tc := range []struct {
		name   string
		flags  string
		bad    int32 // offers that get no answer
		want   string
		offers int32
	}{
		{"closes", "o1M", 1 << 30, refused, silentTries},
		{"does not answer", "o1MT10", 1 << 30, refused, 2},
		{"closes, two servers", "o1M", 1 << 30, "240 ", silentTries},
		{"does not answer, two servers", "o1MT10", 1 << 30, "240 ", 2},
		{"closes four times", "o1M", silentTries - 1, "240 ", silentTries},
		{"does not answer once", "o1MT10", 1, "240 ", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			two := strings.HasSuffix(tc.name, "two servers")
			start, ready := make(chan struct{}), make(chan struct{})
			bad, offers := offerServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32) bool {
				switch {
				case n == 0:
					return c.WriteLines("200 reader mode") == nil
				case n > tc.bad:
					return takePost(c)
				case two && n == tc.offers && !strings.Contains(tc.flags, "T"):
					waitClosed(ready)
				case strings.Contains(tc.flags, "T"):
					hang(c)
				}
				return false
			})
			_, spool := spoolStore(t)
			hosts, other := fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.1\t%sp%d\n", spool.Port(), tc.flags, bad.Port()), &atomic.Int32{}
			if two {
				var srv *fakeserver.Server
				srv, other = standby(t, start)
				hosts += fmt.Sprintf("127.0.0.2\to1Mp%d\n", srv.Port())
			}
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dserver.hosts": hosts}})
			defer keepBusy(t, s)()
			waitSpoolConnects(t, s, "127.0.0.1")
			c := s.Reader(t)
			id := msgID(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(requeuePostHead(id, "no reply") + "body\r\n.\r\n")
			if two {
				testkit.WaitFor(t, 60*time.Second, "the last offer", func() bool { return offers.Load() == tc.offers })
				close(start)
				waitSpoolConnects(t, s, "127.0.0.2")
				close(ready)
			}
			c.Deadline = 150 * time.Second
			if _, line, err := c.ReadStatus(); err != nil || !strings.HasPrefix(line, tc.want) {
				t.Fatalf("POST: %q (%v) after %d offers, want %q", line, err, offers.Load(), tc.want)
			}
			n, m := offers.Load(), other.Load()
			if n != tc.offers {
				t.Errorf("the post server got %d IHAVE, want %d; the other one %d", n, tc.offers, m)
			}
			if two && m != 1 {
				t.Errorf("the other post server got %d IHAVE, want 1", m)
			}
			c.ExpectCmd(111, "DATE")
			c.ExpectCmd(205, "QUIT")
			if tc.want == refused {
				waitPostfail(t, s, 1)
				line := "post refused " + id + " " + refused
				testkit.WaitFor(t, 15*time.Second, "the log line "+line, func() bool { return strings.Contains(generalLog(s), line) })
			} else {
				waitPostfail(t, s, 0)
			}
			line := fmt.Sprintf("post server 127.0.0.1: no answer to the IHAVE of post %s (failed try %d)", id, tc.offers)
			if tc.want == refused || two {
				testkit.WaitFor(t, 15*time.Second, "the log line "+line, func() bool { return strings.Contains(generalLog(s), line) })
			}
		})
	}
}

// TestPostServerClosesOtherGoesEachTime (D-807): the first post server closes after each IHAVE of
// one post. From the fifth close on the post waits at another server, which is busy with the post
// of another client and goes away with both, so the post starts over and the first server gets it
// again. The tenth close is the end: the client has its 441 then, although the other server is in
// service and could take the post once more, also when the first server closes inside its reply
// that time, for the first time. As TestReaderSpoolClosesSilentlyOtherGoesEachTime.
func TestPostServerClosesOtherGoesEachTime(t *testing.T) {
	t.Run("no reply", func(t *testing.T) { t.Parallel(); postOtherGoesEachTime(t, "") })
	t.Run("the last one is cut", func(t *testing.T) { t.Parallel(); postOtherGoesEachTime(t, "33") })
}

// postOtherGoesEachTime: last is what the first server sends before the tenth close.
func postOtherGoesEachTime(t *testing.T, last string) {
	const most = 10 // endedMax in postNoAnswer()
	id := msgID(t)
	var site atomic.Pointer[Site]
	logged := func(what string) int { return strings.Count(generalLog(site.Load()), what) }
	end := make(chan struct{}) // the servers wait for nothing any more
	defer close(end)
	until := func(ok func() bool) {
		for late := time.After(30 * time.Second); !ok(); {
			select {
			case <-end:
				return
			case <-late:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	service := make(chan struct{}, most) // lets the other server get in service once
	var busy atomic.Bool                 // it has a post to answer
	asked, others := &atomic.Int32{}, &atomic.Int32{}
	// A post server that has IHAVE answered by offer; false closes the connection.
	server := func(ip string, mode func(), offer func(c *fakeserver.Conn, msgid string) bool) *fakeserver.Server {
		return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 3 * time.Minute, Handler: func(c *fakeserver.Conn) {
			for {
				line, err := c.ReadLine()
				if err != nil {
					return
				}
				f := strings.Fields(line)
				switch {
				case strings.EqualFold(line, "mode reader"):
					mode()
					_ = c.WriteLines("200 reader mode")
				case len(f) == 2 && strings.EqualFold(f[0], "ihave"):
					if !offer(c, f[1]) {
						return
					}
				default:
					_ = c.WriteLines("500 unknown command")
				}
			}
		}})
	}
	bad := server("127.0.0.1", func() {}, func(c *fakeserver.Conn, msgid string) bool {
		if msgid != id {
			return takePost(c)
		}
		n := asked.Add(1)
		if n >= silentTries {
			until(busy.Load)
		}
		if n == most {
			_, _ = c.Raw().Write([]byte(last))
		}
		return false
	})
	closed := "post server 127.0.0.1: no answer to the IHAVE of post " + id
	srv := server("127.0.0.2", func() {
		select {
		case <-service:
		case <-end:
		case <-time.After(50 * time.Second):
		}
	}, func(_ *fakeserver.Conn, msgid string) bool {
		if msgid == id {
			others.Add(1)
		}
		n := logged(closed)
		busy.Store(true)
		until(func() bool { return logged(closed) > n })
		time.Sleep(50 * time.Millisecond)
		busy.Store(false)
		return false
	})
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerthreads": "20"}, Files: map[string]string{
		"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.1\to1Mp%d\n127.0.0.2\to1Mp%d\n", spool.Port(), bad.Port(), srv.Port())}})
	site.Store(s)
	defer keepBusy(t, s)()
	testkit.WaitFor(t, 30*time.Second, "the first server in service", func() bool { return logged("mode-reader(127.0.0.1) 200") > 0 })
	post := func(msgid string) *client.Conn {
		c := s.Reader(t)
		c.ExpectCmd(340, "POST")
		c.MustSend(requeuePostHead(msgid, "no reply") + "body\r\n.\r\n")
		return c
	}
	c := post(id)
	for n := silentTries; n <= most; n++ {
		testkit.WaitFor(t, 40*time.Second, fmt.Sprintf("offer %d to the first server", n), func() bool { return int(asked.Load()) == n })
		service <- struct{}{}
		testkit.WaitFor(t, 20*time.Second, "the other server in service", func() bool {
			return logged("mode-reader(127.0.0.2) 200") == n-silentTries+1
		})
		post(fmt.Sprintf("<other%d.%s", n, id[1:]))
	}
	statusIn(t, c, 20*time.Second, 441, "POST")
	c.ExpectCmd(111, "DATE")
	c.ExpectCmd(205, "QUIT")
	waitPostfail(t, s, 1)
	if n, m := asked.Load(), others.Load(); n != most || m != 0 {
		t.Errorf("the post was offered %d times to the first server and %d times to the other one, want %d and 0", n, m, most)
	}
}
