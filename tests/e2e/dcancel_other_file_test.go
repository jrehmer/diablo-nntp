package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dirSwapSource is an LD_PRELOAD shim for dcancel. dcancel asks for its process ID for the name of
// its copy, when it has the spool file $DIRSWAP open. The shim then does what dexpire and diablo can
// do at that moment: the directory of the file goes away, and a new one holds $DIRSWAP_NEW. With
// $DIRSWAP_LATE it does so when dcancel has just removed its empty copy.
const dirSwapSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static void
dirswap(void)
{
    const char *file = getenv("DIRSWAP");
    static int done;
    struct stat a, b;
    char dir[4096], gone[4096];
    int fd;

    if (done || file == NULL || stat(file, &a) != 0)
	return;
    for (fd = 3; fd < 256; ++fd) {
	if (fstat(fd, &b) == 0 && a.st_dev == b.st_dev && a.st_ino == b.st_ino)
	    break;
    }
    if (fd == 256)
	return;
    done = 1;
    snprintf(dir, sizeof(dir), "%s", file);
    *strrchr(dir, '/') = 0;
    snprintf(gone, sizeof(gone), "%s.gone", getenv("DIRSWAP_NEW"));
    if (rename(dir, gone) != 0 || mkdir(dir, 0755) != 0 || rename(getenv("DIRSWAP_NEW"), file) != 0)
	perror("dirswap");
}

pid_t
getpid(void)
{
    if (getenv("DIRSWAP_LATE") == NULL)
	dirswap();
    return ((pid_t (*)(void))dlsym(RTLD_NEXT, "getpid"))();
}

int
remove(const char *path)
{
    int r = ((int (*)(const char *))dlsym(RTLD_NEXT, "remove"))(path);

    if (r == 0 && getenv("DIRSWAP_LATE") != NULL && strstr(path, "/.dcancel.") != NULL)
	dirswap();
    return r;
}
`

// TestDcancelOtherFile (D-661): while dcancel -s reads a spool file, dexpire removes the directory and
// diablo makes it again, with a new file of the same name. Expected, when dcancel would put its copy in
// place ("last"), when it would remove the emptied file ("all"), and when the directory changes between
// the removal of the empty copy and that of the file ("late"): the new file and the history stay as they
// are, dcancel leaves no copy, says why and exits 1. Fails before the fix: the new file is lost.
func TestDcancelOtherFile(t *testing.T) {
	so := preloadShim(t, "dirswap", dirSwapSource)
	for mode, from := range map[string]int{"last": 2, "all": 0, "late": 0} {
		t.Run(mode, func(t *testing.T) {
			s, ids, path, old := cancelOffsetSite(t, false, false)
			want := bytes.ReplaceAll(old, []byte("offset-"), []byte("newer--"))
			// In the spool, as the shim renames it to its place.
			other := filepath.Join(filepath.Dir(filepath.Dir(path)), "other")
			if err := os.WriteFile(other, want, 0o644); err != nil {
				t.Fatal(err)
			}
			history := mustRead(t, filepath.Join(s.Dir, "dhistory"))
			env := []string{lockFaultEnv(so), "DIRSWAP=" + path, "DIRSWAP_NEW=" + other}
			if mode == "late" {
				env = append(env, "DIRSWAP_LATE=1")
			}
			out, err := runWith(t, s, strings.Join(ids[from:], "\n")+"\n", env, "dcancel", "-s")
			if !fileExists(other + ".gone") {
				t.Fatalf("the directory was not changed:\n%s", out)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(out, "another file has this name now") {
				t.Errorf("dcancel -s: %v, want exit status 1 and the reason:\n%s", err, out)
			}
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, want) {
				t.Errorf("the new file was changed: %v", err)
			}
			if mustRead(t, filepath.Join(s.Dir, "dhistory")) != history {
				t.Error("dcancel changed the history")
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".dcancel.*")); len(left) != 0 {
				t.Errorf("dcancel left %v", left)
			}
		})
	}
}
