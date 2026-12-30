package e2e

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// partialReadSource is an LD_PRELOAD shim for dhisexpire: the first read() of a block of records
// that gives less than one record makes $PARTIAL_HOLD/reached and waits for $PARTIAL_HOLD/go (at
// most 60 s). At that moment dhisexpire is at the end of the history, which is not marked dead yet.
const partialReadSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/types.h>
#include <unistd.h>

#define RECSIZE 28	/* sizeof(History) */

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

ssize_t
read(int fd, void *buf, size_t n)
{
    static ssize_t (*real)(int, void *, size_t);
    ssize_t r;

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    r = real(fd, buf, n);
    if (n == RECSIZE * 4096 && r > 0 && r < RECSIZE)
	hold();
    return r;
}
`

// TestDhisexpirePartialLastRecord: a history of three records ends inside the third one when
// dhisexpire -a reads its end for the first time (a preloaded library holds it there), because a
// writer has added only a part of the record so far, or because a crash cut the record off. The
// writer then finishes the record (first case only), and two more records are added before
// dhisexpire marks the history dead. Expected: exit status 0, and every whole record is in the new
// history. Fails before the fix (D-605): dhisexpire went on inside the record, so the new history
// had none of the records after the second one.
func TestDhisexpirePartialLastRecord(t *testing.T) {
	so := preloadShim(t, "partial", partialReadSource)
	for _, tc := range []struct {
		name     string
		finished bool // the writer goes on and finishes the third record
	}{
		{"writer inside the record", true},
		{"cut off by a crash", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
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
