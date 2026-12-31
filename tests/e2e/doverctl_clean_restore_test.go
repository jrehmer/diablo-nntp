package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// restoreHoldSource holds dreaderd while it unpacks a compressed overview data file: once in
// all processes, right after the mkstemp() of the .over-restore file, before its fsync() or
// before its link() (RESTORE_AT). It makes the file RESTORE_HELD and waits (at most 60 s) until
// RESTORE_GO exists. With RESTORE_REUSE the first two of these files are removed as soon as they
// are made, as clean does it, and there is a new file of the same name, as of another restore.
// With RESTORE_FAULT=lock the lock of the first such file fails with ENOLCK, with fstat its fstat()
// with EIO.
// In doverctl it moves the file RESTORE_NEW to the name RESTORE_OLD when RESTORE_OLD, already
// open, is about to be locked: another clean has removed the old file, and a new restore has its name.
// Without RESTORE_NEW the lstat() of the file fails with EIO from then on.
const restoreHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

typedef int (*fcntl_fn)(int, int, ...);

static int restore_fd = -1;
static int reused;
static int old_locked;

static void
hold(const char *at)
{
    const char *want = getenv("RESTORE_AT");
    const char *held = getenv("RESTORE_HELD");
    const char *go = getenv("RESTORE_GO");
    int fd, i;

    if (want == NULL || held == NULL || go == NULL || strcmp(at, want) != 0 ||
	(fd = open(held, O_WRONLY | O_CREAT | O_EXCL, 0600)) < 0)
	return;
    close(fd);
    for (i = 0; i < 12000 && access(go, F_OK) != 0; ++i)
	usleep(5000);
}

static int
made(const char *name, char *path)
{
    int (*real)(char *) = (int (*)(char *))dlsym(RTLD_NEXT, name);
    int fd = real(path);

    if (fd >= 0 && strstr(path, "/.over-restore.") != NULL) {
	restore_fd = fd;
	if (getenv("RESTORE_REUSE") != NULL && reused++ < 2) {
	    unlink(path);
	    close(open(path, O_WRONLY | O_CREAT | O_EXCL, 0600));
	}
	hold("mkstemp");
    }
    return fd;
}

int
mkstemp(char *path)
{
    return made("mkstemp", path);
}

#if defined(__GLIBC__)
int
mkstemp64(char *path)
{
    return made("mkstemp64", path);
}
#endif

int
fsync(int fd)
{
    int (*real)(int) = (int (*)(int))dlsym(RTLD_NEXT, "fsync");

    if (fd >= 0 && fd == restore_fd)
	hold("fsync");
    return real(fd);
}

int
link(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "link");

    if (strstr(from, "/.over-restore.") != NULL)
	hold("link");
    return real(from, to);
}

static int
fault(const char *what)
{
    const char *want = getenv("RESTORE_FAULT");

    return want != NULL && strcmp(what, want) == 0;
}

static int
lockcall(const char *name, int fd, int cmd, va_list va)
{
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);
    const char *old = getenv("RESTORE_OLD");
    const char *new = getenv("RESTORE_NEW");
    struct stat a, b;

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    switch (cmd) {
    case F_GETFD:
    case F_GETFL:
	return real(fd, cmd);
    case F_DUPFD:
    case F_DUPFD_CLOEXEC:
    case F_SETFD:
    case F_SETFL:
	return real(fd, cmd, va_arg(va, int));
    }
    if (cmd == F_SETLKW && fd == restore_fd && fault("lock")) {
	restore_fd = -1;
	errno = ENOLCK;
	return -1;
    }
    if (old != NULL && cmd == F_SETLK && fstat(fd, &a) == 0 &&
	stat(old, &b) == 0 && a.st_dev == b.st_dev && a.st_ino == b.st_ino) {
	if (new != NULL)
	    rename(new, old);
	else
	    old_locked = 1;
    }
    return real(fd, cmd, va_arg(va, struct flock *));
}

int
fcntl(int fd, int cmd, ...)
{
    va_list va;
    int r;

    va_start(va, cmd);
    r = lockcall("fcntl", fd, cmd, va);
    va_end(va);
    return r;
}

int
fcntl64(int fd, int cmd, ...)
{
    va_list va;
    int r;

    va_start(va, cmd);
    r = lockcall("fcntl64", fd, cmd, va);
    va_end(va);
    return r;
}

static int
statfails(int fd, const char *path)
{
    if (path != NULL ? !old_locked || strstr(path, ".over-restore.") == NULL :
	fd < 0 || fd != restore_fd || !fault("fstat"))
	return 0;
    restore_fd = -1;
    errno = EIO;
    return 1;
}

#define REAL(sym, ...) ((int (*)(__VA_ARGS__))dlsym(RTLD_NEXT, sym))
#define STATS(f, fsym, l, lsym, buf) \
int f(int fd, struct buf *st) \
{ return statfails(fd, NULL) ? -1 : REAL(fsym, int, struct buf *)(fd, st); } \
int l(const char *path, struct buf *st) \
{ return statfails(-1, path) ? -1 : REAL(lsym, const char *, struct buf *)(path, st); }

#ifdef __NetBSD__	/* its header renames the two; the plain names are the old ABI */
STATS(fstat, "__fstat50", lstat, "__lstat50", stat)
#else
STATS(fstat, "fstat", lstat, "lstat", stat)
#endif
#ifdef __GLIBC__	/* with _FILE_OFFSET_BITS=64, and before glibc 2.33 */
STATS(fstat64, "fstat64", lstat64, "lstat64", stat64)
int
__fxstat64(int ver, int fd, struct stat64 *st)
{
    return statfails(fd, NULL) ? -1 : REAL("__fxstat64", int, int, struct stat64 *)(ver, fd, st);
}
int
__lxstat64(int ver, const char *path, struct stat64 *st)
{
    return statfails(-1, path) ? -1 : REAL("__lxstat64", int, const char *, struct stat64 *)(ver, path, st);
}
#endif
`

// TestDoverctlCleanKeepsRestoreFile (D-592): e2e.test holds the articles 100 to 111 without 102,
// four per data file, and dexpireover -z has compressed d.100. The late article 102 makes
// dreaderd unpack that file into .over-restore.XXXXXX. A preloaded library holds it there while
// doverctl clean runs: before the new file is synced, before it gets its plain name, and right
// after it was made, when it is not locked yet. An abandoned .over-restore file is beside it.
// Expected: clean exits 0, removes the abandoned file and leaves the locked one alone. One that
// is not locked yet goes too, and dreaderd makes a new one. The feed gets 235, OVER lists all
// twelve articles, and no .over-restore file and no .gz file is left.
// In the case reuse two files have gone before dreaderd could lock them, and other files have
// their names. Expected: dreaderd leaves those alone, and the third try takes the article.
// In reuse-lock and reuse-fstat the first file has gone in the same way, and its lock or the
// fstat() after it fails. Expected: the feed gets 400, general.log has the error, and the other
// file is still there.
func TestDoverctlCleanKeepsRestoreFile(t *testing.T) {
	so := preloadShim(t, "restorehold", restoreHoldSource)
	for _, at := range []string{"fsync", "link", "mkstemp", "reuse", "reuse-lock", "reuse-fstat"} {
		t.Run(at, func(t *testing.T) {
			s, dir, ids := cleanLateSite(t, "*:x30:e4:F1:Z1\n", 100, 101, 103, 104, 105, 106, 107, 108, 109, 110, 111)
			s.Proc.Stop()
			data := filepath.Join(dir, "d.100.e2e.test")
			old := time.Now().Add(-24 * time.Hour)
			if err := os.Chtimes(data, old, old); err != nil {
				t.Fatal(err)
			}
			if out := s.Run(t, "dexpireover", "-y", "-z", "-v"); !hfxExists(data+".gz") || hfxExists(data) {
				t.Fatalf("setup: %s was not compressed:\n%s", data, out)
			}
			abandoned := filepath.Join(dir, ".over-restore.abcdef")
			writeOver(t, abandoned, []byte("abandoned"))

			gates := t.TempDir()
			held, resume := filepath.Join(gates, "held"), filepath.Join(gates, "go")
			defer os.WriteFile(resume, nil, 0o600)
			env := s.Env
			s.Env = append(slices.Clone(env), lockFaultEnv(so), "RESTORE_HELD="+held, "RESTORE_GO="+resume)
			want := 2 // the abandoned file and the one of dreaderd
			fault, fails := strings.CutPrefix(at, "reuse-")
			if fails { // the abandoned file and the one with the name of dreaderd's
				s.Env = append(s.Env, "RESTORE_REUSE=1", "RESTORE_FAULT="+fault)
			} else if at == "reuse" {
				s.Env = append(s.Env, "RESTORE_AT=fsync", "RESTORE_REUSE=1")
				want = 4
			} else {
				s.Env = append(s.Env, "RESTORE_AT="+at)
			}
			restartReader(t, s)
			s.Env = env

			ids[102] = msgID(t)
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", ids[102])
			p.MustSend(client.Stuff(overviewLateXref(ids[102], "e2e.test", 102)))
			if fails {
				p.ExpectStatus(400, "IHAVE "+ids[102])
			} else if !waitMarker(held, testkit.Deadline()) {
				t.Fatal("dreaderd was not held while it unpacked the data file")
			}
			restores := func() (n int) {
				for _, f := range filesBelow(t, dir) {
					if strings.HasPrefix(f, ".over-restore.") {
						n++
					}
				}
				return n
			}
			if n := restores(); n != want {
				t.Errorf("%d .over-restore files before clean, want %d", n, want)
			}
			if fails {
				why := regexp.MustCompile(`Unable to open/create .*/d\.100\.e2e\.test: ` +
					map[string]string{"lock": ".*locks available", "fstat": "(Input/output|I/O) error"}[fault])
				testkit.WaitFor(t, testkit.Deadline(), "the error in general.log", func() bool {
					return why.MatchString(generalLog(s))
				})
				return
			}
			out, err := s.TryRun("doverctl", "-v", "clean")
			if err != nil {
				t.Errorf("doverctl clean: %v\n%s", err, out)
			}
			if hfxExists(abandoned) {
				t.Errorf("clean kept the abandoned file:\n%s", out)
			}
			// only the file that dreaderd has locked stays
			want = 1
			if at == "mkstemp" {
				want = 0
			}
			if n := restores(); n != want {
				t.Errorf("%d .over-restore files after clean, want %d:\n%s", n, want, out)
			}
			if err := os.WriteFile(resume, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			p.ExpectStatus(235, "IHAVE "+ids[102])

			line, over := overviewLateOver(t, s, "e2e.test", 100, 111)
			for n, id := range ids {
				if over[n] != id {
					t.Errorf("OVER does not list article %d: %q %v", n, line, over)
				}
			}
			for _, f := range filesBelow(t, dir) {
				if strings.HasPrefix(f, ".over-restore.") || strings.HasSuffix(f, ".gz") {
					t.Errorf("%s is left after the article was taken", f)
				}
			}
		})
	}
}

// TestDoverctlCleanTopRestore (D-639): clean recognizes restore temporaries at the
// top of a hierarchy group home, honoring the file's lock and the dry-run flag.
func TestDoverctlCleanTopRestore(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full", "crc"} {
		t.Run(layout, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": layout})
			abandoned := filepath.Join(home, ".over-restore.abcdef")
			writeOver(t, abandoned, []byte("abandoned"))
			checkExists := func(path, out string) {
				t.Helper()
				if _, err := os.Lstat(path); err != nil {
					t.Errorf("clean did not keep %s: %v\n%s", path, err, out)
				}
			}
			checkGone := func(path, out string) {
				t.Helper()
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("clean did not remove %s: %v\n%s", path, err, out)
				}
			}
			if layout == "crc" {
				out := s.Run(t, "doverctl", "-v", "clean")
				checkExists(abandoned, out)
				return
			}

			locked := filepath.Join(home, ".over-restore.Ab1._d")
			writeOver(t, locked, []byte("in use"))
			f, err := os.OpenFile(locked, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
			if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
				t.Fatal(err)
			}

			nearMisses := []string{".over-restore.backups", ".over-restore.abcde", ".over-restore.ab-cde"}
			for _, name := range nearMisses {
				writeOver(t, filepath.Join(home, name), []byte("unrelated"))
			}
			target := filepath.Join(t.TempDir(), "target")
			writeOver(t, target, []byte("unrelated"))
			link := filepath.Join(home, ".over-restore.SyM123")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}

			out := s.Run(t, "doverctl", "-v", "-n", "clean")
			if !strings.Contains(out, "Deleting old temp file: "+abandoned) {
				t.Errorf("dry run did not report the abandoned restore file:\n%s", out)
			}
			if !strings.Contains(out, "Temporary files in use, keeping "+locked) ||
				strings.Contains(out, "Deleting old temp file: "+locked) {
				t.Errorf("dry run must report the locked restore file only as kept:\n%s", out)
			}
			checkExists(abandoned, out)
			checkExists(locked, out)

			out = s.Run(t, "doverctl", "-v", "clean")
			checkGone(abandoned, out)
			checkExists(locked, out)
			if !strings.Contains(out, "Temporary files in use, keeping "+locked) {
				t.Errorf("clean did not report keeping the locked restore file:\n%s", out)
			}

			lk.Type = syscall.F_UNLCK
			if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
				t.Fatal(err)
			}
			out = s.Run(t, "doverctl", "-v", "clean")
			checkGone(locked, out)
			for _, name := range nearMisses {
				checkExists(filepath.Join(home, name), out)
			}
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("clean changed the restore-named symlink: target %q, err %v\n%s", got, err, out)
			}
			if data, err := os.ReadFile(target); err != nil || string(data) != "unrelated" {
				t.Errorf("clean changed the symlink target: data %q, err %v\n%s", data, err, out)
			}
		})
	}
}

// TestDoverctlCleanRestoreNameReused (D-592): clean has opened an abandoned .over-restore file.
// Before it locks the file, a preloaded library puts another file at that name, which the test
// holds locked as dreaderd does. Expected: clean exits 0 and the new file is still there.
func TestDoverctlCleanRestoreNameReused(t *testing.T) {
	so := preloadShim(t, "restorehold", restoreHoldSource)
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	name := filepath.Join(home, "e2e", ".over-restore.abcdef")
	other := filepath.Join(home, "restore.new")
	writeOver(t, name, []byte("abandoned"))
	writeOver(t, other, []byte("another restore"))
	f, err := os.OpenFile(other, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
	s.Env = append(s.Env, lockFaultEnv(so), "RESTORE_OLD="+name, "RESTORE_NEW="+other)
	out, err := s.TryRun("doverctl", "-v", "clean")
	if err != nil {
		t.Errorf("doverctl clean: %v\n%s", err, out)
	}
	want, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(name); err != nil || !os.SameFile(got, want) {
		t.Errorf("the file of the other restore is not at its name after clean: %v\n%s", err, out)
	}
}

// TestDoverctlCleanRestoreCheckError (D-592): clean has locked an abandoned .over-restore file, and
// the lstat() of its name fails with EIO from a preloaded library. Expected: clean (without -v) says
// so, exits 1 and keeps the file.
func TestDoverctlCleanRestoreCheckError(t *testing.T) {
	so := preloadShim(t, "restorehold", restoreHoldSource)
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	name := filepath.Join(home, "e2e", ".over-restore.abcdef")
	writeOver(t, name, []byte("abandoned"))
	s.Env = append(s.Env, lockFaultEnv(so), "RESTORE_OLD="+name)
	out, err := s.TryRun("doverctl", "clean")
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		t.Errorf("doverctl clean: %v, want exit status 1", err)
	}
	if !strings.Contains(out, "Unable to check ") || !strings.Contains(out, "e2e/.over-restore.abcdef, keeping it: ") ||
		!strings.Contains(out, "1 file operations failed") {
		t.Errorf("clean does not report the error:\n%s", out)
	}
	if !hfxExists(name) {
		t.Errorf("clean removed the file:\n%s", out)
	}
}
