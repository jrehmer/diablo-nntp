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
	"github.com/go-while/nntp-testkit/fakeserver"
)

// silentTries is silentMax in spoolReplyEnded().
const silentTries = 5

// replylessServer is a spool server that closes the connection without a reply when it is asked for
// the article bad, the first closes times. It has every article, and counts the commands for bad in
// asked. It knows WHEREIS only for bad, so dreaderd asks for the others with ARTICLE. before, if
// not nil, is called with the count ahead of each close, mode ahead of the reply to "mode reader".
func replylessServer(t *testing.T, ip string, art []string, bad string, closes int32, asked *atomic.Int32, before func(n int32), mode func()) *fakeserver.Server {
	t.Helper()
	head, body := splitArticle(art)
	return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 3 * time.Minute, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(strings.ToLower(line))
			if line = strings.ToLower(line); line == "mode reader" {
				if mode != nil {
					mode()
				}
				_ = c.WriteLines("200 reader mode")
				continue
			}
			if len(f) < 2 || f[0] != "article" && f[0] != "head" && f[0] != "whereis" {
				_ = c.WriteLines("500 unknown command")
				continue
			}
			if f[1] == strings.ToLower(bad) {
				if n := asked.Add(1); n <= closes {
					if before != nil {
						before(n)
					}
					return
				}
			}
			switch f[0] {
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
			art := newArticle(id, "e2e.test", "silent", "body")
			asked := &atomic.Int32{}
			var first *fakeserver.Server
			hosts := ""
			var ips []string
			for i := range tc.servers {
				ip := fmt.Sprintf("127.0.0.%d", i+1)
				srv := replylessServer(t, ip, art, id, 1<<30, asked, nil, nil)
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
				feedReader(t, s, fed, "e2e.test", art)
				waitCount(t, c, "e2e.test", 1)
			} else {
				cmd = fmt.Sprintf(cmd, id)
			}
			waitSpoolConnects(t, s, ips...)
			c.Deadline, other.Deadline = 90*time.Second, 90*time.Second
			c.MustSend(cmd + "\r\n")
			testkit.WaitFor(t, 30*time.Second, "the request at the spool server", func() bool { return asked.Load() > 0 })
			other.MustSend("ARTICLE <other." + id[1:] + "\r\n")
			if code, line, err := c.ReadStatus(); err != nil || code != tc.want {
				t.Fatalf("%s: %q %v after %d commands at the spool server, want %d", cmd, line, err, asked.Load(), tc.want)
			}
			c.ExpectCmd(111, "DATE")
			statusIn(t, other, 60*time.Second, 220, "the client behind it")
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
		srv := replylessServer(t, "127.0.0.1", newArticle(id, "e2e.test", "silent", "body"), id, silentTries-1, asked, nil, nil)
		s := NewReaderSite(t, ReaderOptions{Spool: srv})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		c.MustSend("ARTICLE " + id + "\r\n")
		statusIn(t, c, 90*time.Second, 220, "ARTICLE")
		if n := asked.Load(); n != silentTries {
			t.Errorf("%d commands for the article at the spool server, want %d", n, silentTries)
		}
	})
	t.Run("other server", func(t *testing.T) {
		t.Parallel()
		id := msgID(t)
		art := newArticle(id, "e2e.test", "silent", "body")
		start, ready := make(chan struct{}), make(chan struct{})
		wait := func(c <-chan struct{}) {
			select {
			case <-c:
			case <-time.After(90 * time.Second):
			}
		}
		asked, good := &atomic.Int32{}, &atomic.Int32{}
		bad := replylessServer(t, "127.0.0.1", art, id, 1<<30, asked, func(n int32) {
			if n == silentTries {
				wait(ready)
			}
		}, nil)
		srv := replylessServer(t, "127.0.0.2", art, id, 0, good, nil, func() { wait(start) }) // not in service before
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
		statusIn(t, c, 30*time.Second, 220, "ARTICLE")
		if n, m := asked.Load(), good.Load(); n != silentTries || m != 1 {
			t.Errorf("%d and %d commands for the article at the servers, want %d and 1", n, m, silentTries)
		}
	})
}
