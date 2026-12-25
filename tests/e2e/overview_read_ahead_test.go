package e2e

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// Marks each pread() of an overview data file: its name, the offset and the length asked for.
const overReadsSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
/*MARK*/
#define OVER_READ(name, type) \
ssize_t name(int fd, void *buf, size_t len, type off) \
{ \
    ssize_t (*real)(int, void *, size_t, type) = \
	(ssize_t (*)(int, void *, size_t, type))dlsym(RTLD_NEXT, #name); \
    char path[4096]; \
    char *p; \
    fdpath(fd, path, sizeof(path)); \
    if ((p = strstr(path, "/data.")) != NULL) \
	shim_mark("%s %ld %ld", p + 1, (long)off, (long)len); \
    return real(fd, buf, len, off); \
}
OVER_READ(pread, off_t)
#ifdef __GLIBC__
OVER_READ(pread64, off64_t)

/* called instead of the two above with _FORTIFY_SOURCE=3 (Ubuntu's default) */
ssize_t
__pread_chk(int fd, void *buf, size_t len, off_t off, size_t buflen)
{
    (void)buflen;
    return pread(fd, buf, len, off);
}

ssize_t
__pread64_chk(int fd, void *buf, size_t len, off64_t off, size_t buflen)
{
    (void)buflen;
    return pread64(fd, buf, len, off);
}
#endif
`

// TestOverviewReadAheadNextDataFile: 60 articles in overview data files of 16 (dexpire.ctl e16),
// so that they are in four files (1-15, 16-31, 32-47, 48-60). A shim lists the reads of these
// files. OVER and XHDR of 1-60 read article 1 alone, then the rest of its file at once, and each
// file after it whole with one read. HEAD 40, OVER 20 and HEAD 5 read only their own record.
// Each reply has the number and the subject of the articles asked for (HEAD: the subject).
func TestOverviewReadAheadNextDataFile(t *testing.T) {
	so := preloadShim(t, "overreads", withMark(overReadsSource))
	mark := filepath.Join(t.TempDir(), "mark")
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: []string{lockFaultEnv(so), "SHIM_MARK=" + mark},
		Files: map[string]string{"dexpire.ctl": "*:x30:e16\n"}})

	const n = 60
	var arts [][]string
	for i := 1; i <= n; i++ {
		arts = append(arts, newArticle(msgID(t), "e2e.test", "overview "+strconv.Itoa(i), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	c := s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "all articles in GROUP", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 3 && f[0] == "211" && f[3] == strconv.Itoa(n)
	})

	// reads sends cmd, expects one row for each of the articles first to last, and returns, for
	// each data file it reads, the lengths of the reads.
	reads := func(code, first, last int, row, cmd string) [][]int {
		t.Helper()
		seen := len(shimMarks(mark))
		c.ExpectCmd(code, "%s", cmd)
		got := c.ReadDotLines()
		if strings.HasPrefix(cmd, "HEAD ") {
			got = slices.DeleteFunc(got, func(l string) bool { return !strings.HasPrefix(l, "Subject:") })
		}
		if len(got) != last-first+1 {
			t.Errorf("%s: %d rows, want %d", cmd, len(got), last-first+1)
		}
		for i, l := range got {
			if want := fmt.Sprintf(row, first+i); !strings.HasPrefix(l+"\t", want+"\t") {
				t.Errorf("%s: row %q, want %q", cmd, l, want)
			}
		}
		var files []string
		var lens [][]int
		for _, l := range shimMarks(mark)[seen:] {
			f := strings.Fields(l) // process, file, offset, length
			k := slices.Index(files, f[1])
			if k < 0 {
				k = len(files)
				files, lens = append(files, f[1]), append(lens, nil)
			}
			size, err := strconv.Atoi(f[3])
			if err != nil {
				t.Fatalf("mark %q: %v", l, err)
			}
			lens[k] = append(lens[k], size)
		}
		return lens
	}

	const over, head = "%[1]d\toverview %[1]d", "Subject: overview %d"
	record := 0 // the longest read of one record
	for _, w := range []struct {
		code     int
		row, cmd string
	}{{224, over, "OVER 1-60"}, {221, "%[1]d overview %[1]d", "XHDR Subject 1-60"}} {
		got := reads(w.code, 1, n, w.row, w.cmd)
		ok := len(got) == 4 && len(got[0]) == 2 && got[0][0]*8 < got[0][1]
		for i := 1; ok && i < 4; i++ {
			ok = len(got[i]) == 1
		}
		if !ok {
			t.Errorf("%s: reads of %v bytes in each data file, want article 1, the rest of its file, and one read for each other file", w.cmd, got)
		}
		if len(got) > 0 {
			record = max(record, 2*got[0][0])
		}
	}
	for _, w := range []struct {
		code, art int
		row, cmd  string
	}{{221, 40, head, "HEAD 40"}, {224, 20, over, "OVER 20"}, {221, 5, head, "HEAD 5"}} {
		if got := reads(w.code, w.art, w.art, w.row, w.cmd); len(got) != 1 || len(got[0]) != 1 || got[0][0] > record {
			t.Errorf("%s: reads of %v bytes, want one of one record", w.cmd, got)
		}
	}
	c.ExpectCmd(205, "QUIT")
}
