package e2e

import (
	"fmt"
	"github.com/go-while/nntp-testkit/client"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDexpire: dexpire -a removes the spool directory of an article older than the spool's
// keeptime; diablo then answers STAT for it with 430, and the history still remembers it, so
// the same article offered again is refused (435) instead of stored a second time.
func TestDexpire(t *testing.T) {
	s := NewSite(t, SiteOptions{SpoolCtl: `spool 00
    minfree 1m
    keeptime 1
end
metaspool trad
    spool 00
end
expire * trad
`})
	// The site's 127.0.0.2 label may also read from the spool (STAT).
	id := msgID(t)
	p := s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "to be expired", "old body")))
	p.ExpectStatus(235, "IHAVE "+id)
	p.ExpectCmd(223, "STAT %s", id)
	p.ExpectCmd(205, "QUIT")

	dirs, _ := filepath.Glob(filepath.Join(s.Dir, "spool", "news", "D.*"))
	if len(dirs) == 0 {
		t.Fatalf("no spool directory after storing %s", id)
	}
	time.Sleep(2 * time.Second) // past keeptime 1 (seconds)
	newerSpoolDir(t, s)         // dexpire keeps a spool's newest directory
	out := s.Run(t, "dexpire", "-a", "-v")

	for _, d := range dirs {
		if _, err := os.Stat(d); err == nil {
			t.Errorf("spool directory %s still there after dexpire -a\ndexpire output:\n%s", d, out)
		}
	}
	p = s.Peer(t)
	p.ExpectCmd(430, "STAT %s", id)
	if code, line := p.Cmd("IHAVE %s", id); code != 435 {
		t.Errorf("IHAVE of the expired %s: %q, want 435 (still in history)", id, line)
		if code == 335 {
			p.MustSend(client.Stuff(newArticle(id, "e2e.test", "to be expired", "old body")))
			_, _, _ = p.ReadStatus()
		}
	}
	p.ExpectCmd(205, "QUIT")
	if strings.Contains(out, "error") {
		t.Logf("dexpire output mentions an error:\n%s", out)
	}
}

// newerSpoolDir creates an empty spool directory for the next minute, as the next time slot
// gives a real site: dexpire never removes a spool's newest directory.
func newerSpoolDir(tb testing.TB, s *Site) {
	tb.Helper()
	d := filepath.Join(s.Dir, "spool", "news", fmt.Sprintf("D.%08x", time.Now().Unix()/60+1))
	if err := os.Mkdir(d, 0o755); err != nil {
		tb.Fatal(err)
	}
}

// articleSpoolDir returns the directory of the article that was just stored below spool/news: the
// newest one. diablo creates the directory of the current ten minutes at each connection, so
// there is an older, empty one when a new ten minutes began after the start (D-530).
func articleSpoolDir(tb testing.TB, s *Site) string {
	tb.Helper()
	dirs, _ := filepath.Glob(filepath.Join(s.Dir, "spool", "news", "D.*")) // sorted by time
	if len(dirs) == 0 {
		tb.Fatal("no spool directory after storing an article")
	}
	return dirs[len(dirs)-1]
}

// TestDexpireKeepsNewestDir: dexpire -a doesn't remove a spool's newest directory, even when
// it is older than keeptime: diablo may be writing into it. The article in it stays
// readable, and the next article is stored.
func TestDexpireKeepsNewestDir(t *testing.T) {
	s := NewSite(t, SiteOptions{SpoolCtl: "spool 00\n    minfree 1m\n    keeptime 1\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n"})
	id := s.Inject(t, "e2e.test", 1)[0]
	dir := articleSpoolDir(t, s)
	time.Sleep(2 * time.Second)
	out := s.Run(t, "dexpire", "-a", "-v")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("newest spool directory removed by dexpire -a: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Keeping") {
		t.Errorf("dexpire didn't say it kept the newest directory:\n%s", out)
	}
	p := s.Peer(t)
	p.ExpectCmd(223, "STAT %s", id)
	next := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", next)
	p.MustSend(client.Stuff(newArticle(next, "e2e.test", "after dexpire", "body")))
	p.ExpectStatus(235, "IHAVE after dexpire")
	p.ExpectCmd(223, "STAT %s", next)
	p.ExpectCmd(205, "QUIT")
}

// TestDexpireKeepsHistoryOfUnremovedDir (D-157): a spool directory that dexpire cannot enter is
// not removed, and its history entries must not be marked expired: the articles are still
// there. dexpire marked every directory it had tried as removed, and the history update then
// expired the records of files that were still on disk.
func TestDexpireKeepsHistoryOfUnremovedDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can enter any directory")
	}
	s := NewSite(t, SiteOptions{SpoolCtl: "spool 00\n    minfree 1m\n    keeptime 1\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n"})
	id := s.Inject(t, "e2e.test", 1)[0]
	dir := articleSpoolDir(t, s)
	time.Sleep(2 * time.Second)
	newerSpoolDir(t, s)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	out := s.Run(t, "dexpire", "-a", "-v")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the directory that could not be entered is gone: %v\n%s", err, out)
	}
	if !strings.Contains(out, "was not removed") {
		t.Errorf("dexpire did not say that it kept the directory:\n%s", out)
	}
	p := s.Peer(t)
	p.ExpectCmd(223, "STAT %s", id) // the history still has the article
	p.ExpectCmd(205, "QUIT")
}
