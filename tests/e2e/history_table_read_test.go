package e2e

import (
	"io"
	"path/filepath"
	"testing"
)

// shortReadSource is an LD_PRELOAD shim: read() and pread() give at most 300000 bytes and mark
// each call that wanted more, as Linux does above 0x7ffff000 bytes.
// SHORT_RECORD cuts a pread at the given record offset in half.
const shortReadSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*MARK*/
static size_t
cut(size_t len, off_t off)
{
    const char *at = getenv("SHORT_RECORD");
    if (at && off == atoll(at) && (len == 28 || len == 32)) {
	shim_mark("short record");
	return len / 2;
    }
    if (len <= 300000)
	return len;
    shim_mark("short");
    return 300000;
}

ssize_t
read(int fd, void *buf, size_t len)
{
    ssize_t (*real)(int, void *, size_t) = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");

    return real(fd, buf, cut(len, -1));
}

ssize_t
pread(int fd, void *buf, size_t len, off_t off)
{
    ssize_t (*real)(int, void *, size_t, off_t) = (ssize_t (*)(int, void *, size_t, off_t))dlsym(RTLD_NEXT, "pread");

    return real(fd, buf, cut(len, off), off);
}

#ifdef __GLIBC__	/* the names with _FILE_OFFSET_BITS=64 and _FORTIFY_SOURCE */
ssize_t
pread64(int fd, void *buf, size_t len, off64_t off)
{
    ssize_t (*real)(int, void *, size_t, off64_t) = (ssize_t (*)(int, void *, size_t, off64_t))dlsym(RTLD_NEXT, "pread64");

    return real(fd, buf, cut(len, off), off);
}

ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}

ssize_t
__pread64_chk(int fd, void *buf, size_t len, off64_t off, size_t buflen)
{
    (void)buflen;
    return pread64(fd, buf, len, off);
}
#endif
`

// tableRecords are three records for diload whose hash table entries are at the begin, in the
// middle and at the end of the table of 256k entries (1 MB) that the test sites have.
var tableRecords = []struct {
	h1, h2 uint32
	id     string
}{
	{0x1000001, 0, "01000001.00000000"},
	{0x1020000, 0, "01020000.00000000"},
	{0x103ffff, 0, "0103ffff.00000000"},
}

// tableHistory makes the site's dhistory with tableRecords in it.
func tableHistory(t *testing.T, s *Site) string {
	t.Helper()
	hist := newHistory(t, s)
	_, in, out, done := histCmd(t, s, nil, "diload", hist)
	for _, r := range tableRecords {
		io.WriteString(in, dumpLine(r.h1, r.h2))
	}
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("diload: %v\n%s", err, out.String())
	}
	return hist
}

// TestHistoryTableShortReads (D-697): a program that opens a history in fast mode reads the hash
// table into memory. It did so with one read(), but Linux gives at most 0x7ffff000 bytes at once
// and the table of hsize 512m has 0x80000000, so dhisexpire and diload -f always ended there. Here a preloaded library gives at most 300000 bytes, with the table of 1 MB of
// hsize 256k. Expected: exit status 0, and every record is found, wherever its table entry is.
// Fails before the fix: exit status 1.
func TestHistoryTableShortReads(t *testing.T) {
	so := preloadShim(t, "shortread", withMark(shortReadSource))
	for _, tc := range []struct {
		name  string
		cmd   []string
		input string
	}{
		{"dhisexpire", []string{"dhisexpire", "-a"}, ""},
		{"diload", []string{"diload", "-f", "-u"}, dumpLine(0x5555555, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := tableHistory(t, s)
			mark := filepath.Join(t.TempDir(), "mark")
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "SHIM_MARK=" + mark}, tc.cmd[0], append(tc.cmd[1:], hist)...)
			io.WriteString(in, tc.input)
			in.Close()
			err := <-done
			if len(shimMarked(mark, "short")) == 0 {
				t.Fatalf("no read was cut short: %v\n%s", err, out.String())
			}
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.cmd, err, out.String())
			}
			for _, r := range tableRecords {
				if _, found := histExp(t, s, hist, r.id); !found {
					t.Errorf("%s was in the history and is not found any more", r.id)
				}
			}
			if tc.input != "" {
				if _, found := histExp(t, s, hist, "05555555.00000000"); !found {
					t.Error("the record that diload added is not found")
				}
			}
		})
	}
}
