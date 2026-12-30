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
// front of it, and one that begins there fails with EIO. With BADPAGE_ONCE all reads after the first
// short one work.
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
    static int cut;

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    m = suffix != NULL ? strlen(suffix) : 0;
    if (m > 0 && n >= m && strcmp(path + n - m, suffix) == 0 && !(cut && getenv("BADPAGE_ONCE") != NULL)) {
	off_t left = atoll(getenv("BADPAGE_AT")) - lseek(fd, 0, SEEK_CUR);

	if ((off_t)len > left) {
	    shim_mark("bad page");
	    cut = 1;
	}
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
//
// When the disk gives the rest at the next read, dexpire marks the same records as without the
// fault, and dspoolrefeed looks at all three. Before, both went on inside the second record, and
// dexpire set its mark in the link of the third one.
func TestHistoryBadPage(t *testing.T) {
	so := preloadShim(t, "badpage", withMark(badPageSource))
	for _, tc := range []struct {
		name string
		once bool
		cmd  []string
		says string
		code int
	}{
		{"dhisexpire", false, []string{"dhisexpire", "-a", "dhistory"}, "Error reading the history file", 1},
		{"dexpire", false, []string{"dexpire", "-a", "-h"}, "were not checked", 0},
		{"dexpire, once", true, []string{"dexpire", "-a", "-h"}, "", 0},
		{"dspoolrefeed, once", true, []string{"dspoolrefeed", "dhistory"}, "dspoolrefeed: 3 history entries", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := tableHistory(t, s)
			read := func() []byte {
				b, err := os.ReadFile(hist)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			before := read()
			want := before
			if tc.once && tc.cmd[0] == "dexpire" {
				s.Run(t, tc.cmd[0], tc.cmd[1:]...)
				if want = read(); bytes.Equal(want, before) {
					t.Fatal("dexpire marked nothing without the fault")
				}
				if err := os.WriteFile(hist, before, 0644); err != nil {
					t.Fatal(err)
				}
			}
			mark := filepath.Join(t.TempDir(), "mark")
			env := []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "BADPAGE_FILE=/" + filepath.Base(hist),
				"BADPAGE_AT=" + strconv.Itoa(len(before)-2*28+10)}
			if tc.once {
				env = append(env, "BADPAGE_ONCE=1")
			}
			cmd, in, out, done := histCmd(t, s, env, tc.cmd[0], tc.cmd[1:]...)
			in.Close()
			<-done
			if len(shimMarked(mark, "bad page")) == 0 {
				t.Fatalf("no read met the bad page:\n%s", out.String())
			}
			if c := cmd.ProcessState.ExitCode(); c != tc.code || !strings.Contains(out.String(), tc.says) {
				t.Errorf("exit status %d, want %d and %q\n%s", c, tc.code, tc.says, out.String())
			}
			// dexpire has marked what is in front of a page that stays bad
			if after := read(); tc.name != "dexpire" && !bytes.Equal(after, want) {
				t.Errorf("the history is not as expected:\n%x\nwant\n%x", after[len(after)-3*28:], want[len(want)-3*28:])
			}
		})
	}
}
