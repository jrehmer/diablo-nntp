package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-337: after a switch between `hierarchy` and `hierarchy-full` made by editing readergrouphash,
// dexpireover and doverctl clean leave the files of every moved group in its old directory alone
// (D-336: a dreaderd started before the change may still write them), and dexpireover keeps the
// group's first article number while its over file is there. `doverctl clean -o` removes them,
// only with dreaderd stopped.

// coRemoveLine is what doverctl clean -o prints for each file it removes (also with -n).
const coRemoveLine = " in the directory of the other hierarchy layout: "

// coGroups are the groups of these tests: the swGroups and x.y (the top of the group home in
// plain hierarchy, x/ in hierarchy-full).
func coGroups() []string {
	return append(swNames(""), "x.y")
}

// coLeftovers are the over file and the data files d.0, d.4 of every group of coGroups whose
// directory differs between from and to, in its directory of from, that clean -o removes after
// the switch to to (remove), and those it keeps (kept): with plain hierarchy e2e.x and e2e.x.gz
// share e2e/ (D-325), so e2e/d.<n>.e2e.x.gz is also the name of e2e.x's compressed data in the
// directory of e2e.x in both layouts; it is judged by both groups, not removed.
func coLeftovers(t *testing.T, home, from, to string) (remove, kept []string) {
	t.Helper()
	for _, g := range coGroups() {
		if swDir(g, from) == swDir(g, to) {
			continue
		}
		for _, f := range swOldFiles(home, g, from) {
			if !hfxExists(f) {
				t.Fatalf("after the feed with %s: %s is missing", from, f)
			}
			if from == "hierarchy" && g == "e2e.x.gz" && strings.HasPrefix(filepath.Base(f), "d.") {
				kept = append(kept, f)
				continue
			}
			remove = append(remove, f)
		}
	}
	return remove, kept
}

// coGroupOf is the group whose leftover f is (its name follows "o.0." or "d.<n>.").
func coGroupOf(f string) string {
	b := filepath.Base(f)
	return b[strings.Index(b[2:], ".")+3:]
}

// coCheckRemoved fails unless out has the coRemoveLine of each of the files in want exactly once
// and the "left alone" line of D-336 (swAloneLine) of each of the files in alone exactly once,
// and no line that reports another removal or a problem (hfxBad, "Deleting", "Removing");
// "Removed empty directory" lines pass only with dirs.
func coCheckRemoved(t *testing.T, what, out string, want, alone []string, dirs bool) {
	t.Helper()
	exp := map[string]bool{}
	for _, f := range want {
		exp["Removing file of "+coGroupOf(f)+coRemoveLine+f] = true
	}
	for _, f := range alone {
		exp["file of "+coGroupOf(f)+swAloneLine+f] = true
	}
	said := map[string]int{}
	for _, l := range strings.Split(out, "\n") {
		if exp[l] {
			said[l]++
			continue
		}
		if dirs && strings.HasPrefix(l, "Removed empty directory: ") {
			continue
		}
		for _, b := range append([]string{"Deleting", "Removing", "Removed", "removing"}, hfxBad...) {
			if strings.Contains(l, b) {
				t.Errorf("%s reports: %s", what, l)
				break
			}
		}
	}
	for l := range exp {
		if said[l] != 1 {
			t.Errorf("%s: %d times %q, want once", what, said[l], l)
		}
	}
}

// coLookalikes are an admin's files at the top of the group home, which clean -o must keep:
// notes.txt; o.0.x.y.bak (the over file name of a group x.y.bak, not in the active file: x.y.bak
// is no group, and its directory is x.y/ or x/y/), o.0.e2e.test and d.0.e2e.test (names of
// e2e.test, whose directory is e2e/ in both layouts: no group's files at the top), and a symlink
// d.64.x.y -> notes.txt (the name of x.y's data at the top: the top follows and removes no link,
// D-338). Returns the regular files with their contents.
func coLookalikes(t *testing.T, home string) map[string][]byte {
	t.Helper()
	read := func(rel string) []byte {
		b, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	m := map[string][]byte{
		filepath.Join(home, "notes.txt"):    []byte("an admin's notes\n"),
		filepath.Join(home, "o.0.x.y.bak"):  read(swRel("e2e.test", "hierarchy")),
		filepath.Join(home, "o.0.e2e.test"): read(swRel("e2e.test", "hierarchy")),
		filepath.Join(home, "d.0.e2e.test"): read("e2e/d.0.e2e.test"),
	}
	for f, b := range m {
		writeOver(t, f, b)
	}
	if err := os.Symlink("notes.txt", filepath.Join(home, "d.64.x.y")); err != nil {
		t.Fatal(err)
	}
	return m
}

// coSite is a reader site with the coGroups, readergrouphash from and dexpire.ctl "*:x30:e4",
// fed with swArts articles crossposted to all of them (bases 0 and 4), switched to to by editing
// readergrouphash, restarted and fed with swArts more articles to all but e2e.q.quiet (OVER
// read until dreaderd has them), and left running. Returns the site, the group home and the
// GROUP line and OVER 1-12 of each group with to.
func coSite(t *testing.T, from, to string) (*Site, string, map[string]string, map[string][]string) {
	t.Helper()
	st := fakeserver.NewStore()
	all := coGroups()
	for _, g := range all {
		st.AddGroup(g, "clean -o test group")
	}
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: all,
		Config: map[string]string{"readergrouphash": from},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	swFeed(t, s, st, all, swArts, "before")
	for _, g := range all {
		readOver(t, s, g, swArts)
	}
	s.Proc.Stop()
	swSwitch(t, s, from, to, all)
	restartReader(t, s)
	var after []string
	for _, g := range all {
		if g != swQuiet {
			after = append(after, g)
		}
	}
	swFeed(t, s, st, after, swArts, "after")
	lines := map[string]string{}
	over := map[string][]string{}
	for _, g := range all {
		want := swArts // articles 7-12, in the new directory
		switch {
		case g == swQuiet:
			want = 0
		case swDir(g, from) == swDir(g, to):
			want = 2 * swArts
		}
		testkit.WaitFor(t, 10*time.Second, fmt.Sprintf("OVER of %s: %d lines", g, want), func() bool {
			lines[g], over[g] = swOver(t, s, g)
			return len(over[g]) == want
		})
	}
	return s, home, lines, over
}

// coCheckFiles fails for each file of snap that is gone or changed, unless it is in gone, which
// must be gone; and for a file below home that is not in snap.
func coCheckFiles(t *testing.T, what, home string, snap map[string][]byte, gone []string) {
	t.Helper()
	isGone := map[string]bool{}
	for _, f := range gone {
		isGone[f] = true
	}
	for f, want := range snap {
		got, err := os.ReadFile(f)
		switch {
		case isGone[f] && err == nil:
			t.Errorf("%s: %s is still there", what, strings.TrimPrefix(f, home+"/"))
		case isGone[f]:
		case err != nil:
			t.Errorf("%s: %s is gone: %v", what, strings.TrimPrefix(f, home+"/"), err)
		case !bytes.Equal(got, want):
			t.Errorf("%s: %s was changed", what, strings.TrimPrefix(f, home+"/"))
		}
	}
	for f := range swFiles(t, home) {
		if _, ok := snap[f]; !ok {
			t.Errorf("%s: new file %s", what, strings.TrimPrefix(f, home+"/"))
		}
	}
}

// coCheckLink fails unless the symlink d.64.x.y of the coLookalikes is there unchanged.
func coCheckLink(t *testing.T, what, home string) {
	t.Helper()
	if l, err := os.Readlink(filepath.Join(home, "d.64.x.y")); err != nil || l != "notes.txt" {
		t.Errorf("%s: the symlink d.64.x.y: %q, %v", what, l, err)
	}
}

// TestDoverctlCleanOtherLayout: `doverctl clean -o` removes the over and data files that the
// groups of the active file have in their directory of the other hierarchy layout after a switch
// between `hierarchy` and `hierarchy-full` made by editing readergrouphash, with dreaderd stopped;
// nothing else. The higher articles here are less than a day old. Removing the old
// layout files alone does not let dexpireover pass the unresolved lower numbers.
//
// Input: the coGroups (e2e.test and e2e.x: e2e/ in both layouts; e2e.x.gz: e2e/ or e2e/x/; a.b.c:
// a.b/ or a/b/; o.1.2: o.1/ or o/1/; e2e.q.quiet: e2e/ or e2e/q/; x.y: the top or x/), dexpire.ctl
// "*:x30:e4", 6 articles crossposted to all, readergrouphash switched (subtests
// hierarchy_to_full, full_to_hierarchy), dreaderd restarted, 6 more articles to all but
// e2e.q.quiet, dreaderd stopped (its pid file log/dreaderd.pid stays, naming the dead process);
// the coLookalikes at the top. Steps and expected results:
//   - `doverctl -v clean` (without -o): nothing removed, every file unchanged (as D-336);
//   - `doverctl -v -n clean -o`: one line "Removing file of <group> in the directory of the
//     other hierarchy layout: <path>" for each of the old over file, d.0 and d.4 of the moved
//     groups (coLeftovers), no other removal; nothing changed;
//   - `doverctl -v -w a.b.c clean -o`: only a.b.c's three old files removed (with the line); the
//     other old files each with the "left alone" line, with hierarchy_to_full also
//     e2e/d.0.e2e.x.gz and e2e/d.4.e2e.x.gz (e2e.x.gz's old over file stays, #527 r1 M1);
//   - `doverctl -v clean -o`: the old files of the other groups removed (with the line), every
//     other file unchanged (the files of the configured layout, the lookalikes, the symlink, and
//     with hierarchy_to_full e2e/d.0.e2e.x.gz and e2e/d.4.e2e.x.gz, also e2e.x's compressed data
//     name in its directory, D-325); "Removed empty directory" lines allowed; a second run
//     removes nothing;
//   - `dexpireover -a -v`: no "first article number not moved" line; after a restart GROUP of
//     e2e.test and e2e.x "211 12 1 12" with OVER 1-12 as before, of e2e.x.gz, a.b.c, o.1.2 and
//     x.y "211 12 1 12" with OVER 1-12 the 6 articles 7-12 as before: slots 1-6 in the
//     configured layout remain unresolved, so removing old-layout files does not advance NB.
//
// On main 297b8ed4 -o after clean is taken as the directory argument, which clean ignores: the
// -n and -o runs remove nothing and print no "Removing file of" line, and GROUP of the moved
// groups stays "211 12 1 12" (dexpireover: "first article number not moved").
func TestDoverctlCleanOtherLayout(t *testing.T) {
	for _, sw := range []struct{ name, from, to string }{
		{"hierarchy_to_full", "hierarchy", "hierarchy-full"},
		{"full_to_hierarchy", "hierarchy-full", "hierarchy"},
	} {
		t.Run(sw.name, func(t *testing.T) {
			s, home, lines, before := coSite(t, sw.from, sw.to)
			s.Proc.Stop()
			pidFile := filepath.Join(s.Dir, "log", "dreaderd.pid")
			if !hfxExists(pidFile) {
				t.Errorf("no stale %s after dreaderd stopped", pidFile)
			}
			for g, l := range lines {
				if !strings.HasPrefix(l, fmt.Sprintf("211 %d 1 %d ", 2*swArts, 2*swArts)) && g != swQuiet {
					t.Fatalf("before the tool: GROUP %s %q, want 211 %d 1 %d", g, l, 2*swArts, 2*swArts)
				}
			}
			remove, kept := coLeftovers(t, home, sw.from, sw.to)
			coLookalikes(t, home)
			snap := swFiles(t, home)
			t.Logf("leftovers to remove %q, kept %q", remove, kept)

			// without -o: as D-336
			out, err := s.TryRun("doverctl", "-v", "clean")
			if err != nil {
				t.Errorf("doverctl -v clean: %v", err)
			}
			coCheckRemoved(t, "doverctl -v clean", out, nil, append(append([]string{}, remove...), kept...), false)
			coCheckFiles(t, "doverctl -v clean", home, snap, nil)
			coCheckLink(t, "doverctl -v clean", home)
			if t.Failed() {
				t.Logf("doverctl -v clean:\n%s", out)
			}

			// -n: the list, nothing removed
			out, err = s.TryRun("doverctl", "-v", "-n", "clean", "-o")
			if err != nil {
				t.Errorf("doverctl -v -n clean -o: %v", err)
			}
			coCheckRemoved(t, "doverctl -v -n clean -o", out, remove, nil, false)
			coCheckFiles(t, "doverctl -v -n clean -o", home, snap, nil)
			coCheckLink(t, "doverctl -v -n clean -o", home)
			t.Logf("doverctl -v -n clean -o: %v\n%s", err, out)

			// -w: the files of the matching groups only
			var abc, rest []string
			for _, f := range remove {
				if coGroupOf(f) == "a.b.c" {
					abc = append(abc, f)
				} else {
					rest = append(rest, f)
				}
			}
			if len(abc) != 3 {
				t.Fatalf("a.b.c leftovers %q, want 3", abc)
			}
			out, err = s.TryRun("doverctl", "-v", "-w", "a.b.c", "clean", "-o")
			if err != nil {
				t.Errorf("doverctl -v -w a.b.c clean -o: %v", err)
			}
			// kept: e2e.x.gz, which -w leaves out, keeps its old over file (M1 of r1)
			coCheckRemoved(t, "doverctl -v -w a.b.c clean -o", out, abc, append(append([]string{}, rest...), kept...), true)
			coCheckFiles(t, "doverctl -v -w a.b.c clean -o", home, snap, abc)
			if t.Failed() {
				t.Logf("doverctl -v -w a.b.c clean -o:\n%s", out)
			}

			out, err = s.TryRun("doverctl", "-v", "clean", "-o")
			if err != nil {
				t.Errorf("doverctl -v clean -o: %v", err)
			}
			coCheckRemoved(t, "doverctl -v clean -o", out, rest, nil, true)
			coCheckFiles(t, "doverctl -v clean -o", home, snap, remove)
			coCheckLink(t, "doverctl -v clean -o", home)
			t.Logf("doverctl -v clean -o: %v\n%s", err, out)
			out, err = s.TryRun("doverctl", "-v", "clean", "-o")
			if err != nil {
				t.Errorf("second doverctl -v clean -o: %v", err)
			}
			coCheckRemoved(t, "second doverctl -v clean -o", out, nil, nil, true)
			var left []string
			for f := range swFiles(t, home) {
				left = append(left, strings.TrimPrefix(f, home+"/"))
			}
			sort.Strings(left)
			t.Logf("files left: %q", left)

			out = expireOver(t, s, "-a", "-v")
			if strings.Contains(out, "first article number not moved") {
				t.Errorf("dexpireover -a -v after clean -o still holds the first article number:\n%s", out)
			}

			restartReader(t, s)
			for _, g := range coGroups() {
				line, over := swOver(t, s, g)
				// Moved groups keep unresolved slots 1-6; OVER still lists only 7-12.
				want := "211 12 1 12 "
				switch {
				case g == swQuiet:
					t.Logf("after clean -o and dexpireover: GROUP %s %q (before %q), OVER %q", g, line, lines[g], over)
					want = ""
				}
				if want != "" && !strings.HasPrefix(line, want) {
					t.Errorf("after clean -o and dexpireover: GROUP %s %q, want %q", g, line, want)
				}
				if strings.Join(over, "\n") != strings.Join(before[g], "\n") {
					t.Errorf("after clean -o and dexpireover: OVER 1-12 of %s %q; before %q", g, over, before[g])
				}
			}
		})
	}
}

// TestDoverctlCleanOtherLayoutRunning: `doverctl clean -o` refuses, exit status 1 and nothing
// removed, while dreaderd may run: by its pid file log/dreaderd.pid naming a live process, or by
// its control socket run/.dreadersock accepting a connection; also when the pid file holds no
// pid. Input: the coSite of hierarchy_to_full, dreaderd running; subtests in order:
//   - running: dreaderd as started ("dreaderd may be running (<pid file> names the live process
//     <pid>...");
//   - socket: dreaderd running, its pid file removed ("its control socket <path> accepts
//     connections");
//   - live_pid: dreaderd stopped, the pid file holding the pid of the test process;
//   - no_pid: dreaderd stopped, the pid file holding "garbage" ("holds no pid").
//
// Each: `doverctl -v clean -o` and `doverctl -v -n clean -o` exit 1 with "stop it first,
// nothing done" and the reason, and no "Removing" line; the old files are all there unchanged.
// At the end, the pid file removed and dreaderd stopped, `doverctl clean -o` exits 0 (control).
// On main 297b8ed4 -o is ignored and clean exits 0.
func TestDoverctlCleanOtherLayoutRunning(t *testing.T) {
	s, home, _, _ := coSite(t, "hierarchy", "hierarchy-full")
	remove, kept := coLeftovers(t, home, "hierarchy", "hierarchy-full")
	snap := hfxSnapshot(t, append(append([]string{}, remove...), kept...))
	pidFile := filepath.Join(s.Dir, "log", "dreaderd.pid")
	sock := filepath.Join(s.Dir, "run", ".dreadersock")
	refuse := func(t *testing.T, reason string) {
		t.Helper()
		for _, args := range [][]string{{"-v", "clean", "-o"}, {"-v", "-n", "clean", "-o"}} {
			out, err := s.TryRun("doverctl", args...)
			what := "doverctl " + strings.Join(args, " ")
			if err == nil {
				t.Errorf("%s: exit 0, want 1", what)
			}
			if !strings.Contains(out, "clean -o: dreaderd may be running (") ||
				!strings.Contains(out, "): stop it first, nothing done\n") || !strings.Contains(out, reason) {
				t.Errorf("%s: no refusal with %q", what, reason)
			}
			if strings.Contains(out, "Removing") || strings.Contains(out, "Deleting") {
				t.Errorf("%s removes files", what)
			}
			t.Logf("%s: %v\n%s", what, err, out)
		}
		for f, want := range snap {
			if got, err := os.ReadFile(f); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s of the old layout is gone or changed: %v", strings.TrimPrefix(f, home+"/"), err)
			}
		}
	}

	t.Run("running", func(t *testing.T) {
		pid := readMainPid(t, s)
		refuse(t, pidFile+" names the live process "+strconv.Itoa(pid)+";")
	})
	t.Run("socket", func(t *testing.T) {
		if err := os.Remove(pidFile); err != nil {
			t.Fatal(err)
		}
		refuse(t, "its control socket "+sock+" accepts connections")
	})
	s.Proc.Stop()
	t.Run("live_pid", func(t *testing.T) {
		writeOver(t, pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"))
		refuse(t, pidFile+" names the live process "+strconv.Itoa(os.Getpid())+";")
	})
	t.Run("no_pid", func(t *testing.T) {
		writeOver(t, pidFile, []byte("garbage\n"))
		refuse(t, pidFile+" holds no pid;")
	})
	if err := os.Remove(pidFile); err != nil {
		t.Fatal(err)
	}
	if !hfxExists(sock) {
		t.Logf("no socket %s left behind by the stopped dreaderd", sock)
	}
	out, err := s.TryRun("doverctl", "-v", "clean", "-o")
	if err != nil {
		t.Errorf("doverctl -v clean -o with dreaderd stopped and no pid file: %v\n%s", err, out)
	}
	coCheckRemoved(t, "doverctl -v clean -o", out, remove, nil, true)
}

// TestDoverctlCleanOtherLayoutCrc: with readergrouphash crc there is no other hierarchy layout:
// `doverctl -v clean -o` and `doverctl -v -n clean -o` exit 1 with "clean -o: readergrouphash is
// crc:20\2, not hierarchy or hierarchy-full: there is no other hierarchy layout, nothing done" and
// change nothing; `doverctl -o convert crc md5-32/16` exits 1 with "-o is an option of clean
// only" (on main: "Unknown option: -o"). Input: groups e2e.test and a.b.c, 3 articles, dreaderd
// stopped, a copy of a.b.c's over file named a.b/o.0.a.b.c (the old hierarchy name of a.b.c in a
// directory crc never makes). On main 297b8ed4 -o after clean is ignored and clean exits 0.
func TestDoverctlCleanOtherLayoutCrc(t *testing.T) {
	st := fakeserver.NewStore()
	groups := []string{"e2e.test", "a.b.c"}
	for _, g := range groups {
		st.AddGroup(g, "clean -o crc test group")
	}
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "crc"}})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	swFeed(t, s, st, groups, 3, "crc")
	for _, g := range groups {
		readOver(t, s, g, 3)
	}
	s.Proc.Stop()
	rel := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "a.b.c"))[0]
	b, err := os.ReadFile(filepath.Join(home, rel))
	if err != nil {
		t.Fatalf("over file of a.b.c %q: %v", rel, err)
	}
	if err := os.MkdirAll(filepath.Join(home, "a.b"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeOver(t, filepath.Join(home, "a.b", "o.0.a.b.c"), b)
	snap := swFiles(t, home)

	for _, args := range [][]string{{"-v", "clean", "-o"}, {"-v", "-n", "clean", "-o"}} {
		what := "doverctl " + strings.Join(args, " ")
		out, err := s.TryRun("doverctl", args...)
		if err == nil {
			t.Errorf("%s: exit 0, want 1", what)
		}
		if !strings.Contains(out, "clean -o: readergrouphash is crc") ||
			!strings.Contains(out, ", not hierarchy or hierarchy-full: there is no other hierarchy layout, nothing done\n") {
			t.Errorf("%s: no refusal", what)
		}
		t.Logf("%s: %v\n%s", what, err, out)
		coCheckFiles(t, what, home, snap, nil)
	}
	out, err := s.TryRun("doverctl", "-o", "convert", "crc", "md5-32/16")
	if err == nil || !strings.Contains(out, "-o is an option of clean only\n") {
		t.Errorf("doverctl -o convert crc md5-32/16: %v, no refusal", err)
	}
	t.Logf("doverctl -o convert crc md5-32/16: %v\n%s", err, out)
	coCheckFiles(t, "doverctl -o convert", home, snap, nil)
}

// TestDoverctlCleanOtherLayoutWildPair: chatgpt-1's M1 on bd164322 (#527 r1). With plain
// hierarchy e2e.x and e2e.x.gz share e2e/, so after the switch to hierarchy-full the old
// e2e/d.<n>.e2e.x.gz is e2e.x.gz's file in its directory of the other layout and also the name
// of e2e.x's compressed data in e2e.x's own directory. clean -o judges it by both groups as if
// e2e.x.gz's old over file were gone, because the same run removes it; but with -w leaving
// e2e.x.gz out that over file stays, so the D-336 rule must hold: the file is left alone.
//
// Input: readergrouphash hierarchy, groups e2e.x and e2e.x.gz, dexpire.ctl "*:x30:e4", 6 articles
// to e2e.x.gz only (e2e/o.0.e2e.x.gz, d.0, d.4; e2e.x has none), dreaderd stopped, a copy of
// d.4 as e2e/d.16.e2e.x.gz (a base past e2e.x.gz's range), readergrouphash changed to
// hierarchy-full, dreaderd not started again (e2e.x.gz has no files in e2e/x/). Expected:
//   - `doverctl -v -w e2e.x clean -o` (e2e.x.gz left out): exit 0, the four old files of
//     e2e.x.gz there unchanged, each with "file of e2e.x.gz in the directory of the other
//     hierarchy layout, left alone", no removal;
//   - `doverctl -v -n -w 'e2e.x*' clean -o`: the same lines as the run below, nothing removed
//     (with -n the old over file stays, so this shows that it is not what the data files are
//     judged by);
//   - `doverctl -v -w 'e2e.x*' clean -o` (both groups): e2e/o.0.e2e.x.gz removed with the
//     "Removing file of e2e.x.gz ..." line; e2e/d.4.e2e.x.gz and e2e/d.16.e2e.x.gz, stale for
//     both groups, removed with "Deleting stale overview data e2e.x.gz: <path>"; e2e/d.0 kept.
//     e2e.x has no articles; e2e.x.gz's reading is judged by its over file of the configured
//     layout (e2e/x/o.0.e2e.x.gz, missing: the default 256 entries per data file make base 4
//     misaligned and keep base 0), not by the old one in e2e/, whether readdir() gives the old
//     over file before the data files or after them (r2).
//
// On bd164322 the first run removes e2e/d.16.e2e.x.gz ("Deleting stale overview data") although
// e2e.x.gz's old over file stays. On main 297b8ed4 the second run removes nothing (-o ignored).
func TestDoverctlCleanOtherLayoutWildPair(t *testing.T) {
	groups := []string{"e2e.x", "e2e.x.gz"}
	st := fakeserver.NewStore()
	for _, g := range groups {
		st.AddGroup(g, "clean -o pair test group")
	}
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	swFeed(t, s, st, []string{"e2e.x.gz"}, swArts, "pair")
	readOver(t, s, "e2e.x.gz", swArts)
	s.Proc.Stop()
	old := swOldFiles(home, "e2e.x.gz", "hierarchy")
	for _, f := range old {
		if !hfxExists(f) {
			t.Fatalf("after the feed: %s is missing", f)
		}
	}
	// a data file of a base past e2e.x.gz's range (an old one): stale for both groups
	d16 := filepath.Join(home, "e2e", "d.16.e2e.x.gz")
	writeOver(t, d16, hfxSnapshot(t, old[2:])[old[2]])
	swSwitch(t, s, "hierarchy", "hierarchy-full", groups)
	snap := swFiles(t, home)

	out, err := s.TryRun("doverctl", "-v", "-w", "e2e.x", "clean", "-o")
	if err != nil {
		t.Errorf("doverctl -v -w e2e.x clean -o: %v", err)
	}
	coCheckRemoved(t, "doverctl -v -w e2e.x clean -o", out, nil, append(append([]string{}, old...), d16), true)
	coCheckFiles(t, "doverctl -v -w e2e.x clean -o", home, snap, nil)
	t.Logf("doverctl -v -w e2e.x clean -o: %v\n%s", err, out)

	overLine := "Removing file of e2e.x.gz" + coRemoveLine + old[0]
	var lines []string
	for _, f := range []string{old[2], d16} {
		lines = append(lines, "Deleting stale overview data e2e.x.gz: "+f)
	}
	for _, args := range [][]string{{"-v", "-n", "-w", "e2e.x*", "clean", "-o"}, {"-v", "-w", "e2e.x*", "clean", "-o"}} {
		what := "doverctl " + strings.Join(args, " ")
		out, err = s.TryRun("doverctl", args...)
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
		t.Logf("%s: %v\n%s", what, err, out)
		for _, l := range append(lines, overLine) {
			if n := strings.Count(out, l+"\n"); n != 1 {
				t.Errorf("%s: %d times %q, want once", what, n, l)
			}
		}
		if args[1] == "-n" {
			coCheckFiles(t, what, home, snap, nil)
		} else {
			coCheckFiles(t, what, home, snap, []string{old[0], old[2], d16})
		}
	}
}

// coRemoveGateSource is a preloaded library for TestDoverctlCleanOtherLayoutStartDuringRun: the
// first remove() or unlink() of a path that contains $REMOVEGATE_MATCH makes the file
// $REMOVEGATE_HELD and waits (at most 30 s) until $REMOVEGATE_GO exists, then removes the path.
const coRemoveGateSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int held;

static void
gate(const char *path)
{
    const char *m = getenv("REMOVEGATE_MATCH");
    const char *h = getenv("REMOVEGATE_HELD");
    const char *g = getenv("REMOVEGATE_GO");
    int fd;
    int i;

    if (held || m == NULL || h == NULL || g == NULL || strstr(path, m) == NULL)
	return;
    held = 1;
    if ((fd = open(h, O_WRONLY | O_CREAT, 0644)) >= 0)
	close(fd);
    for (i = 0; i < 3000 && access(g, F_OK) != 0; ++i)
	usleep(10000);
}

int
remove(const char *path)
{
    static int (*real)(const char *);

    if (real == NULL)
	real = (int (*)(const char *))dlsym(RTLD_NEXT, "remove");
    gate(path);
    return real(path);
}

int
unlink(const char *path)
{
    static int (*real)(const char *);

    if (real == NULL)
	real = (int (*)(const char *))dlsym(RTLD_NEXT, "unlink");
    gate(path);
    return real(path);
}
`

// TestDoverctlCleanOtherLayoutStartDuringRun: chatgpt-1's M2 on bd164322 (#527 r1). The check of
// main() is no lock: dreaderd removes its pid file and socket when it starts, so one started
// during a clean -o run can write the files of the other layout again before they are removed.
// clean -o asks again right before each removal and stops at once.
//
// Input: the coSite of hierarchy_to_full, dreaderd stopped (15 leftovers); `doverctl -v clean -o`
// run with a preloaded library that holds its first removal below the group home (after the
// re-check for that file passed) until the test has started dreaderd again (pid file and socket
// up). Expected: doverctl exits 1 with "clean -o: dreaderd may be running (<pid file> names the
// live process <pid>; ...): stopped, 1 files removed before; stop dreaderd and run it again";
// exactly one "Removing file of" line and exactly one of the leftovers gone, the others there
// unchanged. On bd164322 (one check at the start) every leftover is removed and the exit status
// is 0. Skipped where LD_PRELOAD shims do not run.
func TestDoverctlCleanOtherLayoutStartDuringRun(t *testing.T) {
	so := preloadShim(t, "removegate", coRemoveGateSource)
	s, home, _, _ := coSite(t, "hierarchy", "hierarchy-full")
	s.Proc.Stop()
	remove, _ := coLeftovers(t, home, "hierarchy", "hierarchy-full")
	snap := hfxSnapshot(t, remove)
	gates := t.TempDir()
	held, goFile := filepath.Join(gates, "held"), filepath.Join(gates, "go")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean", "-o")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
		"REMOVEGATE_MATCH="+home+"/", "REMOVEGATE_HELD="+held, "REMOVEGATE_GO="+goFile)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	testkit.WaitFor(t, 20*time.Second, "doverctl clean -o holds its first removal", func() bool {
		return hfxExists(held)
	})
	restartReader(t, s)
	pid := readMainPid(t, s)
	writeOver(t, goFile, nil)
	var err error
	select {
	case err = <-done:
	case <-time.After(45 * time.Second):
		t.Fatalf("doverctl clean -o did not finish; output:\n%s", b.String())
	}
	out := b.String()
	t.Logf("doverctl -v clean -o, dreaderd (pid %d) started during the run: %v\n%s", pid, err, out)
	if err == nil {
		t.Errorf("doverctl -v clean -o: exit 0, want 1")
	}
	want := "clean -o: dreaderd may be running (" + filepath.Join(s.Dir, "log", "dreaderd.pid") +
		" names the live process " + strconv.Itoa(pid) + ";"
	if !strings.Contains(out, want) || !strings.Contains(out, "): stopped, 1 files removed before; stop dreaderd and run it again\n") {
		t.Errorf("doverctl -v clean -o: no stop with %q", want)
	}
	if n := strings.Count(out, "Removing file of "); n != 1 {
		t.Errorf("doverctl -v clean -o: %d \"Removing file of\" lines, want 1", n)
	}
	var gone []string
	for _, f := range remove {
		got, err := os.ReadFile(f)
		switch {
		case err != nil:
			gone = append(gone, strings.TrimPrefix(f, home+"/"))
		case !bytes.Equal(got, snap[f]):
			t.Errorf("%s was changed", strings.TrimPrefix(f, home+"/"))
		}
	}
	if len(gone) != 1 {
		t.Errorf("leftovers gone %q, want exactly one", gone)
	}
}

// TestDoverctlCleanOtherLayoutCombinedFlags: go-while's F1 on bd164322 (#527 r1). The parser
// read only the first letter of an option of a letter that takes no value and dropped the rest:
// `-on` was -o without the dry run -n, so `doverctl -on clean` removed every leftover. A letter
// that takes no value (m, n, o, V) must now stand alone, and the value of -v and -d must be a
// number.
//
// Input: the coSite of hierarchy_to_full, dreaderd stopped. Subtests, each on the same spool:
//   - refused: `doverctl -on clean`, `doverctl clean -on`, `doverctl -no clean`, `doverctl -ov
//     clean`, `doverctl -vo clean` each exit 1 with "Unknown option: <arg>", print no
//     "Removing" or "Deleting" line, and change no file;
//   - split: `doverctl -o -n -v clean` exits 0 with the 13 "Removing file of" lines of the
//     leftovers and changes no file (a dry run);
//   - clean_n: a copy of a.b.c's over file as a/b/o.0.a.b.zz (a group not in the active file);
//     `doverctl -v clean -n` exits 0 with "Group for over file not found, removing <path>" and
//     keeps it (on main 297b8ed4 `-n` after clean was taken as the unused directory argument and
//     the clean was real: the file was removed).
//
// On bd164322 -on, clean -on and -ov remove the 13 leftovers (exit 0), -no and -vo exit 0.
func TestDoverctlCleanOtherLayoutCombinedFlags(t *testing.T) {
	s, home, _, _ := coSite(t, "hierarchy", "hierarchy-full")
	s.Proc.Stop()
	remove, _ := coLeftovers(t, home, "hierarchy", "hierarchy-full")
	snap := swFiles(t, home)

	t.Run("refused", func(t *testing.T) {
		for _, args := range [][]string{{"-on", "clean"}, {"clean", "-on"}, {"-no", "clean"}, {"-ov", "clean"}, {"-vo", "clean"}} {
			what := "doverctl " + strings.Join(args, " ")
			out, err := s.TryRun("doverctl", args...)
			t.Logf("%s: %v\n%s", what, err, out)
			bad := args[0]
			if bad == "clean" {
				bad = args[1]
			}
			if err == nil {
				t.Errorf("%s: exit 0, want 1", what)
			}
			if !strings.Contains(out, "Unknown option: "+bad+" (") {
				t.Errorf("%s: no \"Unknown option: %s\"", what, bad)
			}
			if strings.Contains(out, "Removing") || strings.Contains(out, "Deleting") {
				t.Errorf("%s removes files", what)
			}
			coCheckFiles(t, what, home, snap, nil)
		}
	})
	t.Run("split", func(t *testing.T) {
		out, err := s.TryRun("doverctl", "-o", "-n", "-v", "clean")
		if err != nil {
			t.Errorf("doverctl -o -n -v clean: %v", err)
		}
		coCheckRemoved(t, "doverctl -o -n -v clean", out, remove, nil, false)
		coCheckFiles(t, "doverctl -o -n -v clean", home, snap, nil)
		if t.Failed() {
			t.Logf("doverctl -o -n -v clean:\n%s", out)
		}
	})
	t.Run("clean_n", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(home, swRel("a.b.c", "hierarchy-full")))
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(home, "a", "b", "o.0.a.b.zz")
		writeOver(t, f, b)
		out, err := s.TryRun("doverctl", "-v", "clean", "-n")
		t.Logf("doverctl -v clean -n: %v\n%s", err, out)
		if err != nil {
			t.Errorf("doverctl -v clean -n: %v", err)
		}
		if !strings.Contains(out, "Group for over file not found, removing "+f+"\n") {
			t.Errorf("doverctl -v clean -n: no \"Group for over file not found, removing %s\"", f)
		}
		if !hfxExists(f) {
			t.Errorf("doverctl -v clean -n removed %s: not a dry run", f)
		}
	})
}

// coPairSite is the spool of TestDoverctlCleanOtherLayoutRemoveFails: readergrouphash hierarchy,
// groups e2e.x and e2e.x.gz (both in e2e/), dexpire.ctl "*:x30:e4", 6 articles to e2e.x.gz only,
// dreaderd stopped, then 38 copies of e2e/d.4.e2e.x.gz as d.12 ... d.160 (bases past e2e.x.gz's
// range, made after the over file so that readdir() returns some of them before it), and
// readergrouphash changed to hierarchy-full without a restart (e2e.x.gz has no files in e2e/x/).
// Returns the site, the group home, e2e.x.gz's old over file, its d.0 and the data files that
// are stale for both groups once that over file is gone (d.4 and the copies).
func coPairSite(t *testing.T) (s *Site, home, over, d0 string, stale []string) {
	t.Helper()
	groups := []string{"e2e.x", "e2e.x.gz"}
	st := fakeserver.NewStore()
	for _, g := range groups {
		st.AddGroup(g, "clean -o pair test group")
	}
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
	home = strings.TrimSpace(s.Run(t, "dpath", "group"))
	swFeed(t, s, st, []string{"e2e.x.gz"}, swArts, "pair")
	readOver(t, s, "e2e.x.gz", swArts)
	s.Proc.Stop()
	old := swOldFiles(home, "e2e.x.gz", "hierarchy")
	snap := hfxSnapshot(t, old)
	stale = []string{old[2]}
	for k := 3; k <= 40; k++ {
		f := filepath.Join(home, "e2e", fmt.Sprintf("d.%d.e2e.x.gz", 4*k))
		writeOver(t, f, snap[old[2]])
		stale = append(stale, f)
	}
	swSwitch(t, s, "hierarchy", "hierarchy-full", groups)
	return s, home, old[0], old[1], stale
}

// TestDoverctlCleanOtherLayoutRemoveFails: chatgpt-1's Medium on 7a1547d4 (#527 r2). clean -o
// judges e2e/d.<n>.e2e.x.gz (e2e.x.gz's file in its directory of the other layout, and the name
// of e2e.x's compressed data in e2e.x's own directory) by both readings only once e2e.x.gz's old
// over file there is gone. r2 took it as gone whenever e2e.x.gz was selected, also when its
// removal failed and before the over file was reached at all (one readdir() pass), so data files
// that the kept old index still covers could be removed.
//
// Input: coPairSite. Subtests, each on a spool of its own:
//   - fails: remove() and unlink() of o.0.e2e.x.gz fail with EPERM (a preloaded library);
//     `doverctl -v clean -o` exits 1 with "Unable to remove <home>/e2e/o.0.e2e.x.gz"; every file
//     is there unchanged, and each of d.0, d.4 and the 38 copies has the "left alone" line;
//   - works: `doverctl -v -n clean -o` and then `doverctl -v clean -o` both exit 0 with
//     "Removing file of e2e.x.gz ..." for the over file and "Deleting stale overview data
//     e2e.x.gz: <path>" for d.4 and each copy; -n changes nothing, the run removes exactly those
//     (d.0 kept). The copies that readdir() returns before the over file show that the result
//     does not depend on the order (the over files of a directory are taken first).
//
// On 7a1547d4 `fails` removes d.4 and the 38 copies. With one readdir() pass the copies returned
// before the over file are left alone in `works`. Skipped (fails) where LD_PRELOAD shims do not
// run.
func TestDoverctlCleanOtherLayoutRemoveFails(t *testing.T) {
	t.Run("fails", func(t *testing.T) {
		so := preloadShim(t, "removefail", tlRemoveFailSource)
		s, home, over, d0, stale := coPairSite(t)
		snap := swFiles(t, home)
		base := s.Env
		s.Env = append(slices.Clone(base), lockFaultEnv(so), "REMOVEFAIL_NAME=o.0.e2e.x.gz")
		out, err := s.TryRun("doverctl", "-v", "clean", "-o")
		s.Env = base
		t.Logf("doverctl -v clean -o, the removal of %s failing: %v\n%s", over, err, out)
		if err == nil {
			t.Errorf("doverctl -v clean -o: exit 0, want 1")
		}
		if !hfxExists(over) || !strings.Contains(out, "Unable to remove "+over+": ") {
			t.Fatalf("the removal of %s did not fail: the shim did not work", over)
		}
		for _, f := range append([]string{d0}, stale...) {
			if l := "file of e2e.x.gz" + swAloneLine + f + "\n"; !strings.Contains(out, l) {
				t.Errorf("no %q", strings.TrimSpace(l))
			}
		}
		if strings.Contains(out, "Deleting") {
			t.Errorf("doverctl -v clean -o removes data files although %s stays", over)
		}
		coCheckFiles(t, "doverctl -v clean -o", home, snap, nil)
	})
	t.Run("works", func(t *testing.T) {
		s, home, over, _, stale := coPairSite(t)
		coCheckPairWorks(t, s, home, over, stale)
	})
}

// coCheckPairWorks runs `doverctl -v -n clean -o` and then `doverctl -v clean -o` on the
// coPairSite s (with s.Env as given) and fails unless both exit 0 with "Removing file of e2e.x.gz
// ..." for the old over file and "Deleting stale overview data e2e.x.gz: <path>" for each file
// of stale, -n changes nothing, and the run removes exactly those.
func coCheckPairWorks(t *testing.T, s *Site, home, over string, stale []string) {
	t.Helper()
	snap := swFiles(t, home)
	want := []string{"Removing file of e2e.x.gz" + coRemoveLine + over}
	for _, f := range stale {
		want = append(want, "Deleting stale overview data e2e.x.gz: "+f)
	}
	for _, args := range [][]string{{"-v", "-n", "clean", "-o"}, {"-v", "clean", "-o"}} {
		what := "doverctl " + strings.Join(args, " ")
		out, err := s.TryRun("doverctl", args...)
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
		missing := 0
		for _, l := range want {
			if n := strings.Count(out, l+"\n"); n != 1 {
				t.Errorf("%s: %d times %q, want once", what, n, l)
				missing++
			}
		}
		if missing > 0 || t.Failed() {
			t.Logf("%s:\n%s", what, out)
		}
		if args[1] == "-n" {
			coCheckFiles(t, what, home, snap, nil)
		} else {
			coCheckFiles(t, what, home, snap, append([]string{over}, stale...))
		}
	}
}

// coKeptLine is what doverctl clean -o -v prints for a data file in the directory of the other
// hierarchy layout that it keeps because the over file there of its group was not removed.
const coKeptLine = " in the directory of the other hierarchy layout kept: its over file there was not removed: "

// coSingleSite is a reader site with the group a.b.c only (a.b/ in plain hierarchy, a/b/ in
// hierarchy-full: every file name of it has one reading, D-318 does not apply), readergrouphash
// from, dexpire.ctl "*:x30:e4", 6 articles to a.b.c (bases 0 and 4), dreaderd stopped, and
// readergrouphash changed to to without a restart. Returns the site, the group home and the old
// files (over file, d.0, d.4) in a.b.c's directory of from.
func coSingleSite(t *testing.T, from, to string) (*Site, string, []string) {
	t.Helper()
	groups := []string{"a.b.c"}
	st := fakeserver.NewStore()
	st.AddGroup("a.b.c", "clean -o single test group")
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": from},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	swFeed(t, s, st, groups, swArts, "single")
	readOver(t, s, "a.b.c", swArts)
	s.Proc.Stop()
	old := swOldFiles(home, "a.b.c", from)
	for _, f := range old {
		if !hfxExists(f) {
			t.Fatalf("after the feed: %s is missing", f)
		}
	}
	swSwitch(t, s, from, to, groups)
	return s, home, old
}

// coCheckSingleWorks runs `doverctl -v -n clean -o` and then `doverctl -v clean -o` on the
// coSingleSite s (with s.Env as given) and fails unless both exit 0 with the same "Removing
// file of a.b.c ..." lines, one for each of the old files, and no "kept" line; -n changes
// nothing, the run removes exactly the old files.
func coCheckSingleWorks(t *testing.T, s *Site, home string, old []string) {
	t.Helper()
	snap := swFiles(t, home)
	var said [2][]string
	for i, args := range [][]string{{"-v", "-n", "clean", "-o"}, {"-v", "clean", "-o"}} {
		what := "doverctl " + strings.Join(args, " ")
		out, err := s.TryRun("doverctl", args...)
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
		coCheckRemoved(t, what, out, old, nil, true)
		if strings.Contains(out, coKeptLine) {
			t.Errorf("%s keeps a data file", what)
		}
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "Removing file of ") {
				said[i] = append(said[i], l)
			}
		}
		sort.Strings(said[i])
		if i == 0 {
			coCheckFiles(t, what, home, snap, nil)
		} else {
			coCheckFiles(t, what, home, snap, old)
		}
		if t.Failed() {
			t.Logf("%s:\n%s", what, out)
		}
	}
	if !slices.Equal(said[0], said[1]) {
		t.Errorf("-n reports %q, the run %q", said[0], said[1])
	}
}

// TestDoverctlCleanOtherLayoutSingle: go-while's N1 on 82011236 (#527 r3). With -o
// the data files of a group whose every name has one reading (no X/X.gz pair) in its directory
// of the other hierarchy layout were removed also when the removal of its old over file there
// failed, so the kept old index lost its data. Now a data file there goes only when this run
// removed (-n: would remove) the group's old over file there, or there is none.
//
// Input: coSingleSite (a.b.c, 6 articles), subtests to_full (hierarchy to hierarchy-full, old
// files in a.b/) and to_hier (the other way, old files in a/b/), each with:
//   - fails: a preloaded library makes remove() and unlink() of o.0.a.b.c fail with EPERM;
//     `doverctl -v clean -o` exits 1 with "Unable to remove <old over file>: "; the old over
//     file, d.0 and d.4 are there unchanged, d.0 and d.4 each with "data file of a.b.c in the
//     directory of the other hierarchy layout kept: its over file there was not removed: <path>"
//     and no "Removing file of" line for them;
//   - works (no library, a spool of its own): `doverctl -v -n clean -o` and `doverctl -v clean
//     -o` exit 0 with the same three "Removing file of a.b.c ..." lines and no "kept" line; -n
//     changes nothing, the run removes the three old files;
//   - linked (chatgpt-1's M on 995905de, #530 r2): as fails, but the old over file is also the
//     configured over file (o.0.a.b.c in a.b.c's directory of the new layout) by a hard link,
//     made before the run; the same result, and the configured over file is there unchanged.
//
// On 40d63ede `fails` removes d.0 and d.4 ("Removing file of a.b.c ..." for both) and keeps only
// the over file; on 995905de `linked` does so (the hold-back asked whether a writer of the old
// layout is left, and a linked old over file is the configured one: none). Skipped (fails,
// linked) where LD_PRELOAD shims do not run.
func TestDoverctlCleanOtherLayoutSingle(t *testing.T) {
	for _, sw := range []struct{ name, from, to string }{
		{"to_full", "hierarchy", "hierarchy-full"},
		{"to_hier", "hierarchy-full", "hierarchy"},
	} {
		t.Run(sw.name, func(t *testing.T) {
			fails := func(t *testing.T, link bool) {
				so := preloadShim(t, "removefail", tlRemoveFailSource)
				s, home, old := coSingleSite(t, sw.from, sw.to)
				if link {
					cur := swOldFiles(home, "a.b.c", sw.to)[0]
					if err := os.MkdirAll(filepath.Dir(cur), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(cur); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if err := os.Link(old[0], cur); err != nil {
						t.Fatalf("link %s to %s: %v", old[0], cur, err)
					}
				}
				snap := swFiles(t, home)
				base := s.Env
				s.Env = append(slices.Clone(base), lockFaultEnv(so), "REMOVEFAIL_NAME=o.0.a.b.c")
				out, hung, err := tlRunLimit(s, 30*time.Second, "doverctl", "-v", "clean", "-o")
				s.Env = base
				t.Logf("doverctl -v clean -o, the removal of %s failing: %v\n%s", old[0], err, out)
				if hung {
					t.Fatalf("doverctl -v clean -o did not finish in 30s")
				}
				if err == nil {
					t.Errorf("doverctl -v clean -o: exit 0, want 1")
				}
				if !hfxExists(old[0]) || !strings.Contains(out, "Unable to remove "+old[0]+": ") {
					t.Fatalf("the removal of %s did not fail: the shim did not work", old[0])
				}
				for _, f := range old[1:] {
					if l := "data file of a.b.c" + coKeptLine + f + "\n"; !strings.Contains(out, l) {
						t.Errorf("no %q", strings.TrimSpace(l))
					}
					if l := "Removing file of a.b.c" + coRemoveLine + f + "\n"; strings.Contains(out, l) {
						t.Errorf("%q although the over file stays", strings.TrimSpace(l))
					}
				}
				coCheckFiles(t, "doverctl -v clean -o", home, snap, nil)
			}
			t.Run("fails", func(t *testing.T) { fails(t, false) })
			t.Run("linked", func(t *testing.T) { fails(t, true) })
			t.Run("works", func(t *testing.T) {
				s, home, old := coSingleSite(t, sw.from, sw.to)
				coCheckSingleWorks(t, s, home, old)
			})
		})
	}
}

// TestDoverctlCleanOtherLayoutWildSecond: with hierarchy-full configured, the groups a.bc.z and
// a.bc.z.gz share a.bc/ in plain hierarchy (a.bc.z: a/bc/ in hierarchy-full, a.bc.z.gz: a/bc/z/),
// so an old a.bc/d.<n>.a.bc.z.gz has two readings that are both of the other layout there: the
// plain data of a.bc.z.gz and the name of the compressed data of a.bc.z. With -w leaving a.bc.z
// out, a.bc.z's old over file there stays, and such a file is kept as for the first reading
// (the same evidence, #527 r3 N1).
//
// Input: readergrouphash hierarchy, groups a.bc.z and a.bc.z.gz, dexpire.ctl "*:x30:e4", 6
// articles crossposted to both, dreaderd stopped, readergrouphash changed to hierarchy-full.
// Expected:
//   - `doverctl -v -w a.bc.z.gz clean -o`: exit 0; a.bc/o.0.a.bc.z.gz removed ("Removing file
//     of a.bc.z.gz ..."); a.bc/d.0.a.bc.z.gz and d.4.a.bc.z.gz kept, each with "data file of
//     a.bc.z in the directory of the other hierarchy layout kept: its over file there was not
//     removed: <path>"; a.bc.z's three old files kept with the "left alone" line;
//   - `doverctl -v clean -o`: exit 0, the five old files left removed, a.bc/ with them.
//
// On 40d63ede the first run removes d.0.a.bc.z.gz and d.4.a.bc.z.gz.
func TestDoverctlCleanOtherLayoutWildSecond(t *testing.T) {
	groups := []string{"a.bc.z", "a.bc.z.gz"}
	st := fakeserver.NewStore()
	for _, g := range groups {
		st.AddGroup(g, "clean -o shared directory test group")
	}
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	for _, g := range groups {
		if rel := hierListPath(t, s, g); rel != "a.bc/o.0."+g {
			t.Fatalf("listgrouphashfile %s with hierarchy = %q, want a.bc/o.0.%s", g, rel, g)
		}
	}
	swFeed(t, s, st, groups, swArts, "shared")
	for _, g := range groups {
		readOver(t, s, g, swArts)
	}
	s.Proc.Stop()
	dir := filepath.Join(home, "a.bc")
	var z, gz []string
	for _, f := range []string{"o.0.", "d.0.", "d.4."} {
		z = append(z, filepath.Join(dir, f+"a.bc.z"))
		gz = append(gz, filepath.Join(dir, f+"a.bc.z.gz"))
	}
	for _, f := range append(slices.Clone(z), gz...) {
		if !hfxExists(f) {
			t.Fatalf("after the feed: %s is missing", f)
		}
	}
	conf := s.ReadFile(t, "diablo.config")
	s.WriteFile(t, "diablo.config", strings.Replace(conf, "readergrouphash\thierarchy\n", "readergrouphash\thierarchy-full\n", 1))
	for g, want := range map[string]string{"a.bc.z": "a/bc/o.0.a.bc.z", "a.bc.z.gz": "a/bc/z/o.0.a.bc.z.gz"} {
		if rel := hierListPath(t, s, g); rel != want {
			t.Fatalf("listgrouphashfile %s with hierarchy-full = %q, want %q", g, rel, want)
		}
	}
	snap := swFiles(t, home)

	out, err := s.TryRun("doverctl", "-v", "-w", "a.bc.z.gz", "clean", "-o")
	t.Logf("doverctl -v -w a.bc.z.gz clean -o: %v\n%s", err, out)
	if err != nil {
		t.Errorf("doverctl -v -w a.bc.z.gz clean -o: %v", err)
	}
	if l := "Removing file of a.bc.z.gz" + coRemoveLine + gz[0] + "\n"; strings.Count(out, l) != 1 {
		t.Errorf("not once: %q", strings.TrimSpace(l))
	}
	for _, f := range gz[1:] {
		if l := "data file of a.bc.z" + coKeptLine + f + "\n"; strings.Count(out, l) != 1 {
			t.Errorf("not once: %q", strings.TrimSpace(l))
		}
		if strings.Contains(out, coRemoveLine+f+"\n") {
			t.Errorf("%s removed although a.bc.z's old over file stays", f)
		}
	}
	for _, f := range z {
		if l := "file of a.bc.z" + swAloneLine + f + "\n"; strings.Count(out, l) != 1 {
			t.Errorf("not once: %q", strings.TrimSpace(l))
		}
	}
	coCheckFiles(t, "doverctl -v -w a.bc.z.gz clean -o", home, snap, gz[:1])

	out, err = s.TryRun("doverctl", "-v", "clean", "-o")
	t.Logf("doverctl -v clean -o: %v\n%s", err, out)
	if err != nil {
		t.Errorf("doverctl -v clean -o: %v", err)
	}
	coCheckRemoved(t, "doverctl -v clean -o", out, append(slices.Clone(z), gz[1:]...), nil, true)
	coCheckFiles(t, "doverctl -v clean -o", home, snap, append(slices.Clone(z), gz...))
}

// coReaddirLastSource is a preloaded library that makes readdir() (readdir64() on glibc) return
// the names that start with $READDIRORDER_LAST after all the others of the directory, in the
// order the system gave, so that a test does not depend on the order of the file system (ext4
// and xfs differ). The listing is read in full at the first readdir() after opendir() or
// rewinddir() (seekdir(), which the rewinddir() macro of illumos calls) and copied (each entry by the length of its name, as struct dirent of illumos
// has a d_name of one byte). With $READDIRORDER_LOG each listing is appended to that file as one
// line "order: <name> <name> ...", so the test can see that the library ran.
const coReaddirLastSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dirent.h>
#include <dlfcn.h>
#include <fcntl.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#ifdef __NetBSD__
#define REAL_READDIR "__readdir30"	/* <dirent.h> renames readdir() */
#else
#define REAL_READDIR "readdir"
#endif

struct order {
    DIR *dir;
    char **ent;
    size_t n;
    size_t next;
    int filled;
};
static struct order orders[64];

static struct order *
find(DIR *d, int make)
{
    int i;

    for (i = 0; i < 64; ++i) {
	if (orders[i].dir == d)
	    return &orders[i];
    }
    if (!make)
	return NULL;
    for (i = 0; i < 64; ++i) {
	if (orders[i].dir == NULL) {
	    orders[i].dir = d;
	    return &orders[i];
	}
    }
    return NULL;
}

static void
drop(struct order *o)
{
    size_t i;

    for (i = 0; i < o->n; ++i)
	free(o->ent[i]);
    free(o->ent);
    o->ent = NULL;
    o->n = o->next = 0;
    o->filled = 0;
}

static int
last(const char *name)
{
    const char *p = getenv("READDIRORDER_LAST");

    return p != NULL && *p && strncmp(name, p, strlen(p)) == 0;
}

static void
logorder(struct order *o, size_t nameoff)
{
    const char *f = getenv("READDIRORDER_LOG");
    size_t len = sizeof("order:\n");
    size_t i;
    char *line;
    int fd;

    if (f == NULL)
	return;
    for (i = 0; i < o->n; ++i)
	len += 1 + strlen(o->ent[i] + nameoff);
    if ((line = malloc(len)) == NULL)
	return;
    strcpy(line, "order:");
    for (i = 0; i < o->n; ++i) {
	strcat(line, " ");
	strcat(line, o->ent[i] + nameoff);
    }
    strcat(line, "\n");
    if ((fd = open(f, O_WRONLY | O_CREAT | O_APPEND, 0644)) >= 0) {
	if (write(fd, line, strlen(line)) < 0)
	    line[0] = 0;
	close(fd);
    }
    free(line);
}

static void
fill(struct order *o, void *(*next)(DIR *), size_t nameoff, size_t size)
{
    char **all = NULL;
    char **out;
    size_t n = 0;
    size_t cap = 0;
    size_t i;
    size_t k = 0;
    void *e;

    while ((e = next(o->dir)) != NULL) {
	const char *name = (const char *)e + nameoff;
	size_t len = nameoff + strlen(name) + 1;
	char *c;

	if (n == cap) {
	    char **m = realloc(all, (cap ? 2 * cap : 64) * sizeof(*all));

	    if (m == NULL)
		break;
	    all = m;
	    cap = cap ? 2 * cap : 64;
	}
	if ((c = calloc(1, len > size ? len : size)) == NULL)
	    break;
	memcpy(c, e, nameoff);
	strcpy(c + nameoff, name);
	all[n++] = c;
    }
    if ((out = malloc((n ? n : 1) * sizeof(*out))) == NULL) {
	out = all;
	k = n;
    } else {
	for (i = 0; i < n; ++i) {
	    if (!last(all[i] + nameoff))
		out[k++] = all[i];
	}
	for (i = 0; i < n; ++i) {
	    if (last(all[i] + nameoff))
		out[k++] = all[i];
	}
	free(all);
    }
    o->ent = out;
    o->n = k;
    o->next = 0;
    o->filled = 1;
    logorder(o, nameoff);
}

static struct dirent *(*real_readdir)(DIR *);

static void *
next_dirent(DIR *d)
{
    return real_readdir(d);
}

struct dirent *
readdir(DIR *d)
{
    struct order *o;

    if (real_readdir == NULL)
	real_readdir = (struct dirent *(*)(DIR *))dlsym(RTLD_NEXT, REAL_READDIR);
    if ((o = find(d, 1)) == NULL)
	return real_readdir(d);
    if (!o->filled)
	fill(o, next_dirent, offsetof(struct dirent, d_name), sizeof(struct dirent));
    return o->next < o->n ? (struct dirent *)o->ent[o->next++] : NULL;
}

#ifdef __GLIBC__	/* _FILE_OFFSET_BITS=64 makes readdir() readdir64() */
static struct dirent64 *(*real_readdir64)(DIR *);

static void *
next_dirent64(DIR *d)
{
    return real_readdir64(d);
}

struct dirent64 *
readdir64(DIR *d)
{
    struct order *o;

    if (real_readdir64 == NULL)
	real_readdir64 = (struct dirent64 *(*)(DIR *))dlsym(RTLD_NEXT, "readdir64");
    if ((o = find(d, 1)) == NULL)
	return real_readdir64(d);
    if (!o->filled)
	fill(o, next_dirent64, offsetof(struct dirent64, d_name), sizeof(struct dirent64));
    return o->next < o->n ? (struct dirent64 *)o->ent[o->next++] : NULL;
}
#endif

#ifdef rewinddir	/* illumos <dirent.h>: rewinddir(d) is seekdir(d, 0L) */
#undef rewinddir
#endif

void
rewinddir(DIR *d)
{
    static void (*real)(DIR *);
    struct order *o;

    if (real == NULL)
	real = (void (*)(DIR *))dlsym(RTLD_NEXT, "rewinddir");
    if ((o = find(d, 0)) != NULL)
	drop(o);	/* read again: the first pass may have removed files */
    real(d);
}

void
seekdir(DIR *d, long loc)
{
    static void (*real)(DIR *, long);
    struct order *o;

    if (real == NULL)
	real = (void (*)(DIR *, long))dlsym(RTLD_NEXT, "seekdir");
    if ((o = find(d, 0)) != NULL)
	drop(o);	/* the rewinddir() of illumos */
    real(d, loc);
}

int
closedir(DIR *d)
{
    static int (*real)(DIR *);
    struct order *o;

    if (real == NULL)
	real = (int (*)(DIR *))dlsym(RTLD_NEXT, "closedir");
    if ((o = find(d, 0)) != NULL) {
	drop(o);
	o->dir = NULL;
    }
    return real(d);
}
`

// coReaddirShim builds coReaddirLastSource and gives the environment that makes the over files
// ("o.") come last in every listing of doverctl, with the log file of the listings.
func coReaddirShim(t *testing.T) (env []string, log string) {
	t.Helper()
	so := preloadShim(t, "readdirlast", coReaddirLastSource)
	log = filepath.Join(t.TempDir(), "readdir.log")
	return []string{lockFaultEnv(so), "READDIRORDER_LAST=o.", "READDIRORDER_LOG=" + log}, log
}

// coCheckOrder fails unless the log of coReaddirShim has a listing that holds name and, in it,
// name comes after every name that starts with "d." (the library ran and put the over file
// last).
func coCheckOrder(t *testing.T, log, name string) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no listing logged by the readdir library: %v", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(strings.TrimPrefix(l, "order:"))
		i := slices.Index(f, name)
		if i < 0 {
			continue
		}
		for _, x := range f[i+1:] {
			if strings.HasPrefix(x, "d.") {
				t.Fatalf("listing with %s after %s: %s", x, name, l)
			}
		}
		t.Logf("listing: %s", l)
		return
	}
	t.Fatalf("no listing with %s logged by the readdir library:\n%s", name, b)
}

// TestDoverctlCleanOtherLayoutReaddirOrder: go-while's N2 on 82011236 (#527 r3). scanDirectory()
// judges the over files of a directory before its data files (two passes), so that a data file
// in a directory of the other hierarchy layout sees whether this run removed its group's over
// file there. With one pass the result depended on readdir() order: on ext4 the copies that came
// before the over file were kept, on xfs the over file came first and nothing showed. A
// preloaded library (coReaddirLastSource) now returns every name starting with "o." after all
// the others, the order in which one pass gives a different result.
//
// Input and expected results: the subtest pair is TestDoverctlCleanOtherLayoutRemoveFails/works
// (coPairSite, coCheckPairWorks) and single is TestDoverctlCleanOtherLayoutSingle/
// to_full/works (coSingleSite, coCheckSingleWorks), each with the library; and the
// log of the library shows a listing with the old over file after every data file of its
// directory. A doverctl with one pass keeps every data file there (pair: the 39 "Deleting stale
// overview data" lines missing; single: d.0 and d.4 kept). Skipped where LD_PRELOAD shims do not
// run.
func TestDoverctlCleanOtherLayoutReaddirOrder(t *testing.T) {
	t.Run("pair", func(t *testing.T) {
		env, log := coReaddirShim(t)
		s, home, over, _, stale := coPairSite(t)
		s.Env = append(slices.Clone(s.Env), env...)
		coCheckPairWorks(t, s, home, over, stale)
		coCheckOrder(t, log, filepath.Base(over))
	})
	t.Run("single", func(t *testing.T) {
		env, log := coReaddirShim(t)
		s, home, old := coSingleSite(t, "hierarchy", "hierarchy-full")
		s.Env = append(slices.Clone(s.Env), env...)
		coCheckSingleWorks(t, s, home, old)
		coCheckOrder(t, log, filepath.Base(old[0]))
	})
}

// coFullBacklog listens on the AF_UNIX stream socket path with a backlog of 0, never accepts,
// and connects to it (non-blocking) until a connection is no longer queued: on Linux connect()
// then fails with EAGAIN, elsewhere it may stay pending (EINPROGRESS). A blocking connect() to
// it then waits. Skips where such a connect() is refused at once (FreeBSD, NetBSD:
// ECONNREFUSED for a full backlog), as there is no wait to bound. Everything is closed and the
// path removed at the end of the test.
func coFullBacklog(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var fds []int
	t.Cleanup(func() {
		for _, fd := range fds {
			syscall.Close(fd)
		}
		os.Remove(path)
	})
	lfd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	fds = append(fds, lfd)
	if err := syscall.Bind(lfd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatalf("bind %s: %v", path, err)
	}
	if err := syscall.Listen(lfd, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 128; i++ {
		cfd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		fds = append(fds, cfd)
		if err := syscall.SetNonblock(cfd, true); err != nil {
			t.Fatal(err)
		}
		err = syscall.Connect(cfd, &syscall.SockaddrUnix{Name: path})
		switch {
		case err == nil:
			continue // queued
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EINPROGRESS):
			t.Logf("connection %d to the backlog of 0: %v", i+1, err)
			return
		default:
			t.Skipf("connection %d to the full AF_UNIX backlog: %v at once, no wait to bound here", i+1, err)
		}
	}
	t.Skip("128 connections queued on a backlog of 0: it does not fill up here")
}

// TestDoverctlCleanOtherLayoutBacklog: go-while's N2 on 7a1547d4 (#527 r2). clean -o asks
// dreaderd's control socket whether it runs; connect() had no time limit, so on a dreaderd that
// does not accept (wedged, its listen backlog full) doverctl waited for ever. The connect() is
// now non-blocking, waited for at most 3 s, and a socket that takes no connection counts as
// "cannot tell", which refuses as any other unknown answer does.
//
// Input: coSingleSite (hierarchy to hierarchy-full, dreaderd stopped: its pid file names the
// dead process); at run/.dreadersock a socket of the test with a backlog of 0, filled
// (coFullBacklog). `doverctl -v clean -o` and `doverctl -v -n clean -o` each within 15 s: exit 1
// with "clean -o: dreaderd may be running (... its control socket <path> ...): stop it first,
// nothing done", no "Removing" line, nothing changed. On 40d63ede (blocking connect()) doverctl
// does not finish (killed after 15 s). Skipped where a connect() to a full backlog is refused at
// once (no wait).
func TestDoverctlCleanOtherLayoutBacklog(t *testing.T) {
	s, home, _ := coSingleSite(t, "hierarchy", "hierarchy-full")
	sock := filepath.Join(s.Dir, "run", ".dreadersock")
	coFullBacklog(t, sock)
	snap := swFiles(t, home)
	for _, args := range [][]string{{"-v", "clean", "-o"}, {"-v", "-n", "clean", "-o"}} {
		what := "doverctl " + strings.Join(args, " ")
		start := time.Now()
		out, hung, err := tlRunLimit(s, 15*time.Second, "doverctl", args...)
		t.Logf("%s (%.1fs): hung %v, %v\n%s", what, time.Since(start).Seconds(), hung, err, out)
		if hung {
			t.Errorf("%s did not finish in 15s: connect() to the full backlog waits", what)
			continue
		}
		if err == nil {
			t.Errorf("%s: exit 0, want 1", what)
		}
		if !strings.Contains(out, "clean -o: dreaderd may be running (") ||
			!strings.Contains(out, "its control socket "+sock) ||
			!strings.Contains(out, "): stop it first, nothing done\n") {
			t.Errorf("%s: no refusal by the control socket %s", what, sock)
		}
		if strings.Contains(out, "Removing") || strings.Contains(out, "Deleting") {
			t.Errorf("%s removes files", what)
		}
		coCheckFiles(t, what, home, snap, nil)
	}
}

// TestDoverctlCleanOtherLayoutStrayOver: #530 r3. A hierarchy over file name parses as
// "o.<number>.<group>", so o.00.<g> and o.1.<g> read as group g's over file too, but dreaderd
// writes only o.0.<g>. clean -o took the removal of any such name in g's directory of the other
// layout as the removal of g's old over file (OtherGone) and then removed g's data files there,
// also when the real o.0.<g> stayed because its removal failed. Now only the removal of o.0.<g>
// itself counts, and in a run that is not -n the file system decides (lstat() / stat() of the
// old over file), not that record.
//
// Input: copies of the old over file as o.00.<g> and o.1.<g> beside it, and a preloaded library
// that makes remove() and unlink() of o.0.<g> fail with EPERM; `doverctl -v clean -o`. Subtests:
//   - single/to_full, single/to_hier: coSingleSite (a.b.c). Expected: exit 1 with "Unable to
//     remove <old over file>: ", the two copies removed ("Removing file of a.b.c ..."), the old
//     over file, d.0 and d.4 there unchanged, the data files each with "data file of a.b.c in
//     the directory of the other hierarchy layout kept: its over file there was not removed:
//     <path>" and no "Removing file of" line;
//   - pair: coPairSite (e2e.x and e2e.x.gz, the D-318 pair bypass). Expected: exit 1, the two
//     copies removed, the old over file, d.0, d.4 and the 38 copies of d.4 there unchanged, each
//     data file with "file of e2e.x.gz ... left alone" and no "Deleting" line.
//
// On 542c5038 single/* removes d.0 and d.4 and pair removes d.4 and the 38 copies. Skipped
// where LD_PRELOAD shims do not run.
func TestDoverctlCleanOtherLayoutStrayOver(t *testing.T) {
	// strays copies over (the old o.0.<g>) as o.00.<g> and o.1.<g> and returns their paths.
	strays := func(t *testing.T, over, g string) []string {
		t.Helper()
		b, err := os.ReadFile(over)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range []string{"o.00.", "o.1."} {
			f := filepath.Join(filepath.Dir(over), p+g)
			if err := os.WriteFile(f, b, 0o644); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	// run runs `doverctl -v clean -o` with the removal of o.0.<g> failing and checks what is
	// common to the subtests: exit 1, the over file there, the copies removed, no data file
	// removed, every other file unchanged.
	run := func(t *testing.T, so string, s *Site, home, g, over string, stray []string) string {
		t.Helper()
		snap := swFiles(t, home)
		base := s.Env
		s.Env = append(slices.Clone(base), lockFaultEnv(so), "REMOVEFAIL_NAME=o.0."+g)
		out, hung, err := tlRunLimit(s, 30*time.Second, "doverctl", "-v", "clean", "-o")
		s.Env = base
		t.Logf("doverctl -v clean -o, the removal of %s failing: %v\n%s", over, err, out)
		if hung {
			t.Fatalf("doverctl -v clean -o did not finish in 30s")
		}
		if err == nil {
			t.Errorf("doverctl -v clean -o: exit 0, want 1")
		}
		if !hfxExists(over) || !strings.Contains(out, "Unable to remove "+over+": ") {
			t.Fatalf("the removal of %s did not fail: the shim did not work", over)
		}
		for _, f := range stray {
			if l := "Removing file of " + g + coRemoveLine + f + "\n"; strings.Count(out, l) != 1 {
				t.Errorf("not once: %q", strings.TrimSpace(l))
			}
		}
		if strings.Contains(out, "Deleting") {
			t.Errorf("doverctl -v clean -o removes data files although %s stays", over)
		}
		coCheckFiles(t, "doverctl -v clean -o", home, snap, stray)
		return out
	}
	for _, sw := range []struct{ name, from, to string }{
		{"to_full", "hierarchy", "hierarchy-full"},
		{"to_hier", "hierarchy-full", "hierarchy"},
	} {
		t.Run("single/"+sw.name, func(t *testing.T) {
			so := preloadShim(t, "removefail", tlRemoveFailSource)
			s, home, old := coSingleSite(t, sw.from, sw.to)
			stray := strays(t, old[0], "a.b.c")
			out := run(t, so, s, home, "a.b.c", old[0], stray)
			for _, f := range old[1:] {
				if l := "data file of a.b.c" + coKeptLine + f + "\n"; !strings.Contains(out, l) {
					t.Errorf("no %q", strings.TrimSpace(l))
				}
				if l := "Removing file of a.b.c" + coRemoveLine + f + "\n"; strings.Contains(out, l) {
					t.Errorf("%q although the over file stays", strings.TrimSpace(l))
				}
			}
		})
	}
	t.Run("pair", func(t *testing.T) {
		so := preloadShim(t, "removefail", tlRemoveFailSource)
		s, home, over, d0, stale := coPairSite(t)
		stray := strays(t, over, "e2e.x.gz")
		out := run(t, so, s, home, "e2e.x.gz", over, stray)
		for _, f := range append([]string{d0}, stale...) {
			if l := "file of e2e.x.gz" + swAloneLine + f + "\n"; !strings.Contains(out, l) {
				t.Errorf("no %q", strings.TrimSpace(l))
			}
		}
	})
}
