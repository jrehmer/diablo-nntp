package e2e

// F-04, #538 council r2: a -r retry after a run that met an error, a full queue that still gets
// a runner, and a queue directory that cannot be read.

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// overFile returns the overview index (over.*) of group in the reader site s, found by the
// group name in its header (OverHead: four ints, then the name).
func overFile(t *testing.T, s *Site, group string) string {
	t.Helper()
	found := ""
	filepath.WalkDir(filepath.Join(s.Dir, "spool", "group"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "over.") || found != "" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || len(b) < 16+256 {
			return nil
		}
		name := b[16 : 16+256]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		if string(name) == group {
			found = p
		}
		return nil
	})
	if found == "" {
		t.Fatalf("no overview index of %s", group)
	}
	return found
}

// TestDnocemReaderRetryAfterError (r2 finding 1): a notice names e2e.test for an article
// crossposted to e2e.test, e2e.other and e2e.third. On the first run the overview index of
// e2e.third cannot be opened: e2e.test and e2e.other are cancelled, the run exits 1 (in a queue
// the notice would stay). On the second run the record in e2e.test is found though it is
// cancelled already (its header is the Message-ID), its Xref is followed again, and e2e.third is
// cancelled too. Skipped as root (the unreadable index would open all the same).
func TestDnocemReaderRetryAfterError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens the index all the same")
	}
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReaderGroups(t, k, nil, []string{"e2e.test", "e2e.other", "e2e.third"},
		newArticle(id, "e2e.test,e2e.other,e2e.third", "spam", "body"))
	for _, g := range []string{"e2e.test", "e2e.other", "e2e.third"} {
		waitCount(t, c, g, 1)
	}
	third := overFile(t, s, "e2e.third")
	if err := os.Chmod(third, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(third, 0o644) })
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test")))

	if _, err := runDnocem(t, s, k, notice, "-r", "-v"); err == nil {
		t.Errorf("first run: exit 0, want 1 (e2e.third's index cannot be opened)")
	}
	for g, want := range map[string]bool{"e2e.test": false, "e2e.other": false, "e2e.third": true} {
		if got, _ := readerIds(t, c, g); hasString(got, id) != want {
			t.Errorf("after the first run %s lists the article %v, want %v", g, !want, want)
		}
	}

	if err := os.Chmod(third, 0o644); err != nil {
		t.Fatal(err)
	}
	out := mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, "reader: 1 cancelled (0 in the groups named, 1 by Xref number, 0 by scan of other groups), 0 not found") ||
		!strings.Contains(out, "2 cancelled before") {
		t.Errorf("second run: want 1 cancelled by Xref number, 0 not found, 2 cancelled before")
	}
	// e2e.other is known cancelled at its Xref number, not sent to a scan as another article
	if !strings.Contains(out, "e2e.other:1 "+id+" was cancelled before (Xref)") {
		t.Errorf("second run: e2e.other not taken as cancelled before at its Xref number")
	}
	for _, g := range []string{"e2e.test", "e2e.other", "e2e.third"} {
		if got, _ := readerIds(t, c, g); hasString(got, id) {
			t.Errorf("after the second run %s still lists the article", g)
		}
	}
}

// TestNocemTriggerQueueFullDrains (r2 finding 2): the feeder queue holds 1000 files (left while
// dnocem could not run); a notice fed then is dropped (the queue is full), but dnocem -Q is
// started all the same and drains the queue.
func TestNocemTriggerQueueFullDrains(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, map[string]string{"feedernocem": "on"})
	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		// no article: refused at once, and removed, by the run
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("0000000001.1.%d", i)), []byte("junk\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	lines, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, msgID(t)+" e2e.test"))))
	p := s.Peer(t)
	ihave(t, p, lines)
	p.ExpectCmd(205, "QUIT")
	if !strings.Contains(generalLog(s), "queue full (1000 files") {
		t.Errorf("no queue full line in the log")
	}
	testkit.WaitFor(t, testkit.Deadline(), "the queue drained", func() bool {
		names, _ := queueFiles(t, s, "feeder")
		return len(names) == 0
	})
}

// TestDnocemQueueUnreadable (r2 finding 3): a queue directory that cannot be read (mode 0300; its
// lock file exists) is an error, not an empty queue: exit 1, and the log says so. Skipped as
// root.
func TestDnocemQueueUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads the directory all the same")
	}
	k := newNocemKeys(t)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	k.install(t, s, nocemCtl)
	dir, _ := queueNotice(t, s, nocemArticle(nocemText(nocemFields{}, msgID(t)+" e2e.test")))
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r")
	if code != 1 || !strings.Contains(out, "cannot read it") {
		t.Errorf("dnocem -Q: exit %d, want 1 and \"cannot read it\"", code)
	}
}
