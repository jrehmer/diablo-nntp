package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// TestOverviewDataNotMapped: dreaderd reads the overview data file, which the feed appends to,
// without mapping it. Each read is cut to 4093 bytes. OVER of the newest article gives its
// Message-ID after each of the first 20 of 300 articles and after the last, OVER of all gives the
// number, subject and Message-ID of each, and HEAD 7 a long header line and the Message-ID. On ZFS
// on Linux a mapping there can leave zeros in the page cache over the next header.
func TestOverviewDataNotMapped(t *testing.T) {
	src := strings.Replace(spoolPreadSource, `"/spool/news/D."`, `"/data."`, 1)
	so := preloadShim(t, "overpread", withMark(src))
	mark := filepath.Join(t.TempDir(), "mark")
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: []string{lockFaultEnv(so), "SHIM_MARK=" + mark}})
	c := s.Reader(t)

	const n = 300 // more than one data file (256 articles)
	var ids []string
	long := "X-Long: " + strings.Repeat("h", 400)
	for i := 1; i <= n; i++ {
		id := msgID(t)
		ids = append(ids, id)
		feedReader(t, s, st, "e2e.test", append([]string{long}, newArticle(id, "e2e.test", "overview "+strconv.Itoa(i), "body")...))
		if i > 20 && i < n {
			continue
		}
		testkit.WaitFor(t, testkit.Deadline(), "article "+strconv.Itoa(i)+" in GROUP", func() bool {
			_, line := c.Cmd("GROUP e2e.test")
			f := strings.Fields(line)
			return len(f) > 3 && f[0] == "211" && f[3] == strconv.Itoa(i)
		})
		c.ExpectCmd(224, "OVER %d", i)
		if over := c.ReadDotLines(); len(over) != 1 || !strings.Contains(over[0], id) {
			t.Errorf("OVER %d: %q, want one line with %s", i, over, id)
		}
	}
	c.ExpectCmd(224, "OVER 1-%d", n)
	over := c.ReadDotLines()
	if len(over) != n {
		t.Fatalf("OVER 1-%d: %d lines", n, len(over))
	}
	for i, l := range over {
		if !strings.HasPrefix(l, strconv.Itoa(i+1)+"\toverview "+strconv.Itoa(i+1)+"\t") || !strings.Contains(l, ids[i]) {
			t.Fatalf("OVER 1-%d, line %d: %q, want article %s", n, i+1, l, ids[i])
		}
	}
	c.ExpectCmd(221, "HEAD 7")
	if head := c.ReadDotLines(); !containsLine(head, long) || !containsLine(head, "Message-ID: "+ids[6]) {
		t.Errorf("HEAD 7: %.300q", head)
	}
	c.ExpectCmd(205, "QUIT")

	mapped, short := 0, 0
	for _, l := range shimMarks(mark) {
		if strings.HasSuffix(l, " mapped") {
			mapped++
		} else if strings.HasSuffix(l, " short") {
			short++
		}
	}
	if mapped != 0 || short == 0 {
		t.Errorf("%d mappings of an overview data file and %d short reads, want none and some", mapped, short)
	}
}

// While the file SHIM_ARM exists, a write of an overview index record stops 4 bytes before its
// end; the write of the rest waits until the file is gone, and then fails.
const overPartialSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
/*MARK*/
static int partial;

static int
over_file(int fd)
{
    char link[64], path[4096];
    ssize_t n;

    snprintf(link, sizeof(link), "/proc/self/fd/%d", fd);
    if ((n = readlink(link, path, sizeof(path) - 1)) <= 0)
	return 0;
    path[n] = 0;
    return strstr(path, "/over.") != NULL;
}

#define OVER_WRITE(name, type) \
ssize_t name(int fd, const void *buf, size_t len, type off) \
{ \
    __typeof__(&name) real = dlsym(RTLD_NEXT, #name); \
    const char *arm = getenv("SHIM_ARM"); \
    if (partial && len == 4 && over_file(fd)) { \
	int i; \
	partial = 0; \
	for (i = 0; i < 6000 && access(arm, F_OK) == 0; ++i) \
	    usleep(10000); \
	shim_mark("failed"); \
	errno = ENOSPC; \
	return -1; \
    } \
    if (len == 32 && *(const int *)buf != 0 && arm && access(arm, F_OK) == 0 && over_file(fd)) { \
	ssize_t n = real(fd, buf, 28, off); \
	partial = 1; \
	shim_mark("partial"); \
	return n; \
    } \
    return real(fd, buf, len, off); \
}
OVER_WRITE(pwrite, off_t)
#ifdef __GLIBC__
OVER_WRITE(pwrite64, off64_t)
#endif
`

// groupLast sends GROUP e2e.test until its last number is n.
func groupLast(t *testing.T, c *client.Conn, n string) {
	t.Helper()
	testkit.WaitFor(t, testkit.Deadline(), "article "+n+" in GROUP", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 3 && f[0] == "211" && f[3] == n
	})
}

// TestOverviewRecordTakenBack: the index record of article 3 is written only in part, while a
// reader goes through articles 1 and 2 and reads ahead; then the write fails and the feed takes
// the data of article 3 and its number back (D-671). The next article gets the same number and the
// same place in the data file, and has a header of the same length. HEAD 3 finds nothing before it
// came. After that HEAD and OVER of 3 in the same connection give the next article.
func TestOverviewRecordTakenBack(t *testing.T) {
	t.Run("next", func(t *testing.T) { overTakenBack(t, false) })
	t.Run("itself first", func(t *testing.T) { overTakenBack(t, true) })
}

func overTakenBack(t *testing.T, itself bool) {
	so := preloadShim(t, "overpartial", withMark(overPartialSource))
	dir := t.TempDir()
	mark, arm := filepath.Join(dir, "mark"), filepath.Join(dir, "arm")
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "SHIM_ARM=" + arm}})
	id := func(n int) string { return fmt.Sprintf("<back%d@e2e.test>", n) }
	art := func(n int) []string { return newArticle(id(n), "e2e.test", fmt.Sprintf("overview %d", n), "body") }
	c := s.Reader(t)
	feedReader(t, s, st, "e2e.test", art(1), art(2))
	groupLast(t, c, "2")
	index := overIndexPath(t, s, "e2e.test")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(arm, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(arm)
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(335, "IHAVE %s", id(3))
	p.MustSend(client.Stuff(art(3)))
	testkit.WaitFor(t, testkit.Deadline(), "the partial index record", func() bool {
		return len(shimMarked(mark, "partial")) > 0
	})
	for n := 1; n <= 2; n++ {
		c.ExpectCmd(221, "HEAD %d", n)
		if head := c.ReadDotLines(); !containsLine(head, "Message-ID: "+id(n)) {
			t.Errorf("HEAD %d: %q", n, head)
		}
	}
	if err := os.Remove(arm); err != nil {
		t.Fatal(err)
	}
	p.ExpectStatus(400, "IHAVE "+id(3))
	if len(shimMarked(mark, "failed")) != 1 {
		t.Fatalf("the index write did not fail once: %q", shimMarks(mark))
	}
	// HEAD 3 is 423 also when only the high mark is back at 2
	if after, err := os.ReadFile(index); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the index is not as before the failed write (%v)", err)
	}
	if itself {
		if code, line := c.Cmd("HEAD 3"); code != 423 {
			t.Errorf("HEAD 3 after the failed write: %q, want 423", line)
			if code == 221 {
				t.Logf("%q", c.ReadDotLines())
			}
		}
	}

	feedReader(t, s, st, "e2e.test", art(4))
	groupLast(t, c, "3")
	c.ExpectCmd(221, "HEAD 3")
	if head := c.ReadDotLines(); !containsLine(head, "Message-ID: "+id(4)) {
		t.Errorf("HEAD 3 is not the next article: %q", head)
	}
	c.ExpectCmd(224, "OVER 3")
	if over := c.ReadDotLines(); len(over) != 1 || !strings.Contains(over[0], id(4)) {
		t.Errorf("OVER 3 is not the next article: %q", over)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestOverviewZerosReadAgain: zeros over a header in the data file, as from the ZFS fault, are
// not kept by the reader process: once the file is right again, HEAD in the same connection
// finds the article. Above 2^31-1 also with zeros over the Message-ID only.
func TestOverviewZerosReadAgain(t *testing.T) {
	t.Run("header", func(t *testing.T) { overZerosReadAgain(t, 1) })
	t.Run("Message-ID", func(t *testing.T) { overZerosReadAgain(t, 1<<31+5) })
}

func overZerosReadAgain(t *testing.T, no int64) {
	ls := newLargeSite(t, no, 1, "")
	s, id, c := ls.s, ls.ids[0], ls.conn(t)

	var name string
	var data []byte
	err := filepath.WalkDir(s.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "data.") {
			return err
		}
		b, err := os.ReadFile(path)
		if err == nil && bytes.Contains(b, []byte(id)) {
			name, data = path, b
		}
		return err
	})
	if err != nil || name == "" {
		t.Fatalf("no data file with %s: %v", id, err)
	}
	write := func(b []byte) { // in place: the reader may have the file open
		f, err := os.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(b, 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	zeros := make([]byte, len(data))
	if no > 1 {
		zeros = bytes.ReplaceAll(data, []byte(id), make([]byte, len(id)))
	}
	write(zeros)
	if code, line := c.Cmd("HEAD %d", no); code != 423 {
		t.Fatalf("HEAD with zeros over the header: %q, want 423", line)
	}
	write(data)
	c.ExpectCmd(221, "HEAD %d", no)
	if head := c.ReadDotLines(); !containsLine(head, "Message-ID: "+id) {
		t.Errorf("HEAD: %q", head)
	}
	c.ExpectCmd(205, "QUIT")
}
