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

// backupTmpSource is an LD_PRELOAD shim for dhisexpire and the unfinished backup $BAKTMP.
//
//	BAKTMP_HOLD=dir    the step BAKTMP_AT makes dir/reached and waits for dir/go (at most 60 s)
//	BAKTMP_AT=step     before: before the first link() to $BAKTMP; link: after the first link() to $BAKTMP; rename: after the rename() from it
//	BAKTMP_EXDEV=1     a link() to $BAKTMP fails with EXDEV, as on another filesystem
//	BAKTMP_STAT=n      the stat() number n of $BAKTMP fails with EIO
//	BAKTMP_LSTAT=n     the lstat() number n of $BAKTMP fails with EIO
//	BAKTMP_ENOSPC=1    each write() to the file at $BAKTMP fails with ENOSPC
//	BAKTMP_CHMOD=n     the stat() number n of $BAKTMP takes all rights from the file
const backupTmpSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_STAT "__stat50"	/* <sys/stat.h> renames stat() and lstat() to these */
#define REAL_LSTAT "__lstat50"
#else
#define REAL_STAT "stat"
#define REAL_LSTAT "lstat"
#endif
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static int
istmp(const char *path)
{
    const char *tmp = getenv("BAKTMP");

    return tmp != NULL && strcmp(path, tmp) == 0;
}

static void
hold(const char *step)
{
    static int held;
    const char *dir = getenv("BAKTMP_HOLD");
    const char *at = getenv("BAKTMP_AT");
    char p[4096];
    int i, f;

    if (dir == NULL || at == NULL || strcmp(step, at) != 0 || held++)
	return;
    snprintf(p, sizeof(p), "%s/reached", dir);
    if ((f = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(f);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	usleep(10000);
}

int
link(const char *from, const char *to)
{
    int r;

    if (istmp(to) && getenv("BAKTMP_EXDEV") != NULL) {
	errno = EXDEV;
	return -1;
    }
    if (istmp(to))
	hold("before");
    r = ((int (*)(const char *, const char *))dlsym(RTLD_NEXT, "link"))(from, to);
    if (r == 0 && istmp(to))
	hold("link");
    return r;
}

int
rename(const char *from, const char *to)
{
    int r = ((int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename"))(from, to);

    if (r == 0 && istmp(from))
	hold("rename");
    return r;
}

static int
fail(const char *path)
{
    static int calls;
    const char *nth;

    if (!istmp(path))
	return 0;
    ++calls;
    if ((nth = getenv("BAKTMP_CHMOD")) != NULL && calls == atoi(nth))
	chmod(path, 0);
    if ((nth = getenv("BAKTMP_STAT")) == NULL || calls != atoi(nth))
	return 0;
    errno = EIO;
    return 1;
}

ssize_t
write(int fd, const void *buf, size_t n)
{
    if (getenv("BAKTMP_ENOSPC") != NULL && getenv("BAKTMP") != NULL) {
	struct stat a, b;

	if (fstat(fd, &a) == 0 &&
	    ((int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_STAT))(getenv("BAKTMP"), &b) == 0 &&
	    a.st_dev == b.st_dev && a.st_ino == b.st_ino) {
	    errno = ENOSPC;
	    return -1;
	}
    }
    return ((ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write"))(fd, buf, n);
}

static int
lfail(const char *path)
{
    static int calls;
    const char *nth = getenv("BAKTMP_LSTAT");

    if (nth == NULL || !istmp(path) || ++calls != atoi(nth))
	return 0;
    errno = EIO;
    return 1;
}

int
lstat(const char *path, struct stat *st)
{
    int (*real)(const char *, struct stat *) =
	(int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_LSTAT);

    return lfail(path) ? -1 : real(path, st);
}

int
stat(const char *path, struct stat *st)
{
    int (*real)(const char *, struct stat *) =
	(int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_STAT);

    return fail(path) ? -1 : real(path, st);
}

#ifdef __GLIBC__	/* the names they have with _FILE_OFFSET_BITS=64 */
int
stat64(const char *path, struct stat64 *st)
{
    int (*real)(const char *, struct stat64 *) =
	(int (*)(const char *, struct stat64 *))dlsym(RTLD_NEXT, "stat64");

    return fail(path) ? -1 : real(path, st);
}

int
lstat64(const char *path, struct stat64 *st)
{
    int (*real)(const char *, struct stat64 *) =
	(int (*)(const char *, struct stat64 *))dlsym(RTLD_NEXT, "lstat64");

    return lfail(path) ? -1 : real(path, st);
}
#endif
`

// TestDhisexpireBackupNameShared (D-577): two histories have the same backup name (-o), on the
// filesystem of the first one and on another one for the second. The first dhisexpire -a is held
// after its trial link to the temporary name, or after it has renamed its link to the backup name. A
// dhisexpire -a -m of the second history begins to copy its backup under the temporary name, and
// the first run goes on. Expected: it leaves the file of the other run alone, which ends with exit
// status 0 and a whole backup. After the trial link the first run ends with exit status 1 and its
// old history stays in use, as the name is taken; after the rename it ends with 0. Fails before
// the fix: the first run removed the file, and the second one ended without a backup.
func TestDhisexpireBackupNameShared(t *testing.T) {
	so := preloadShim(t, "backuptmp", backupTmpSource)
	late := preloadShim(t, "latebackup", lateBackupSource)
	for _, at := range []string{"link", "rename"} {
		t.Run(at, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			keep := keepHistory(t, hist)
			bak := filepath.Join(s.Dir, "shared.bak")
			other := NewSite(t, SiteOptions{NoStart: true})
			otherHist := newHistory(t, other)
			record := addRecord(t, other, otherHist)

			hold := t.TempDir()
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "BAKTMP=" + bak + ".tmp",
				"BAKTMP_AT=" + at, "BAKTMP_HOLD=" + hold}, "dhisexpire", "-a", "-o", bak, hist)
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "the first dhisexpire to reach the "+at, func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			run := holdLateBackup(t, other, late, otherHist, bak)
			file, err := os.Stat(bak + ".tmp")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if now, err := os.Stat(bak + ".tmp"); err != nil || !os.SameFile(file, now) {
				t.Errorf("the first run has removed the unfinished backup of the other one (%v)", err)
			}
			if at == "link" {
				if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out.String(), "Unable to make the history backup") {
					t.Errorf("the first dhisexpire: exit status %d, want 1 and the reason\n%s", got, out)
				}
				old, errOld := os.Stat(keep)
				if now, err := os.Stat(hist); err != nil || errOld != nil || !os.SameFile(old, now) || markedDead(t, hist) {
					t.Errorf("the first history is not in use as before (%v, %v)", err, errOld)
				}
			} else {
				if err != nil {
					t.Errorf("the first dhisexpire: %v\n%s", err, out)
				}
				wantNewHistory(t, hist, keep)
			}

			run.release(t)
			if out, err := run.wait(t); err != nil {
				t.Fatalf("the other dhisexpire: %v\n%s", err, out)
			}
			wantNewHistory(t, otherHist, run.keep)
			wantWholeBackup(t, other, bak, run.keep, record, "")
		})
	}
}

// TestDhisexpireBackupStatFails (D-577): dhisexpire -a -m with the backup on another filesystem
// cannot look at the unfinished backup (stat() fails with EIO) when it has just locked it, before the
// close at the end of the copy, or after it; or it cannot open the file again before the close (no
// right). Expected: exit status 1 and the reason of the system. In the first case the old history
// stays in use, else the new one is in use; there is no backup, and the file, which could be another
// run's, stays until the next run, which makes a whole backup. Fails before the fix: the run said
// that another dhisexpire is writing the file, or that it was removed or replaced, and after the
// failed open "Bad file descriptor" on the systems where strerror() has one buffer (the BSDs).
func TestDhisexpireBackupStatFails(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	so := preloadShim(t, "backuptmp", backupTmpSource)
	for _, tc := range []struct {
		name, env string
		reason    syscall.Errno
	}{
		{"AfterLock", "BAKTMP_STAT=1", syscall.EIO},
		{"BeforeClose", "BAKTMP_STAT=2", syscall.EIO},
		{"AfterClose", "BAKTMP_STAT=3", syscall.EIO},
		{"OpenBeforeClose", "BAKTMP_CHMOD=2", syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.reason == syscall.EACCES && os.Geteuid() == 0 {
				t.Skip("root may write everywhere")
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			record := addRecord(t, s, hist)
			keep := keepHistory(t, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			env := []string{lockFaultEnv(so), "BAKTMP=" + bak + ".tmp", "BAKTMP_EXDEV=1"}

			_, in, buf, done := histCmd(t, s, append(env, tc.env), "dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			err := <-done
			out := buf.String()
			before := "Unable to copy the old history to "
			if tc.name == "AfterLock" {
				before = "Unable to make the history backup "
				old, errOld := os.Stat(keep)
				if now, err := os.Stat(hist); err != nil || errOld != nil || !os.SameFile(old, now) || markedDead(t, hist) {
					t.Errorf("the old history is not in use as before (%v, %v)", err, errOld)
				}
			} else {
				wantNewHistory(t, hist, keep)
			}
			if got := lateExitStatus(t, err); got != 1 || !hasReason(out, before+bak+": ", tc.reason) {
				t.Errorf("exit status %d, want 1 and the reason %q\n%s", got, tc.reason, out)
			}
			if fileExists(bak) {
				t.Errorf("the file has got the name of the backup")
			}
			if err := os.Chmod(bak+".tmp", 0o644); err != nil {
				t.Errorf("the unfinished backup is gone: %v", err)
			}

			keep = keepHistory(t, hist)
			_, in, buf, done = histCmd(t, s, env, "dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			if err := <-done; err != nil {
				t.Fatalf("the next dhisexpire: %v\n%s", err, buf.String())
			}
			wantNewHistory(t, hist, keep)
			wantWholeBackup(t, s, bak, keep, record, "")
		})
	}
}

// TestDhisexpireTrialLinkCheckFails (D-577): dhisexpire -a has made its trial link to the temporary
// name of the backup, and its look at that name fails with EIO. Expected: exit status 1 and the
// reason of the system, before the history is marked dead (it is not written to at all); the file at
// the temporary name stays, as it is not known whose it is; the next run ends with 0 and leaves none.
// Fails before the fix: the history was marked dead, the link for the backup failed because the name
// was taken, and the message had no reason.
func TestDhisexpireTrialLinkCheckFails(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes lstat(), which glibc before 2.33 does not export (programs call __lxstat)")
	}
	so := preloadShim(t, "backuptmp", backupTmpSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	record := addRecord(t, s, hist)
	keep := keepHistory(t, hist)
	bak := hist + ".bak"
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(hist, past, past); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(hist)
	if err != nil {
		t.Fatal(err)
	}

	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "BAKTMP=" + bak + ".tmp", "BAKTMP_LSTAT=2"},
		"dhisexpire", "-a", hist)
	in.Close()
	err = <-done
	if got := lateExitStatus(t, err); got != 1 || !hasReason(out.String(), "Unable to make the history backup "+bak+": ", syscall.EIO) {
		t.Errorf("exit status %d, want 1 and the reason of the system\n%s", got, out)
	}
	now, err := os.Stat(hist)
	if err != nil || !os.SameFile(old, now) || markedDead(t, hist) {
		t.Errorf("the history is not in use as before (%v)", err)
	} else if !now.ModTime().Equal(old.ModTime()) {
		t.Errorf("the history was written to: it was marked dead for a moment")
	}
	if !fileExists(bak + ".tmp") {
		t.Errorf("the file at the temporary name was removed")
	}
	if fileExists(bak) {
		t.Errorf("the run has made a backup")
	}

	s.Run(t, "dhisexpire", "-a", hist)
	wantNewHistory(t, hist, keep)
	wantWholeBackup(t, s, bak, keep, record, "")
	if fileExists(bak + ".tmp") {
		t.Errorf("%s.tmp left behind", bak)
	}
}

// TestDhisexpireTrialLinkTwoRuns (D-577): a dhisexpire -a is held just before or after its trial link,
// and another history is put in place, as by one of before D-269 that makes no backup (-o 0). Expected: the held run
// ends with exit status 1, as the history was replaced, and the trial link is gone. The first
// case fails at #694: the link stayed, and with it later the whole history of the other run. 7.0-REL
// removes the link.
func TestDhisexpireTrialLinkTwoRuns(t *testing.T) {
	so := preloadShim(t, "backuptmp", backupTmpSource)
	for _, at := range []string{"before", "link"} {
		t.Run(at, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			keep := keepHistory(t, hist)
			tmp := hist + ".bak.tmp"

			hold := t.TempDir()
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "BAKTMP=" + tmp, "BAKTMP_AT=" + at, "BAKTMP_HOLD=" + hold},
				"dhisexpire", "-a", hist, hist+".a")
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to reach the trial link", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			// as a dhisexpire of before D-269 does it, which does not wait for the held one
			b, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hist+".b", b, 0o644); err != nil {
				t.Fatal(err)
			}
			old, err := os.OpenFile(keep, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			setMagic(t, old, 0xDEADF5E6)
			old.Close()
			if err := os.Rename(hist+".b", hist); err != nil {
				t.Fatal(err)
			}
			other, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out.String(), hist+" was replaced or moved away") {
				t.Errorf("the held dhisexpire: exit status %d, want 1 and the reason\n%s", got, out)
			}
			wantNewHistory(t, hist, keep)
			if now, err := os.Stat(hist); err != nil || !os.SameFile(other, now) {
				t.Errorf("the history is not the one the other run has put in place (%v)", err)
			}
			if fileExists(tmp) {
				t.Errorf("%s left behind", tmp)
			}
			if fileExists(hist + ".a") {
				t.Errorf("%s.a left behind", hist)
			}
		})
	}
}

// TestDhisexpireBackupTwoErrors (D-577): the copy of the old history fails because the disk is full,
// and then the look at the unfinished copy fails with EIO. Expected: exit status 1 and the first
// reason, the new history is in use, and the file stays, as it is not known whose it is. Fails at
// #694 where strerror() has one buffer (shown on FreeBSD): the message had the second reason.
func TestDhisexpireBackupTwoErrors(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	so := preloadShim(t, "backuptmp", backupTmpSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	addRecord(t, s, hist)
	keep := keepHistory(t, hist)
	bak := filepath.Join(t.TempDir(), "dhistory.bak")
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "BAKTMP=" + bak + ".tmp", "BAKTMP_EXDEV=1", "BAKTMP_STAT=2",
		"BAKTMP_ENOSPC=1"}, "dhisexpire", "-a", "-m", "-o", bak, hist)
	in.Close()
	err := <-done
	if got := lateExitStatus(t, err); got != 1 || !hasReason(out.String(), "Unable to copy the old history to "+bak+": ", syscall.ENOSPC) {
		t.Errorf("exit status %d, want 1 and the reason %q\n%s", got, syscall.ENOSPC, out)
	}
	wantNewHistory(t, hist, keep)
	if !fileExists(bak + ".tmp") {
		t.Errorf("the unfinished backup is gone")
	}
	if fileExists(bak) {
		t.Errorf("the file has got the name of the backup")
	}
}
