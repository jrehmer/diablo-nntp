package e2e

// The backup of the old history on another filesystem (dhisexpire -a -m -o, D-577): it has to be
// copied, which can take minutes. dhisexpire opens the backup file before it marks the old
// history dead, puts the new history in place and only then copies, so that no diablo process
// waits for the copy, and nothing that happens to the copy touches the history in use.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// lateBackupSource is an LD_PRELOAD shim for dhisexpire with the backup $LATEBAK.
//
//	LATEBAK=path       the backup; dhisexpire writes it as path.tmp first (path.new on main). A
//	                   link() to such a name fails with EXDEV, as on another filesystem, and
//	                   the first write() to the file writes only half of its bytes
//	LATEBAK_HOLD=dir   the step LATEBAK_AT makes dir/reached and waits for dir/go (at most 60 s)
//	LATEBAK_AT=step    write: before the second write(), the default; close: after the first
//	                   close() of the file; rename: before the rename() to path; dead: when the
//	                   history has been marked dead; sync: before the fsync() of LATEBAK_SYNC
//	LATEBAK_ENOSPC=1   every write() from the second on fails with ENOSPC
//	LATEBAK_CLOSE=1    the first close() of the file reports EIO
//	LATEBAK_LOCK=n     the lock number n that is asked for on path.tmp fails with EIO
//	LATEBAK_SYNC=n     the first fsync() of LATEBAK_SYNCFILE with at least n bytes is the step sync
//	LATEBAK_SYNCFAIL=1 that fsync() fails with EIO; later ones succeed, as on Linux
//	LATEBAK_UNBUFFERED=1  each output line is written at once, as when the buffer is full
//
// It writes "latebak: marked dead" to stderr when a history is marked dead (the write of a header
// with HDEADMAGIC).
const lateBackupSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>

#define HEADSIZE 16	/* sizeof(HistHead) */

static char tmp[4096];	/* the unfinished backup, from the link() */

int
link(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "link");
    const char *bak = getenv("LATEBAK");

    if (bak != NULL && strncmp(to, bak, strlen(bak)) == 0 && to[strlen(bak)] == '.') {
	snprintf(tmp, sizeof(tmp), "%s", to);
	errno = EXDEV;
	return -1;
    }
    return real(from, to);
}

static void __attribute__((constructor))
unbuffered(void)
{
    const char *on = getenv("LATEBAK_UNBUFFERED");

    if (on != NULL && *on != 0)
	setvbuf(stdout, NULL, _IONBF, 0);
}

/* Is fd the unfinished backup? */
static int
isbackup(int fd)
{
    struct stat a, b;

    return tmp[0] != 0 && fstat(fd, &a) == 0 && stat(tmp, &b) == 0 &&
	a.st_dev == b.st_dev && a.st_ino == b.st_ino;
}

static void
hold(const char *step)
{
    const char *dir = getenv("LATEBAK_HOLD");
    const char *at = getenv("LATEBAK_AT");
    char p[4096];
    int i, f;

    if (dir == NULL || strcmp(step, at != NULL ? at : "write") != 0)
	return;
    snprintf(p, sizeof(p), "%s/reached", dir);
    if ((f = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(f);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	usleep(10000);
}

static int
lock(const char *name, int fd, int cmd, void *arg)
{
    typedef int (*fcntl_fn)(int, int, ...);
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);
    static int calls;
    const char *bak = getenv("LATEBAK");
    const char *nth = getenv("LATEBAK_LOCK");
    struct stat a, b;
    char p[4096];

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    if (cmd == F_SETLK && bak != NULL && nth != NULL && ((struct flock *)arg)->l_type == F_WRLCK) {
	snprintf(p, sizeof(p), "%s.tmp", bak);
	if (fstat(fd, &a) == 0 && stat(p, &b) == 0 && a.st_dev == b.st_dev &&
	    a.st_ino == b.st_ino && ++calls == atoi(nth)) {
	    errno = EIO;
	    return -1;
	}
    }
    return real(fd, cmd, arg);
}

int
fcntl(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return lock("fcntl", fd, cmd, arg);
}

int
fcntl64(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return lock("fcntl64", fd, cmd, arg);
}

int
rename(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");
    const char *bak = getenv("LATEBAK");

    if (bak != NULL && strcmp(to, bak) == 0)
	hold("rename");
    return real(from, to);
}

int
close(int fd)
{
    static int (*real)(int);
    static int calls;
    int r;

    if (real == NULL)
	real = (int (*)(int))dlsym(RTLD_NEXT, "close");
    if (!isbackup(fd) || ++calls != 1)
	return real(fd);
    r = real(fd);
    hold("close");
    if (getenv("LATEBAK_CLOSE") != NULL) {
	errno = EIO;
	return -1;
    }
    return r;
}

int
fsync(int fd)
{
    int (*real)(int) = (int (*)(int))dlsym(RTLD_NEXT, "fsync");
    static int calls;
    const char *size = getenv("LATEBAK_SYNC");
    const char *file = getenv("LATEBAK_SYNCFILE");
    struct stat st, new;

    /* of the new history, and not before the first record is in it */
    if (size == NULL || file == NULL || fstat(fd, &st) < 0 || stat(file, &new) < 0 ||
	st.st_dev != new.st_dev || st.st_ino != new.st_ino ||
	st.st_size < atol(size) || ++calls != 1)
	return real(fd);
    hold("sync");
    if (getenv("LATEBAK_SYNCFAIL") != NULL) {
	errno = EIO;
	return -1;
    }
    return real(fd);
}

ssize_t
write(int fd, const void *buf, size_t n)
{
    static ssize_t (*real)(int, const void *, size_t);
    static int calls;
    static const char dead[] = "latebak: marked dead\n";
    unsigned int magic;

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (n == HEADSIZE) {
	memcpy(&magic, buf, sizeof(magic));
	if (magic == 0xDEADF5E6U) {
	    ssize_t r = real(fd, buf, n);

	    if (real(2, dead, sizeof(dead) - 1) < 0)
		_exit(99);
	    hold("dead");
	    return r;
	}
    }
    if (n <= HEADSIZE || !isbackup(fd))
	return real(fd, buf, n);
    if (++calls == 1)
	return real(fd, buf, n / 2);
    if (calls == 2)
	hold("write");
    if (getenv("LATEBAK_ENOSPC") != NULL) {
	errno = ENOSPC;
	return -1;
    }
    return real(fd, buf, n);
}
`

// statDirFailSource is an LD_PRELOAD shim that makes one stat() or lstat() of $STATDIR fail with
// EIO: the call number $STATDIR_NTH. It then writes "statdir: failed" to stderr. The names are
// those of statFailSource.
const statDirFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_STAT "__stat50"	/* <sys/stat.h> renames stat() to it */
#define REAL_LSTAT "__lstat50"
#else
#define REAL_STAT "stat"
#define REAL_LSTAT "lstat"
#endif
#include <dlfcn.h>
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static int
fail(const char *path)
{
    static int calls;
    static const char msg[] = "statdir: failed\n";
    const char *dir = getenv("STATDIR");
    const char *nth = getenv("STATDIR_NTH");

    if (dir == NULL || nth == NULL || strcmp(path, dir) != 0 || ++calls != atoi(nth))
	return 0;
    if (write(2, msg, sizeof(msg) - 1) < 0)
	_exit(99);
    errno = EIO;
    return 1;
}

int
stat(const char *path, struct stat *st)
{
    int (*real)(const char *, struct stat *) =
	(int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_STAT);

    return fail(path) ? -1 : real(path, st);
}

int
lstat(const char *path, struct stat *st)
{
    int (*real)(const char *, struct stat *) =
	(int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_LSTAT);

    return fail(path) ? -1 : real(path, st);
}

#ifdef __GLIBC__	/* the name stat() has with _FILE_OFFSET_BITS=64 */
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

    return fail(path) ? -1 : real(path, st);
}
#endif
`

// lateBackup is a dhisexpire -a -m -o bak that the shim holds while it copies the backup.
type lateBackup struct {
	keep string // a link to the old history, made before the run
	cmd  *exec.Cmd
	out  *bytes.Buffer // to be read after wait
	done chan error
	hold string
}

// keepHistory gives the history file hist a second name and returns it, so that a test can look
// at the old history after it has been replaced.
func keepHistory(t *testing.T, hist string) string {
	t.Helper()
	keep := filepath.Join(filepath.Dir(hist), "old-history")
	os.Remove(keep)
	if err := os.Link(hist, keep); err != nil {
		t.Fatal(err)
	}
	return keep
}

// startLateBackup starts dhisexpire -a -m -o bak on hist under the shim so, which holds it in the
// middle of the copy of the old history to bak.tmp, or at another step (at).
func startLateBackup(t *testing.T, s *Site, so, hist, bak string, at ...string) *lateBackup {
	t.Helper()
	b := &lateBackup{keep: keepHistory(t, hist), hold: t.TempDir()}
	env := []string{lockFaultEnv(so), "LATEBAK=" + bak, "LATEBAK_HOLD=" + b.hold}
	for _, step := range at {
		if !strings.Contains(step, "=") { // else a variable for the shim
			step = "LATEBAK_AT=" + step
		}
		env = append(env, step)
	}
	cmd, in, out, done := histCmd(t, s, env, "dhisexpire", "-a", "-m", "-o", bak, hist)
	in.Close()
	b.cmd, b.out, b.done = cmd, out, done
	return b
}

// held waits until the run is held, and returns true, or has ended.
func (b *lateBackup) held(t *testing.T) bool {
	t.Helper()
	ended := false
	testkit.WaitFor(t, 60*time.Second, "dhisexpire to copy the old history", func() bool {
		select {
		case err := <-b.done:
			b.done <- err // for wait
			ended = true
		default:
		}
		return ended || fileExists(filepath.Join(b.hold, "reached"))
	})
	return !ended
}

// holdLateBackup is startLateBackup and held; the test fails when the run ends before.
func holdLateBackup(t *testing.T, s *Site, so, hist, bak string, at ...string) *lateBackup {
	t.Helper()
	b := startLateBackup(t, s, so, hist, bak, at...)
	if !b.held(t) {
		out, err := b.wait(t)
		t.Fatalf("dhisexpire ended before it copied the old history: %v\n%s", err, out)
	}
	return b
}

// release lets the copy go on.
func (b *lateBackup) release(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(b.hold, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// wait returns the output of the run and how it ended.
func (b *lateBackup) wait(t *testing.T) (string, error) {
	t.Helper()
	select {
	case err := <-b.done:
		return b.out.String(), err
	case <-time.After(60 * time.Second):
		t.Fatal("dhisexpire still runs after 60 s")
	}
	return "", nil
}

// lateExitStatus is the exit status of a finished command from its error, -1 when a signal ended it.
func lateExitStatus(t *testing.T, err error) int {
	t.Helper()
	var ee *exec.ExitError
	if err == nil {
		return 0
	}
	if !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return ee.ExitCode()
}

// wantNewHistory checks that hist is not the old history (keep), that it is alive, and that the
// old one is still marked dead, as the processes that have it open must go to the new one.
func wantNewHistory(t *testing.T, hist, keep string) {
	t.Helper()
	a, err := os.Stat(hist)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(keep)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(a, b) {
		t.Errorf("the old history is still, or again, the one in use")
	}
	if markedDead(t, hist) {
		t.Errorf("the history in use is marked dead")
	}
	if !markedDead(t, keep) {
		t.Errorf("the old history is marked alive again")
	}
}

// wantWholeBackup checks that bak is a byte for byte copy of the old history (keep), that
// dhisexpire -u makes it usable (it has the record want and not the record not, and takes a new
// one), and that no bak.tmp is left.
func wantWholeBackup(t *testing.T, s *Site, bak, keep, want, not string) {
	t.Helper()
	b, err := os.ReadFile(bak)
	if err != nil {
		t.Fatal(err)
	}
	k, err := os.ReadFile(keep)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, k) {
		t.Errorf("the backup (%d bytes) is not the old history (%d bytes)", len(b), len(k))
	}
	if fileExists(bak + ".tmp") {
		t.Errorf("%s.tmp left behind", bak)
	}
	s.Run(t, "dhisexpire", "-u", bak)
	if _, found := histExp(t, s, bak, want); !found {
		t.Errorf("%s is not in the backup after dhisexpire -u", want)
	}
	if not != "" {
		if _, found := histExp(t, s, bak, not); found {
			t.Errorf("%s, added after the switch, is in the backup", not)
		}
	}
	_, in, out, done := histCmd(t, s, nil, "diload", bak)
	io.WriteString(in, dumpLine(0x1234567, 0x89abcde))
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("diload into the backup: %v\n%s", err, out.String())
	}
	if _, found := histExp(t, s, bak, "01234567.089abcde"); !found {
		t.Errorf("the backup did not take a new record")
	}
}

// TestDhisexpireBackupCopiedAfterSwitch (D-577): while dhisexpire -a -m copies the old history to a
// backup on another filesystem, the new history is already in use: a connection that had the
// old one open gets the answer to a CHECK and can send an article, and a new connection is
// greeted. When the copy is done the exit status is 0, the backup is the whole old history, and
// dhisexpire -u makes it usable. Fails on main: the history was marked dead during the copy, and
// no process could use it.
func TestDhisexpireBackupCopiedAfterSwitch(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	s := NewSite(t, SiteOptions{Config: map[string]string{"precommittime": "0"}})
	hist := filepath.Join(s.Dir, "dhistory")
	bak := filepath.Join(t.TempDir(), "dhistory.bak")
	before := s.Inject(t, "e2e.test", 1)[0]
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	p.ExpectCmd(438, "CHECK %s", before) // opens the old history

	run := holdLateBackup(t, s, so, hist, bak)
	if markedDead(t, hist) {
		t.Errorf("the history is marked dead while the old one is copied to the backup")
	}
	if fileExists(bak) {
		t.Errorf("the unfinished backup already has its name")
	}
	p.Deadline = 20 * time.Second
	during := msgID(t)
	if code, line, err := p.TryCmd("CHECK %s", during); err != nil || code != 238 {
		t.Fatalf("CHECK while the old history is copied to the backup: %q %v, want 238", line, err)
	}
	p.MustSend("TAKETHIS " + during + "\r\n" +
		client.Stuff(newArticle(during, "e2e.test", "during the copy", "body")))
	p.ExpectStatus(239, "TAKETHIS")
	q := s.Peer(t)
	q.ExpectCmd(203, "MODE STREAM")
	q.ExpectCmd(438, "CHECK %s", before)
	q.ExpectCmd(438, "CHECK %s", during)

	run.release(t)
	if out, err := run.wait(t); err != nil {
		t.Fatalf("dhisexpire: %v\n%s", err, out)
	}
	wantNewHistory(t, hist, run.keep)
	wantWholeBackup(t, s, bak, run.keep, before, during)
	q.ExpectCmd(223, "STAT %s", during)
	q.ExpectCmd(205, "QUIT")
	p.ExpectCmd(205, "QUIT")
}

// TestDhisexpireBackupCopyFails (D-577): a copy of the old history that fails, because the disk is
// full, because the close reports a late write error or because it cannot get its final name, ends dhisexpire -a -m with exit status 1 and an
// error that names the backup and the reason. The new history stays in use, no half backup is
// left, and an earlier backup keeps its content. Fails on main: the old history came back, and
// the error had no reason.
func TestDhisexpireBackupCopyFails(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	swap := preloadShim(t, "swapsig", swapSignalSource)
	for _, tc := range []struct {
		name   string
		reason syscall.Errno
		env    string
	}{
		{"DiskFull", syscall.ENOSPC, "LATEBAK_ENOSPC=1"},
		{"Close", syscall.EIO, "LATEBAK_CLOSE=1"},
		{"Rename", syscall.EIO, ""},
		{"LockAfterClose", syscall.EIO, "LATEBAK_LOCK=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist)
			keep := keepHistory(t, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			if err := os.WriteFile(bak, []byte("an earlier backup"), 0o644); err != nil {
				t.Fatal(err)
			}

			env := []string{lockFaultEnv(so), "LATEBAK=" + bak, tc.env}
			if tc.env == "" {
				env = []string{lockFaultEnv(so) + " " + swap, "LATEBAK=" + bak, "SWAPSIG_FAIL=" + bak}
			}
			_, in, buf, done := histCmd(t, s, env, "dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			err := <-done
			out := buf.String()
			if got := lateExitStatus(t, err); got != 1 {
				t.Errorf("exit status %d, want 1\n%s", got, out)
			}
			for _, want := range []string{"Unable to copy the old history to " + bak + ": ",
				"The new history is in use"} {
				if !strings.Contains(out, want) {
					t.Errorf("the output has no %q\n%s", want, out)
				}
			}
			if !hasReason(out, "", tc.reason) {
				t.Errorf("the output does not name the error %q\n%s", tc.reason, out)
			}
			wantNewHistory(t, hist, keep)
			if b, err := os.ReadFile(bak); err != nil || string(b) != "an earlier backup" {
				t.Errorf("the earlier backup is now %d bytes, %v", len(b), err)
			}
			for _, name := range []string{bak + ".tmp", hist + ".new", hist + ".tmp"} {
				// without the lock the file can be another run's: it is not removed
				if left := name == bak+".tmp" && tc.name == "LockAfterClose"; fileExists(name) != left {
					t.Errorf("%s there: %v, want %v", name, !left, left)
				}
			}
			if _, found := histExp(t, s, hist, addSecond()); !found {
				t.Errorf("a record added afterwards is not in the new history")
			}
		})
	}
}

// TestDhisexpireBackupCopySignal (D-577): SIGINT, SIGHUP or SIGTERM while dhisexpire -a -m copies
// the old history ends the run with exit status 1 and a message, and removes the unfinished
// backup; SIGKILL leaves that as .tmp, and the next run removes it. The new history stays in
// use, the old one stays marked dead, and a process that had it open (diload) adds its next record
// to the new one. Fails on main: the signals brought the old history back, and SIGKILL left it
// marked dead.
func TestDhisexpireBackupCopySignal(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"INT", syscall.SIGINT},
		{"HUP", syscall.SIGHUP},
		{"TERM", syscall.SIGTERM},
		{"KILL", syscall.SIGKILL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			run := holdLateBackup(t, s, so, hist, bak)
			if err := run.cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			out, err := run.wait(t)
			killed := tc.sig == syscall.SIGKILL
			if got := lateExitStatus(t, err); killed != (got == -1) || !killed && got != 1 {
				t.Errorf("dhisexpire: %v, want exit status 1 (none after SIGKILL)\n%s", err, out)
			}
			if !killed && !strings.Contains(out, "the new history is in use") {
				t.Errorf("no message that the new history is in use\n%s", out)
			}
			wantNewHistory(t, hist, run.keep)
			if fileExists(bak) {
				t.Errorf("an unfinished backup has the final name")
			}
			if left := fileExists(bak + ".tmp"); left != killed {
				t.Errorf("%s.tmp there: %v, want %v", bak, left, killed)
			}
			for _, name := range []string{hist + ".new", hist + ".tmp"} {
				if fileExists(name) {
					t.Errorf("%s left behind", name)
				}
			}
			second := addSecond()
			if _, found := histExp(t, s, hist, second); !found {
				t.Errorf("the record added after the signal is not in the new history")
			}

			// the next run is not disturbed by what is left
			keep := keepHistory(t, hist)
			_, in, buf, done := histCmd(t, s, []string{lockFaultEnv(so), "LATEBAK=" + bak},
				"dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			if err := <-done; err != nil {
				t.Fatalf("the next dhisexpire: %v\n%s", err, buf.String())
			}
			wantNewHistory(t, hist, keep)
			wantWholeBackup(t, s, bak, keep, second, "")
		})
	}
}

// TestDhisexpireBackupSignalAtRename: a SIGTERM when the copy of the old history is complete and
// gets its final name no longer ends dhisexpire -a -m, which would report a failure although the
// backup is there: exit status 0 and a whole backup. On main it brought the old history back.
func TestDhisexpireBackupSignalAtRename(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	swap := preloadShim(t, "swapsig", swapSignalSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	addSecond := openHistWriter(t, s, hist)
	record := addSecond()
	keep := keepHistory(t, hist)
	bak := filepath.Join(t.TempDir(), "dhistory.bak")
	_, in, buf, done := histCmd(t, s, []string{lockFaultEnv(so) + " " + swap, "LATEBAK=" + bak,
		"SWAPSIG=" + strconv.Itoa(int(syscall.SIGTERM)), "SWAPSIG_RENAME=" + bak},
		"dhisexpire", "-a", "-m", "-o", bak, hist)
	in.Close()
	err := <-done
	out := buf.String()
	if err != nil || !strings.Contains(out, "swapsig: renamed") {
		t.Fatalf("dhisexpire with a SIGTERM at the rename of the backup: %v, want exit status 0\n%s", err, out)
	}
	wantNewHistory(t, hist, keep)
	wantWholeBackup(t, s, bak, keep, record, "")
}

// TestDhisexpireBackupNohup: dhisexpire -a started with SIGHUP ignored, as nohup does, keeps ignoring
// it. A SIGHUP while it copies the old history, or while the history is marked dead, does not end
// the run: exit status 0 and a whole backup. Fails on a first version of the late copy, and the
// second case fails on main.
func TestDhisexpireBackupNohup(t *testing.T) {
	late := preloadShim(t, "latebackup", lateBackupSource)
	swap := preloadShim(t, "swapsig", swapSignalSource)
	for _, during := range []string{"Copy", "Dead"} {
		t.Run(during, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			record := addRecord(t, s, hist)
			keep := keepHistory(t, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			hold := t.TempDir()
			env := []string{lockFaultEnv(late), "LATEBAK=" + bak, "LATEBAK_HOLD=" + hold}
			if during == "Dead" { // on one filesystem the backup is made while the history is dead
				env = []string{lockFaultEnv(swap), "SWAPSIG=" + strconv.Itoa(int(syscall.SIGHUP)), "SWAPSIG_RENAME=" + bak}
			}
			cmd := exec.Command("/bin/sh", "-c", `trap "" HUP; exec "$@"`, "sh",
				filepath.Join(s.Bin, "dhisexpire"), "-a", "-m", "-o", bak, hist)
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), env...)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if during == "Copy" {
				run := &lateBackup{hold: hold}
				testkit.WaitFor(t, 60*time.Second, "dhisexpire to copy the old history", func() bool {
					return fileExists(filepath.Join(hold, "reached"))
				})
				if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
					t.Error(err)
				}
				run.release(t)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("dhisexpire: %v, want exit status 0\n%s", err, out.String())
			}
			if during == "Dead" && !strings.Contains(out.String(), "swapsig: renamed") {
				t.Fatalf("the signal was not raised\n%s", out.String())
			}
			wantNewHistory(t, hist, keep)
			wantWholeBackup(t, s, bak, keep, record, "")
		})
	}
}

// TestDhisexpireBackupNotPossible (D-577): when the backup file on another filesystem cannot be
// made (no such directory, or no right to write there) or cannot be locked, dhisexpire -a -m ends with exit status 1
// and the reason before it has marked the history dead, and leaves the history as it was. Fails
// on main: the history was marked dead first and then alive again, and the error had no reason.
func TestDhisexpireBackupNotPossible(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name   string
		reason syscall.Errno
	}{
		{"NoDirectory", syscall.ENOENT},
		{"NoRight", syscall.EACCES},
		{"NoLock", syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "save")
			env := "LATEBAK_LOCK="
			mode := os.FileMode(0o555)
			switch tc.reason {
			case syscall.EACCES:
				if os.Geteuid() == 0 {
					t.Skip("root may write everywhere")
				}
			case syscall.EIO:
				env, mode = "LATEBAK_LOCK=1", 0o755
			}
			if tc.reason != syscall.ENOENT {
				if err := os.Mkdir(dir, mode); err != nil {
					t.Fatal(err)
				}
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			keep := keepHistory(t, hist)
			bak := filepath.Join(dir, "dhistory.bak")
			_, in, buf, done := histCmd(t, s, []string{lockFaultEnv(so), "LATEBAK=" + bak, env},
				"dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			err := <-done
			out := buf.String()
			if got := lateExitStatus(t, err); got != 1 {
				t.Errorf("exit status %d, want 1\n%s", got, out)
			}
			if !hasReason(out, bak+": ", tc.reason) || !strings.Contains(out, "keeping old history") {
				t.Errorf("the output does not name the backup, the error %q and that the old history is kept\n%s", tc.reason, out)
			}
			if strings.Contains(out, "latebak: marked dead") {
				t.Errorf("the history was marked dead before the backup file was opened\n%s", out)
			}
			a, errA := os.Stat(hist)
			b, errB := os.Stat(keep)
			if errA != nil || errB != nil || !os.SameFile(a, b) || markedDead(t, hist) {
				t.Errorf("the old history is not in use as before (%v, %v)", errA, errB)
			}
			if fileExists(hist + ".new") {
				t.Errorf("%s.new left behind", hist)
			}
		})
	}
}

// TestDhisexpireSyncBeforeDead (D-708): dhisexpire writes the new history to the disk with an fsync()
// before it marks the old one dead, with and without -a, as every process waits for the fsync()
// after that. A record added to the old history during that fsync() is in the new one. When it
// fails, the run ends with exit status 1 and the reason, the history was never marked dead and
// stays in use, and the new one is removed. Fails before the fix: the first fsync() of the records
// came when the history was dead.
func TestDhisexpireSyncBeforeDead(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name string
		args []string
		fail bool
	}{
		{"Install", []string{"-a"}, false},
		{"NoInstall", nil, false},
		{"SyncFails", []string{"-a"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist) // one record, the second one below
			st, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			run := &lateBackup{hold: t.TempDir()}
			env := []string{lockFaultEnv(so), "LATEBAK_HOLD=" + run.hold, "LATEBAK_AT=sync",
				"LATEBAK_SYNC=" + strconv.FormatInt(st.Size(), 10), "LATEBAK_SYNCFILE=" + hist + ".new"}
			if tc.fail {
				env = append(env, "LATEBAK_SYNCFAIL=1")
			}
			cmd, in, out, done := histCmd(t, s, env, "dhisexpire", append(tc.args, hist)...)
			in.Close()
			run.cmd, run.out, run.done = cmd, out, done
			if !run.held(t) {
				out, err := run.wait(t)
				t.Fatalf("dhisexpire did not sync the new history: %v\n%s", err, out)
			}
			if markedDead(t, hist) {
				t.Fatal("the history is marked dead before the records of the new one are synced")
			}
			second := addSecond()
			run.release(t)
			output, err := run.wait(t)
			if !tc.fail {
				if err != nil {
					t.Fatalf("dhisexpire: %v\n%s", err, output)
				}
				name := hist
				if len(tc.args) == 0 {
					name += ".new"
				}
				for _, id := range []string{"056789ab.0cdef012", second} {
					if _, found := histExp(t, s, name, id); !found {
						t.Errorf("%s is not in the new history", id)
					}
				}
				return
			}
			if got := lateExitStatus(t, err); got != 1 || !hasReason(output, "", syscall.EIO) {
				t.Errorf("exit status %d, want 1 and the error %q\n%s", got, syscall.EIO, output)
			}
			if strings.Contains(output, "latebak: marked dead") || markedDead(t, hist) {
				t.Errorf("the history was marked dead after the failed sync\n%s", output)
			}
			if fileExists(hist + ".new") {
				t.Errorf("%s.new left behind", hist)
			}
			if _, found := histExp(t, s, hist, second); !found {
				t.Errorf("%s is not in the history", second)
			}
		})
	}
}

// addRecord adds one record to the history hist and returns its hash.
func addRecord(t *testing.T, s *Site, hist string) string {
	t.Helper()
	_, in, out, done := histCmd(t, s, nil, "diload", hist)
	io.WriteString(in, dumpLine(0x56789ab, 0xcdef012))
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("diload %s: %v\n%s", hist, err, out.String())
	}
	return "056789ab.0cdef012"
}

// TestDhisexpireBackupNextToNew: a new history with the name of the backup and .new behind it, the
// name the unfinished backup had once, and a backup name that is a link to the history: a hard
// link, as a run leaves it that ended after its backup was made, or a symbolic one. dhisexpire -a puts the whole new history in
// place and keeps the old one as the backup, also with -m and the backup on the same or on
// another filesystem, and leaves no temporary file. Fails on main: without -m making the backup
// removed the new history, so the old one came back, and after the hard link one more link to the
// old history was left. With -m and another filesystem a first version of the late copy put an
// empty file in place.
func TestDhisexpireBackupNextToNew(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name  string
		copy  bool                       // -m
		other bool                       // the backup is on another filesystem
		link  func(string, string) error // makes the backup name a link to the history
	}{
		{"SameFilesystem", false, false, nil},
		{"SameFilesystemCopyMode", true, false, nil},
		{"OtherFilesystem", true, true, nil},
		{"BackupIsHardLink", false, false, os.Link},
		{"BackupIsHardLinkCopyMode", true, false, os.Link},
		{"BackupIsSymlink", false, false, os.Symlink},
		{"BackupIsSymlinkOtherFilesystem", true, true, os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			record := addRecord(t, s, hist)
			dir := filepath.Join(s.Dir, "other")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			keep := keepHistory(t, hist)
			bak := filepath.Join(dir, "dhistory")
			if tc.link != nil {
				if err := tc.link(hist, bak); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"-a", "-o", bak}
			var env []string
			if tc.copy {
				args = append(args, "-m")
			}
			if tc.other {
				env = []string{lockFaultEnv(so), "LATEBAK=" + bak}
			}
			newName := bak + ".new"
			if tc.link != nil {
				newName = hist + ".new"
			}
			_, in, buf, done := histCmd(t, s, env, "dhisexpire", append(args, hist, newName)...)
			in.Close()
			if err := <-done; err != nil {
				t.Errorf("dhisexpire: %v\n%s", err, buf.String())
			}
			wantNewHistory(t, hist, keep)
			if _, found := histExp(t, s, hist, record); !found {
				t.Errorf("the record is not in the history in use")
			}
			for _, name := range []string{newName, bak + ".new"} {
				if fileExists(name) {
					t.Errorf("%s left behind", name)
				}
			}
			if fi, err := os.Lstat(bak); err != nil || !fi.Mode().IsRegular() {
				t.Errorf("the backup is not a regular file (%v)", err)
			}
			wantWholeBackup(t, s, bak, keep, record, "")
		})
	}
}

// TestDhisexpireBackupOutputClosed: when nobody reads the output of dhisexpire -a -m, from the start
// or from the moment on when the history is marked dead, the run goes on: exit status 0 and a
// whole backup. Fails on main without a buffer for the output: SIGPIPE ended the run at the next line,
// and the history stayed marked dead. Fails with a buffer on a first version of the late copy,
// where SIGPIPE ended the run before the copy.
func TestDhisexpireBackupOutputClosed(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name, env string
		start     bool // closed from the start
	}{
		{"Buffered", "LATEBAK_UNBUFFERED=", false},
		{"Unbuffered", "LATEBAK_UNBUFFERED=1", false},
		{"UnbufferedFromStart", "LATEBAK_UNBUFFERED=1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			record := addRecord(t, s, hist)
			keep := keepHistory(t, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			run := &lateBackup{hold: t.TempDir()}
			cmd := exec.Command(filepath.Join(s.Bin, "dhisexpire"), "-a", "-m", "-o", bak, hist)
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "LATEBAK="+bak,
				"LATEBAK_HOLD="+run.hold, "LATEBAK_AT=dead", tc.env)
			cmd.Stdout = w
			if tc.start {
				r.Close()
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to mark the history dead", func() bool {
				return fileExists(filepath.Join(run.hold, "reached"))
			})
			if !tc.start {
				r.Close() // the few lines until now fit into the pipe
			}
			run.release(t)
			if err := cmd.Wait(); err != nil {
				t.Errorf("dhisexpire with a closed output pipe: %v, want exit status 0", err)
			}
			wantNewHistory(t, hist, keep)
			wantWholeBackup(t, s, bak, keep, record, "")
		})
	}
}

// TestDhisexpireBackupNameInUse: a backup that would replace the history, the new history or the
// temporary file of one of them, also through a symbolic link to its directory, is refused with exit status 1 before
// anything is done: the history stays in use as it was, and no new one is made. Fails on main:
// with -o and the name of the new history, or with dhistory.bak as the new history, dhisexpire -a
// exited 0 with the old history, marked dead, in place; with -m there was no backup.
func TestDhisexpireBackupNameInUse(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	record := addRecord(t, s, hist)
	before, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() { // a case that is not refused must not spoil the next one
		os.Remove(hist)
		if err := os.WriteFile(hist, before, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	linkDir := filepath.Join(s.Dir, "link-to-dir")
	if err := os.Symlink(".", linkDir); err != nil {
		t.Fatal(err)
	}
	rebuilt := filepath.Join(s.Dir, "rebuilt")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"NewHistory", []string{"-o", rebuilt, hist, rebuilt}},
		{"NewHistoryByDefault", []string{hist, hist + ".bak"}},
		{"HistoryItself", []string{"-o", hist, hist}},
		{"HistoryBySymlinkedDir", []string{"-o", filepath.Join(linkDir, "dhistory"), hist, rebuilt}},
		{"HistoryByRelativeName", []string{"-o", "dhistory", hist, rebuilt}},
		{"UnfinishedBackup", []string{"-o", rebuilt, hist, rebuilt + ".tmp"}},
	} {
		for _, mode := range []string{"", "-m"} {
			t.Run(tc.name+mode, func(t *testing.T) {
				args := append([]string{"-a"}, tc.args...)
				if mode != "" {
					args = append([]string{mode}, args...)
				}
				restore()
				out, err := s.TryRun("dhisexpire", args...)
				if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, "would replace") {
					t.Errorf("dhisexpire %v: exit status %d, want 1 and the reason\n%s", args, got, out)
				}
				now, err := os.ReadFile(hist)
				if err != nil || !bytes.Equal(now, before) {
					t.Errorf("the history has changed (%v)", err)
				}
				for _, name := range []string{rebuilt, rebuilt + ".tmp", hist + ".new", hist + ".bak", hist + ".tmp"} {
					if fileExists(name) {
						t.Errorf("%s was made", name)
						os.Remove(name)
					}
				}
			})
		}
	}
	// -m puts the copy of the new history at dhistory.tmp before it gets its name
	restore()
	old, err := os.Stat(hist)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.TryRun("dhisexpire", "-a", "-m", "-o", hist+".tmp", hist)
	if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, "would replace") {
		t.Errorf("dhisexpire -a -m -o dhistory.tmp: exit status %d, want 1 and the reason\n%s", got, out)
	}
	if now, err := os.Stat(hist); err != nil || !os.SameFile(old, now) {
		t.Errorf("another file is at the name of the history (%v)", err)
	}
	if _, found := histExp(t, s, hist, record); !found {
		t.Errorf("the record is not in the history any more")
	}
}

// TestDhisexpireNewHistoryGone: when the new history is not at its name any more before the switch
// (here its name is a symbolic link to the name of the unfinished backup, which cannot be seen as
// long as neither is there), dhisexpire -a -m ends with exit status 1 before it marks the history
// dead: it must not put another file, here an empty one, in place.
func TestDhisexpireNewHistoryGone(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	record := addRecord(t, s, hist)
	bak := filepath.Join(t.TempDir(), "dhistory.bak")
	name := filepath.Join(s.Dir, "rebuilt")
	if err := os.Symlink(bak+".tmp", name); err != nil {
		t.Fatal(err)
	}
	_, in, buf, done := histCmd(t, s, []string{lockFaultEnv(so), "LATEBAK=" + bak},
		"dhisexpire", "-a", "-m", "-o", bak, hist, name)
	in.Close()
	err := <-done
	out := buf.String()
	if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, "The new history was removed or replaced") {
		t.Errorf("exit status %d, want 1 and the reason\n%s", got, out)
	}
	if strings.Contains(out, "latebak: marked dead") || markedDead(t, hist) {
		t.Errorf("the history was marked dead\n%s", out)
	}
	if _, found := histExp(t, s, hist, record); !found {
		t.Errorf("the record is not in the history any more")
	}
}

// TestDhisexpireBackupCopyOverlap: a second dhisexpire -a -m with the same names, begun on the new
// history while the first one makes its backup, never touches the first one's file, and at the
// final name there is always a whole backup: an earlier one until the new one is complete. While
// the first one copies, or is about to rename its copy, the second ends with exit status 1 before
// the switch and leaves the history in use as it is; a SIGTERM to the first one afterwards ends it
// as usual. Only between the close of the complete copy, which drops the lock, and the next step
// of the first one can the second take the file for one that was left: the first one then ends
// with exit status 1, and the second makes its backup. A lock that fails with an error (EIO) ends
// the second run, too. Fails on a first version of the late
// copy: the second run began its own copy, and the first one, held at the rename, gave that
// unfinished file the final name.
func TestDhisexpireBackupCopyOverlap(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, tc := range []struct {
		name, at string
		term     bool // the first run gets a SIGTERM at the end
		wins     bool // the second run makes the backup
	}{
		{"Write", "write", false, false},
		{"WriteTERM", "write", true, false},
		{"Rename", "rename", false, false},
		{"RenameLockError", "rename", false, false},
		{"Close", "close", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			first := addRecord(t, s, hist)
			bak := filepath.Join(t.TempDir(), "dhistory.bak")
			const earlier = "an earlier backup"
			if err := os.WriteFile(bak, []byte(earlier), 0o644); err != nil {
				t.Fatal(err)
			}
			wantEarlier := func(when string) {
				t.Helper()
				if b, err := os.ReadFile(bak); err != nil || string(b) != earlier {
					t.Errorf("%s: %d bytes at the name of the backup (%v), want the earlier one", when, len(b), err)
				}
			}

			a := holdLateBackup(t, s, so, hist, bak, tc.at)
			firstOld, err := os.ReadFile(a.keep)
			if err != nil {
				t.Fatal(err)
			}
			wantNewHistory(t, hist, a.keep)
			wantEarlier("the first run is held")

			if tc.wins {
				b := holdLateBackup(t, s, so, hist, bak) // in the middle of its copy
				a.release(t)
				out, err := a.wait(t)
				if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, "another dhisexpire is writing it") {
					t.Errorf("the first dhisexpire: exit status %d, want 1 and the reason\n%s", got, out)
				}
				wantEarlier("the first run has ended")
				b.release(t)
				if out, err := b.wait(t); err != nil {
					t.Fatalf("the second dhisexpire: %v\n%s", err, out)
				}
				wantNewHistory(t, hist, b.keep)
				wantWholeBackup(t, s, bak, b.keep, first, "")
				return
			}

			inUse, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			lock, reason := "LATEBAK_LOCK=", "another dhisexpire is writing it"
			if tc.name == "RenameLockError" { // the second run cannot find out whether the file is locked
				lock, reason = "LATEBAK_LOCK=1", ""
			}
			b := startLateBackup(t, s, so, hist, bak, lock)
			if b.held(t) {
				t.Errorf("the second run has made the new history and begun its own copy")
				a.release(t)
				out, err := a.wait(t)
				t.Logf("the first run: %v\n%s", err, out)
				if c, err := os.ReadFile(bak); err != nil || string(c) != earlier && !bytes.Equal(c, firstOld) {
					t.Errorf("an unfinished backup has the final name (%d bytes, %v)", len(c), err)
				}
				b.release(t)
				b.wait(t)
				return
			}
			out, err := b.wait(t)
			if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, reason) ||
				reason == "" && !hasReason(out, bak+": ", syscall.EIO) {
				t.Errorf("the second dhisexpire: exit status %d, want 1 and the reason\n%s", got, out)
			}
			if now, err := os.Stat(hist); err != nil || !os.SameFile(inUse, now) || strings.Contains(out, "latebak: marked dead") {
				t.Errorf("the second run has marked the history dead or replaced it (%v)\n%s", err, out)
			}
			if fileExists(hist + ".new") {
				t.Errorf("%s.new left behind", hist)
			}
			if !fileExists(bak + ".tmp") {
				t.Errorf("the second run has removed the first one's file")
			}
			wantEarlier("the second run has ended")

			if tc.term {
				if err := a.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				out, err := a.wait(t)
				if got := lateExitStatus(t, err); got != 1 {
					t.Errorf("the first dhisexpire after a SIGTERM: exit status %d, want 1\n%s", got, out)
				}
				wantEarlier("the first run has ended")
				if fileExists(bak + ".tmp") {
					t.Errorf("%s.tmp left behind", bak)
				}
				return
			}
			a.release(t)
			if out, err := a.wait(t); err != nil {
				t.Fatalf("the first dhisexpire: %v\n%s", err, out)
			}
			if b, err := os.ReadFile(bak); err != nil || !bytes.Equal(b, firstOld) {
				t.Errorf("the backup (%d bytes, %v) is not the old history of the first run", len(b), err)
			}
			if fileExists(bak + ".tmp") {
				t.Errorf("%s.tmp left behind", bak)
			}
		})
	}
}

// TestDhisexpireBackupIsDirectory: a directory as the backup name, also with a backup on another
// filesystem, is refused with exit status 1 at the start: the rename at the end would fail, when
// the new history is in use already. So is one that cannot be looked at (EIO). Fails on a first
// version of the late copy.
func TestDhisexpireBackupIsDirectory(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	keep := keepHistory(t, hist)
	bak := filepath.Join(t.TempDir(), "save")
	if err := os.Mkdir(bak, 0o755); err != nil {
		t.Fatal(err)
	}
	fail := preloadShim(t, "statdirfail", statDirFailSource)
	for _, mode := range []string{"-a", "-am", "unknown"} {
		args := []string{"-a", "-o", bak, hist}
		if mode != "-a" {
			args = append([]string{"-m"}, args...)
		}
		reason := syscall.EISDIR
		env := []string{lockFaultEnv(so), "LATEBAK=" + bak}
		if mode == "unknown" {
			if glibcBefore(2, 33) {
				continue // it does not export lstat(): programs call __lxstat
			}
			reason = syscall.EIO
			env = []string{lockFaultEnv(so) + " " + fail, "LATEBAK=" + bak, "STATDIR=" + bak, "STATDIR_NTH=1"}
		}
		_, in, buf, done := histCmd(t, s, env, "dhisexpire", args...)
		in.Close()
		err := <-done
		out := buf.String()
		if got := lateExitStatus(t, err); got != 1 ||
			!hasReason(out, bak+": ", reason) {
			t.Errorf("dhisexpire %v: exit status %d, want 1 and the reason\n%s", args, got, out)
		}
		a, errA := os.Stat(hist)
		b, errB := os.Stat(keep)
		if errA != nil || errB != nil || !os.SameFile(a, b) || strings.Contains(out, "latebak: marked dead") {
			t.Errorf("dhisexpire %v: the old history is not in use as before (%v, %v)\n%s", args, errA, errB, out)
		}
		if fileExists(hist+".new") || fileExists(bak+".tmp") {
			t.Errorf("dhisexpire %v: a file was made", args)
		}
	}
}

// TestDhisexpireNewHistoryStat: when the new history cannot be looked at (EIO) right after it was
// made, dhisexpire -a ends with exit status 1 and names the error. The old history stays in use,
// and the new file is removed, so that the next run works. Fails on a first version, which went
// on, said that the new history had been replaced, and left the file.
func TestDhisexpireNewHistoryStat(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	so := preloadShim(t, "statdirfail", statDirFailSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	record := addRecord(t, s, hist)
	keep := keepHistory(t, hist)
	// the first stat() of the name is that of HistoryOpen(): there must be no such file yet
	_, in, buf, done := histCmd(t, s, []string{lockFaultEnv(so), "STATDIR=" + hist + ".new", "STATDIR_NTH=2"},
		"dhisexpire", "-a", hist)
	in.Close()
	err := <-done
	out := buf.String()
	if got := lateExitStatus(t, err); got != 1 || !hasReason(out, hist+".new: ", syscall.EIO) {
		t.Errorf("exit status %d, want 1 and the reason\n%s", got, out)
	}
	a, errA := os.Stat(hist)
	b, errB := os.Stat(keep)
	if errA != nil || errB != nil || !os.SameFile(a, b) || markedDead(t, hist) {
		t.Errorf("the old history is not in use as before (%v, %v)\n%s", errA, errB, out)
	}
	if fileExists(hist + ".new") {
		t.Errorf("%s.new left behind", hist)
	}
	s.Run(t, "dhisexpire", "-a", hist)
	wantNewHistory(t, hist, keep)
	if _, found := histExp(t, s, hist, record); !found {
		t.Errorf("the record is not in the history")
	}
}

// hasReason reports whether out has the text before and then the text of the error e. The C
// library and Go write it with other capitals, and musl and illumos have another text for EIO.
func hasReason(out, before string, e syscall.Errno) bool {
	out = strings.ToLower(out)
	before = strings.ToLower(before)
	return strings.Contains(out, before+strings.ToLower(e.Error())) ||
		e == syscall.EIO && (strings.Contains(out, before+"input/output error") || strings.Contains(out, before+"i/o error"))
}

// TestDhisexpireBackupNameUnknown: when the directory of a name cannot be looked at (EIO), dhisexpire
// cannot tell whether the backup and a history have the same name. It ends with exit status 1
// before it removes anything. Here the history has the name of the unfinished backup, and each of
// the calls that compare the names fails once: the history keeps its name and its content. Fails on
// a first version, which took the names for different ones and removed the history.
func TestDhisexpireBackupNameUnknown(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	late := preloadShim(t, "latebackup", lateBackupSource)
	so := preloadShim(t, "statdirfail", statDirFailSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	made := newHistory(t, s)
	record := addRecord(t, s, made)
	before, err := os.ReadFile(made)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Dir, "h")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "dhistory")
	hist := bak + ".tmp"
	for _, other := range []bool{false, true} {
		failed := 0
		for nth := 1; nth <= 5; nth++ {
			os.Remove(hist)
			if err := os.WriteFile(hist, before, 0o644); err != nil {
				t.Fatal(err)
			}
			old, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			env := []string{lockFaultEnv(so), "STATDIR=" + dir, "STATDIR_NTH=" + strconv.Itoa(nth)}
			if other {
				env[0] = lockFaultEnv(so) + " " + late
				env = append(env, "LATEBAK="+bak)
			}
			_, in, buf, done := histCmd(t, s, env, "dhisexpire", "-a", "-m", "-o", bak, hist)
			in.Close()
			err = <-done
			out := buf.String()
			if got := lateExitStatus(t, err); got != 1 {
				t.Errorf("stat %d of the directory fails: exit status %d, want 1\n%s", nth, got, out)
			}
			now, err := os.Stat(hist)
			if err != nil || !os.SameFile(old, now) {
				t.Fatalf("stat %d of the directory fails: the history has lost its name (%v)\n%s", nth, err, out)
			}
			if b, err := os.ReadFile(hist); err != nil || !bytes.Equal(b, before) {
				t.Errorf("stat %d of the directory fails: the history has changed (%v)\n%s", nth, err, out)
			}
			if strings.Contains(out, "statdir: failed") {
				failed++
				if !hasReason(out, "", syscall.EIO) {
					t.Errorf("stat %d of the directory fails: the output does not name the error\n%s", nth, out)
				}
			} else if !strings.Contains(out, "would replace") { // the names were compared
				t.Errorf("stat %d of the directory: no reason\n%s", nth, out)
			}
		}
		if failed < 4 {
			t.Errorf("only %d calls of stat() for the directory were made to fail, want at least 4", failed)
		}
	}
	if _, found := histExp(t, s, hist, record); !found {
		t.Errorf("the record is not in the history any more")
	}
}

// TestDhistorySaveOtherFilesystem (D-577): adm/biweekly.atrim with path_dhistory_save on another
// filesystem: exit status 0 and a whole backup there; when the copy fails, exit status 1, the
// trimmed history in use, and the server's active file is trimmed all the same.
func TestDhistorySaveOtherFilesystem(t *testing.T) {
	t.Run("Copied", func(t *testing.T) {
		save := otherFSDir(t, t.TempDir())
		s := NewSite(t, SiteOptions{Setup: withAdm(admSource(t)), Config: map[string]string{"path_dhistory_save": save}})
		id := s.Inject(t, "e2e.test", 1)[0]
		hist := filepath.Join(s.Dir, "dhistory")
		keep := keepHistory(t, hist)
		out := runAdm(t, s, "biweekly.atrim")
		for _, want := range []string{"copying the old one to " + save, "dhisexpire exit status 0"} {
			if !strings.Contains(out, want) {
				t.Errorf("biweekly.atrim: no %q\n%s", want, out)
			}
		}
		wantNewHistory(t, hist, keep)
		wantWholeBackup(t, s, filepath.Join(save, "dhistory.bak"), keep, id, "")
	})
	t.Run("Fails", func(t *testing.T) {
		so := preloadShim(t, "latebackup", lateBackupSource)
		save := t.TempDir()
		bak := filepath.Join(save, "dhistory.bak")
		s := NewSite(t, SiteOptions{Setup: withAdm(admSource(t)), Config: map[string]string{"path_dhistory_save": save}})
		id := s.Inject(t, "e2e.test", 1)[0]
		hist := filepath.Join(s.Dir, "dhistory")
		keep := keepHistory(t, hist)
		cmd := exec.Command(filepath.Join(s.Dir, "adm", "biweekly.atrim"))
		cmd.Dir = t.TempDir()
		cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "LATEBAK="+bak, "LATEBAK_ENOSPC=1")
		b, err := cmd.CombinedOutput()
		out := string(b)
		if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out, "dhisexpire exit status 1, dkp exit status 0") {
			t.Errorf("biweekly.atrim: exit status %d, want 1, and dkp's 0\n%s", got, out)
		}
		wantNewHistory(t, hist, keep)
		if fileExists(bak) || fileExists(bak+".tmp") {
			t.Errorf("a part of the backup is left in %s", save)
		}
		p := s.Peer(t)
		p.ExpectCmd(435, "IHAVE %s", id)
		p.ExpectCmd(205, "QUIT")
	})
}
