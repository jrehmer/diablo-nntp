package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listFailSource is an LD_PRELOAD shim for stdio: before the LISTFAIL_CALL-th fgets() of a
// stream of the file LISTFAIL_FILE, its descriptor is replaced by a write-only one, so that
// this read and every later one fails (EBADF) and the stream has its error flag set. The
// stream is made unbuffered at the first call: nothing is read ahead. __fgets_chk is fgets()
// as a build with _FORTIFY_SOURCE calls it.
const listFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>

static void
fail(FILE *f)
{
    static int calls;
    const char *file = getenv("LISTFAIL_FILE");
    const char *at = getenv("LISTFAIL_CALL");
    struct stat a, b;

    if (file == NULL || at == NULL || stat(file, &a) != 0 ||
	fstat(fileno(f), &b) != 0 || a.st_dev != b.st_dev || a.st_ino != b.st_ino)
	return;
    if (++calls == 1)
	setvbuf(f, NULL, _IONBF, 0);
    if (calls == atoi(at)) {
	int fd = open("/dev/null", O_WRONLY);

	dup2(fd, fileno(f));
	close(fd);
	fprintf(stderr, "listfail: reads fail from call %d\\n", calls);
    }
}

char *
fgets(char *s, int size, FILE *f)
{
    static char *(*real)(char *, int, FILE *);

    if (real == NULL)
	real = (char *(*)(char *, int, FILE *))dlsym(RTLD_NEXT, "fgets");
    fail(f);
    return real(s, size, f);
}

#ifdef __GLIBC__
char *
__fgets_chk(char *s, size_t len, int size, FILE *f)
{
    (void)len;
    return fgets(s, size, f);
}
#endif
`

// TestDgrpctlCheckgroupsReadError (D-351): checkgroups took a read error for the end of the
// list. With exec every group of the hierarchy not read yet was deleted, and the status was
// 0. Now nothing is added, changed or deleted, no command is printed, and the status is 1.
// The preloaded library makes the third line of the list fail to read. A directory as the
// file (where it cannot be read) is refused the same way; that part needs no preloaded
// library. Fails before: the groups are deleted (or printed as to delete) and the status
// is 0.
func TestDgrpctlCheckgroupsReadError(t *testing.T) {
	list := "e2e.test\tNew description.\ne2e.added\tAdded.\ne2e.keep1\tOne.\ne2e.keep2\tTwo.\n"
	kept := []string{"e2e.test", "e2e.keep1", "e2e.keep2"}
	for _, mode := range [][]string{{"checkgroups"}, {"checkgroups", "exec"}} {
		for _, what := range []string{"read error", "directory"} {
			t.Run(strings.Join(mode, " ")+"/"+what, func(t *testing.T) {
				s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: kept, NoStart: true})
				file := filepath.Join(s.Dir, "list.txt")
				var env []string
				if what == "directory" {
					file = s.Dir
					if _, err := os.ReadFile(file); err == nil {
						t.Skip("read(2) of a directory does not fail on this platform")
					}
				} else {
					so := preloadShim(t, "listfail", listFailSource)
					s.WriteFile(t, "list.txt", list)
					env = []string{"LD_PRELOAD=" + so, "LISTFAIL_FILE=" + file, "LISTFAIL_CALL=3"}
				}
				before := s.ReadFile(t, "dactive.kp")
				out, err := runWith(t, s, "", env, "dgrpctl", append(mode, file)...)
				if got := exitCode(t, out, err); got != 1 {
					t.Errorf("exit status %d, want 1\n%s", got, out)
				}
				if !strings.Contains(out, ">> checkgroups: cannot read "+file+": ") {
					t.Errorf("no \"cannot read\" line:\n%s", out)
				}
				if what == "read error" && !strings.Contains(out, "listfail: reads fail") {
					t.Fatalf("the read did not fail:\n%s", out)
				}
				if strings.Contains(out, "dgrpctl ") || strings.Contains(out, ">> Checkgroups:") {
					t.Errorf("something was done or proposed:\n%s", out)
				}
				if after := s.ReadFile(t, "dactive.kp"); after != before {
					t.Errorf("the active file changed:\n%s\n%s", out, after)
				}
			})
		}
	}
}

// lastAllocFailSource is an LD_PRELOAD shim: the first realloc() to ALLOCFAIL_SIZE bytes
// fails.
const lastAllocFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>

void *
realloc(void *ptr, size_t size)
{
    static void *(*real)(void *, size_t);
    static int failed;
    const char *at = getenv("ALLOCFAIL_SIZE");

    if (real == NULL)
	real = (void *(*)(void *, size_t))dlsym(RTLD_NEXT, "realloc");
    if (!failed && at != NULL && size == (size_t)atol(at)) {
	failed = 1;
	if (write(2, "allocfail\n", 10) != 10)
	    abort();
	errno = ENOMEM;
	return NULL;
    }
    return real(ptr, size);
}
`

// TestDgrpctlCheckgroupsNoMemory (D-351): the allocation for the last line of a list, which
// has no newline, fails after fgets() has set the end of the file. The list was taken as
// whole, and exec deleted the group of that line with status 0. Now nothing is changed or
// proposed and the status is 1. Fails before.
func TestDgrpctlCheckgroupsNoMemory(t *testing.T) {
	// a last line of 200 bytes: the only allocation of 402 ((200+1)*2)
	last := "e2e.last\t" + strings.Repeat("x", 200-len("e2e.last\t"))
	for _, mode := range [][]string{{"checkgroups"}, {"checkgroups", "exec"}} {
		t.Run(strings.Join(mode, " "), func(t *testing.T) {
			so := preloadShim(t, "allocfail", lastAllocFailSource)
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.keep", "e2e.last"}, NoStart: true})
			s.WriteFile(t, "list.txt", "e2e.keep\tKept.\n"+last)
			before := s.ReadFile(t, "dactive.kp")
			out, err := runWith(t, s, "", []string{"LD_PRELOAD=" + so, "ALLOCFAIL_SIZE=402"},
				"dgrpctl", append(mode, filepath.Join(s.Dir, "list.txt"))...)
			if !strings.Contains(out, "allocfail\n") {
				t.Fatalf("no allocation failed:\n%s", out)
			}
			if got := exitCode(t, out, err); got != 1 {
				t.Errorf("exit status %d, want 1\n%s", got, out)
			}
			if !strings.Contains(out, ">> checkgroups: cannot read ") || strings.Contains(out, "dgrpctl ") ||
				strings.Contains(out, ">> Checkgroups:") {
				t.Errorf("want only the \"cannot read\" line:\n%s", out)
			}
			if after := s.ReadFile(t, "dactive.kp"); after != before {
				t.Errorf("the active file changed:\n%s\n%s", out, after)
			}
		})
	}
}
