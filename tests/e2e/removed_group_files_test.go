package e2e

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// removedGroupTools are the two programs that remove the overview files of no group.
var removedGroupTools = []struct {
	name string
	args []string
}{
	{"doverctl", []string{"-v", "clean"}},
	{"dexpireover", []string{"-a", "-v"}},
}

// TestRemovedGroupFiles (D-323): two groups have the same crc file name hash, so the one that
// gets its first article later has iteration 1 in its file names (`over.0.<hash>.1`). One of the
// two is removed with dgrpctl rmgroup while dreaderd runs.
// Expected: `doverctl clean` and `dexpireover -a` remove the over and data files of the removed
// group, also when it was the one with iteration 1. The files of the other group do not change,
// and its articles can be read, the old one and a new one.
// **Fails** without the fix when the group with iteration 1 is removed: its files stay.
func TestRemovedGroupFiles(t *testing.T) {
	for _, tool := range removedGroupTools {
		for _, tc := range []struct {
			name          string
			removed, kept int // iteration of the removed and of the other group
		}{
			{"iteration_1_removed", 1, 0},
			{"iteration_0_removed", 0, 1},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				st, spool := spoolStore(t)
				groups := []string{crcCollideA, crcCollideB} // by iteration
				s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{"e2e.test"}, groups...)})
				dir, hash := groupFiles(t, s, crcCollideA)
				if d, h := groupFiles(t, s, crcCollideB); d != dir || h != hash {
					t.Fatalf("test setup: %s and %s do not share a file name hash", crcCollideA, crcCollideB)
				}
				dir = filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), dir)
				c := s.Reader(t)
				feed := func(group, count string) {
					feedReader(t, s, st, "e2e.test", newArticle(msgID(t), group, "subject", "body"))
					testkit.WaitFor(t, testkit.Deadline(), "GROUP "+group+" with "+count+" articles", func() bool {
						_, line := c.Cmd("GROUP %s", group)
						return strings.HasPrefix(line, "211 "+count+" ")
					})
				}
				files := [2][2]string{}
				for i, g := range groups {
					feed(g, "1")
					end := hash + []string{"", ".1"}[i]
					files[i] = [2]string{filepath.Join(dir, "over.0."+end), filepath.Join(dir, "data.0."+end)}
					if b, err := os.ReadFile(files[i][0]); err != nil || !bytes.Contains(b[:272], []byte(g+"\x00")) {
						t.Fatalf("test setup: %s is not the over file of %s: %v", files[i][0], g, err)
					}
				}
				var before [2][]byte
				for i, f := range files[tc.kept] {
					b, err := os.ReadFile(f)
					if err != nil {
						t.Fatalf("test setup: %v", err)
					}
					before[i] = b
				}
				s.Run(t, "dgrpctl", "rmgroup", groups[tc.removed])

				out := s.Run(t, tool.name, tool.args...)

				for _, f := range files[tc.removed] {
					if _, err := os.Stat(f); !os.IsNotExist(err) {
						t.Errorf("%s of the removed group is still there (%v)", filepath.Base(f), err)
					}
				}
				for i, f := range files[tc.kept] {
					if b, err := os.ReadFile(f); err != nil {
						t.Errorf("%s of the other group: %v", filepath.Base(f), err)
					} else if !bytes.Equal(b, before[i]) {
						t.Errorf("%s of the other group was changed", filepath.Base(f))
					}
				}
				feed(groups[tc.kept], "2")
				if got := overLines(t, c, "OVER 1-"); len(got) != 2 {
					t.Errorf("OVER 1- in the other group: %d articles, want 2", len(got))
				}
				if t.Failed() {
					t.Logf("%s:\n%s", tool.name, out)
				}
			})
		}
	}
}

// TestRemovedGroupFilesKept (D-323): files of an iteration that no group has in dactive.kp, which
// stay because they can be the files of a group that is there.
// Setup: the group A with the files of iteration 0, and over and data files of iteration 1 with
// the same hash. In the cases setup_* the group B with the same hash is in dactive.kp with
// iteration 0, as it is until dreaderd has made its files and written ITER: its over file of
// iteration 1 is missing, empty, cut short, filled with zeros or complete. In the other cases A
// is the only group, and the over file of iteration 1 names A, has no name (version 1), is of an
// unknown version, is short or cannot be read, or the one of iteration 0 does not show that
// A has iteration 0: it has no name or cannot be read.
// Expected: `doverctl clean` and `dexpireover -a` change none of the files. In the two control
// cases the over file of iteration 1 names B, or there is none, and B is not in dactive.kp: the files of
// iteration 1 go.
func TestRemovedGroupFilesKept(t *testing.T) {
	version := func(b []byte, v uint32) []byte {
		b = bytes.Clone(b)
		binary.NativeEndian.PutUint32(b, v)
		return b
	}
	good := dexpireoverOverFile
	for _, tool := range removedGroupTools {
		for _, tc := range []struct {
			name   string
			second bool   // B is in dactive.kp
			over0  []byte // nil: the good one of A
			over1  []byte // nil: none
			noRead int    // iteration of the over file without read permission, -1 = none
			gone   bool   // the files of iteration 1 are removed
		}{
			{"setup_over_missing", true, nil, nil, -1, false},
			{"setup_over_empty", true, nil, []byte{}, -1, false},
			{"setup_over_short", true, nil, good(crcCollideB)[:100], -1, false},
			{"setup_over_zero", true, nil, make([]byte, 4096), -1, false},
			{"setup_over_complete", true, nil, good(crcCollideB), -1, false},
			{"over_names_the_group", false, nil, good(crcCollideA), -1, false},
			{"over_version_1", false, nil, version(good(crcCollideB), 1), -1, false},
			{"over_version_99", false, nil, version(good(crcCollideB), 99), -1, false},
			{"over_short", false, nil, good(crcCollideB)[:100], -1, false},
			{"over_unreadable", false, nil, good(crcCollideB), 1, false},
			{"over_0_version_1", false, version(good(crcCollideA), 1), good(crcCollideB), -1, false},
			{"over_0_unreadable", false, nil, good(crcCollideB), 0, false},
			{"control_removed_group", false, nil, good(crcCollideB), -1, true},
			{"control_over_missing", false, nil, nil, -1, true},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				if tc.noRead >= 0 && os.Geteuid() == 0 {
					t.Skip("root can read every file")
				}
				s, home := overSite(t, nil)
				groups := []string{crcCollideA}
				if tc.second {
					groups = append(groups, crcCollideB)
				}
				for _, g := range groups {
					s.Run(t, "dgrpctl", "newgroup", g, "y")
				}
				s.Run(t, "dgrpctl", "adjust", crcCollideA, "NB", "=1")
				s.Run(t, "dgrpctl", "adjust", crcCollideA, "NE", "=300")
				dir, hash := groupFiles(t, s, crcCollideA)
				dir = filepath.Join(home, dir)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if tc.over0 == nil {
					tc.over0 = good(crcCollideA)
				}
				content := map[string][]byte{
					"over.0." + hash:          tc.over0,
					"data.256." + hash:        []byte("data of iteration 0"),
					"data.256." + hash + ".1": []byte("data of iteration 1"),
				}
				if tc.over1 != nil {
					content["over.0."+hash+".1"] = tc.over1
				}
				for f, b := range content {
					writeOver(t, filepath.Join(dir, f), b)
				}
				locked := ""
				if tc.noRead >= 0 {
					locked = filepath.Join(dir, "over.0."+hash+[]string{"", ".1"}[tc.noRead])
					if err := os.Chmod(locked, 0); err != nil {
						t.Fatal(err)
					}
				}

				out, err := s.TryRun(tool.name, tool.args...)
				if err != nil && tc.noRead != 0 {
					t.Errorf("%s: %v", tool.name, err)
				}
				if locked != "" {
					if err := os.Chmod(locked, 0o644); err != nil {
						t.Errorf("%s: %v", filepath.Base(locked), err)
					}
				}

				for f, want := range content {
					got, err := os.ReadFile(filepath.Join(dir, f))
					gone := tc.gone && strings.HasSuffix(f, ".1")
					switch {
					case gone && !os.IsNotExist(err):
						t.Errorf("%s of the removed group is still there (%v)", f, err)
					case !gone && err != nil:
						t.Errorf("%s was removed: %v", f, err)
					case !gone && !bytes.Equal(got, want):
						t.Errorf("%s was changed", f)
					}
					if !tc.gone && strings.HasSuffix(f, ".1") && !strings.Contains(out, "left alone: "+filepath.Join(dir, f)) {
						t.Errorf("no line that %s is left alone", f)
					}
				}
				if t.Failed() {
					t.Logf("%s:\n%s", tool.name, out)
				}
			})
		}
	}
}

// runAtOpenSource runs the shell command RUN_CMD once, just before the process opens a file with
// the name RUN_AT (without its directory) for the first time.
const runAtOpenSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>

static int
open_run(const char *real, const char *path, int flags, mode_t mode)
{
    static int done;
    int (*next)(const char *, int, ...) = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, real);
    const char *at = getenv("RUN_AT");
    const char *cmd = getenv("RUN_CMD");
    const char *name = strrchr(path, '/');

    if (!done && at != NULL && cmd != NULL && strcmp(name ? name + 1 : path, at) == 0) {
	char *copy = strdup(cmd);

	done = 1;
	unsetenv("LD_PRELOAD");
	unsetenv("LD_PRELOAD_64");
	unsetenv("RUN_AT");
	if (copy == NULL || system(copy) != 0)
	    abort();
	free(copy);
    }
    return next(path, flags, mode);
}

#define RUN(name) \
int \
name(const char *path, int flags, ...) \
{ \
    mode_t mode = 0; \
    if (flags & O_CREAT) { \
	va_list ap; \
	va_start(ap, flags); \
	mode = (mode_t)va_arg(ap, int); \
	va_end(ap); \
    } \
    return open_run(#name, path, flags, mode); \
}
RUN(open)
#if defined(__linux__) && !defined(open64)
RUN(open64)
#endif
`

// TestRemovedGroupFilesNewGroup (D-323): a group is made while the program decides about a file
// with the hash of the group.
// Setup: the group A with an over file of iteration 0, and a data file of iteration 1 without an
// over file, as a removed group can leave it. When the program has looked for new groups, and
// asks for the over file of iteration 1, the group B with the same hash is made and gets this over
// file, as dreaderd does it at the first article, before ITER is written.
// Expected: `doverctl clean` and `dexpireover -a` see B and keep the data file, which B uses now.
// **Fails** when the active file is not looked at again before the removal.
func TestRemovedGroupFilesNewGroup(t *testing.T) {
	so := preloadShim(t, "runatopen", runAtOpenSource)
	for _, tool := range removedGroupTools {
		t.Run(tool.name, func(t *testing.T) {
			s, home := overSite(t, nil)
			s.Run(t, "dgrpctl", "newgroup", crcCollideA, "y")
			dir, hash := groupFiles(t, s, crcCollideA)
			dir = filepath.Join(home, dir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			over, data := filepath.Join(dir, "over.0."+hash+".1"), filepath.Join(dir, "data.0."+hash+".1")
			writeOver(t, filepath.Join(dir, "over.0."+hash), dexpireoverOverFile(crcCollideA))
			writeOver(t, data, []byte("data of iteration 1"))
			work := t.TempDir()
			writeOver(t, filepath.Join(work, "over"), dexpireoverOverFile(crcCollideB))
			writeOver(t, filepath.Join(work, "run"), []byte("set -e\n'"+filepath.Join(s.Bin, "dgrpctl")+"' newgroup "+crcCollideB+
				" y\ncp '"+filepath.Join(work, "over")+"' '"+over+"'\n"))

			out, err := runWith(t, s, "", []string{lockFaultEnv(so), "RUN_AT=" + filepath.Base(over),
				"RUN_CMD=sh '" + filepath.Join(work, "run") + "'"}, tool.name, tool.args...)

			if err != nil {
				t.Errorf("%s: %v", tool.name, err)
			}
			if _, err := os.Stat(over); err != nil {
				t.Errorf("test setup or removal: %v", err)
			}
			if _, err := os.Stat(data); err != nil {
				t.Errorf("the data file of the new group was removed: %v", err)
			}
			if t.Failed() {
				t.Logf("%s:\n%s", tool.name, out)
			}
		})
	}
}
