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
