package e2e

// F-04, #538 council r1: dnocem -Q with -n, a queue file that cannot be removed, gpgv failing
// without a verdict, a missing or unrunnable dbin/dnocem when a daemon queues a notice, and a
// Subject with many blanks before its "@@" tag on the reader.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// runQueue runs dnocem args... for the site with a 60 s limit and returns its output and exit
// status (-1 when it was killed at the limit).
func runQueue(t *testing.T, s *Site, args ...string) (string, int) {
	t.Helper()
	waitSpoolClosedFor(t, s, args)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dnocem"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	out, err := cmd.CombinedOutput()
	t.Logf("dnocem %s:\n%s", strings.Join(args, " "), out)
	if ctx.Err() != nil {
		return string(out), -1
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		t.Fatalf("dnocem: %v", err)
	}
	return string(out), 0
}

// queueNotice writes notice into the reader queue of s (as a daemon would) and returns the
// queue directory and the file's path.
func queueNotice(t *testing.T, s *Site, notice string) (string, string) {
	t.Helper()
	dir := filepath.Join(s.Dir, "nocem", "reader")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.1.1")
	if err := os.WriteFile(path, []byte(notice), 0o640); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestDnocemQueueDryRun (r1 finding 1): dnocem -n -Q reports a queued notice and leaves it (and
// an old temporary file) in the queue, the overview untouched, and ends; a real run afterwards
// acts on the notice, removes it and the old temporary file.
func TestDnocemQueueDryRun(t *testing.T) {
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	tmp := filepath.Join(dir, ".tmp.old")
	if err := os.WriteFile(tmp, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(tmp, old, old); err != nil {
		t.Fatal(err)
	}

	out, code := runQueue(t, s, "-G", k.gpgv, "-n", "-Q", dir, "-r")
	if code != 0 || !strings.Contains(out, "dry run") {
		t.Errorf("dnocem -n -Q: exit %d, want 0 and a dry run line", code)
	}
	if !exists(path) || !exists(tmp) {
		t.Errorf("after -n: notice there %v, old .tmp there %v, want both", exists(path), exists(tmp))
	}
	if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id) {
		t.Errorf("after -n %s was hidden", id)
	}

	if _, code = runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 0 {
		t.Errorf("dnocem -Q: exit %d, want 0", code)
	}
	if exists(path) || exists(tmp) {
		t.Errorf("after the run: notice there %v, old .tmp there %v, want neither", exists(path), exists(tmp))
	}
	if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
		t.Errorf("%s not hidden", id)
	}
}

// TestDnocemQueueUnlinkFailure (r1 finding 2): a queued notice that cannot be removed (the queue
// directory read-only; its lock file exists) is an error: the run ends (no loop), exit 1, the
// log says so, the file stays. Skipped as root, who may remove it all the same.
func TestDnocemQueueUnlinkFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory")
	}
	k := newNocemKeys(t)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	k.install(t, s, nocemCtl)
	// a notice that is refused (not signed): handled, so to be removed
	dir, path := queueNotice(t, s, nocemArticle(nocemText(nocemFields{}, msgID(t)+" e2e.test")))
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })

	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r")
	if code != 1 {
		t.Errorf("dnocem -Q: exit %d, want 1 (-1: it did not end)", code)
	}
	if !strings.Contains(out, "cannot remove 0000000001.1.1, left in the queue") {
		t.Errorf("dnocem does not say the notice could not be removed")
	}
	if !exists(path) {
		t.Errorf("the notice is gone")
	}
}

// TestDnocemQueueGpgvFailure (r1 finding 5): gpgv killed by a signal, or exiting 2 without any
// signature status line, is an error, not a refusal: the queued notice stays, exit 1, the log
// says why; with the real gpgv the next run acts on it.
func TestDnocemQueueGpgvFailure(t *testing.T) {
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	for name, tc := range map[string]struct{ script, why string }{
		"signal": {"#!/bin/sh\nkill -TERM $$\n", "killed by signal 15"},
		"exit 2": {"#!/bin/sh\nexit 2\n", "exit status 2 without a signature status"},
	} {
		t.Run(name, func(t *testing.T) {
			script := filepath.Join(s.Dir, "gpgv-"+strings.ReplaceAll(name, " ", ""))
			if err := os.WriteFile(script, []byte(tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			out, code := runQueue(t, s, "-G", script, "-Q", dir, "-r")
			if code != 1 || !strings.Contains(out, tc.why) || !strings.Contains(out, "not checked") {
				t.Errorf("exit %d, want 1 and %q", code, tc.why)
			}
			if !exists(path) {
				t.Errorf("the notice is gone")
			}
		})
	}
	if out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 0 || !strings.Contains(out, "reader: 1 cancelled") {
		t.Errorf("with gpgv: exit %d, want 0 and 1 cancelled", code)
	}
	if exists(path) {
		t.Errorf("the notice is still queued")
	}
	if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
		t.Errorf("%s not hidden", id)
	}
}

// TestNocemTriggerDnocemMissing (r1 finding 3): feedernocem on, but dbin/dnocem is missing, or
// is a file the exec refuses: the notice is still taken (235), stays in the queue, and the log
// names the problem.
func TestNocemTriggerDnocemMissing(t *testing.T) {
	k := newNocemKeys(t)
	for name, want := range map[string]string{
		"missing":     "dbin/dnocem is not executable",
		"exec failed": "dbin/dnocem: exec: ",
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"feedernocem": "on"}, Setup: func(tb testing.TB, s *Site) {
				k.install(t, s, nocemCtl)
				if name == "exec failed" {
					if err := os.MkdirAll(filepath.Join(s.Dir, "dbin"), 0o755); err != nil {
						tb.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(s.Dir, "dbin", "dnocem"), []byte("\x7fnot a program\n"), 0o755); err != nil {
						tb.Fatal(err)
					}
				}
			}})
			lines, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, msgID(t)+" e2e.test"))))
			p := s.Peer(t)
			ihave(t, p, lines)
			p.ExpectCmd(205, "QUIT")
			if names, _ := queueFiles(t, s, "feeder"); len(names) != 1 {
				t.Errorf("queue: %v, want the notice", names)
			}
			testkit.WaitFor(t, testkit.Deadline(), "the log line", func() bool {
				g := generalLog(s)
				return strings.Contains(g, want) && strings.Contains(g, "the notice stays in")
			})
		})
	}
}

// TestNocemTriggerReaderSubjectBlanks (r1 finding 4): a notice whose Subject has 20 blanks before
// its "@@" tag is queued by the reader's feed and acted on.
func TestNocemTriggerReaderSubjectBlanks(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readernocem": "on"}})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "spam", "body"))
	c := s.Reader(t)
	defer c.Cmd("QUIT")
	waitCount(t, c, "e2e.test", 1)
	notice := strings.Replace(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))),
		"Subject: @@NCM", "Subject:"+strings.Repeat(" ", 20)+"@@NCM", 1)
	l, _ := noticeLines(notice)
	feedReader(t, s, st, "news.lists.filters", l)
	testkit.WaitFor(t, testkit.Deadline(), "the article hidden", func() bool {
		got, _ := readerIds(t, c, "e2e.test")
		return !hasString(got, id)
	})
}
