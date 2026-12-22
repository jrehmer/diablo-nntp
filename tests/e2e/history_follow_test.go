package e2e

import (
	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fedArticle sends one article over p with IHAVE and returns its message-id. The session has
// used the history for it, and where the precommit cache keeps stored articles too
// (needPostCache) a CHECK for the id is refused from there (postcommittime, 45 minutes).
func fedArticle(t *testing.T, p *client.Conn, subject string) string {
	t.Helper()
	id := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", subject, "body")))
	p.ExpectStatus(235, "IHAVE "+subject)
	return id
}

// needPostCache skips the test where CHECK looks in the history before the precommit cache:
// lib/config.h sets DO_PCOMMIT_POSTCACHE for these systems only.
func needPostCache(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "linux", "freebsd", "illumos", "solaris":
	default:
		t.Skip("DO_PCOMMIT_POSTCACHE is off here: a CHECK always uses the history")
	}
}

// replaceHistory runs dhisexpire -a without a backup, after a check that a feed child has the
// history open: a removed history that no child has open later was closed by it. (Whether it
// is still open right after dhisexpire is not checked: the child may have looked by then.)
func replaceHistory(t *testing.T, s *Site) (hist string) {
	t.Helper()
	hist = s.Dir + "/dhistory"
	if got := childFds(t, s.Proc.Pid(), func(file string) bool { return file == hist }); len(got) == 0 {
		t.Fatal("the feed child does not have the history open; the test does not see what it should")
	}
	if out, err := s.TryRun("dhisexpire", "-a", "-o", "0", hist); err != nil {
		t.Fatalf("dhisexpire -a: %v\n%s", err, out)
	}
	return hist
}

// TestFeederQuietFollowsNewHistory: a feed session noticed that dhisexpire had replaced the
// history only when it used it. A connection whose peer sends nothing kept the removed file
// open, and its space (a RAM disk's memory) was not freed until the peer came back.
func TestFeederQuietFollowsNewHistory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/<pid>/fd (Linux)")
	}
	s := NewSite(t, SiteOptions{})
	p := s.Peer(t)
	first := fedArticle(t, p, "history follow first")
	hist := replaceHistory(t, s)

	// nothing is sent: the session has to notice it by itself
	testkit.WaitFor(t, 20*time.Second, "the removed history closed by a quiet session", func() bool {
		return len(deletedSpoolFds(t, s.Proc.Pid(), hist)) == 0
	})

	p.ExpectCmd(223, "STAT %s", first)
	second := fedArticle(t, p, "history follow second")
	p.ExpectCmd(223, "STAT %s", second)
	p.ExpectCmd(205, "QUIT")
}

// TestFeederCachedChecksFollowNewHistory: a CHECK that the precommit cache refuses never
// reaches the history, so a session with only such offers kept the removed file open however
// busy it was. The CHECKs come too often for the session to be quiet for 10 seconds.
func TestFeederCachedChecksFollowNewHistory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/<pid>/fd (Linux)")
	}
	s := NewSite(t, SiteOptions{})
	p := s.Peer(t)
	id := fedArticle(t, p, "history follow cached")
	hist := replaceHistory(t, s)

	closed := false
	for end := time.Now().Add(8 * time.Second); !closed && time.Now().Before(end); {
		p.ExpectCmd(438, "CHECK %s", id)
		time.Sleep(500 * time.Millisecond)
		closed = len(deletedSpoolFds(t, s.Proc.Pid(), hist)) == 0
	}
	if !closed {
		t.Fatal("a session whose CHECKs are all refused from the precommit cache still has the removed history open after 8 s")
	}
	// it only closes the old one: opening the new one here could wait for a dhisexpire at work
	if got := childFds(t, s.Proc.Pid(), func(file string) bool { return file == hist }); len(got) > 0 {
		t.Fatalf("the session has opened the new history without a use for it: %v", got)
	}
	// a new article is the first use of the history after the close (a STAT in the quiet test)
	second := fedArticle(t, p, "history follow after the close")
	p.ExpectCmd(223, "STAT %s", second)
	p.ExpectCmd(223, "STAT %s", id)
	p.ExpectCmd(205, "QUIT")
}

// TestFeederDeadHistoryNotReplaced: dhisexpire without -a leaves the history marked dead at its
// name. A session that looks for a new history must not wait for one then, or end: the commands
// that do not use the history are answered as before, and after dhisexpire -u the session has a
// usable history again. "own": the dead file is the one the session has open. "newer": it is a
// new one, installed by dhisexpire -a just before, that the session has not used yet.
// "relative": as "own", with a path_dhistory that is relative to the spool directory diablo
// starts in. Storing an article changes the session's directory, so it no longer finds the
// name; it must keep the history it has open. "relative-other": another session, in the same
// directory since it has read the article, uses the history while it is dead and so makes an
// empty one there. (That session is lost then, before this change too.) The first session must
// not take that file for the new history.
func TestFeederDeadHistoryNotReplaced(t *testing.T) {
	needPostCache(t)
	for _, c := range []struct {
		name     string
		newer    bool
		relative bool
		other    bool
	}{
		{"own", false, false, false},
		{"newer", true, false, false},
		{"relative", false, true, false},
		{"relative-other", false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var o SiteOptions
			if c.relative {
				o.Config = map[string]string{"path_dhistory": "dhistory"}
			}
			s := NewSite(t, o)
			p := s.Peer(t)
			id := fedArticle(t, p, "history dead")
			hist := s.Dir + "/dhistory"
			if c.relative {
				hist = s.Dir + "/spool/news/dhistory"
			}
			var q *client.Conn
			if c.other {
				q = s.Peer(t)
				q.ExpectCmd(220, "ARTICLE %s", id)
				q.ReadDotLines()
			}
			if c.newer {
				if out, err := s.TryRun("dhisexpire", "-a", "-o", "0", hist); err != nil {
					t.Fatalf("dhisexpire -a: %v\n%s", err, out)
				}
			}
			if out, err := s.TryRun("dhisexpire", hist, hist+".new"); err != nil {
				t.Fatalf("dhisexpire: %v\n%s", err, out)
			}
			if c.other {
				q.ExpectCmd(430, "STAT %s", id)
				if made, _ := filepath.Glob(s.Dir + "/spool/news/D.*/dhistory"); len(made) == 0 {
					t.Fatal("the other session made no history in the article directory; the test does not see what it should")
				}
			}
			p.ExpectCmd(438, "CHECK %s", id)
			time.Sleep(12 * time.Second) // one pass of the 10 s wait
			p.ExpectCmd(438, "CHECK %s", id)
			if out, err := s.TryRun("dhisexpire", "-u", hist); err != nil {
				t.Fatalf("dhisexpire -u: %v\n%s", err, out)
			}
			p.ExpectCmd(223, "STAT %s", id)
			p.ExpectCmd(205, "QUIT")
		})
	}
}

// TestFeederLogProgramNoHistory: a feed session logs a refused article itself, and with a piped
// incoming log it starts the log program for that, after it has opened the history. The program
// inherited the descriptor, so a removed history stayed open in it even when the session had
// closed it. The same for the spool file of the article the session has stored (D-459).
func TestFeederLogProgramNoHistory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/<pid>/fd (Linux)")
	}
	prog, out := d429LogProgram(t, t.TempDir(), false)
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_incominglog": "|" + prog}})
	p := s.Peer(t)
	id := fedArticle(t, p, "history log program")
	// a duplicate: the session logs it (an accepted article is logged by the master)
	p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "history log program", "body")))
	p.ExpectStatus(439, "TAKETHIS of a duplicate")

	hist := s.Dir + "/dhistory"
	isHist := func(file string) bool { return file == hist }
	isSpool := func(file string) bool { return strings.HasPrefix(file, s.Dir+"/spool/news/D.") }
	session := childFds(t, s.Proc.Pid(), isHist)
	if len(session) == 0 {
		t.Fatal("no feed child has the history open; the test does not see what it should")
	}
	if len(childFds(t, s.Proc.Pid(), isSpool)) == 0 {
		t.Fatal("no feed child has a spool file open; the test does not see what it should")
	}
	pid, err := strconv.Atoi(strings.SplitN(session[0], ":", 2)[0])
	if err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 10*time.Second, "the log program started by the feed session", func() bool {
		return len(childFds(t, pid, func(file string) bool { return file == out })) > 0
	})
	if got := childFds(t, pid, isHist); len(got) > 0 {
		t.Fatalf("the log program has the history open: %v", got)
	}
	if got := childFds(t, pid, isSpool); len(got) > 0 {
		t.Fatalf("the log program has the session's spool file open: %v", got)
	}
	p.ExpectCmd(205, "QUIT")
}
