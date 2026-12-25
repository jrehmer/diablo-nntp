package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// histStatSource is an LD_PRELOAD shim: once the file $HISTSTAT_ON exists, the call $HISTSTAT_CALL
// (stat, or fstat on an open file) fails with EIO for the file $HISTSTAT.
const histStatSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_STAT "__stat50"	/* <sys/stat.h> renames stat() and fstat() to these */
#define REAL_FSTAT "__fstat50"
#else
#define REAL_STAT "stat"
#define REAL_FSTAT "fstat"
#endif
#include <dlfcn.h>
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static int
on(const char *call)
{
    const char *want = getenv("HISTSTAT_CALL");
    const char *file = getenv("HISTSTAT_ON");
    int e = errno, r;

    r = want != NULL && file != NULL && getenv("HISTSTAT") != NULL &&
	strcmp(want, call) == 0 && access(file, F_OK) == 0;
    errno = e;
    return r;
}

#define SHIM(NAME, FNAME, REAL, FREAL, ST)						\
int											\
NAME(const char *path, struct ST *st)							\
{											\
    if (on("stat") && strcmp(path, getenv("HISTSTAT")) == 0) {				\
	errno = EIO;									\
	return -1;									\
    }											\
    return ((int (*)(const char *, struct ST *))dlsym(RTLD_NEXT, REAL))(path, st);	\
}											\
int											\
FNAME(int fd, struct ST *st)								\
{											\
    struct ST h;									\
    int r = ((int (*)(int, struct ST *))dlsym(RTLD_NEXT, FREAL))(fd, st);		\
											\
    if (r == 0 && on("fstat") &&							\
	((int (*)(const char *, struct ST *))dlsym(RTLD_NEXT, REAL))(getenv("HISTSTAT"), &h) == 0 && \
	h.st_dev == st->st_dev && h.st_ino == st->st_ino) {				\
	errno = EIO;									\
	return -1;									\
    }											\
    return r;										\
}

SHIM(stat, fstat, REAL_STAT, REAL_FSTAT, stat)
#ifdef __GLIBC__	/* the names they have with _FILE_OFFSET_BITS=64 */
SHIM(stat64, fstat64, "stat64", "fstat64", stat64)
#endif
`

func histStatShim(t *testing.T) string {
	t.Helper()
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	return preloadShim(t, "histstat", histStatSource)
}

// TestDhisexpireHistoryStatFails (D-596): dhisexpire has read the history to its end (the library of
// TestDhisexpirePartialLastRecord holds it there), and its look at the open history or at the one at
// the name fails with EIO. Expected: exit status 1 and the reason of the system, the history is in
// place and alive, and the new history of the run is removed. Fails on the first version of the fix,
// which said that the history was replaced or moved away.
func TestDhisexpireHistoryStatFails(t *testing.T) {
	so := preloadShim(t, "partial", partialReadSource) + ":" + histStatShim(t)
	for _, call := range []string{"fstat", "stat"} {
		t.Run(call, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addRecord(t, s, hist)
			f, err := os.OpenFile(hist, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			f.Close()
			keep := keepHistory(t, hist)

			hold := t.TempDir()
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "PARTIAL_HOLD=" + hold,
				"HISTSTAT=" + hist, "HISTSTAT_CALL=" + call, "HISTSTAT_ON=" + filepath.Join(hold, "go")},
				"dhisexpire", hist, hist+".a")
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to read the end of the history", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if got := lateExitStatus(t, err); got != 1 || !hasReason(out.String(), "Unable to look at the history "+hist+": ", syscall.EIO) {
				t.Errorf("exit status %d, want 1 and the reason of the system\n%s", got, out)
			}
			old, errOld := os.Stat(keep)
			if now, err := os.Stat(hist); err != nil || errOld != nil || !os.SameFile(old, now) || markedDead(t, hist) {
				t.Errorf("the history is not in use as before (%v, %v)", err, errOld)
			}
			if fileExists(hist + ".a") {
				t.Errorf("%s.a left behind", hist)
			}
		})
	}
}

// TestDlockhistoryStatFails (D-607): dlockhistory -s 1 (without -a) has the history open, and from
// then on its look at the name fails with EIO. Expected: it ends with exit status 1 and the reason of
// the system. Fails on the first version of the fix, which waited without a word, with nothing locked.
func TestDlockhistoryStatFails(t *testing.T) {
	so := histStatShim(t)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	on := filepath.Join(t.TempDir(), "on")
	cmd, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "HISTSTAT=" + hist,
		"HISTSTAT_CALL=stat", "HISTSTAT_ON=" + on}, "dlockhistory", "-f", "-s", "1", hist)
	in.Close()
	if !waitOpenLock(t, hist) {
		_ = cmd.Process.Kill()
		t.Fatalf("dlockhistory did not open the history: %v\n%s", <-done, out)
	}
	if err := os.WriteFile(on, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if got := lateExitStatus(t, err); got != 1 || !hasReason(out.String(), "Unable to look at "+hist+": ", syscall.EIO) {
			t.Errorf("exit status %d, want 1 and the reason of the system\n%s", got, out)
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Errorf("dlockhistory still runs\n%s", strings.TrimSpace(out.String()))
	}
}
