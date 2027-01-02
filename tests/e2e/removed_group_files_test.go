package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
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
// two is removed with dgrpctl rmgroup and dreaderd is stopped, so that no process has the files open.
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
				files := [2][2]string{}
				for i, g := range groups {
					feedAndWait(t, s, st, g, "1")
					end := hash + []string{"", ".1"}[i]
					files[i] = [2]string{filepath.Join(dir, "over.0."+end), filepath.Join(dir, "data.0."+end)}
					if b, err := os.ReadFile(files[i][0]); err != nil || !bytes.Contains(b[:272], []byte(g+"\x00")) {
						t.Fatalf("test setup: %s is not the over file of %s: %v", files[i][0], g, err)
					}
				}
				s.Proc.Stop()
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
				startReaderEnv(t, s)
				c := feedAndWait(t, s, st, groups[tc.kept], "2")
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

// feedAndWait feeds an article to group and returns a new reader connection with the group
// selected, once GROUP gives count articles.
func feedAndWait(t *testing.T, s *Site, st *fakeserver.Store, group, count string) *client.Conn {
	t.Helper()
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), group, "subject", "body"))
	c := s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "GROUP "+group+" with "+count+" articles", func() bool {
		_, line := c.Cmd("GROUP %s", group)
		return strings.HasPrefix(line, "211 "+count+" ")
	})
	return c
}

// TestRemovedGroupFilesKept (D-323): files of an iteration that no group has in dactive.kp.
// Setup: the group A with the files of iteration 0, and data files of iteration 1 with the same
// hash, in most cases with an over file of iteration 1. In the cases setup_* the group B with the
// same hash is in dactive.kp with iteration 0, as it is until dreaderd has made its files and
// written ITER.
// Expected: `doverctl clean` and `dexpireover -a` remove the files of iteration 1 only when their over
// file names B, B is not in dactive.kp, and no process has the over file open. They change nothing when the
// over file is missing, names a group of dactive.kp, does not tell its group (empty, short, zeros,
// version 1 or 99, no permission), is locked as dreaderd does it, or has a second name, or when the
// over file of iteration 0 does not name A, so that A can be on its way to another iteration. With -n
// they name the files they would remove and change nothing.
// The case removed_group **fails** without the fix: the files stay.
func TestRemovedGroupFilesKept(t *testing.T) {
	version := func(b []byte, v uint32) []byte {
		b = bytes.Clone(b)
		binary.NativeEndian.PutUint32(b, v)
		return b
	}
	goodA, good := dexpireoverOverFile(crcCollideA), dexpireoverOverFile(crcCollideB)
	for _, tool := range removedGroupTools {
		for _, tc := range []struct {
			name   string
			second bool   // B is in dactive.kp
			over0  []byte // of A, nil: none
			over1  []byte // nil: none
			state  string // of the over file of iteration 1
			gone   bool   // the files of iteration 1 are removed
		}{
			{"setup_over_missing", true, goodA, nil, "", false},
			{"setup_over_empty", true, goodA, []byte{}, "", false},
			{"setup_over_zero", true, goodA, make([]byte, 4096), "", false},
			{"setup_over_complete", true, goodA, good, "", false},
			{"over_missing", false, goodA, nil, "", false},
			{"over_names_the_group", false, goodA, goodA, "", false},
			{"over_names_group_of_other_hash", false, goodA, dexpireoverOverFile("e2e.gone"), "", false},
			{"over_version_1", false, goodA, version(good, 1), "", false},
			{"over_version_99", false, goodA, version(good, 99), "", false},
			{"over_short", false, goodA, good[:100], "", false},
			{"over_unreadable", false, goodA, good, "unreadable", false},
			{"over_locked", false, goodA, good, "locked", false},
			{"over_second_name", false, goodA, good, "linked", false},
			{"over_0_version_1", false, version(goodA, 1), good, "", false},
			{"over_0_missing", false, nil, good, "", false},
			{"removed_group", false, goodA, good, "", true},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				if tc.state == "unreadable" && os.Geteuid() == 0 {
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
				content := map[string][]byte{
					"data.256." + hash:           []byte("data of iteration 0"),
					"data.0." + hash + ".1":      []byte("data of iteration 1"),
					"data.256." + hash + ".1.gz": []byte("more data of iteration 1"),
				}
				over1 := filepath.Join(dir, "over.0."+hash+".1")
				if tc.over0 != nil {
					content["over.0."+hash] = tc.over0
				}
				if tc.over1 != nil {
					content[filepath.Base(over1)] = tc.over1
				}
				for f, b := range content {
					writeOver(t, filepath.Join(dir, f), b)
				}
				var err error
				switch tc.state {
				case "unreadable":
					err = os.Chmod(over1, 0)
				case "linked":
					err = os.Link(over1, filepath.Join(t.TempDir(), "link"))
				case "locked":
					var f *os.File
					if f, err = os.OpenFile(over1, os.O_RDWR, 0); err == nil {
						defer f.Close()
						lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: 4, Len: 4}
						err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk)
					}
				}
				if err != nil {
					t.Fatal(err)
				}

				for _, dry := range []bool{true, false} {
					args := tool.args
					if dry {
						args = append([]string{"-n"}, args...)
					}
					out := s.Run(t, tool.name, args...)
					if tc.state == "unreadable" && !dry {
						os.Chmod(over1, 0o644)
					}
					for f, want := range content {
						path, one := filepath.Join(dir, f), strings.HasSuffix(strings.TrimSuffix(f, ".gz"), ".1")
						// not before the last run: it cannot be read, or the close drops the lock
						if tc.state == "" || !dry {
							got, err := os.ReadFile(path)
							gone := tc.gone && one && !dry
							switch {
							case gone && !os.IsNotExist(err):
								t.Errorf("%s of the removed group is still there (%v)", f, err)
							case !gone && err != nil:
								t.Errorf("%s was removed: %v", f, err)
							case !gone && !bytes.Equal(got, want):
								t.Errorf("%s was changed", f)
							}
						}
						if !one {
							continue
						}
						if n := strings.Count(out, "Group for over file not found, removing "+path+"\n"); n != map[bool]int{true: 1}[tc.gone] {
							t.Errorf("%d lines that %s is removed, gone is %v (-n: %v)", n, f, tc.gone, dry)
						}
						if got := strings.Contains(out, "left alone: "+path+"\n"); got == tc.gone {
							t.Errorf("line that %s is left alone: %v, want %v (-n: %v)", f, got, !tc.gone, dry)
						}
					}
					if t.Failed() {
						t.Logf("%s %q:\n%s", tool.name, args, out)
					}
				}
			})
		}
	}
}

// runAtSource runs shell commands at three points, each once: RUN_DIR_CMD before the first
// opendir(".") of the process (doverctl clean and dexpireover have read the active file then),
// RUN_OPEN_CMD before the first open() and RUN_REMOVE_CMD before the first remove() of a file with the
// name RUN_OPEN_AT or RUN_REMOVE_AT (without its directory).
const runAtSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_OPENDIR "__opendir30"
#else
#define REAL_OPENDIR "opendir"
#endif
#include <dirent.h>
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void
run_once(int *done, const char *path, const char *at, const char *cmd)
{
    const char *name = strrchr(path, '/');
    char *copy;

    if (*done || at == NULL || cmd == NULL || strcmp(name ? name + 1 : path, at) != 0)
	return;
    *done = 1;
    copy = strdup(cmd);
    unsetenv("LD_PRELOAD");
    unsetenv("LD_PRELOAD_64");
    if (copy == NULL || system(copy) != 0)
	abort();
    free(copy);
}

DIR *
opendir(const char *path)
{
    static int done;
    DIR *(*next)(const char *) = (DIR *(*)(const char *))dlsym(RTLD_NEXT, REAL_OPENDIR);

    run_once(&done, path, ".", getenv("RUN_DIR_CMD"));
    return next(path);
}

int
remove(const char *path)
{
    static int done;
    int (*next)(const char *) = (int (*)(const char *))dlsym(RTLD_NEXT, "remove");

    run_once(&done, path, getenv("RUN_REMOVE_AT"), getenv("RUN_REMOVE_CMD"));
    return next(path);
}

static int
open_run(const char *real, const char *path, int flags, mode_t mode)
{
    static int done;
    int (*next)(const char *, int, ...) = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, real);

    run_once(&done, path, getenv("RUN_OPEN_AT"), getenv("RUN_OPEN_CMD"));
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

// TestRemovedGroupFilesNewGroup (D-323): a group takes the iteration of a removed group while the
// program removes the files. Setup: three groups with the same md5 hash and directory. The holder
// has iteration 0, and the removed group has an article and the files of iteration 1. dreaderd runs.
//
// while_removing_*: the program is held at the removal of the data file. Then another group with the
// hash, or the removed one, is made and gets an article. The program goes on 300 ms after the feed has
// begun. Expected: the article is taken, and OVER gives it in a dreaderd started afterwards. **Fails** when the
// over file goes first, and no lock keeps dreaderd from the data file: OVER gives nothing.
//
// before_the_check_*: the removed group is made again, or another one with the hash is made, just before the
// program opens the over file, when it has looked for new groups. In one case the removed group was also
// in dactive.kp when the program read that file, and was removed before the scan of the directories, so that
// it is not new to the program. Expected: the files stay. For the other group a dreaderd process can have
// gone past this over file without having written ITER. A second one, finding it gone, would use iteration 1.
//
// third_group_above: the other group has its article, and so iteration 2, before the removed one is
// removed. Expected: the files of iteration 1 stay, as the program cannot tell whether a dreaderd process is
// still on its way up for that group.
func TestRemovedGroupFilesNewGroup(t *testing.T) {
	so := preloadShim(t, "runat", runAtSource)
	const holder, removed, other = "e2e.m0015", "e2e.m0021", "e2e.m0031"
	for _, tool := range removedGroupTools {
		for _, tc := range []struct {
			name    string
			made    string // the group that is made during the run
			holding bool   // while the data file is removed, else before the over file is opened
			known   bool   // the group is in dactive.kp at the start of the run
		}{
			{"third_group_above", "", false, false},
			{"while_removing_other_group", other, true, false},
			{"while_removing_same_group", removed, true, false},
			{"before_the_check_other_group", other, false, false},
			{"before_the_check_same_group", removed, false, false},
			{"before_the_check_known_group", removed, false, true},
		} {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				st, spool := spoolStore(t)
				s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", holder, removed},
					Config: map[string]string{"readergrouphash": "md5-32:2/256"}})
				name := cleanDirsOver(t, s, removed)
				if h := cleanDirsOver(t, s, holder); h != name || !strings.HasSuffix(name, ".0.o.32.0") {
					t.Fatalf("test setup: over files %s and %s", h, name)
				}
				over := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), strings.TrimSuffix(name, ".0.o.32.0")+".1.o.32.0")
				data := strings.TrimSuffix(over, "o.32.0") + "d.32.0"
				feedAndWait(t, s, st, holder, "1")
				feedAndWait(t, s, st, removed, "1")
				for _, f := range []string{over, data} {
					if _, err := os.Stat(f); err != nil {
						t.Fatalf("test setup: %v", err)
					}
				}
				if tc.made == "" {
					s.Run(t, "dgrpctl", "newgroup", other, "y")
					feedAndWait(t, s, st, other, "1")
					if _, err := os.Stat(strings.TrimSuffix(over, ".1.o.32.0") + ".2.o.32.0"); err != nil {
						t.Fatalf("test setup: %v", err)
					}
				}
				s.Proc.Stop()
				s.Run(t, "dgrpctl", "rmgroup", removed)

				work := t.TempDir()
				mark, release := filepath.Join(work, "mark"), filepath.Join(work, "go")
				dgrpctl := "'" + filepath.Join(s.Bin, "dgrpctl") + "' "
				env := []string{lockFaultEnv(so)}
				if tc.made == "" {
					touch(t, mark)
				} else if tc.holding {
					startReaderEnv(t, s)
					env = append(env, "RUN_REMOVE_AT="+filepath.Base(data), "RUN_REMOVE_CMD=touch '"+mark+
						"'; i=0; while [ ! -e '"+release+"' ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done")
				} else {
					env = append(env, "RUN_OPEN_AT="+filepath.Base(over), "RUN_OPEN_CMD="+dgrpctl+"newgroup "+tc.made+" y && touch '"+mark+"'")
					if tc.known {
						s.Run(t, "dgrpctl", "newgroup", removed, "y")
						env = append(env, "RUN_DIR_CMD="+dgrpctl+"rmgroup "+removed)
					}
				}
				type result struct {
					out string
					err error
				}
				done := make(chan result, 1)
				go func() {
					out, err := runWith(t, s, "", env, tool.name, tool.args...)
					done <- result{out, err}
				}()
				testkit.WaitFor(t, testkit.Deadline(), "the program at the point of the test", func() bool {
					_, err := os.Stat(mark)
					return err == nil
				})
				if tc.holding {
					s.Run(t, "dgrpctl", "newgroup", tc.made, "y")
					go func() {
						time.Sleep(300 * time.Millisecond)
						os.WriteFile(release, nil, 0o644)
					}()
					feedReader(t, s, st, "e2e.test", newArticle(msgID(t), tc.made, "after", "body"))
				}
				r := <-done
				if r.err != nil {
					t.Errorf("%s: %v", tool.name, r.err)
				}
				if tc.holding {
					s.Proc.Stop()
					startReaderEnv(t, s)
					c := s.Reader(t)
					c.ExpectCmd(211, "GROUP %s", tc.made)
					if code, line := c.Cmd("OVER 1-"); code != 224 {
						t.Errorf("OVER 1- in the new group: %q, want its article", line)
					} else if l := c.ReadDotLines(); len(l) != 1 || !strings.Contains(l[0], "\tafter\t") {
						t.Errorf("OVER 1- in the new group: %q, want its article", l)
					}
				} else {
					for _, f := range []string{over, data} {
						if _, err := os.Stat(f); err != nil {
							t.Errorf("a file was removed: %v", err)
						}
					}
				}
				if t.Failed() {
					t.Logf("%s:\n%s", tool.name, r.out)
				}
			})
		}
	}
}

// TestRemovedGroupFilesHigherInUse (D-323): three groups with the same md5 hash and directory have the
// iterations 0, 1 and 2. The last two are removed while dreaderd runs, so that a process of it still has the
// over file of iteration 2 open. Then the program runs, the group of iteration 2 is made again, and the
// same dreaderd takes an article for it.
// Expected: OVER gives the article in a dreaderd started afterwards. **Fails** when the program removes the
// files of iteration 1 meanwhile: the new dreaderd then looks for the group there. When the group is
// removed for good and no dreaderd runs, two runs remove the files of both iterations.
func TestRemovedGroupFilesHigherInUse(t *testing.T) {
	groups := []string{"e2e.m0015", "e2e.m0021", "e2e.m0031"} // by iteration
	for _, tool := range removedGroupTools {
		t.Run(tool.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{"e2e.test"}, groups...),
				Config: map[string]string{"readergrouphash": "md5-32:2/256"}})
			base := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), strings.TrimSuffix(cleanDirsOver(t, s, groups[0]), ".0.o.32.0"))
			var files []string
			for i, g := range groups {
				if i == 2 { // so that only the files of iteration 2 are open later
					s.Proc.Stop()
					startReaderEnv(t, s)
				}
				feedAndWait(t, s, st, g, "1")
				for _, f := range []string{"o", "d"} {
					f = fmt.Sprintf("%s.%d.%s.32.0", base, i, f)
					if _, err := os.Stat(f); err != nil {
						t.Fatalf("test setup: %v", err)
					}
					files = append(files, f)
				}
			}
			s.Run(t, "dgrpctl", "rmgroup", groups[1])
			s.Run(t, "dgrpctl", "rmgroup", groups[2])
			out := s.Run(t, tool.name, tool.args...)
			s.Run(t, "dgrpctl", "newgroup", groups[2], "y")
			feedReader(t, s, st, "e2e.test", newArticle(msgID(t), groups[2], "after", "body"))
			s.Proc.Stop()
			startReaderEnv(t, s)
			c := s.Reader(t)
			c.ExpectCmd(211, "GROUP %s", groups[2])
			if code, line := c.Cmd("OVER 1-"); code != 224 {
				t.Errorf("OVER 1- in the group made again: %q, want its article", line)
			} else if l := c.ReadDotLines(); len(l) != 1 || !strings.Contains(l[0], "\tafter\t") {
				t.Errorf("OVER 1- in the group made again: %q, want its article", l)
			}
			s.Proc.Stop()
			s.Run(t, "dgrpctl", "rmgroup", groups[2])
			for range 2 {
				out += s.Run(t, tool.name, tool.args...)
			}
			for i, f := range files {
				if _, err := os.Stat(f); (err == nil) != (i < 2) {
					t.Errorf("%s after two runs without dreaderd: %v", filepath.Base(f), err)
				}
			}
			if t.Failed() {
				t.Logf("%s:\n%s", tool.name, out)
			}
		})
	}
}
