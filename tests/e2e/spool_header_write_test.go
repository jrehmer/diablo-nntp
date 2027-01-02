package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// TestFeederSpoolHeaderWriteFailureTryAgain (D-458): the write of the small header that diablo
// puts in front of each article in the spool fails once (ENOSPC), nothing else. The article is
// not taken: 431 (TAKETHIS) or 436 (IHAVE), not in the history (STAT 430), and the spool file is
// cut back to where the article began. Offered again it is taken, and it and the articles before
// and after it are read back whole. A compressed spool (compresslvl) writes the header twice,
// before the article and again when the stored length is known: each of the two fails in a case
// of its own. In the "short" cases the first 10 bytes of the header are written before the
// failure.
// **Fails** on main 77569938: 239 to the TAKETHIS. ARTICLE then answers 430, except where only
// the second header of a compressed article failed: that one keeps a wrong stored length.
func TestFeederSpoolHeaderWriteFailureTryAgain(t *testing.T) {
	so := preloadShim(t, "spoolheader", spoolHeaderFaultSource)
	for _, tc := range []struct {
		name, spoolCtl string
		nth, short     int
	}{
		{"plain", DefaultSpoolCtl, 1, 0},
		{"plain-short", DefaultSpoolCtl, 1, 10},
		{"compressed-first", compressedSpoolCtl, 1, 0},
		{"compressed-first-short", compressedSpoolCtl, 1, 10},
		{"compressed-second", compressedSpoolCtl, 2, 0},
		{"compressed-second-short", compressedSpoolCtl, 2, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flag := filepath.Join(t.TempDir(), "fail")
			s := NewSite(t, SiteOptions{SpoolCtl: tc.spoolCtl, Env: []string{lockFaultEnv(so),
				"SPOOLHDR_FLAG=" + flag, "SPOOLHDR_NTH=" + strconv.Itoa(tc.nth), "SPOOLHDR_SHORT=" + strconv.Itoa(tc.short)}})
			testSpoolHeaderWriteFailure(t, s, flag)
		})
	}
}

func testSpoolHeaderWriteFailure(t *testing.T, s *Site, flag string) {
	fail := func(on bool) {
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
	var ids []string
	bodies := map[string][]string{}
	article := func(what string, lines int) (string, []string) {
		id := msgID(t)
		ids = append(ids, id)
		bodies[id] = append([]string{what}, fullSpoolBody(lines)...)
		return id, newArticle(id, "e2e.test", what, bodies[id]...)
	}
	ihave := func(c *client.Conn, want int, id string, art []string, what string) {
		t.Helper()
		c.ExpectCmd(335, "IHAVE %s", id)
		c.MustSend(client.Stuff(art))
		c.ExpectStatus(want, what)
	}

	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	id, art := article("before", 5)
	fullSpoolTake(t, p, 239, id, art, "", "TAKETHIS before the failure")

	id, art = article("offered with TAKETHIS", 30)
	fail(true)
	fullSpoolTake(t, p, 431, id, art, "FileWriteError", "TAKETHIS with a failed header write")
	p.ExpectCmd(430, "STAT %s", id)
	fail(false)
	fullSpoolTake(t, p, 239, id, art, "", "the same TAKETHIS again")
	id, art = article("between", 5)
	fullSpoolTake(t, p, 239, id, art, "", "TAKETHIS after the failure")

	// The session ends right after a failure: nothing of that article stays in the file.
	size := spoolBytes(t, s)
	id, art = article("offered with IHAVE", 30)
	fail(true)
	ihave(p, 436, id, art, "IHAVE with a failed header write")
	p.ExpectCmd(430, "STAT %s", id)
	p.ExpectCmd(205, "QUIT")
	for _, f := range spoolFiles(t, s) {
		testkit.WaitFor(t, 10*time.Second, "the session to let go of the spool file", func() bool { return spoolLockPid(t, f) == 0 })
	}
	if n := spoolBytes(t, s); n != size {
		t.Errorf("the spool files have %d bytes after the failed article, want %d as before it", n, size)
	}
	fail(false)

	q := s.Peer(t)
	ihave(q, 235, id, art, "the same IHAVE again")
	id, art = article("after", 5)
	ihave(q, 235, id, art, "IHAVE after the failure")
	for _, id := range ids {
		if body := fetchBody(t, q, id); !slices.Equal(body, bodies[id]) {
			t.Errorf("ARTICLE %s (%s): %d body lines, not the %d sent", id, bodies[id][0], len(body), len(bodies[id]))
		}
	}
	q.ExpectCmd(205, "QUIT")

	logged := generalLog(s) + s.Proc.Stderr()
	for _, want := range []string{"spool article header write failed: No space left on device", "Error writing article file (No space left on device)"} {
		if n := strings.Count(logged, want); n != 1 {
			t.Errorf("%q is logged %d times, want once in ten seconds:\n%s", want, n, logged)
		}
	}
}

// spoolBytes returns the size of all spool files together.
func spoolBytes(t *testing.T, s *Site) int64 {
	t.Helper()
	var n int64
	for _, f := range spoolFiles(t, s) {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		n += st.Size()
	}
	return n
}

// spoolHeaderFaultSource makes one write() of a spool article header fail with ENOSPC, after
// SPOOLHDR_SHORT bytes of it: the SPOOLHDR_NTH one since the file SPOOLHDR_FLAG appeared. The
// header is known by its two magic bytes and its own length in the fourth (SpoolArtHdr,
// lib/defs.h), in a write to a spool file (B.*).
const spoolHeaderFaultSource = `#define _GNU_SOURCE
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
    static int seen;		/* header writes since the flag appeared */
    static int rest;		/* the next write is the rest of a short one */
    const unsigned char *b = buf;
    const char *flag = getenv("SPOOLHDR_FLAG");
    const char *nth = getenv("SPOOLHDR_NTH");
    const char *part = getenv("SPOOLHDR_SHORT");

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (flag == NULL || nth == NULL || part == NULL || access(flag, F_OK) != 0) {
	seen = rest = 0;
	return(real(fd, buf, n));
    }
    if (rest && spoolfile(fd)) {
	rest = 0;
	errno = ENOSPC;
	return(-1);
    }
    if (n > 4 && b[0] == 0xff && b[1] == 0x99 && b[3] == n && spoolfile(fd) &&
	++seen == atoi(nth)
    ) {
	if (atoi(part) > 0) {
	    rest = 1;
	    return(real(fd, buf, (size_t)atoi(part)));
	}
	errno = ENOSPC;
	return(-1);
    }
    return(real(fd, buf, n));
}
`
