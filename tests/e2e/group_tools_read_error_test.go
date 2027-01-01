package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// unreadableDir opens a directory where read(2) of one fails, to give a program an input
// that cannot be read; elsewhere the test is skipped.
func unreadableDir(t *testing.T, dir string) *os.File {
	t.Helper()
	if _, err := os.ReadFile(dir); err == nil {
		t.Skip("read(2) of a directory does not fail on this platform")
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// TestDsyncgroupsFileReadError (D-351): a -G file that cannot be read gave status 0 and no
// line without -D. Now it says so and exits 1, also with -z. A whole file without the "."
// line is used as before without -D.
func TestDsyncgroupsFileReadError(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	unreadableDir(t, s.Dir)
	for _, extra := range [][]string{nil, {"-z"}} {
		out, err := s.TryRun("dsyncgroups", append([]string{"-G", s.Dir, "-g"}, extra...)...)
		if got := exitCode(t, out, err); got != 1 {
			t.Errorf("%q: exit status %d, want 1\n%s", extra, got, out)
		}
		if !strings.Contains(out, "-G file "+s.Dir+": read error (") || strings.Contains(out, "(-D)") {
			t.Errorf("%q: want a read error line:\n%s", extra, out)
		}
	}
	s.WriteFile(t, "list.txt", "e2e.made 10 1 y\n")
	out := s.Run(t, "dsyncgroups", "-G", filepath.Join(s.Dir, "list.txt"), "-g")
	if kpFields(t, s, "e2e.made") == nil {
		t.Errorf("the group of a file without a \".\" line was not made:\n%s", out)
	}
}

// TestDgrpctlMasscancelReadError (D-351): a standard input that cannot be read was taken as
// an empty one, status 0. Now it is 1; an empty input is still 0.
func TestDgrpctlMasscancelReadError(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	f := unreadableDir(t, s.Dir)
	cmd := exec.Command(filepath.Join(s.Bin, "dgrpctl"), "masscancel", "e2e.test")
	cmd.Dir, cmd.Env, cmd.Stdin = s.Dir, append(os.Environ(), s.Env...), f
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	if got := exitCode(t, b.String(), err); got != 1 ||
		!strings.Contains(b.String(), ">> masscancel: cannot read standard input: ") {
		t.Errorf("exit status %d, want 1 and a \"cannot read\" line:\n%s", got, b.String())
	}
	out, err := runWith(t, s, "", nil, "dgrpctl", "masscancel", "e2e.test")
	if got := exitCode(t, out, err); got != 0 || out != "" {
		t.Errorf("empty input: exit status %d\n%s", got, out)
	}
}

// TestDgrpctlOverviewReadError (D-351): dgrpctl masscancel took an over file whose header it
// could not read for a bad one and re-initialized it: the overview of the group was lost.
// Now the file is unchanged and the status is 1: when each read fails, and when one fails and
// the next gives 10 bytes only, or when after those 10 bytes the file seems to end although
// it holds a whole header. When the read after the 10 bytes gives the rest of the header, the
// cancel is done, status 0. An empty over file and one shorter than a header are made anew as
// before.
func TestDgrpctlOverviewReadError(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("the fault shim needs the path of a descriptor")
	}
	for name, env := range map[string][]string{
		"error":              nil,
		"short read":         {"READFAIL_SHORT=1"},
		"short read, rest":   {"READFAIL_SHORT=1", "READFAIL_ONCE=1"},
		"short read, no end": {"READFAIL_SHORT=1", "READFAIL_EOF=1"},
	} {
		t.Run(name, func(t *testing.T) {
			so := preloadShim(t, "readfail", readFailSource)
			s, id, over := overReaderSite(t)
			before, err := os.ReadFile(over)
			if err != nil {
				t.Fatal(err)
			}
			mark := filepath.Join(s.Dir, "readfail.mark")
			out, err := runWith(t, s, id+"\n", append([]string{"LD_PRELOAD=" + so,
				"READFAIL_PATH=/" + filepath.Base(over), "READFAIL_CALL=1", "READFAIL_MARK=" + mark}, env...),
				"dgrpctl", "masscancel", "e2e.test")
			if b, e := os.ReadFile(mark); e != nil || (env != nil) != strings.Contains(string(b), "short read") {
				t.Fatalf("the reads did not fail as wanted: %q\n%s", b, out)
			}
			if slices.Contains(env, "READFAIL_ONCE=1") {
				after, _ := os.ReadFile(over)
				if got := exitCode(t, out, err); got != 0 || !strings.Contains(out, ">> cancelled") ||
					len(after) != len(before) || bytes.Equal(before, after) {
					t.Errorf("exit status %d, %d bytes, were %d; want 0 and the cancel done:\n%s",
						got, len(after), len(before), out)
				}
				return
			}
			if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, "e2e.test: overview read failed: ") {
				t.Errorf("exit status %d, want 1 and \"overview read failed\":\n%s", got, out)
			}
			if after, _ := os.ReadFile(over); !bytes.Equal(before, after) {
				t.Errorf("%s changed (%d bytes, were %d):\n%s", over, len(after), len(before), out)
			}
		})
	}
	for name, content := range map[string]string{"empty file": "", "10 bytes": "0123456789"} {
		t.Run(name, func(t *testing.T) {
			s, _, over := overReaderSite(t)
			if err := os.WriteFile(over, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := runWith(t, s, "", nil, "dgrpctl", "masscancel", "e2e.test")
			if got := exitCode(t, out, err); got != 0 {
				t.Errorf("exit status %d, want 0\n%s", got, out)
			}
			if st, err := os.Stat(over); err != nil || st.Size() < 1000 {
				t.Errorf("the over file was not made anew: %v %v\n%s", st, err, out)
			}
		})
	}
}

// writeFailSource is an LD_PRELOAD shim: write() to a descriptor whose path ends in
// WRITEFAIL_PATH fails with EIO.
const writeFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
ssize_t
write(int fd, const void *buf, size_t len)
{
    static ssize_t (*real)(int, const void *, size_t);
    const char *suffix = getenv("WRITEFAIL_PATH");
    char path[4096];
    size_t n, m;

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (suffix != NULL) {
	fdpath(fd, path, sizeof(path));
	n = strlen(path);
	m = strlen(suffix);
	if (n >= m && strcmp(path + n - m, suffix) == 0) {
	    errno = EIO;
	    return -1;
	}
    }
    return real(fd, buf, len);
}
`

// TestDgrpctlMasscancelWriteError (D-351): when the write of the cancel failed, masscancel
// printed the error and "cancelled" as well. Now only the error, status 1.
func TestDgrpctlMasscancelWriteError(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("the fault shim needs the path of a descriptor")
	}
	so := preloadShim(t, "writefail", writeFailSource)
	s, id, over := overReaderSite(t)
	out, err := runWith(t, s, id+"\n", []string{"LD_PRELOAD=" + so, "WRITEFAIL_PATH=/" + filepath.Base(over)},
		"dgrpctl", "masscancel", "e2e.test")
	if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, ">> masscancel: overview write failed: ") ||
		strings.Contains(out, ">> cancelled") {
		t.Errorf("exit status %d, want 1, the error and no \"cancelled\":\n%s", got, out)
	}
}

// failOnceSource is an LD_PRELOAD shim for stdio: fopen() of the file FAILONCE_FILE gives a
// stream whose read at offset FAILONCE_AT fails once with EIO, and goes on after that.
const failOnceSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

static long pos;
static int failed;

static long
readsome(void *cookie, char *buf, size_t len)
{
    long at = atol(getenv("FAILONCE_AT"));
    long r;

    if (!failed) {
	if (pos == at) {
	    failed = 1;
	    if (write(2, "failonce\n", 9) != 9)
		abort();
	    errno = EIO;
	    return -1;
	}
	if ((long)len > at - pos)
	    len = at - pos;
    }
    if ((r = read((int)(intptr_t)cookie, buf, len)) > 0)
	pos += r;
    return r;
}

static int
done(void *cookie)
{
    return close((int)(intptr_t)cookie);
}

#ifdef __linux__
static ssize_t rd(void *c, char *buf, size_t len) { return readsome(c, buf, len); }
#else
static int rd(void *c, char *buf, int len) { return readsome(c, buf, len); }
#endif

static FILE *
opened(const char *path, const char *mode, const char *name)
{
    const char *file = getenv("FAILONCE_FILE");
    FILE *(*real)(const char *, const char *);
    int fd;

    if (file != NULL && strcmp(path, file) == 0 && (fd = open(path, O_RDONLY)) >= 0) {
#ifdef __linux__
	cookie_io_functions_t io = { rd, NULL, NULL, done };

	return fopencookie((void *)(intptr_t)fd, "r", io);
#else
	return funopen((void *)(intptr_t)fd, rd, NULL, NULL, done);
#endif
    }
    real = (FILE *(*)(const char *, const char *))dlsym(RTLD_NEXT, name);
    return real(path, mode);
}

FILE *
fopen(const char *path, const char *mode)
{
    return opened(path, mode, "fopen");
}

#ifdef __linux__
FILE *
fopen64(const char *path, const char *mode)
{
    return opened(path, mode, "fopen64");
}
#endif
`

// TestDsyncgroupsLongLineReadError (D-351): a read error while the rest of an overlong line
// was thrown away did not end the file: when reads went on, the rest of that line was taken
// for a line of its own and its first word made a group.
func TestDsyncgroupsLongLineReadError(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "freebsd" {
		t.Skip("the fault shim needs fopencookie() or funopen()")
	}
	so := preloadShim(t, "failonce", failOnceSource)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.local"}, NoStart: true})
	head := "e2e.ok 10 1 y\n" + "e2e.long 10 1 " + strings.Repeat("y", 5000) + " "
	s.WriteFile(t, "list.txt", head+"e2e.tail 10 1 y\n.\n")
	list := filepath.Join(s.Dir, "list.txt")
	out, err := runWith(t, s, "", []string{"LD_PRELOAD=" + so, "FAILONCE_FILE=" + list,
		"FAILONCE_AT=" + strconv.Itoa(len(head))}, "dsyncgroups", "-G", list, "-g", "-D")
	if !strings.Contains(out, "failonce\n") {
		t.Fatalf("no read failed:\n%s", out)
	}
	if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, "read error (") {
		t.Errorf("exit status %d, want 1 and a read error line:\n%s", got, out)
	}
	if kpFields(t, s, "e2e.tail") != nil {
		t.Errorf("the rest of the long line was made a group:\n%s", out)
	}
	if kpFields(t, s, "e2e.ok") == nil || kpFields(t, s, "e2e.local") == nil {
		t.Errorf("e2e.ok not made or e2e.local deleted:\n%s", out)
	}
}
