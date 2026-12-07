package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// dirGoneSource stands in for doverctl clean removing an empty group directory (#536 review
// F2): the first open() with O_CREAT of all processes whose path contains DIRGONE_FILE first
// removes the directory of that path (rmdir(), so only an empty one), then opens. It makes the
// marker "removed" in DIRGONE_DIR when rmdir() worked, "rmfailed" when not. With
// DIRGONE_MKDIR instead, the first mkdir() of all processes whose path ends in DIRGONE_MKDIR first
// removes the directory above it (a layout of two levels and more), with the same markers. Off
// unless DIRGONE_DIR is set.
const dirGoneSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

typedef int (*open_fn)(const char *, int, ...);

static int
open_real(const char *name, const char *path, int flags, mode_t mode)
{
    open_fn real = (open_fn)dlsym(RTLD_NEXT, name);

    if (real == NULL)
	real = (open_fn)dlsym(RTLD_NEXT, "open");
    return real(path, flags, mode);
}

static void
dirgone(const char *name, const char *path, int flags)
{
    const char *dir = getenv("DIRGONE_DIR");
    const char *file = getenv("DIRGONE_FILE");
    char p[4096];
    char d[4096];
    char *slash;
    int fd;

    if (dir == NULL || file == NULL || (flags & O_CREAT) == 0 || path == NULL ||
	strstr(path, file) == NULL)
	return;
    snprintf(p, sizeof(p), "%s/claim", dir);
    if ((fd = open_real(name, p, O_WRONLY | O_CREAT | O_EXCL, 0644)) < 0)
	return;
    close(fd);
    snprintf(d, sizeof(d), "%s", path);
    if ((slash = strrchr(d, '/')) == NULL)
	return;
    *slash = 0;
    snprintf(p, sizeof(p), "%s/%s", dir, rmdir(d) == 0 ? "removed" : "rmfailed");
    if ((fd = open_real(name, p, O_WRONLY | O_CREAT, 0644)) >= 0)
	close(fd);
}

static int
open_call(const char *name, const char *path, int flags, va_list ap)
{
    mode_t mode = 0;
    int e;

#ifdef O_TMPFILE
    if ((flags & O_CREAT) || (flags & O_TMPFILE) == O_TMPFILE)
#else
    if (flags & O_CREAT)
#endif
	mode = (mode_t)va_arg(ap, int);
    e = errno;
    dirgone(name, path, flags);
    errno = e;
    return open_real(name, path, flags, mode);
}

int
mkdir(const char *path, mode_t mode)
{
    static int (*real)(const char *, mode_t);
    const char *dir = getenv("DIRGONE_DIR");
    const char *suffix = getenv("DIRGONE_MKDIR");
    size_t n = path ? strlen(path) : 0;
    size_t m = suffix ? strlen(suffix) : 0;
    char p[4096];
    char d[4096];
    char *slash;
    int fd;

    if (real == NULL)
	real = (int (*)(const char *, mode_t))dlsym(RTLD_NEXT, "mkdir");
    if (dir != NULL && suffix != NULL && m > 0 && n >= m && strcmp(path + n - m, suffix) == 0) {
	snprintf(p, sizeof(p), "%s/mkclaim", dir);
	if ((fd = open_real("open", p, O_WRONLY | O_CREAT | O_EXCL, 0644)) >= 0) {
	    close(fd);
	    snprintf(d, sizeof(d), "%s", path);
	    if ((slash = strrchr(d, '/')) != NULL) {
		*slash = 0;
		snprintf(p, sizeof(p), "%s/%s", dir, rmdir(d) == 0 ? "removed" : "rmfailed");
		if ((fd = open_real("open", p, O_WRONLY | O_CREAT, 0644)) >= 0)
		    close(fd);
	    }
	}
    }
    return real(path, mode);
}

int
open(const char *path, int flags, ...)
{
    va_list ap;
    int r;

    va_start(ap, flags);
    r = open_call("open", path, flags, ap);
    va_end(ap);
    return r;
}

#ifdef __linux__	/* glibc with _FILE_OFFSET_BITS=64 */
int
open64(const char *path, int flags, ...)
{
    va_list ap;
    int r;

    va_start(ap, flags);
    r = open_call("open64", path, flags, ap);
    va_end(ap);
    return r;
}
#endif
`

// TestDreaderdOverDirRemovedBeforeCreate (#536 review F2, pre-existing): doverctl clean removes
// a group directory it finds empty (scanDirectory()). dreaderd's OpenOverInfo() makes the
// directory of a new over file (MakeGroupDirectory(), which finds it there or makes it) and then
// creates the file with xopen(O_CREAT); a clean that removed the directory in between made that
// xopen() fail with ENOENT, and the overview of the article was not written (IHAVE `400 Error
// writing data`). The same happens in the D-310 window: dreaderd finds the over file removed by
// clean and goes "again", and clean then removes the emptied directory. Now OpenOverInfo() makes
// the directory again on ENOENT (three times at most).
//
// Input: readergrouphash hierarchy; the first article of e2e.test from the feed peer; a
// preloaded open() removes the empty directory e2e/ just before dreaderd's create of
// e2e/o.0.e2e.test (dirGoneSource). Expected: IHAVE 235, the over file has its header, OVER 1
// gives the article. **Fails** on c5de1d87: IHAVE 400, no over file.
func TestDreaderdOverDirRemovedBeforeCreate(t *testing.T) {
	so := preloadShim(t, "dirgone", dirGoneSource)
	marks := t.TempDir()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Env:    []string{lockFaultEnv(so), "DIRGONE_DIR=" + marks, "DIRGONE_FILE=o.0.e2e.test"},
	})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	over := filepath.Join(home, "e2e", "o.0.e2e.test")

	id := msgID(t)
	art := newArticle(id, "e2e.test", "group directory removed", "body")
	head, body := splitArticle(art)
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p := s.dialFrom(t, PeerIP)
	code, line, _, ferr := p.TryIhave(id, []byte(strings.Join(art, "\r\n")+"\r\n"))
	p.TryCmd("QUIT") // dreaderd may have closed the feed after an error
	if _, err := os.Stat(filepath.Join(marks, "removed")); err != nil {
		_, rmerr := os.Stat(filepath.Join(marks, "rmfailed"))
		t.Fatalf("test setup: the group directory was not removed before the create of the over file (rmdir failed: %v; IHAVE %d %s)",
			rmerr == nil, code, line)
	}
	if ferr != nil || code != 235 {
		t.Errorf("IHAVE of the first article: %d %s %v, want 235", code, line, ferr)
	}
	if ok, why := overHeadOK(over, "e2e.test"); !ok {
		t.Errorf("over file of e2e.test: %s", why)
	}

	c := s.Reader(t)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		_, line := c.Cmd("GROUP e2e.test")
		if f := strings.Fields(line); len(f) > 1 && f[0] == "211" && f[1] != "0" || time.Now().After(deadline) {
			break
		}
	}
	if code, line := c.Cmd("OVER 1"); code != 224 {
		t.Errorf("OVER 1: %s, want 224 and the article", line)
	} else if lines := c.ReadDotLines(); len(lines) != 1 || !strings.Contains(lines[0], id) {
		t.Errorf("OVER 1: %q, want one line with %s", lines, id)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestDreaderdOverDirRemovedBeforeMkdir (#536 review r2 R1, pre-existing area): in a layout with
// two directory levels (hierarchy: e2e.sub.test has e2e/sub/), MakeGroupDirectory() finds e2e/
// and then makes e2e/sub/; a doverctl clean that removes the empty e2e/ in between makes that
// mkdir() fail with ENOENT. OpenOverInfo() logged "Error on overview dir open/create" first and
// then looked at errno for its retry (cf0496dd), or lost the overview (c5de1d87). Now it makes
// the directories again before it logs anything.
//
// Input: readergrouphash hierarchy; group e2e.sub.test; the group home has an empty e2e/; the
// first article of e2e.sub.test from the feed peer; a preloaded mkdir() removes e2e/ just before
// dreaderd's mkdir() of e2e/sub (dirGoneSource, DIRGONE_MKDIR). Expected: IHAVE 235, the over file
// e2e/sub/o.0.e2e.sub.test has its header, OVER 1 gives the article, and the general log has no
// "Error on overview". **Fails** on cf0496dd (the error line is logged) and on c5de1d87 (IHAVE 400).
func TestDreaderdOverDirRemovedBeforeMkdir(t *testing.T) {
	so := preloadShim(t, "dirgone", dirGoneSource)
	marks := t.TempDir()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.sub.test"},
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Env:    []string{lockFaultEnv(so), "DIRGONE_DIR=" + marks, "DIRGONE_MKDIR=/e2e/sub"},
	})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	if err := os.MkdirAll(filepath.Join(home, "e2e"), 0o755); err != nil {
		t.Fatal(err)
	}
	over := filepath.Join(home, "e2e", "sub", "o.0.e2e.sub.test")

	id := msgID(t)
	art := newArticle(id, "e2e.sub.test", "outer group directory removed", "body")
	head, body := splitArticle(art)
	st.AddArticle("e2e.sub.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p := s.dialFrom(t, PeerIP)
	code, line, _, ferr := p.TryIhave(id, []byte(strings.Join(art, "\r\n")+"\r\n"))
	p.TryCmd("QUIT") // dreaderd may have closed the feed after an error
	if _, err := os.Stat(filepath.Join(marks, "removed")); err != nil {
		_, rmerr := os.Stat(filepath.Join(marks, "rmfailed"))
		t.Fatalf("test setup: e2e/ was not removed before the mkdir() of e2e/sub (rmdir failed: %v; IHAVE %d %s)",
			rmerr == nil, code, line)
	}
	if ferr != nil || code != 235 {
		t.Errorf("IHAVE of the first article: %d %s %v, want 235", code, line, ferr)
	}
	if ok, why := overHeadOK(over, "e2e.sub.test"); !ok {
		t.Errorf("over file of e2e.sub.test: %s", why)
	}
	if g := generalLog(s); strings.Contains(g, "Error on overview") {
		t.Errorf("an error was logged for the directory made again")
	}

	c := s.Reader(t)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		_, line := c.Cmd("GROUP e2e.sub.test")
		if f := strings.Fields(line); len(f) > 1 && f[0] == "211" && f[1] != "0" || time.Now().After(deadline) {
			break
		}
	}
	if code, line := c.Cmd("OVER 1"); code != 224 {
		t.Errorf("OVER 1: %s, want 224 and the article", line)
	} else if lines := c.ReadDotLines(); len(lines) != 1 || !strings.Contains(lines[0], id) {
		t.Errorf("OVER 1: %q, want one line with %s", lines, id)
	}
	c.ExpectCmd(205, "QUIT")
}
