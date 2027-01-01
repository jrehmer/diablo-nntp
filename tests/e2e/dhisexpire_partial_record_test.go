package e2e

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// partialReadSource is an LD_PRELOAD shim for dhisexpire: the first read() of a block of records
// that gives less than one record makes $PARTIAL_HOLD/reached and waits for $PARTIAL_HOLD/go (at
// most 60 s). At that moment dhisexpire is at the end of the history, which is not marked dead yet.
// With PARTIAL_TEST_MODE the first record cannot be read past its tenth byte, in the first or in the
// second pass ("1...", "2..."), or comes in reads of ten bytes ("s..."), or the header that is to be
// marked dead comes with 4 of its 16 bytes ("h..."). With "w..." the write of the dead
// mark stops after two bytes and its retry gives EIO. Recovery writes work.
const partialReadSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/types.h>
#include <unistd.h>

#define RECSIZE 28	/* version 2 */

static void
hold(void)
{
    const char *dir = getenv("PARTIAL_HOLD");
    static int calls;
    char p[4096];
    int i, f;

    if (dir == NULL || calls++ != 0)
	return;
    snprintf(p, sizeof(p), "%s/reached", dir);
    if ((f = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(f);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	usleep(10000);
}

static int history = -1;

ssize_t
write(int fd, const void *buf, size_t n)
{
    static ssize_t (*real)(int, const void *, size_t);
    static int stage;
    const char *mode = getenv("PARTIAL_TEST_MODE");

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (fd == history && mode != NULL && *mode == 'w') {
	if (stage == 0 && n == 16 && lseek(fd, 0, SEEK_CUR) == 0) {
	    ssize_t r = real(fd, buf, 2);

	    if (r == 2)
		stage = 1;
	    return r;
	}
	if (stage == 1) {
	    stage = 2;
	    fprintf(stderr, "EIO after two marker bytes\n");
	    errno = EIO;
	    return -1;
	}
    }
    return real(fd, buf, n);
}

ssize_t
read(int fd, void *buf, size_t n)
{
    static ssize_t (*real)(int, void *, size_t);
    ssize_t r;
    static off_t start;
    const char *mode = getenv("PARTIAL_TEST_MODE");

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    if (mode != NULL) {
	if (history < 0 && n == RECSIZE * 4096) {
	    history = fd;
	    start = lseek(fd, 0, SEEK_CUR);
	    /* the record is there only when the second pass reads */
	    if (*mode == '2')
		return 0;
	}
	if (history == fd) {
	    off_t pos = lseek(fd, 0, SEEK_CUR);

	    if (*mode == 'h' && pos == 0 && n == 16)
		return real(fd, buf, 4);
	    if (*mode != 'h' && *mode != 'w' && pos >= start && pos < start + RECSIZE) {
		if (*mode == 's') {
		    if (n > 10) {
			fprintf(stderr, "limited history read to ten bytes\n");
			n = 10;
		    }
		} else if (pos >= start + 10) {
		    errno = EIO;
		    return -1;
		} else if (n > (size_t)(start + 10 - pos)) {
		    n = start + 10 - pos;
		}
	    }
	}
    }
    r = real(fd, buf, n);
    /* The hold is also used with version 4, with 32 bytes per record. */
    if ((n == RECSIZE * 4096 || n == 32 * 4096) && r > 0 && (size_t)r < n / 4096)
	hold();
    return r;
}

#ifdef __GLIBC__	/* the name that a build with _FORTIFY_SOURCE calls */
ssize_t
__read_chk(int fd, void *buf, size_t n, size_t size)
{
    (void)size;
    return read(fd, buf, n);
}
#endif
`

// TestDhisexpirePartialLastRecord: a history of three records ends inside the third one when
// dhisexpire -a reads its end for the first time (a preloaded library holds it there), because a
// writer has added only a part of the record so far, or because a crash cut the record off. The
// writer then finishes the record (first case only), and two more records are added before
// dhisexpire marks the history dead. Expected: exit status 0, and every whole record is in the new
// history. Fails before the fix (D-605): dhisexpire went on inside the record, so the new history
// had none of the records after the second one. D-753: after a read error inside a record, or a
// header that is not whole, the old history stays in place as it was; reads of ten bytes lose nothing.
func TestDhisexpirePartialLastRecord(t *testing.T) {
	so := preloadShim(t, "partial", partialReadSource)
	for _, mode := range []string{"1st pass error", "2nd pass error", "short reads", "header short", "write error after two bytes"} {
		t.Run(mode, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "32"}})
			hist := newHistory(t, s)
			id := addRecord(t, s, hist)
			before, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			env := []string{lockFaultEnv(so), "PARTIAL_TEST_MODE=" + mode}
			_, in, out, done := histCmd(t, s, env, "dhisexpire", "-a", hist)
			in.Close()
			err = <-done
			if mode == "short reads" {
				if err != nil || !strings.Contains(out.String(), "limited history read to ten bytes") {
					t.Fatalf("short reads: %v\n%s", err, out.String())
				}
			} else {
				var exit *exec.ExitError
				want := "Error reading the history file"
				if mode == "header short" {
					want = "Unable to read history header"
				}
				if mode == "write error after two bytes" {
					want = "Unable to write history header"
					if !strings.Contains(out.String(), "EIO after two marker bytes") {
						t.Fatalf("missed the short write:\n%s", out.String())
					}
				}
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(out.String(), want) {
					t.Fatalf("want exit 1 and %q: %v\n%s", want, err, out.String())
				}
				now, err := os.Stat(hist)
				if err != nil || !os.SameFile(st, now) {
					t.Fatalf("old history replaced or missing: %v", err)
				}
				after, err := os.ReadFile(hist)
				if err != nil || !bytes.Equal(before, after) || fileExists(hist+".new") {
					t.Fatalf("old history changed or new file left behind: %v", err)
				}
			}
			if _, found := histExp(t, s, hist, id); !found {
				t.Fatalf("lost %s", id)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		finished bool // the writer goes on and finishes the third record
	}{
		{"writer inside the record", true},
		{"cut off by a crash", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "32"}})
			hist := newHistory(t, s)
			add := func(lines string) {
				t.Helper()
				_, in, out, done := histCmd(t, s, nil, "diload", hist)
				io.WriteString(in, lines)
				in.Close()
				if err := <-done; err != nil {
					t.Fatalf("diload: %v\n%s", err, out.String())
				}
			}
			add(dumpLine(0x1111111, 1) + dumpLine(0x2222222, 2) + dumpLine(0x3333333, 3))
			whole, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			cut := int64(len(whole)) - 18 // 10 of the 28 bytes are there
			if err := os.Truncate(hist, cut); err != nil {
				t.Fatal(err)
			}

			hold := t.TempDir()
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "PARTIAL_HOLD=" + hold}, "dhisexpire", "-a", hist)
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to read a part of a record", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			if markedDead(t, hist) {
				t.Fatal("the history is marked dead already")
			}
			want := []string{"01111111.00000001", "02222222.00000002", "04444444.00000004", "05555555.00000005"}
			if tc.finished {
				f, err := os.OpenFile(hist, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt(whole[cut:], cut); err != nil {
					t.Fatal(err)
				}
				f.Close()
				want = append(want, "03333333.00000003")
			}
			add(dumpLine(0x4444444, 4) + dumpLine(0x5555555, 5))
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("dhisexpire -a: %v\n%s", err, out.String())
			}
			for _, id := range want {
				if _, found := histExp(t, s, hist, id); !found {
					t.Errorf("%s was in the old history and is not in the new one", id)
				}
			}
			// none made of the old and the new bytes at one place
			if dump := s.Run(t, "didump", "-q", hist); strings.Count(dump, "DUMP ") != len(want) {
				t.Errorf("the new history has not just the %d records:\n%s", len(want), dump)
			}
			if t.Failed() {
				t.Logf("dhisexpire -a:\n%s", out.String())
			}
		})
	}
}
