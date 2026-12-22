package e2e

// D-461 and D-462: a label whose queue file cannot be opened made the diablo master close
// its own descriptor 0 (normally /dev/null) at the next flush, and a dicmd connection that
// then got the free number 0 was taken for an accept() error, neither served nor closed.
// Here the queue file of the label broken cannot be opened because a directory has its name,
// which stops every user, root too, unlike a file mode.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"

	testkit "github.com/go-while/nntp-testkit"
)

// brokenQueueSite starts a feeder with the diablo.config lines config and the outgoing labels
// labels, in this order in dnewsfeeds (opts: further lines of each), and a directory in the
// place of dqueue/broken.
func brokenQueueSite(t *testing.T, config map[string]string, opts string, labels ...string) *Site {
	t.Helper()
	feeds := GlobalLabel + "label peer\n    inhost " + PeerIP + "\n    alias e2e.peer\n    addgroup *\nend\n"
	for _, l := range labels {
		feeds += "label " + l + "\n    hostname 127.0.0.1\n    alias e2e." + l + "\n    addgroup *\n" + opts + "end\n"
	}
	return NewSite(t, SiteOptions{Config: config, Newsfeeds: feeds, Setup: func(tb testing.TB, s *Site) {
		if err := os.Mkdir(filepath.Join(s.Dir, "dqueue", "broken"), 0o755); err != nil {
			tb.Fatal(err)
		}
	}})
}

// feedBrokenQueue feeds one article on p and waits until the master has logged, for the n-th
// time, that it could not open dqueue/broken: it does so for the first article after each
// flush. It returns the article's message-id.
func feedBrokenQueue(t *testing.T, s *Site, p *client.Conn, n int) string {
	t.Helper()
	id := feedQueueArticle(t, p)
	testkit.WaitFor(t, 10*time.Second, "failed open "+strconv.Itoa(n)+" of dqueue/broken in the general log", func() bool {
		return strings.Count(generalLog(s), "Unable to open/create dqueue entry for broken (") >= n
	})
	return id
}

func feedQueueArticle(t *testing.T, p *client.Conn) string {
	t.Helper()
	id := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "queued", "body")))
	p.ExpectStatus(235, "IHAVE "+id)
	return id
}

// dialControl connects to the master's command socket and sends nothing.
func dialControl(t *testing.T, s *Site) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("unix", filepath.Join(s.Dir, "run", ".diablosock"), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// controlCommand sends cmd on c and returns the reply up to its "." line; it gives up after
// 10 seconds.
func controlCommand(c net.Conn, cmd string) (string, error) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, cmd+"\n"); err != nil {
		return "", err
	}
	var reply strings.Builder
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return reply.String() + line, err
		}
		if line == ".\n" {
			return reply.String(), nil
		}
		reply.WriteString(line)
	}
}

// flushQueues sends "flush" on a connection of its own and returns when the master is done.
func flushQueues(t *testing.T, s *Site) {
	t.Helper()
	c := dialControl(t, s)
	defer c.Close()
	if out, err := controlCommand(c, "flush"); err != nil {
		t.Fatalf("flush: %q, %v", out, err)
	}
}

// TestDicmdWaitingBehindFlush (D-461): an article is queued for the label broken, then two
// connections to the command socket are open before either sends anything, as when cron
// starts two dicmd in the same second. "flush" on the first gets its reply and the connection
// is closed; "version" on the second must be answered within 10 s.
//
// With D-462 fixed descriptor 0 stays in use, so this fails only when neither is fixed: the
// flush closed descriptor 0, the second connection got it, and DoCommand() took 0 for an
// accept() error (no reply, not closed).
func TestDicmdWaitingBehindFlush(t *testing.T) {
	s := brokenQueueSite(t, nil, "", "broken")
	feedBrokenQueue(t, s, s.Peer(t), 1)

	first, second := dialControl(t, s), dialControl(t, s)
	if out, err := controlCommand(first, "flush"); err != nil {
		t.Fatalf("flush on the first connection: %q, %v", out, err)
	}
	first.Close()
	out, err := controlCommand(second, "version")
	if err != nil || !strings.HasPrefix(out, "211 DIABLO Version ") {
		t.Fatalf("version on the connection that waited behind the flush: %q, %v; want 211 DIABLO Version", out, err)
	}
}

// TestFeederNewPeerBrokenQueue (D-462): one session feeds an article for the label broken,
// the queues are flushed, and it feeds another one. A peer that connects then must get its
// 200 greeting and an answer to MODE STREAM. The incoming log is off: the master opens it
// again for the first article after a flush, and it would take the free descriptor.
//
// Before, the flush closed the master's descriptor 0, the new peer's socket got the number 0,
// and the new session closed it with the copy of the feed list: fe_NotifyFd of the label
// broken was 0.
func TestFeederNewPeerBrokenQueue(t *testing.T) {
	s := brokenQueueSite(t, map[string]string{"path_incominglog": "NONE"}, "", "broken")
	p := s.Peer(t)
	feedBrokenQueue(t, s, p, 1)
	flushQueues(t, s)
	feedBrokenQueue(t, s, p, 2)

	nc, r := dialPeerRaw(t, s)
	line, err := greetingWithin(nc, r, 10*time.Second)
	if err != nil || !strings.HasPrefix(line, "200 ") {
		t.Fatalf("greeting of a peer that connects after the flush: %q, %v; want 200", line, err)
	}
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(nc, "MODE STREAM\r\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(line, "203 ") {
		t.Fatalf("MODE STREAM of that peer: %q, %v; want 203", line, err)
	}
}

// TestFeederStdinBrokenQueue (D-462, Linux): descriptor 0 of the master is /dev/null, and
// still is after an article for the label broken and a flush.
func TestFeederStdinBrokenQueue(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the master's descriptor 0 from /proc/<pid>/fd")
	}
	s := brokenQueueSite(t, nil, "", "broken")
	stdin := fmt.Sprintf("/proc/%d/fd/0", s.Proc.Pid())
	if got, err := os.Readlink(stdin); err != nil || got != "/dev/null" {
		t.Fatalf("descriptor 0 of the master at the start: %q, %v; want /dev/null", got, err)
	}
	feedBrokenQueue(t, s, s.Peer(t), 1)
	flushQueues(t, s)
	if got, err := os.Readlink(stdin); err != nil || got != "/dev/null" {
		t.Errorf("descriptor 0 of the master after the flush: %q, %v; want /dev/null", got, err)
	}
}

// TestFeederOtherLabelsBrokenQueue (D-462): the label broken between the labels early and
// late in dnewsfeeds, without and with rtflush, over four rounds of three articles and one
// flush: another label's queue file is not disturbed.
//
// Before, that queue file could get the free descriptor 0, which the next flush closed
// through the label broken.
func TestFeederOtherLabelsBrokenQueue(t *testing.T) {
	for _, c := range []struct{ name, opts string }{
		{"no rtflush", ""},
		{"rtflush", "    rtflush\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := brokenQueueSite(t, nil, c.opts, "early", "broken", "late")
			p := s.Peer(t)
			var ids []string
			for round := 1; round <= 4; round++ {
				ids = append(ids, feedBrokenQueue(t, s, p, round), feedQueueArticle(t, p), feedQueueArticle(t, p))
				testkit.WaitFor(t, 10*time.Second, "the master has queued every article", func() bool {
					return masterArticles(t, s) == len(ids)
				})
				flushQueues(t, s)
				for _, l := range []string{"early", "late"} {
					b, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", l))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if err := queueHasArticles(string(b), ids); err != nil {
						t.Errorf("round %d: dqueue/%s after the flush: %v\n%s", round, l, err, b)
					}
				}
			}
			for _, line := range strings.Split(generalLog(s), "\n") {
				if strings.Contains(line, "failure writing to feed") {
					t.Errorf("general log: %s", line)
				}
			}
		})
	}
}

var rawArticlesRE = regexp.MustCompile(` arts=(\d+) `)

// masterArticles is the number of articles the master has written to the queues of their
// labels so far ("rawstats").
func masterArticles(t *testing.T, s *Site) int {
	t.Helper()
	c := dialControl(t, s)
	defer c.Close()
	out, err := controlCommand(c, "rawstats")
	m := rawArticlesRE.FindStringSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("rawstats: %q, %v", out, err)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// queueHasArticles checks that the queue file content q names the articles ids, in order.
func queueHasArticles(q string, ids []string) error {
	lines := strings.SplitAfter(q, "\n")
	if n := len(lines) - 1; n != len(ids) || lines[n] != "" {
		return fmt.Errorf("%d lines, want %d", n, len(ids))
	}
	for i, id := range ids {
		if f := strings.Fields(lines[i]); len(f) < 3 || f[1] != id {
			return fmt.Errorf("line %d is %q, want the one of %s", i+1, lines[i], id)
		}
	}
	return nil
}
