package e2e

// dreaderd/post.c: what a client gets for its post when the post server closes the connection
// instead of answering.

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// offerServer is a post server on ip that hands the nth IHAVE (from 1) to answer, which returns
// false to have the connection closed. A "mode reader" (flag M of dserver.hosts) goes to answer
// too, with n 0.
func offerServer(t *testing.T, ip string, answer func(c *fakeserver.Conn, n int32) bool) (*fakeserver.Server, *atomic.Int32) {
	t.Helper()
	offers := &atomic.Int32{}
	return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 3 * time.Minute, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			switch {
			case strings.EqualFold(line, "mode reader"):
				if !answer(c, 0) {
					return
				}
			case !strings.HasPrefix(strings.ToUpper(line), "IHAVE "):
				_ = c.WriteLines("500 unknown command")
			default:
				if !answer(c, offers.Add(1)) {
					return
				}
			}
		}
	}}), offers
}

// takePost takes the article of an IHAVE.
func takePost(c *fakeserver.Conn) bool {
	_ = c.WriteLines("335 send it")
	_, err := c.ReadDotBlock()
	return err == nil && c.WriteLines("235 ok") == nil
}

// cutReply sends part and nothing more, and gives after the number of octets that come after it
// until dreaderd closes.
func cutReply(c *fakeserver.Conn, part string, after chan<- int64) {
	_, _ = c.Raw().Write([]byte(part))
	if tc, ok := c.Raw().(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	n, _ := io.Copy(io.Discard, c.Raw())
	after <- n
}

// standby is a post server (id 127.0.0.2) that is not in service before start is closed.
func standby(t *testing.T, start <-chan struct{}) (*fakeserver.Server, *atomic.Int32) {
	return offerServer(t, "127.0.0.2", func(c *fakeserver.Conn, n int32) bool {
		if n == 0 {
			waitClosed(start)
			return c.WriteLines("200 reader mode") == nil
		}
		return takePost(c)
	})
}

// waitClosed waits until c is closed, at most 60 seconds.
func waitClosed(c <-chan struct{}) {
	select {
	case <-c:
	case <-time.After(60 * time.Second):
	}
}

// waitPostfail waits for the summary of a session with one post and the given postfail=.
func waitPostfail(t *testing.T, s *Site, n int) {
	t.Helper()
	want := fmt.Sprintf(" postfail=%d ", n)
	testkit.WaitFor(t, 15*time.Second, "posts=1 and"+want+"in the log", func() bool {
		for _, l := range strings.Split(generalLog(s), "\n") {
			if strings.Contains(l, " posts=1 ") && strings.Contains(l, want) {
				return true
			}
		}
		return false
	})
}

// TestPostServerClosesInsideReply (D-649): the post server closes the connection inside the line
// that answers IHAVE. The first time that is a lost connection, as when nothing of the line came:
// the post is offered to the next connection, and the client gets the answer from there. A
// server that does it each time gets two offers, and the client a 441 with the second part, also
// when that is one of a 335: nothing of the article is sent, and another post server that got
// ready meanwhile is not asked. The client is in step after it.
func TestPostServerClosesInsideReply(t *testing.T) {
	for _, tc := range []struct {
		name string
		part string // what comes of the reply to the first IHAVE
		then string // the answer to the second: "" takes the article
		each bool   // the second one is cut too
		want string
	}{
		{"nothing", "", "", false, "240 "},
		{"part of the code", "33", "", false, "240 "},
		{"the code", "335", "", false, "240 "},
		{"part of the text", "335 Se", "", false, "240 "},
		{"part of a refusal", "43", "435 duplicate", false, "441 435 duplicate"},
		{"each time", "33", "33", true, "441 33"},
		{"the code, each time", "335", "335", true, "441 335"},
		{"part of the text, each time", "335 Se", "335 Se", true, "441 335 Se"},
		{"part of the text, each time, two servers", "335 Se", "335 Se", true, "441 335 Se"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			two := strings.HasSuffix(tc.name, "two servers")
			start, ready := make(chan struct{}), make(chan struct{})
			after := make(chan int64, 100)
			post, offers := offerServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32) bool {
				switch {
				case n == 0:
					return c.WriteLines("200 reader mode") == nil
				case n == 1 || tc.each:
					if n == 2 && two {
						waitClosed(ready)
					}
					cutReply(c, tc.part, after)
					return false
				case tc.then == "":
					return takePost(c)
				}
				return c.WriteLines(tc.then) == nil
			})
			_, spool := spoolStore(t)
			hosts, other := fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.1\to1Mp%d\n", spool.Port(), post.Port()), &atomic.Int32{}
			if two {
				var good *fakeserver.Server
				good, other = standby(t, start)
				hosts += fmt.Sprintf("127.0.0.2\to2Mp%d\n", good.Port())
			}
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dserver.hosts": hosts}})
			defer keepBusy(t, s)()
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(requeuePostHead(msgID(t), "cut reply") + "body\r\n.\r\n")
			if two {
				testkit.WaitFor(t, 60*time.Second, "the second offer", func() bool { return offers.Load() == 2 })
				close(start)
				waitSpoolConnects(t, s, "127.0.0.2")
				close(ready)
			}
			c.Deadline = 60 * time.Second
			_, line, err := c.ReadStatus()
			if err != nil || !strings.HasPrefix(line, tc.want) || tc.each && strings.TrimSpace(line) != tc.want {
				t.Errorf("POST: %q (%v), want %q", line, err, tc.want)
			}
			if n, m := offers.Load(), other.Load(); n != 2 || m != 0 {
				t.Errorf("the post server got %d IHAVE and the other one %d, want 2 and 0", n, m)
			}
			for i, cuts := 0, map[bool]int{false: 1, true: 2}[tc.each]; i < cuts; i++ {
				select {
				case n := <-after:
					if n != 0 {
						t.Errorf("the post server got %d octets after a cut reply, want none", n)
					}
				case <-time.After(15 * time.Second):
					t.Fatalf("%d of %d connections with a cut reply were closed by dreaderd", i, cuts)
				}
			}
			c.ExpectCmd(111, "DATE")
			c.ExpectCmd(205, "QUIT")
			if tc.each {
				waitPostfail(t, s, 1)
			} else if tc.want == "240 " {
				waitPostfail(t, s, 0)
			}
		})
	}
}

// TestPostServerNeverAnswersArticle (D-651): the post server answers IHAVE with 335 and closes the
// connection when it has the article, each time, or does not answer until its time (T10 in
// dserver.hosts) is over. The post is offered twice, then the client gets a 441, which is in the
// post log too, and is in step. When another post server gets ready during the second offer,
// that one gets the article, and the client its 240. Controls: a server that closes once and is
// then down for two connections gets the post again, and so does one that closes before its 335
// three times. A reply to IHAVE that is cut counts as one of the two offers (D-649), in either
// order; a close before any reply between them does not. The log and the postfail= of the
// session say what became of the post.
func TestPostServerNeverAnswersArticle(t *testing.T) {
	const refused = "441 No answer from the post server"
	for _, tc := range []struct {
		name   string
		flags  string
		want   string
		offers int32
	}{
		{"closes", "o1M", refused, 2},
		{"does not answer", "o1MT10", refused, 2},
		{"closes, two servers", "o1M", "240 ", 2},
		{"closes once, then down", "o1M", "240 ", 2},
		{"closes before the 335", "o1M", "240 ", 4},
		{"cut reply, no reply, closes", "o1M", refused, 3},
		{"closes, then cut reply", "o1M", "441 33", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			two := strings.HasSuffix(tc.name, "two servers")
			start, ready := make(chan struct{}), make(chan struct{})
			var offers *atomic.Int32
			var down atomic.Int32
			bad, offers := offerServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32) bool {
				if n == 0 {
					if tc.name == "closes once, then down" && offers.Load() == 1 && down.Add(1) <= 2 {
						return false
					}
					return c.WriteLines("200 reader mode") == nil
				}
				switch {
				case tc.name == "closes before the 335" && n < 4, tc.name == "cut reply, no reply, closes" && n == 2:
					return false
				case tc.name == "cut reply, no reply, closes" && n == 1, tc.name == "closes, then cut reply" && n == 2:
					_, _ = c.Raw().Write([]byte("33"))
					return false
				}
				if n > 1 && strings.HasPrefix(tc.want, "240") && !two {
					return takePost(c)
				}
				_ = c.WriteLines("335 send it")
				_, _ = c.ReadDotBlock()
				if n == 2 && two {
					waitClosed(ready)
				}
				if tc.name == "does not answer" {
					_, _ = c.ReadLine() // until dreaderd closes
				}
				return false
			})
			_, spool := spoolStore(t)
			hosts := fmt.Sprintf("127.0.0.1\ts1p%d\n127.0.0.1\t%sp%d\n", spool.Port(), tc.flags, bad.Port())
			other := &atomic.Int32{}
			if two {
				var good *fakeserver.Server
				good, other = standby(t, start)
				hosts += fmt.Sprintf("127.0.0.2\to2Mp%d\n", good.Port())
			}
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dserver.hosts": hosts}})
			defer keepBusy(t, s)()
			waitSpoolConnects(t, s, "127.0.0.1")
			c := s.Reader(t)
			id := msgID(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(requeuePostHead(id, "no answer") + "body\r\n.\r\n")
			if two {
				testkit.WaitFor(t, 60*time.Second, "the second offer", func() bool { return offers.Load() == 2 })
				close(start)
				waitSpoolConnects(t, s, "127.0.0.2")
				close(ready)
			}
			c.Deadline = 150 * time.Second
			if _, line, err := c.ReadStatus(); err != nil || !strings.HasPrefix(line, tc.want) {
				t.Errorf("POST: %q (%v), want %q", line, err, tc.want)
			}
			if n := offers.Load(); n != tc.offers {
				t.Errorf("the post server got %d IHAVE, want %d", n, tc.offers)
			}
			if n := other.Load(); two && n != 1 {
				t.Errorf("the other post server got %d IHAVE, want 1", n)
			}
			c.ExpectCmd(111, "DATE")
			c.ExpectCmd(205, "QUIT")
			if strings.HasPrefix(tc.want, "441") {
				waitPostfail(t, s, 1)
			} else {
				waitPostfail(t, s, 0)
			}
			if line := "post refused " + id + " " + tc.want; strings.HasPrefix(tc.want, "441") {
				testkit.WaitFor(t, 15*time.Second, "the log line "+line, func() bool { return strings.Contains(generalLog(s), line) })
			} else if strings.Contains(generalLog(s), "post refused "+id) {
				t.Errorf("%q in the log", "post refused "+id)
			}
			if line := "post server 127.0.0.1: no answer to the article of post " + id + " (failed try 2)"; tc.want == refused || two {
				testkit.WaitFor(t, 15*time.Second, "the log line "+line, func() bool { return strings.Contains(generalLog(s), line) })
			}
		})
	}
}

// TestPostServerNextAddress (D-649, D-651): the name of the post server leads to two addresses.
// dreaderd uses the second one, as nothing listens at the first one at the start. After a quiet
// minute it would begin with the second one again. That server closes inside its reply to IHAVE,
// or on the article, and by then there is a good one at the first address: the post goes there,
// and the client gets its 240, as with a spool server that closes inside its reply (D-571).
func TestPostServerNextAddress(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"closes inside the reply", "33"},
		{"closes on the article", "335 send it\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bad, offers := offerServer(t, "127.0.0.1", func(c *fakeserver.Conn, _ int32) bool {
				_, _ = c.Raw().Write([]byte(tc.reply))
				if strings.HasSuffix(tc.reply, "\n") {
					_, _ = c.ReadDotBlock()
				}
				return false
			})
			port := bad.Port()
			free6(t, port)
			env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: env, Files: map[string]string{"dserver.hosts": fmt.Sprintf(
				"127.0.0.1\ts1p%d\n%s\to1p%d\n", spool.Port(), dualName, port)}})
			testkit.WaitFor(t, 60*time.Second, "a connection to the second address", func() bool { return bad.Accepted() > 0 })
			time.Sleep(60 * time.Second) // until dreaderd has seen that this address works
			good := serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)),
				Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{})})
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(requeuePostHead(msgID(t), "next address") + "body\r\n.\r\n")
			c.Deadline = 60 * time.Second
			c.ExpectStatus(240, "POST article")
			if n, m := offers.Load(), good.Count("IHAVE"); n != 1 || m != 1 {
				t.Errorf("%d offers to the bad server, %d to the good one; want 1 and 1:\n%s", n, m,
					strings.Join(serverLog(s), "\n"))
			}
		})
	}
}
