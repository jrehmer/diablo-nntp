package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// Marks every mapping of a spool file, returns at most 4093 bytes from each pread() of one, and
// marks how many it returned.
const spoolPreadSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>
/*MARK*/
static int
spool_file(int fd)
{
    char link[64], path[4096];
    ssize_t n;

    if (fd < 0)
	return 0;
    snprintf(link, sizeof(link), "/proc/self/fd/%d", fd);
    if ((n = readlink(link, path, sizeof(path) - 1)) <= 0)
	return 0;
    path[n] = 0;
    return strstr(path, "/spool/news/D.") != NULL;
}

#define SPOOL_IO(mapname, readname, type) \
void *mapname(void *addr, size_t len, int prot, int flags, int fd, type off) \
{ \
    __typeof__(&mapname) real = dlsym(RTLD_NEXT, #mapname); \
    if (spool_file(fd)) \
	shim_mark("mapped"); \
    return real(addr, len, prot, flags, fd, off); \
} \
ssize_t readname(int fd, void *buf, size_t len, type off) \
{ \
    __typeof__(&readname) real = dlsym(RTLD_NEXT, #readname); \
    if (len > 4093 && spool_file(fd)) { \
	shim_mark("short"); \
	len = 4093; \
    } \
    ssize_t n = real(fd, buf, len, off); \
    if (n > 0 && spool_file(fd)) \
	shim_mark("read %ld", (long)n); \
    return n; \
}
SPOOL_IO(mmap, pread, off_t)
#ifdef __GLIBC__
SPOOL_IO(mmap64, pread64, off64_t)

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

// TestSpoolReadNotMapped: diablo (ARTICLE), dreadart and dnewslink read an article from the
// spool file the feeder appends to without mapping it, and whole when each read is cut short.
// On ZFS on Linux a mapping there can leave zeros in the page cache over the next article.
func TestSpoolReadNotMapped(t *testing.T) {
	so := preloadShim(t, "spoolpread", withMark(spoolPreadSource))
	mark := filepath.Join(t.TempDir(), "mark")
	env := []string{lockFaultEnv(so), "SHIM_MARK=" + mark}
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Env: env, Config: map[string]string{"wireformat": "on"}})
	s.Env = append(s.Env, env...)

	body := make([]string, 300)
	for i := range body {
		body[i] = strings.Repeat(string(rune('a'+i%26)), 70)
	}
	want := strings.Join(body, "\n")
	id := msgID(t)
	p := s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "pread", body...)))
	p.ExpectStatus(235, "IHAVE "+id)

	seen := 0
	check := func(who, got string) {
		t.Helper()
		if !strings.Contains(strings.ReplaceAll(got, "\r\n", "\n"), want) {
			t.Errorf("%s: the article is not whole (%d bytes)", who, len(got))
		}
		marks := shimMarks(mark)
		mapped, short := 0, 0
		for _, l := range marks[min(seen, len(marks)):] {
			if strings.HasSuffix(l, " mapped") {
				mapped++
			} else if strings.HasSuffix(l, " short") {
				short++
			}
		}
		seen = len(marks)
		if mapped > 0 || short == 0 {
			t.Errorf("%s: %d mappings of the spool file and %d short reads, want none and some", who, mapped, short)
		}
	}
	p.ExpectCmd(220, "ARTICLE %s", id)
	check("diablo", string(p.RawUntilDot()))
	p.ExpectCmd(205, "QUIT")
	check("dreadart", s.Run(t, "dreadart", id))

	s.waitQueue(t, OutLabel, 1)
	peer, _ := newPeer(t, &fakeserver.PeerOptions{})
	out := s.dnewslink(t, peer, OutLabel)
	arts := peer.Articles()
	if len(arts) != 1 {
		t.Fatalf("the peer got %d articles, want 1\n%s", len(arts), out)
	}
	check("dnewslink", strings.Join(arts[0], "\n"))
}
