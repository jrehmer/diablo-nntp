package e2e

// F-04, #538 go-while's council: a failure is never taken as a handled notice (nocem.ctl read
// errors, a failed spool rewrite in dcancel -s), notices left queued are started at the daemon's
// start, dnocem -n -Q takes no lock, and the queue's names sort in queue order.

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDnocemCtlReadError (finding 1): nocem.ctl that opens but cannot be read (a directory: on
// Linux fopen() takes it and the read fails with EISDIR) is a configuration error: dnocem -Q exits
// 1 before it touches the queue, the notice stays. Linux only (other systems may refuse the
// open, or read a directory's bytes).
func TestDnocemCtlReadError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reading a directory with stdio fails as wanted on Linux only")
	}
	k := newNocemKeys(t)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	k.install(t, s, nocemCtl)
	ctl := filepath.Join(s.Dir, "nocem.ctl")
	if err := os.Remove(ctl); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ctl, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, msgID(t)+" e2e.test"))))
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r")
	if code != 1 || !strings.Contains(out, "cannot read "+ctl) {
		t.Errorf("dnocem -Q with nocem.ctl unreadable: exit %d, want 1 and \"cannot read\"", code)
	}
	if !exists(path) {
		t.Errorf("the notice was removed")
	}
}

// spoolDirs returns the spool directories (D.*) of the feeder site s.
func spoolDirs(t *testing.T, s *Site) []string {
	t.Helper()
	var dirs []string
	filepath.WalkDir(filepath.Join(s.Dir, "spool", "news"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && strings.HasPrefix(d.Name(), "D.") {
			dirs = append(dirs, p)
		}
		return nil
	})
	if len(dirs) == 0 {
		t.Fatal("no spool directory")
	}
	return dirs
}

// readOnlySpool makes the spool directories of s read-only (dcancel cannot create the rewritten
// file) until the test ends.
func readOnlySpool(t *testing.T, s *Site) {
	t.Helper()
	for _, d := range spoolDirs(t, s) {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
		d := d
		t.Cleanup(func() { os.Chmod(d, 0o755) })
	}
}

// TestDcancelSpoolRewriteFailure (finding 3): dcancel -s whose spool file cannot be rewritten (its
// directory read-only, so the new file cannot be created) exits 1. Skipped as root.
func TestDcancelSpoolRewriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes the read-only directory all the same")
	}
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 2)
	readOnlySpool(t, s)
	out, code := dcancelStatus(t, s, ids[0]+"\n", "-s")
	t.Logf("dcancel -s (exit %d):\n%s", code, out)
	if code != 1 || !strings.Contains(out, "Cannot create new spool file") {
		t.Errorf("dcancel -s with a failed rewrite: exit %d, want 1", code)
	}
}

// TestDnocemSpoolRemoveFailure (finding 3): dnocem -Q -h -s whose dcancel -s fails (read-only
// spool directory) keeps the notice queued (exit 1). Skipped as root.
func TestDnocemSpoolRemoveFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes the read-only directory all the same")
	}
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, map[string]string{})
	ids := s.Inject(t, "e2e.test", 1)
	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
		nocemText(nocemFields{}, ids[0]+" e2e.test")))), 0o640); err != nil {
		t.Fatal(err)
	}
	readOnlySpool(t, s)
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
	if code != 1 || !strings.Contains(out, "dcancel -s exited with status 1") {
		t.Errorf("dnocem -Q -h -s with dcancel failing: exit %d, want 1", code)
	}
	if !exists(path) {
		t.Errorf("the notice was removed though dcancel -s failed")
	}
}

// TestNocemTriggerKickAtStart (finding 5): a notice left in the queue (here written before the
// daemon starts) is acted on when diablo (feedernocem) or dreaderd (readernocem) starts, with no
// new article. diablo: the listed Message-ID it never had is refused ahead (CHECK 438). dreaderd:
// the queue is worked and dreaderd keeps running (dnocem is no child of its master).
func TestNocemTriggerKickAtStart(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	t.Run("diablo", func(t *testing.T) {
		unseen := msgID(t)
		notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, unseen+" e2e.test")))
		s := NewSite(t, SiteOptions{Config: map[string]string{"feedernocem": "on"}, Setup: func(tb testing.TB, s *Site) {
			if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
				tb.Fatal(err)
			}
			k.install(t, s, nocemCtl)
			// the history, as a feeder that ran before has it (dnocem's feeder
			// actions need one; diablo's master does not make it)
			s.Run(tb, "dcancel", "-h")
			dir := filepath.Join(s.Dir, "nocem", "feeder")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				tb.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "0000000001.0000000001.0000000001"), []byte(notice), 0o640); err != nil {
				tb.Fatal(err)
			}
		}})
		p := s.Peer(t)
		p.ExpectCmd(203, "MODE STREAM")
		testkit.WaitFor(t, testkit.Deadline(), "the queued notice acted on", func() bool {
			code, _ := p.Cmd("CHECK %s", unseen)
			return code == 438
		})
		p.ExpectCmd(205, "QUIT")
		testkit.WaitFor(t, testkit.Deadline(), "the queue empty", func() bool {
			names, _ := queueFiles(t, s, "feeder")
			return len(names) == 0
		})
	})
	t.Run("dreaderd", func(t *testing.T) {
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
			Config: map[string]string{"readernocem": "on"}})
		if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
			t.Fatal(err)
		}
		k.install(t, s, nocemCtl)
		queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, msgID(t)+" e2e.test"))))
		_, port, _ := strings.Cut(s.Addr, ":")
		startReader(t, s, "[127.0.0.1]:"+port)
		testkit.WaitFor(t, testkit.Deadline(), "the queue worked", func() bool {
			names, _ := queueFiles(t, s, "reader")
			return len(names) == 0 && strings.Contains(generalLog(s), ": run done, 1 notices, 0 left")
		})
		c := s.Reader(t) // dreaderd still answers
		c.ExpectCmd(205, "QUIT")
	})
}

// TestDnocemQueueDryRunNoLock (finding 6): dnocem -n -Q makes no .lock in a queue that has none,
// and works the queue while a real runner holds the lock (the test holds it as one would).
func TestDnocemQueueDryRunNoLock(t *testing.T) {
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	lock := filepath.Join(dir, ".lock")

	out, code := runQueue(t, s, "-G", k.gpgv, "-n", "-Q", dir, "-r")
	if code != 0 || !strings.Contains(out, "dry run") {
		t.Errorf("dnocem -n -Q: exit %d, want 0 and a dry run line", code)
	}
	if exists(lock) {
		t.Errorf("dnocem -n -Q made %s", lock)
	}

	f, err := os.OpenFile(lock, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatalf("lock %s: %v", lock, err)
	}
	out, code = runQueue(t, s, "-G", k.gpgv, "-n", "-Q", dir, "-r")
	if code != 0 || !strings.Contains(out, "dry run") {
		t.Errorf("dnocem -n -Q while a runner holds the lock: exit %d, want 0 and a dry run line", code)
	}
	if !exists(path) {
		t.Errorf("the notice was removed by -n")
	}
}

// TestNocemQueueNameOrder (finding 7): 22 notices fed back to back on one connection, with
// dbin/dnocem missing so they stay queued: the names sorted give the order they were fed in
// (time, pid and sequence of fixed width). On the base the sequence 10 sorted before 2 within
// a second.
func TestNocemQueueNameOrder(t *testing.T) {
	k := newNocemKeys(t)
	s := NewSite(t, SiteOptions{Config: map[string]string{"feedernocem": "on"}, Setup: func(tb testing.TB, s *Site) {
		k.install(t, s, nocemCtl)
	}})
	const n = 22
	var notices [][]string
	for i := 0; i < n; i++ {
		l, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer,
			nocemText(nocemFields{id: fmt.Sprintf("order-%02d", i)}, msgID(t)+" e2e.test"))))
		notices = append(notices, l)
	}
	// signed before, so that they are fed within a second or two
	p := s.Peer(t)
	for _, l := range notices {
		ihave(t, p, l)
	}
	p.ExpectCmd(205, "QUIT")
	names, _ := queueFiles(t, s, "feeder")
	if len(names) != n {
		t.Fatalf("queue: %d files, want %d", len(names), n)
	}
	sort.Strings(names)
	for i, name := range names {
		b, err := os.ReadFile(filepath.Join(s.Dir, "nocem", "feeder", name))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("Notice-ID: order-%02d", i); !strings.Contains(string(b), want) {
			t.Errorf("queue file %d in name order (%s) is not %q", i, name, want)
		}
	}
}
