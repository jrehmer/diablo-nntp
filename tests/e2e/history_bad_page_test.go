package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// badPageSource is an LD_PRELOAD shim: the file whose path ends in BADPAGE_FILE cannot be read from
// the offset BADPAGE_AT on. As the kernel does, a read() that begins before it gives the bytes in
// front of it, and one that begins there fails with EIO.
const badPageSource = `#define _GNU_SOURCE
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
/*MARK*/
ssize_t
read(int fd, void *buf, size_t len)
{
    static ssize_t (*real)(int, void *, size_t);
    const char *suffix = getenv("BADPAGE_FILE");
    char path[4096];
    size_t n, m;

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    m = suffix != NULL ? strlen(suffix) : 0;
    if (m > 0 && n >= m && strcmp(path + n - m, suffix) == 0) {
	off_t left = atoll(getenv("BADPAGE_AT")) - lseek(fd, 0, SEEK_CUR);

	if ((off_t)len > left)
	    shim_mark("bad page");
	if (left <= 0) {
	    errno = EIO;
	    return -1;
	}
	if ((off_t)len > left)
	    len = left;
    }
    return real(fd, buf, len);
}

#ifdef __GLIBC__	/* the name with _FORTIFY_SOURCE */
ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}
#endif
`

// TestHistoryBadPage (D-753): the disk gives no more than 10 of the 28 bytes of the second of three
// records. dhisexpire -a keeps the old history as it is and exits with 1. Fails before the fix: it
// took the short read for the end of the file, put a history with one record in place and exited
// with 0. dexpire says that it has not checked the rest; before, it said nothing.
func TestHistoryBadPage(t *testing.T) {
	so := preloadShim(t, "badpage", withMark(badPageSource))
	for _, tc := range []struct {
		prog, arg, says string
		code            int
	}{
		{"dhisexpire", "dhistory", "Error reading the history file", 1},
		{"dexpire", "-h", "were not checked", 0},
	} {
		t.Run(tc.prog, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := tableHistory(t, s)
			before, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			mark := filepath.Join(t.TempDir(), "mark")
			env := []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "BADPAGE_FILE=/" + filepath.Base(hist),
				"BADPAGE_AT=" + strconv.Itoa(len(before)-2*28+10)}
			cmd, in, out, done := histCmd(t, s, env, tc.prog, "-a", tc.arg)
			in.Close()
			<-done
			if len(shimMarked(mark, "bad page")) == 0 {
				t.Fatalf("no read met the bad page:\n%s", out.String())
			}
			if c := cmd.ProcessState.ExitCode(); c != tc.code || !strings.Contains(out.String(), tc.says) {
				t.Errorf("%s: exit status %d, want %d and %q\n%s", tc.prog, c, tc.code, tc.says, out.String())
			}
			if after, err := os.ReadFile(hist); err != nil || tc.prog == "dhisexpire" && !bytes.Equal(before, after) {
				t.Errorf("the history was changed: %d bytes, %d before (%v)", len(after), len(before), err)
			}
		})
	}
}
