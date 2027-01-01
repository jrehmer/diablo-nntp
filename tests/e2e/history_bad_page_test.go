package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

// TestHistoryBadPage (D-753): the disk gives no more than 10 bytes of the second of three
// records. dhisexpire -a keeps the old history as it is and exits with 1. Fails before the fix: it
// took the short read for the end of the file, put a history with one record in place and exited
// with 0. dexpire says that it has not checked the rest and exits with 1 (D-782); before, it said nothing.
//
// When the disk gives the rest at the next read, dexpire marks the same records as without the
// fault, and dspoolrefeed looks at all three. Before, both went on inside the second record, and
// dexpire set its mark in the link of the third one.
func TestHistoryBadPage(t *testing.T) {
	size := 28
	if os.Getenv("E2E_HISTORYINDEX") == "64" {
		size = 32
	}
	so := preloadShim(t, "badpage", withMark(badPageSource))
	for _, tc := range []struct {
		name string
		once bool
		cmd  []string
		says string
		code int
	}{
		{"dhisexpire", false, []string{"dhisexpire", "-a", "dhistory"}, "Error reading the history file", 1},
		{"dexpire", false, []string{"dexpire", "-a", "-h"}, "were not checked", 1},
		{"dexpire, once", true, []string{"dexpire", "-a", "-h"}, "", 0},
		{"dspoolrefeed, once", true, []string{"dspoolrefeed", "dhistory"}, "dspoolrefeed: 3 history entries", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := tableHistory(t, s)
			// an empty directory in the spool: dexpire leaves the records of a
			// spool object without any directory as they are (D-675)
			if err := os.Mkdir(filepath.Join(s.Dir, "spool", "news", "D.00000001"), 0755); err != nil {
				t.Fatal(err)
			}
			read := func() []byte {
				b, err := os.ReadFile(hist)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			before := read()
			want := before
			if tc.cmd[0] == "dexpire" {
				s.Run(t, tc.cmd[0], tc.cmd[1:]...)
				if want = read(); len(want) != len(before) || bytes.Equal(want, before) {
					t.Fatal("dexpire marked nothing without the fault")
				}
				if !tc.once {
					// Only the first complete record can be marked.
					second := len(before) - 2*size
					copy(want[second:], before[second:])
					if bytes.Equal(want, before) {
						t.Fatal("the first record was not marked in the control run")
					}
				}
				if err := os.WriteFile(hist, before, 0644); err != nil {
					t.Fatal(err)
				}
			}
			mark := filepath.Join(t.TempDir(), "mark")
			env := []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "BADPAGE_FILE=/" + filepath.Base(hist),
				"BADPAGE_AT=" + strconv.Itoa(len(before)-2*size+10)}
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
			if tc.name == "dexpire" {
				offset := "from offset " + strconv.Itoa(len(before)-2*size) + " on"
				if !strings.Contains(out.String(), offset) || !strings.Contains(out.String(), "history file update incomplete") ||
					strings.Contains(out.String(), "history file update complete") {
					t.Errorf("want an incomplete scan %s:\n%s", offset, out.String())
				}
			}
			if after := read(); !bytes.Equal(after, want) {
				t.Errorf("unexpected history (%d bytes, expected %d) after %s", len(after), len(want), tc.name)
			}
		})
	}
	t.Run("refeed queue after a short read", func(t *testing.T) {
		s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds})
		s.Inject(t, "e2e.test", 3)
		want := s.waitQueue(t, OutLabel, 3)
		st, err := os.Stat(filepath.Join(s.Dir, "dhistory"))
		if err != nil {
			t.Fatal(err)
		}
		mark := filepath.Join(t.TempDir(), "mark")
		env := []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "BADPAGE_FILE=/dhistory",
			"BADPAGE_AT=" + strconv.FormatInt(st.Size()-2*int64(size)+10, 10), "BADPAGE_ONCE=1"}
		_, in, out, done := histCmd(t, s, env, "dspoolrefeed", "-o", "dqueue/refeed", "dhistory")
		in.Close()
		if err := <-done; err != nil || len(shimMarked(mark, "bad page")) == 0 {
			t.Fatalf("expected a short read followed by success: %v\n%s", err, out.String())
		}
		if got := refeedLines(t, s, "dqueue/refeed"); !slices.Equal(sorted(got), sorted(want)) {
			t.Errorf("refeed queue %q, want %q", got, want)
		}
	})
}

// TestDexpireHistoryWriteFails (D-782): the history cannot be written when dexpire marks the
// articles that are gone from the spool. It names the error, and a cron job sees exit status 1; the
// next run without the fault marks them.
func TestDexpireHistoryWriteFails(t *testing.T) {
	so := preloadShim(t, "histfail", histFailSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := tableHistory(t, s)
	if err := os.Mkdir(filepath.Join(s.Dir, "spool", "news", "D.00000001"), 0755); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(t.TempDir(), "flag")
	if err := os.WriteFile(flag, nil, 0644); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []bool{true, false} {
		want := 1
		if !fault {
			want = 0
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
		}
		cmd, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "HISTFAIL_FLAG=" + flag}, "dexpire", "-a", "-h1")
		in.Close()
		<-done
		if c := cmd.ProcessState.ExitCode(); c != want || strings.Contains(out.String(), "history write failed") != fault {
			t.Errorf("fault %v: exit status %d, want %d\n%s", fault, c, want, out.String())
		}
		after, err := os.ReadFile(hist)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(after, before) != fault {
			t.Errorf("fault %v: history changed: %v", fault, !bytes.Equal(after, before))
		}
		for _, r := range tableRecords {
			if exp, ok := histExp(t, s, hist, r.id); !ok || (exp&0x4000 == 0) != fault {
				t.Errorf("fault %v: record %s: found %v, ex=%d", fault, r.id, ok, exp)
			}
		}
	}
}
