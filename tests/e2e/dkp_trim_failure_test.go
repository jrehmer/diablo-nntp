package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDKPTrimMissingFile(t *testing.T) {
	dkp := filepath.Join(bin(t), "dkp")
	db := filepath.Join(t.TempDir(), "missing.kp")
	if out, err := exec.Command(dkp, "-t", db).CombinedOutput(); err == nil {
		t.Errorf("dkp reported success for a missing database: %s", out)
	}
}

// TestDKPOpenFails (D-660): "dkp -w" and "dkp -w -x" for a file that cannot be opened say so and
// end with status 1. A lookup (-r) says the same and ends with 0, as before.
func TestDKPOpenFails(t *testing.T) {
	dkp := filepath.Join(bin(t), "dkp")
	db := filepath.Join(t.TempDir(), "missing", "dactive.kp")
	for _, c := range []struct {
		want int
		args []string
	}{
		{1, []string{"-w", db, "a.new", "NB=0000000001"}},
		{1, []string{"-w", "-x", db, "a.new"}},
		{0, []string{"-r", db, "a.new"}},
	} {
		cmd := exec.Command(dkp, c.args...)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if got := cmd.ProcessState.ExitCode(); got != c.want || !strings.Contains(string(out), "Unable to open KPDB "+db) {
			t.Errorf("dkp %s: exit status %d, %q, want %d and the message", strings.Join(c.args, " "), got, out, c.want)
		}
	}
}

// An installation failure must leave the original database untouched and be
// reported, rather than silently sorting the old file and returning success.
func TestDKPTrimRenameFailure(t *testing.T) {
	testDKPTrimFailure(t, `#include <errno.h>
int rename(const char *a, const char *b) {
    (void)a; (void)b; errno = EIO; return -1;
}
`)
}

// Fail a read after the first buffered chunk. The trim must not install the
// partial copy even when its temporary-file writes all succeeded. The input
// stream dkp gets from fdopen() is replaced by one whose second read fails, so
// the injection does not depend on which stdio call dkp reads with.
func TestDKPTrimReadFailure(t *testing.T) {
	testDKPTrimFailure(t, `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdio.h>
#include <sys/types.h>
#include <unistd.h>
static ssize_t rd(void *c, void *buf, size_t n) {
    static int calls;
    if (calls++ > 0) { errno = EIO; return -1; }
    return read((int)(long)c, buf, n < 512 ? n : 512);
}
static int cl(void *c) { return close((int)(long)c); }
#if defined(__NetBSD__)
/* NetBSD has funopen2() for fopencookie() */
#define COOKIE_OPEN(fd, mode) funopen2((void *)(long)(fd), rd, NULL, NULL, NULL, cl)
#else
static ssize_t rd_c(void *c, char *buf, size_t n) { return rd(c, buf, n); }
static FILE *cookie_open(int fd, const char *mode) {
    cookie_io_functions_t io = { rd_c, NULL, NULL, cl };
    return fopencookie((void *)(long)fd, mode, io);
}
#define COOKIE_OPEN(fd, mode) cookie_open(fd, mode)
#endif
FILE *fdopen(int fd, const char *mode) {
    static FILE *(*real_fdopen)(int, const char *);
    if (!real_fdopen) real_fdopen = (FILE *(*)(int, const char *))dlsym(RTLD_NEXT, "fdopen");
    if (mode[0] == 'r') {
        return COOKIE_OPEN(fd, mode);
    }
    return real_fdopen(fd, mode);
}
`)
}

func TestDKPTrimCloseFailure(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/proc/self/fd"); err != nil {
			t.Skip("the close fault injector needs /proc/self/fd")
		}
	}
	testDKPTrimFailure(t, `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
/*FDPATH*/
int fclose(FILE *stream) {
    static int (*real_fclose)(FILE *);
    char path[4096];
    int fail, r;
    if (!real_fclose) real_fclose = dlsym(RTLD_NEXT, "fclose");
    fdpath(fileno(stream), path, sizeof(path));
    fail = strstr(path, "active.kp.tmp") != NULL;
    r = real_fclose(stream);
    if (fail) { errno = EIO; return EOF; }
    return r;
}
`)
}

// The look at the temporary file, for its group, fails with EIO: the file is not trimmed.
func TestDKPTrimStatFailure(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes fstat(), which glibc before 2.33 does not export")
	}
	out := testDKPTrimFailure(t, `#define _GNU_SOURCE
#if defined(__NetBSD__)
#define REAL_FSTAT "__fstat50"	/* <sys/stat.h> renames fstat() to this */
#else
#define REAL_FSTAT "fstat"
#endif
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
/*FDPATH*/
#define SHIM(NAME, REAL, ST)							\
int										\
NAME(int fd, struct ST *st)							\
{										\
    char path[4096];								\
    fdpath(fd, path, sizeof(path));						\
    if (strstr(path, "active.kp.tmp") != NULL) { errno = EIO; return -1; }	\
    return ((int (*)(int, struct ST *))dlsym(RTLD_NEXT, REAL))(fd, st);		\
}
SHIM(fstat, REAL_FSTAT, stat)
#ifdef __GLIBC__	/* the name it has with _FILE_OFFSET_BITS=64 */
SHIM(fstat64, "fstat64", stat64)
#endif
`)
	if !strings.Contains(out, "Unable to set the group of ") || !strings.Contains(out, "/active.kp.tmp") {
		t.Errorf("no message about the group: %q", out)
	}
}

// testDKPTrimFailure trims with the fault injector and returns the output of dkp.
func testDKPTrimFailure(t *testing.T, source string) string {
	t.Helper()
	if !preloadHost(false) {
		t.Skip("the local fault injector uses LD_PRELOAD on Linux, FreeBSD and NetBSD")
	}
	source = withFdPath(source)
	cc := wmCC(t)
	dir := t.TempDir()
	c := filepath.Join(dir, "failrename.c")
	so := filepath.Join(dir, "failrename.so")
	if err := os.WriteFile(c, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, append([]string{"-shared", "-fPIC", "-o", so, c}, shimLibs()...)...).CombinedOutput(); err != nil {
		t.Fatalf("build fault injector: %v\n%s", err, out)
	}
	dkp := filepath.Join(bin(t), "dkp")
	db := filepath.Join(dir, "active.kp")
	if out, err := exec.Command(dkp, "-w", db, "kept", "x="+strings.Repeat("v", 20000)).CombinedOutput(); err != nil {
		t.Fatalf("create database: %v\n%s", err, out)
	}
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(dkp, "-t", db)
	cmd.Env = append(os.Environ(), "LD_PRELOAD="+so)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Errorf("dkp reported success after injected failure: %s", out)
	}
	after, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("original database changed after failed installation")
	}
	leftovers, err := filepath.Glob(db + ".tmp*")
	if err != nil || len(leftovers) != 0 {
		t.Errorf("temporary files left after failure: %q (%v)", leftovers, err)
	}
	return string(out)
}
