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
			line := "spool server 127.0.0.1: connection closed before the end of the reply to " + id + ", not asked again"
			if last := tc.want != 220 || other; last {
				testkit.WaitFor(t, 15*time.Second, "the log line", func() bool { return strings.Contains(generalLog(s), line) })
			} else if strings.Contains(generalLog(s), line) {
				t.Errorf("%q in the log", line)
			}
		})
	}
}

// TestPostServerNeverAnswersIhave (D-807): the post server closes the connection after the IHAVE without
// any reply, or keeps it open until its time (T10) is over, each time. After the fifth close, or
// the second time without an answer, the client gets a 441, which is in the post log too, and is
// in step; or another post server that is in service by then gets the post. With one server that
// closes at the article and one that closes after the IHAVE there are ten offers at most.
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
		{"both bad", "o1M", 1 << 30, refused, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			two, both := strings.HasSuffix(tc.name, "two servers"), tc.name == "both bad"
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
			if two || both {
				var srv *fakeserver.Server
				if two {
					srv, other = standby(t, start)
				} else {
					srv, other = offerServer(t, "127.0.0.2", func(c *fakeserver.Conn, n int32) bool {
						if n == 0 {
							return c.WriteLines("200 reader mode") == nil
						}
						_ = c.WriteLines("335 send it")
						_, _ = c.ReadDotBlock()
						return false
					})
				}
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
			if both && n+m > 10 || !both && n != tc.offers {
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
			if (tc.want == refused || two) && !both {
				testkit.WaitFor(t, 15*time.Second, "the log line "+line, func() bool { return strings.Contains(generalLog(s), line) })
			}
		})
	}
}
