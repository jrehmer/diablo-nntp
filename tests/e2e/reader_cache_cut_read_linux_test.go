package e2e

import (
	"slices"
	"strconv"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// cacheTailSource makes the first pread() of CACHETAIL_LEN bytes, which is that of the last line
// of a cache file (dreaderd/cache.c cacheEndsCut()), return CACHETAIL_RET (-1: EIO); when that is
// empty, every read works.
const cacheTailSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdlib.h>
#include <unistd.h>

#define TAIL_IO(readname, type) \
ssize_t readname(int fd, void *buf, size_t len, type off) \
{ \
    static int done; \
    __typeof__(&readname) real = dlsym(RTLD_NEXT, #readname); \
    const char *want = getenv("CACHETAIL_LEN"); \
    const char *ret = getenv("CACHETAIL_RET"); \
    if (!done && want && ret && *ret && len == strtoul(want, NULL, 10)) { \
	done = 1; \
	errno = EIO; \
	return atoi(ret); \
    } \
    return real(fd, buf, len, off); \
}
TAIL_IO(pread, off_t)
#ifdef __GLIBC__
TAIL_IO(pread64, off64_t)
#endif
`

// TestReaderCacheCutArticleReadFails (D-573): the last line of a cache file cannot be read, or
// only a part of it. It is not known then whether the article is cut, and the file is dropped.
// The article here is whole and has nothing of a cut one: that the server is asked for it a
// second time comes from the read alone, and when the read works it is asked once.
func TestReaderCacheCutArticleReadFails(t *testing.T) {
	so := preloadShim(t, "cachetail", cacheTailSource)
	n := len("\n" + cutReplyLine + "\r\n")
	for _, tc := range []struct {
		name, ret string
		asked     int // ARTICLE commands for three clients
	}{
		{"error", "-1", 2},
		{"short", strconv.Itoa(n - 1), 2},
		{"read works", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			id := msgID(t)
			head, body := splitArticle(newArticle(id, "e2e.test", "whole", "line 1", "line 2"))
			st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercache": "on"},
				Env: []string{lockFaultEnv(so), "CACHETAIL_LEN=" + strconv.Itoa(n), "CACHETAIL_RET=" + tc.ret}})
			for client := range 3 {
				c := s.Reader(t)
				c.ExpectCmd(220, "ARTICLE %s", id)
				if _, got := splitArticle(c.ReadDotLines()); !slices.Equal(got, body) {
					t.Errorf("client %d gets the body %q, want %q", client+1, got, body)
				}
				c.Close()
			}
			if k := spool.Count("ARTICLE"); k != tc.asked {
				t.Errorf("%d ARTICLE commands at the spool server for three clients, want %d", k, tc.asked)
			}
		})
	}
}
