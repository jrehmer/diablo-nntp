package e2e

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// spoolBackOffAfter is SPOOL_FAIL_BACKOFF of util/diablo.c: the articles in a row that cannot
// be written to the spool before the session answers 400 and ends.
const spoolBackOffAfter = 10

// fullSpoolSite starts a feeder whose spool can fill up while its spool files are open. After
// full(true) a session can write room more bytes to its spool files; then every write() to one
// fails with ENOSPC (creating a file still works). full(false) makes room again.
func fullSpoolSite(t *testing.T, o SiteOptions, room int) (s *Site, full func(on bool)) {
	t.Helper()
	so := preloadShim(t, "spoolfull", spoolFullSource)
	flag := filepath.Join(t.TempDir(), "full")
	o.Env = append(o.Env, lockFaultEnv(so), "SPOOLFULL_FLAG="+flag, "SPOOLFULL_ROOM="+strconv.Itoa(room))
	return NewSite(t, o), func(on bool) {
		t.Helper()
		var err error
		if on {
			err = os.WriteFile(flag, nil, 0o644)
		} else {
			err = os.Remove(flag)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// fullSpoolTake sends art with TAKETHIS, expects the status want and why in the answer.
func fullSpoolTake(t *testing.T, c *client.Conn, want int, id string, art []string, why, what string) {
	t.Helper()
	c.MustSend(fmt.Sprintf("TAKETHIS %s\r\n%s", id, client.Stuff(art)))
	if line := c.ExpectStatus(want, what); !strings.Contains(line, why) {
		t.Fatalf("%s: %q, want the reason %q", what, line, why)
	}
}

// fullSpoolBody returns n lines of 64 characters that compress to about half their size.
func fullSpoolBody(n int) []string {
	body := make([]string, n)
	for i := range body {
		body[i] = fmt.Sprintf("%x", sha256.Sum256([]byte(strconv.Itoa(i))))
	}
	return body
}

// fullSpoolEnded expects the 400 of the back-off and the end of the session.
func fullSpoolEnded(t *testing.T, c *client.Conn) {
	t.Helper()
	line, err := c.ReadLine()
	if err != nil || !strings.HasPrefix(line, "400 ") {
		t.Fatalf("after %d articles in a row that could not be written: %q (%v), want 400 and the end of the session", spoolBackOffAfter, line, err)
	}
	connEnded(t, c)
}

// connEnded expects the end of the connection after a 400: EOF or a reset, not a timeout.
func connEnded(t *testing.T, c *client.Conn) {
	t.Helper()
	if line, err := c.ReadLine(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("after the 400: %q (%v), want the end of the connection", line, err)
	}
}

// TestFeederFullDiskOpenFileBacksOff (D-418): the spool fills up after a session has stored
// articles, so its spool file is open and it is the write that fails (ENOSPC), first in the
// middle of a large article. Each such article gets 431 (TAKETHIS) or 436 (IHAVE); after 10 in
// a row the session answers 400 and ends, as when no spool file can be created. Another
// session of the same peer with one such article goes on. Once there is room, the article cut
// in the middle is taken and read back whole, as are the ones stored before.
// **Fails** on main 77569938: no 400 after the 10th, the session waits for more.
func TestFeederFullDiskOpenFileBacksOff(t *testing.T) {
	testFullDiskOpenFile(t, DefaultSpoolCtl)
}

// TestFeederFullDiskOpenFileBacksOffCompressed: the same with a compressed spool (compresslvl),
// where the article is written as one gzip member.
func TestFeederFullDiskOpenFileBacksOffCompressed(t *testing.T) {
	testFullDiskOpenFile(t, compressedSpoolCtl)
}

func testFullDiskOpenFile(t *testing.T, spoolCtl string) {
	// The first article after full(true) starts to go out and is cut: 200 lines are about
	// 13 KB, 7 KB compressed.
	s, full := fullSpoolSite(t, SiteOptions{SpoolCtl: spoolCtl}, 3000)
	large := fullSpoolBody(200)
	p, other := s.Peer(t), s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	other.ExpectCmd(203, "MODE STREAM")
	before := msgID(t)
	for _, id := range []string{msgID(t), msgID(t), before} {
		fullSpoolTake(t, p, 239, id, newArticle(id, "e2e.test", "before the disk is full", large...), "", "TAKETHIS before the disk is full")
	}

	full(true)
	cut := msgID(t)
	cutArt := newArticle(cut, "e2e.test", "cut by the full disk", large...)
	fullSpoolTake(t, p, 431, cut, cutArt, "FileWriteError", "TAKETHIS cut by the full disk")
	id := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "full disk", "body")))
	p.ExpectStatus(436, "IHAVE on a full disk")
	id = msgID(t)
	fullSpoolTake(t, other, 431, id, newArticle(id, "e2e.test", "full disk, other session", large...), "FileWriteError", "TAKETHIS in the other session")
	for i := 3; i <= spoolBackOffAfter; i++ {
		id := msgID(t)
		fullSpoolTake(t, p, 431, id, newArticle(id, "e2e.test", "full disk", "body"), "FileWriteError", fmt.Sprintf("TAKETHIS %d on a full disk", i))
	}
	fullSpoolEnded(t, p)

	logged := generalLog(s) + s.Proc.Stderr()
	for _, want := range []string{"Error writing article file", "asking the peer to back off"} {
		if !strings.Contains(logged, want) {
			t.Errorf("no %q in log/general.log or stderr:\n%s", want, logged)
		}
	}
	if n := logLines(s, "Error writing article file"); n != 2 {
		t.Errorf("%d lines about a failed write, want one for each of the two sessions:\n%s", n, logged)
	}
	if strings.Contains(logged, "unable to open/create article file") {
		t.Errorf("a spool file could not be created; this test is about writes to an open one:\n%s", logged)
	}

	// The count is the session's own: the other one still answers, and stores once it can.
	id = msgID(t)
	other.ExpectCmd(238, "CHECK %s", id)
	full(false)
	fullSpoolTake(t, other, 239, id, newArticle(id, "e2e.test", "room again", "body"), "", "TAKETHIS in the other session after room was made")
	other.ExpectCmd(205, "QUIT")

	q := s.Peer(t)
	q.ExpectCmd(203, "MODE STREAM")
	fullSpoolTake(t, q, 239, cut, cutArt, "", "TAKETHIS of the cut article after room was made")
	for _, id := range []string{before, cut} {
		q.ExpectCmd(220, "ARTICLE %s", id)
		if _, body := splitArticle(q.ReadDotLines()); !slices.Equal(body, large) {
			t.Errorf("ARTICLE %s: %d body lines, not the %d sent", id, len(body), len(large))
		}
	}
	q.ExpectCmd(205, "QUIT")
}

// TestFeederFullDiskCountsWriteFailuresInARow (D-418): what the back-off counts when writes to
// the open spool file fail. Nine such articles, each followed by one that is refused for what
// it is (a missing header, a filtered group, too large, a duplicate), do not end the session:
// the refused ones do not count. An article stored then sets the count back to 0, so the
// session ends (400) only after ten more, again with a refused one after each: those do not
// set the count back.
// **Fails** on main 77569938: no 400 at all.
func TestFeederFullDiskCountsWriteFailuresInARow(t *testing.T) {
	s, full := fullSpoolSite(t, SiteOptions{
		Config:    map[string]string{"feedermaxartsize": "8192"},
		Newsfeeds: strings.Replace(DefaultNewsfeeds, "addgroup *\n", "addgroup *\n    filter e2e.unwanted\n", 1),
	}, 0)
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	dup := msgID(t)
	dupArt := newArticle(dup, "e2e.test", "stored before", "body")
	fullSpoolTake(t, p, 239, dup, dupArt, "", "TAKETHIS before the disk is full")

	noRoom := func(n int) {
		t.Helper()
		id := msgID(t)
		fullSpoolTake(t, p, 431, id, newArticle(id, "e2e.test", "full disk", "body"), "FileWriteError", fmt.Sprintf("TAKETHIS %d on a full disk", n))
	}
	refused := func(n int) {
		t.Helper()
		id := msgID(t)
		art, why := newArticle(id, "e2e.test", "refused", "body"), ""
		switch n % 4 {
		case 0:
			why = "MissingHeader"
			art = slices.DeleteFunc(art, func(l string) bool { return strings.HasPrefix(l, "Subject:") })
		case 1:
			why = "GroupFilter"
			art = newArticle(id, "e2e.unwanted", "refused", "body")
		case 2:
			why = "TooBig"
			art = newArticle(id, "e2e.test", "refused", fullSpoolBody(200)...)
		case 3:
			id, art = dup, dupArt
		}
		fullSpoolTake(t, p, 439, id, art, why, fmt.Sprintf("refused TAKETHIS %d (%s)", n, why))
	}

	full(true)
	for i := 1; i < spoolBackOffAfter; i++ {
		noRoom(i)
		refused(i)
	}
	full(false)
	id := msgID(t)
	fullSpoolTake(t, p, 239, id, newArticle(id, "e2e.test", "room again", "body"), "", "TAKETHIS after room was made")
	full(true)
	for i := 1; i <= spoolBackOffAfter; i++ {
		noRoom(i)
		if i < spoolBackOffAfter {
			refused(i)
		}
	}
	fullSpoolEnded(t, p)
}

// spoolFullSource makes write() to a spool file (B.*) behave as on a disk that has filled up,
// while the file SPOOLFULL_FLAG exists: the process can write SPOOLFULL_ROOM more bytes to
// spool files, a write that is larger than what is left is a short one, and then each fails
// with ENOSPC.
const spoolFullSource = `#define _GNU_SOURCE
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
static int
spoolfile(int fd)
{
    char path[4096];
    const char *base;

    path[0] = 0;
    fdpath(fd, path, sizeof(path));
    base = strrchr(path, '/');
    base = base ? base + 1 : path;
    return(strncmp(base, "B.", 2) == 0);
}

ssize_t
write(int fd, const void *buf, size_t n)
{
    static ssize_t (*real)(int, const void *, size_t);
    static size_t room;
    static int full;
    const char *flag = getenv("SPOOLFULL_FLAG");
    const char *left = getenv("SPOOLFULL_ROOM");
    ssize_t r;

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (flag == NULL || left == NULL || access(flag, F_OK) != 0) {
	full = 0;
	return(real(fd, buf, n));
    }
    if (!spoolfile(fd))
	return(real(fd, buf, n));
    if (!full) {
	full = 1;
	room = (size_t)atol(left);
    }
    if (room == 0) {
	errno = ENOSPC;
	return(-1);
    }
    r = real(fd, buf, (n < room) ? n : room);
    if (r > 0)
	room -= (size_t)r;
    return(r);
}
`
