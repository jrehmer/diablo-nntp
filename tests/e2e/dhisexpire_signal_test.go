package e2e

// Signals while dhisexpire -a puts the new history in place (D-456). From the moment it marks
// the old history dead until the new one has its name, SIGINT, SIGHUP and SIGTERM must mark the
// old one alive again; once the new history is there the old one must stay dead, as the dead
// mark is what makes the processes that have it open switch to the new one.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// swapSignalSource is an LD_PRELOAD shim that raises a signal in dhisexpire itself at a chosen
// step, so that no test has to hit a moment from outside: raise() returns only after the
// signal's handler has run, or at once when the signal is ignored. It first writes "swapsig: "
// and the step to stderr, so that a test sees that the step was reached.
//
//	SWAPSIG=n          the number of the signal
//	SWAPSIG_RENAME=to  raise it when a rename() to the path to has succeeded
//	SWAPSIG_DIRSYNC=1  raise it in the fsync() of a directory
//	SWAPSIG_FAIL=to    raise nothing, make a rename() to the path to fail with EIO
const swapSignalSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static void
mark(const char *step)
{
    char line[128];

    snprintf(line, sizeof(line), "swapsig: %s\n", step);
    if (write(2, line, strlen(line)) < 0)
	_exit(99);
}

static void
signal_at(const char *step)
{
    const char *sig = getenv("SWAPSIG");

    mark(step);
    if (sig != NULL)
	raise(atoi(sig));
}

int
rename(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");
    const char *at = getenv("SWAPSIG_RENAME");
    const char *fail = getenv("SWAPSIG_FAIL");
    int r;

    if (fail != NULL && strcmp(to, fail) == 0) {
	mark("rename failed");
	errno = EIO;
	return -1;
    }
    r = real(from, to);
    if (r == 0 && at != NULL && strcmp(to, at) == 0)
	signal_at("renamed");
    return r;
}

int
fsync(int fd)
{
    int (*real)(int) = (int (*)(int))dlsym(RTLD_NEXT, "fsync");
    struct stat st;

    if (getenv("SWAPSIG_DIRSYNC") != NULL && fstat(fd, &st) == 0 && S_ISDIR(st.st_mode))
	signal_at("directory sync");
    return real(fd);
}
`

// markedDead reports whether the history file path carries the dead mark.
func markedDead(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	magic := make([]byte, len(deadMagic))
	if _, err := io.ReadFull(f, magic); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return bytes.Equal(magic, deadMagic)
}

// swapSignalRun runs dhisexpire -a (with args) on hist under the shim so with env, and returns
// its output and exit error once it has ended. The test fails here when the shim's step was not
// reached.
func swapSignalRun(t *testing.T, s *Site, so, hist, step string, env []string, args ...string) (string, error) {
	t.Helper()
	_, in, out, done := histCmd(t, s, append([]string{lockFaultEnv(so)}, env...),
		"dhisexpire", append(append([]string{"-a"}, args...), hist)...)
	in.Close()
	err := <-done
	if !strings.Contains(out.String(), "swapsig: "+step+"\n") {
		t.Fatalf("dhisexpire did not reach the step %q: %v\n%s", step, err, out.String())
	}
	return out.String(), err
}

// openHistWriter starts a diload that has hist open and has added one record, and returns a
// function that has it add a second one, waits for its end and returns that record's hash.
func openHistWriter(t *testing.T, s *Site, hist string) (addSecond func() string) {
	t.Helper()
	_, in, out, done := histCmd(t, s, nil, "diload", hist)
	io.WriteString(in, dumpLine(0x56789ab, 0xcdef012))
	testkit.WaitFor(t, 30*time.Second, "the first add", func() bool {
		_, found := histExp(t, s, hist, "056789ab.0cdef012")
		return found
	})
	return func() string {
		t.Helper()
		io.WriteString(in, dumpLine(0x6789abc, 0xdef0123))
		in.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("diload: %v\n%s", err, out.String())
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("diload did not end within 30s\n%s", out.String())
		}
		return "06789abc.0def0123"
	}
}

// TestDhisexpireSignalAfterSwap (D-456): a signal that reaches dhisexpire -a once the new
// history has its name, right after the rename or during the sync of the directory, leaves the
// old history dead and lets the run finish: exit status 0, no temporary file left, and a
// process that has the old history open (diload) adds its next record to the new one. Fails on
// main: the signal marked the replaced history alive again, so diload went on writing to it
// and the record is missing from the history; the exit status was 1, and with -m dhistory.new
// was left.
func TestDhisexpireSignalAfterSwap(t *testing.T) {
	so := preloadShim(t, "swapsig", swapSignalSource)
	for _, tc := range []struct {
		name, step string
		sig        syscall.Signal
		args       []string
	}{
		{"RenameINT", "renamed", syscall.SIGINT, nil},
		{"RenameHUP", "renamed", syscall.SIGHUP, nil},
		{"RenameTERM", "renamed", syscall.SIGTERM, nil},
		{"RenameCopyModeTERM", "renamed", syscall.SIGTERM, []string{"-m"}},
		{"DirSyncTERM", "directory sync", syscall.SIGTERM, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist)

			env := []string{fmt.Sprintf("SWAPSIG=%d", tc.sig), "SWAPSIG_RENAME=" + hist}
			if tc.step == "directory sync" {
				env[1] = "SWAPSIG_DIRSYNC=1"
			}
			out, err := swapSignalRun(t, s, so, hist, tc.step, env, tc.args...)
			if err != nil {
				t.Errorf("dhisexpire with the new history in place: %v, want exit status 0\n%s", err, out)
			}
			for _, name := range []string{hist + ".new", hist + ".tmp"} {
				if fileExists(name) {
					t.Errorf("%s left behind", name)
				}
			}
			bak := hist + ".bak" // a link to the old history
			revived := !markedDead(t, bak)
			if revived {
				t.Errorf("the replaced history is marked alive again")
			}

			second := addSecond()
			if _, found := histExp(t, s, hist, second); !found {
				t.Errorf("the record added after the swap is not in the new history")
				if revived {
					_, found = histExp(t, s, bak, second)
					t.Logf("the record is in the replaced history: %v", found)
				}
			}
		})
	}
}

// TestFeederSignalAfterHistorySwap (D-456): the same with a feed connection that was open when
// dhisexpire -a, given a SIGTERM during the sync of the directory, replaced the history: the
// next article it sends is in the new history, and another connection that offers it again is
// told so. The cache of recent message-ids is off (precommittime 0), as it would hide the
// miss for its lifetime. Fails on main: the article is offered again and wanted (335).
func TestFeederSignalAfterHistorySwap(t *testing.T) {
	so := preloadShim(t, "swapsig", swapSignalSource)
	s := NewSite(t, SiteOptions{Config: map[string]string{"precommittime": "0"}})
	hist := filepath.Join(s.Dir, "dhistory")
	p := s.Peer(t)
	feed := func() string {
		t.Helper()
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "history", "body")))
		p.ExpectStatus(235, "IHAVE")
		return id
	}
	before := feed()

	out, err := swapSignalRun(t, s, so, hist, "directory sync",
		[]string{fmt.Sprintf("SWAPSIG=%d", syscall.SIGTERM), "SWAPSIG_DIRSYNC=1"})
	if err != nil {
		t.Errorf("dhisexpire with the new history in place: %v, want exit status 0\n%s", err, out)
	}

	after := feed()
	p.ExpectCmd(205, "QUIT")
	q := s.Peer(t)
	for _, a := range []struct{ when, id string }{{"before", before}, {"after", after}} {
		if code, line := q.Cmd("IHAVE %s", a.id); code != 435 {
			t.Fatalf("the article fed %s the swap, offered again: %d %s, want 435", a.when, code, line)
		}
	}
	q.ExpectCmd(205, "QUIT")
}

// TestDhisexpireSignalBeforeSwap: a signal, or a failing rename, before the new history has its
// name still ends dhisexpire -a with exit status 1 and marks the old history alive again: it
// stays in place, and a process that has it open goes on in it. The signal comes after the
// backup is made, the last step before the rename of the new history. Guards the fix of D-456;
// passes on main too.
func TestDhisexpireSignalBeforeSwap(t *testing.T) {
	so := preloadShim(t, "swapsig", swapSignalSource)
	for _, tc := range []struct {
		name string
		sig  syscall.Signal // 0: the rename of the new history fails
	}{
		{"INT", syscall.SIGINT},
		{"HUP", syscall.SIGHUP},
		{"TERM", syscall.SIGTERM},
		{"RenameFails", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist)
			old, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}

			step, env := "renamed", []string{fmt.Sprintf("SWAPSIG=%d", tc.sig), "SWAPSIG_RENAME=" + hist + ".bak"}
			if tc.sig == 0 {
				step, env = "rename failed", []string{"SWAPSIG_FAIL=" + hist}
			}
			out, err := swapSignalRun(t, s, so, hist, step, env)
			if err == nil {
				t.Errorf("dhisexpire ended with exit status 0 without installing the new history\n%s", out)
			}
			if fi, err := os.Stat(hist); err != nil || !os.SameFile(old, fi) {
				t.Fatalf("the old history is no longer in place: %v\n%s", err, out)
			}
			if markedDead(t, hist) {
				t.Fatalf("the old history is still marked dead\n%s", out)
			}
			if _, found := histExp(t, s, hist, addSecond()); !found {
				t.Errorf("the record added after the failed run is not in the history")
			}
		})
	}
}
