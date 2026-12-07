package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// mapFaultSource makes mmap() of the file named MAPFAULT_FILE (the last part of its path)
// fail with ENOMEM while the file MAPFAULT_FLAG exists, and marks each refusal. Every other
// mmap(), anonymous ones too, goes through.
const mapFaultSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
/*MARK*/
static int
refused(int fd)
{
    const char *flag = getenv("MAPFAULT_FLAG");
    const char *name = getenv("MAPFAULT_FILE");
    char path[4096];
    size_t n, l;

    if (fd < 0 || flag == NULL || name == NULL || access(flag, F_OK) != 0)
	return 0;
    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    l = strlen(name);
    if (n <= l || path[n - l - 1] != '/' || strcmp(path + n - l, name) != 0)
	return 0;
    shim_mark("refused mmap of %s", path);
    return 1;
}

void *
mmap(void *addr, size_t len, int prot, int flags, int fd, off_t off)
{
    static void *(*real)(void *, size_t, int, int, int, off_t);

    if (real == NULL)
	real = (void *(*)(void *, size_t, int, int, int, off_t))dlsym(RTLD_NEXT, "mmap");
    if (refused(fd)) {
	errno = ENOMEM;
	return MAP_FAILED;
    }
    return real(addr, len, prot, flags, fd, off);
}

#ifdef __GLIBC__	/* with _FILE_OFFSET_BITS=64 the program calls mmap64 */
void *
mmap64(void *addr, size_t len, int prot, int flags, int fd, off64_t off)
{
    static void *(*real)(void *, size_t, int, int, int, off64_t);

    if (real == NULL)
	real = (void *(*)(void *, size_t, int, int, int, off64_t))dlsym(RTLD_NEXT, "mmap64");
    if (refused(fd)) {
	errno = ENOMEM;
	return MAP_FAILED;
    }
    return real(addr, len, prot, flags, fd, off);
}
#endif
`

// mapFaultSite starts a reader with dreader.access A (accessSetA: 127.0.0.1 gets e2e.test)
// and the mmap() fault injector for the access cache file name; with armed the injector
// refuses from the start. It returns the site, the flag file and the mark file.
func mapFaultSite(t *testing.T, name string, armed bool) (*Site, string, string) {
	t.Helper()
	so := preloadShim(t, "mapfault", withMark(mapFaultSource))
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail")
	mark := filepath.Join(dir, "mark")
	if armed {
		if err := os.WriteFile(flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: accessSetA, NoStart: true})
	s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, "MAPFAULT_FLAG="+flag, "MAPFAULT_FILE="+name)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s\nmarks:\n%s", generalLog(s), strings.Join(shimMarks(mark), "\n"))
		}
	})
	restartReader(t, s)
	return s, flag, mark
}

// listActive returns the groups LIST ACTIVE gives 127.0.0.1.
func listActive(t *testing.T, s *Site) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(215, "LIST ACTIVE")
	names := activeNames(c.ReadDotLines())
	c.ExpectCmd(205, "QUIT")
	return names
}

// countLogLines counts the lines of log that contain prefix and, after it, suffix.
func countLogLines(log, prefix, suffix string) int {
	n := 0
	for _, l := range strings.Split(log, "\n") {
		if i := strings.Index(l, prefix); i >= 0 && strings.Contains(l[i+len(prefix):], suffix) {
			n++
		}
	}
	return n
}

// TestAccessCacheMapFails: a process loads the access cache files into a new map and uses it
// only when every file is mapped. A preloaded mmap() refuses one of the five files (ENOMEM):
//   - kept: B is installed while the map of the file fails. The refusal is logged (once per
//     process), and the clients keep A's groups. Once mmap() works again, the next check
//     loads B, without a change of dreader.access.
//   - no map: the map fails from the start: the client gets the refusal of an empty map
//     (accessCacheRefusal); once mmap() works, it is served.
//
// **Fails** on 790a2f57: the map was used with the failed list, and its stamp taken. Without
// cache.groupdef, LIST ACTIVE is empty and stays so after the fault; without another file,
// a NULL list with its count is read (the process crashes).
func TestAccessCacheMapFails(t *testing.T) {
	a, b := []string{"e2e.test"}, []string{"e2e.other"}
	for _, name := range accessCacheFiles {
		t.Run("kept/"+name, func(t *testing.T) {
			s, flag, mark := mapFaultSite(t, name, false)
			if got := listActive(t, s); !slices.Equal(got, a) {
				t.Fatalf("with dreader.access A: groups %q, want %q", got, a)
			}
			if err := os.WriteFile(flag, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			s.WriteFile(t, "dreader.access", accessSetB)
			prefix := "Unable to map access cache " + filepath.Join(s.Dir, name) + " ("
			const suffix = "), keeping the one loaded; tried again on the next check"
			testkit.WaitFor(t, 15*time.Second, "the failed map of "+name+" in the log", func() bool {
				if got := listActive(t, s); !slices.Equal(got, a) {
					t.Fatalf("while %s cannot be mapped: groups %q, want A's %q", name, got, a)
				}
				return countLogLines(generalLog(s), prefix, suffix) > 0
			})
			for i := 0; i < 3; i++ {
				if got := listActive(t, s); !slices.Equal(got, a) {
					t.Fatalf("while %s cannot be mapped: groups %q, want A's %q", name, got, a)
				}
			}
			if len(shimMarked(mark, "refused mmap of")) == 0 {
				t.Fatalf("no mmap() of %s was refused", name)
			}
			if n := countLogLines(generalLog(s), prefix, suffix); n > 4 {
				t.Errorf("the failed map is logged %d times, want once per process", n)
			}
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			var got []string
			testkit.WaitFor(t, 15*time.Second, "B once "+name+" can be mapped, without a change of dreader.access", func() bool {
				got = listActive(t, s)
				return slices.Equal(got, b)
			})
		})
	}
	t.Run("no map", func(t *testing.T) {
		s, flag, mark := mapFaultSite(t, "cache.groupdef", true)
		for i := 0; i < 3; i++ {
			if g := strings.TrimSpace(waitGreeting(s.Addr, 10*time.Second)); !isAccessCacheRefusal(g) {
				t.Fatalf("client %d while cache.groupdef cannot be mapped: %q, want %q (with or without a period)", i, g, accessCacheRefusal)
			}
		}
		prefix := "Unable to map access cache " + filepath.Join(s.Dir, "cache.groupdef") + " ("
		const suffix = "), clients are refused; tried again on the next check"
		if n := countLogLines(generalLog(s), prefix, suffix); n == 0 || n > 4 {
			t.Errorf("the failed map is logged %d times, want once per process", n)
		}
		if len(shimMarked(mark, "refused mmap of")) == 0 {
			t.Fatalf("no mmap() of cache.groupdef was refused")
		}
		if err := os.Remove(flag); err != nil {
			t.Fatal(err)
		}
		testkit.WaitFor(t, 15*time.Second, "service once cache.groupdef can be mapped", func() bool {
			return strings.HasPrefix(readerGreeting(s.Addr), "201") // read, no post
		})
		if got := listActive(t, s); !slices.Equal(got, []string{"e2e.test"}) {
			t.Errorf("after the fault: groups %q, want [e2e.test]", got)
		}
	})
}
