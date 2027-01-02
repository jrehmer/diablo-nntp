package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// listWriteFailSource is an LD_PRELOAD shim: the first write() to a file whose name ends in
// dexpover.dat writes 4 bytes only, as on a disk that gets full, and each later one fails. Before
// it fails, another process, as a dexpire for other spools, adds a hash to the list if it can lock
// it.
const listWriteFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>
/*FDPATH*/
ssize_t
write(int fd, const void *buf, size_t len)
{
    static int calls;
    char path[4096];
    size_t n;

    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    if (n >= 12 && strcmp(path + n - 12, "dexpover.dat") == 0) {
	if (calls++ > 0) {
	    pid_t pid = fork();

	    if (pid == 0) {
		struct flock fl = { 0 };

		fl.l_type = F_WRLCK;
		fl.l_whence = SEEK_SET;
		if (fcntl(fd, F_SETLK, &fl) == 0)
		    ((ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write"))(fd, "abcdefgh", 8);
		_exit(0);
	    }
	    waitpid(pid, NULL, 0);
	    errno = ENOSPC;
	    return -1;
	}
	len = len > 4 ? 4 : len;
    }
    return ((ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write"))(fd, buf, len);
}
`

// TestDexpireListError (D-795): "dexpire -a -o" whose list for dexpireover is on a full disk
// (/dev/full) or takes only half a hash. The article expires all the same, dexpire names the file
// and ends with status 1, and no half hash stays in the list: dexpireover would read those that
// later runs add wrongly. Another dexpire cannot add to the list between the failed write and the
// repair, which would cut its hash off. Fails before: status 0 and no message. A list that cannot be opened:
// TestDexpireOverListUnwritable.
func TestDexpireListError(t *testing.T) {
	const old = "12345678" // the hash of an earlier run
	for _, name := range []string{"full", "half"} {
		t.Run(name, func(t *testing.T) {
			var env []string
			if name == "half" {
				env = []string{lockFaultEnv(preloadShim(t, "listwrite", listWriteFailSource))}
			}
			if name == "full" {
				if f, err := os.OpenFile("/dev/full", os.O_WRONLY|os.O_APPEND, 0); err != nil {
					t.Skip("needs /dev/full")
				} else {
					f.Close()
				}
			}
			s := NewSite(t, SiteOptions{SpoolCtl: "spool 00\n    minfree 1m\n    keeptime 1\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n"})
			id := s.Inject(t, "e2e.test", 1)[0]
			dir := articleSpoolDir(t, s)
			time.Sleep(2 * time.Second) // past keeptime 1 (seconds)
			newerSpoolDir(t, s)
			list := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "db")), "dexpover.dat")
			var err error
			switch name {
			case "full":
				err = os.Symlink("/dev/full", list)
			case "half":
				err = os.WriteFile(list, []byte(old), 0o640)
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := runWith(t, s, "", env, "dexpire", "-a", "-o", "-v")
			if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, "Error writing "+list+": ") {
				t.Errorf("dexpire -a -o: exit status %d, want 1 and %q:\n%s", got, "Error writing "+list, out)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("the spool directory is still there (%v):\n%s", err, out)
			}
			if name == "half" {
				if b, err := os.ReadFile(list); err != nil || string(b) != old {
					t.Errorf("the list has %q (%v), want %q", b, err, old)
				}
			}
			if ex := secondPassHistoryEx(t, s, id); ex != "expired" {
				t.Errorf("the article is %q in the history, want expired", ex)
			}
		})
	}
}
