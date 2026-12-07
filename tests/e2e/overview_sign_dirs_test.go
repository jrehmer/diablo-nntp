package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// D-330: with `readergrouphash hierarchy` and `hierarchy-full` the top-level directory of a group
// is its first component (or the first two joined, plain hierarchy), so a group whose first
// component starts with '+', '-' or '_' (RFC 5536 section 3.1.4 allows them in a component, lib
// ValidGroupName() accepts them) has a directory starting with that character. doverctl clean
// (LayoutDirName()) and dexpireover (ScanDirectories()) entered a hierarchy directory only when
// its name started with a letter or digit, so those groups were never cleaned or expired. Such a
// name is not two alphanumerics, so the D-326 rules apply to it: it must be a real directory, and
// no symlink is followed below it. dexpireover -p gives each top-level directory to the worker
// GFIndex(first character) % N, and '_' is not in GFIndex()'s alphabet.

// sdGroups are the groups of these tests: the control e2e.test and one group per sign character.
// Their directories are the same in both layouts.
var sdGroups = []struct{ name, dir string }{
	{"e2e.test", "e2e"},
	{"+e2e.plus", "+e2e"},
	{"-e2e.minus", "-e2e"},
	{"_e2e.under", "_e2e"},
}

// newSignSite is a reader site with the given groups (each in its directory dir of sdGroups or of
// extra), readergrouphash layout and dexpire.ctl "*:x30:e4", fed hfxArts articles crossposted to
// all of them and stopped (newHfxSiteOf()).
func newSignSite(t *testing.T, layout string, extra ...struct{ name, dir string }) *hfxSite {
	t.Helper()
	var groups []string
	want := map[string]string{}
	for _, g := range append(append([]struct{ name, dir string }{}, sdGroups...), extra...) {
		groups = append(groups, g.name)
		want[g.name] = g.dir + "/o.0." + g.name
	}
	return newHfxSiteOf(t, layout, "*:x30:e4\n", groups, want)
}

// sdCountScanned checks the -pN lines of out: N "Scanned" lines (one per worker) and the
// "Parallelizing dexpireover (N forks) finished." line.
func sdCountScanned(t *testing.T, out string, n int) {
	t.Helper()
	got := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Scanned ") {
			got++
		}
	}
	if got != n {
		t.Errorf("%d \"Scanned\" lines, want %d (one per worker)", got, n)
	}
	if line := fmt.Sprintf("Parallelizing dexpireover (%d forks) finished.\n", n); !strings.Contains(out, line) {
		t.Errorf("no %q", strings.TrimSpace(line))
	}
}

// TestDexpireoverSignDirsExpire: `dexpireover -a -v` expires the groups whose directory starts
// with '+', '-' or '_' like the control, also with -p2.
//
// Input: the sdGroups (`hierarchy`, `hierarchy-full`), 12 articles crossposted to all,
// dexpire.ctl "*:x30:e4" (data bases 0, 4, 8, 12), dreaderd stopped, the receive time of the
// articles 1-4 set to 40 days ago in every over file; `dexpireover -a -v`, and `-a -v -p2`.
// Expected: for every group exactly one "expired 4 NB += 4 ... left 8 ... grp=<group>" line; its
// data file of the base 0 removed with "Deleting stale overview data for <group>"; the other data
// files unchanged; nothing else reported; with -p2 two "Scanned" lines; after a restart GROUP
// "211 8 5 12" and OVER 5-12 as before for every group. Fails on main 40d63ede for +e2e.plus,
// -e2e.minus and _e2e.under: no "expired" line, d.0 kept, GROUP "211 12 1 12".
func TestDexpireoverSignDirsExpire(t *testing.T) {
	for _, tc := range []struct {
		name, layout string
		args         []string
	}{
		{"hierarchy", "hierarchy", nil},
		{"hierarchy-full", "hierarchy-full", nil},
		{"hierarchy_p2", "hierarchy", []string{"-p2"}},
		{"hierarchy-full_p2", "hierarchy-full", []string{"-p2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSignSite(t, tc.layout)
			old := time.Now().Add(-40 * 24 * time.Hour)
			var gone, keep []string
			allowed := map[string]string{}
			for _, g := range h.groups {
				hfxAge(t, h.over(g), []int{1, 2, 3, 4}, old)
				gone = append(gone, h.dataOf(g, 0))
				allowed[h.dataOf(g, 0)] = "Deleting stale overview data for "
				keep = append(keep, h.data(g)[1:]...)
			}
			snap := hfxSnapshot(t, keep)

			out := h.run(t, append([]string{"-a", "-v"}, tc.args...)...)

			h.checkGone(t, out, "Deleting stale overview data for ", gone)
			h.checkKept(t, "after dexpireover -a", snap)
			h.checkReports(t, out, allowed)
			for _, g := range h.groups {
				re := regexp.MustCompile(`(?m)^expired 4 +NB \+= 4 +\( *0 can, +0 stale, +4 exprd\) left 8 .* grp=` + regexp.QuoteMeta(g) + `$`)
				if n := len(re.FindAllString(out, -1)); n != 1 {
					t.Errorf("%d \"expired 4 NB += 4 ... left 8\" lines for %s, want 1", n, g)
				}
			}
			if tc.args != nil {
				sdCountScanned(t, out, 2)
			}
			if t.Failed() {
				t.Logf("dexpireover -a -v %s:\n%s", strings.Join(tc.args, " "), out)
			}

			restartReader(t, h.s)
			for _, g := range h.groups {
				h.checkOver(t, "after dexpireover -a", g, 5)
			}
		})
	}
}

// sdParallel are the worker counts of TestDexpireoverSignDirsParallel, one run each.
var sdParallel = []int{3, 5, 7, 16, 3, 5, 7, 16}

// TestDexpireoverSignDirsParallel: with -pN every top-level directory, also one starting with
// '_', is scanned by exactly one worker. A directory goes to the worker GFIndex(first character)
// % N; '_' is not in GFIndex()'s alphabet (lib/hash.c base64: [a-z0-9A-Z+-]), and without the
// guard GFIndex('_') is NULL - base64, a value that depends on where the binary is loaded
// (ASLR): when it is negative and not a multiple of N, no worker takes the directory. Each run is
// a new process, so the test makes several runs with N 3, 5, 7 and 16.
//
// Input: the sdGroups (`hierarchy`, `hierarchy-full`), 12 articles crossposted to all,
// dexpire.ctl "*:x30:e4", dreaderd stopped; run i (1..8): the receive time of article i set to
// 40 days ago in every over file, then `dexpireover -a -v -pN` with N = 3, 5, 7, 16, 3, 5, 7, 16.
// Expected in each run: for every group exactly one "expired 1 NB += 1 ... left <12-i> ...
// grp=<group>" line (not two: one worker; not none); N "Scanned" lines and "Parallelizing
// dexpireover (N forks) finished."; nothing reported but the removal of the data files that fell
// below the range ("Deleting stale overview data for"); after the runs a restart gives GROUP
// "211 4 9 12" for every group. Fails on main 40d63ede in the first run for the three sign
// groups (no line: the directories are not scanned; the test stops at the first failing run). A copy with the D-330 scan fix but without the
// GFIndex() guard misses _e2e.under in some runs, by chance: on the Debian test VM 9 of 10
// subtests failed (-count=5), one passed all eight runs.
func TestDexpireoverSignDirsParallel(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		t.Run(layout, func(t *testing.T) {
			h := newSignSite(t, layout)
			old := time.Now().Add(-40 * 24 * time.Hour)
			for i, n := range sdParallel {
				art := i + 1
				for _, g := range h.groups {
					hfxAge(t, h.over(g), []int{art}, old)
				}
				p := fmt.Sprintf("-p%d", n)

				out := h.run(t, "-a", "-v", p)

				for _, g := range h.groups {
					re := regexp.MustCompile(fmt.Sprintf(`(?m)^expired 1 +NB \+= 1 +\( *0 can, +0 stale, +1 exprd\) left %d .* grp=`, hfxArts-art) + regexp.QuoteMeta(g) + `$`)
					if c := len(re.FindAllString(out, -1)); c != 1 {
						t.Errorf("run %d (%s): %d \"expired 1 NB += 1 ... left %d\" lines for %s, want 1", art, p, c, hfxArts-art, g)
					}
				}
				sdCountScanned(t, out, n)
				h.checkReports(t, out, nil, "Deleting stale overview data for ")
				if t.Failed() {
					t.Logf("dexpireover -a -v %s:\n%s", p, out)
					return
				}
			}

			restartReader(t, h.s)
			first := len(sdParallel) + 1
			for _, g := range h.groups {
				h.checkOver(t, "after the -p runs", g, first)
			}
		})
	}
}

// TestOverToolsSignDirsRemovedGroup: after `dgrpctl rmgroup` both tools remove the files of a
// group whose directory starts with '+', '-' or '_', like those of a control group, and keep the
// files of a group in the same sign directory that is still there.
//
// Input: the sdGroups plus e2e.gone (in e2e/) and +e2e.keep (in +e2e/, beside +e2e.plus), in
// `hierarchy` and `hierarchy-full`, 12 articles crossposted to all, dexpire.ctl "*:x30:e4",
// dreaderd stopped, then `dgrpctl rmgroup` e2e.gone, +e2e.plus, -e2e.minus and _e2e.under.
// Subtests <layout>/dexpireover (`-a -v`) and <layout>/doverctl (`-v clean`). Expected: the over
// file and the four data files of each removed group are removed, each with "Group for over file
// not found, removing <path>"; the files of e2e.test and +e2e.keep are there, the data files
// unchanged; nothing else reported but, with doverctl, "Removed empty directory: <home>/-e2e" and
// ".../_e2e" (those two directories are gone with doverctl, and stay, empty, with dexpireover,
// which removes no directory; +e2e/ and e2e/ stay with both); after a restart GROUP of a removed
// group gives 411 and OVER 1-12 of the others as before. Fails on main 40d63ede for +e2e.plus,
// -e2e.minus and _e2e.under with both tools: their files stay ("is still there", no "removing"
// line); e2e.gone passes there too.
func TestOverToolsSignDirsRemovedGroup(t *testing.T) {
	extra := []struct{ name, dir string }{{"e2e.gone", "e2e"}, {"+e2e.keep", "+e2e"}}
	removed := map[string]bool{"e2e.gone": true, "+e2e.plus": true, "-e2e.minus": true, "_e2e.under": true}
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tool := range []string{"dexpireover", "doverctl"} {
			t.Run(layout+"/"+tool, func(t *testing.T) {
				h := newSignSite(t, layout, extra...)
				for _, g := range h.groups {
					if removed[g] {
						h.s.Run(t, "dgrpctl", "rmgroup", g)
					}
				}
				var gone, keepFiles []string
				allowed := map[string]string{}
				for _, g := range h.groups {
					if removed[g] {
						for _, f := range append([]string{h.over(g)}, h.data(g)...) {
							gone = append(gone, f)
							allowed[f] = "Group for over file not found, removing "
						}
						continue
					}
					keepFiles = append(keepFiles, h.data(g)...)
				}
				snap := hfxSnapshot(t, keepFiles)
				emptied := []string{filepath.Join(h.home, "-e2e"), filepath.Join(h.home, "_e2e")}

				var out string
				if tool == "dexpireover" {
					out = h.run(t, "-a", "-v")
				} else {
					var err error
					out, err = h.s.TryRun("doverctl", "-v", "clean")
					if err != nil {
						t.Errorf("doverctl -v clean: %v", err)
					}
				}

				h.checkGone(t, out, "Group for over file not found, removing ", gone)
				h.checkKept(t, "after "+tool, snap)
				for _, g := range h.groups {
					if !removed[g] && !hfxExists(h.over(g)) {
						t.Errorf("the over file %s is gone", h.rel(h.over(g)))
					}
				}
				if tool == "doverctl" {
					for _, d := range emptied {
						allowed[d] = "Removed empty directory: "
						if hfxExists(d) {
							t.Errorf("the empty directory %s is still there", h.rel(d))
						}
					}
					tlCheckClean(t, h, "doverctl -v clean", out, allowed, nil)
				} else {
					for _, d := range emptied {
						if st, err := os.Stat(d); err != nil || !st.IsDir() {
							t.Errorf("the directory %s is gone: %v", h.rel(d), err)
						}
					}
					h.checkReports(t, out, allowed)
				}
				for _, d := range []string{"e2e", "+e2e"} {
					if st, err := os.Stat(filepath.Join(h.home, d)); err != nil || !st.IsDir() {
						t.Errorf("the directory %s is gone: %v", d, err)
					}
				}
				if t.Failed() {
					t.Logf("%s after rmgroup:\n%s", tool, out)
				}

				restartReader(t, h.s)
				for _, g := range h.groups {
					if removed[g] {
						if line, _ := h.overAfter(t, g, 1, hfxArts); !strings.HasPrefix(line, "411 ") {
							t.Errorf("GROUP %s after rmgroup: %q, want 411", g, line)
						}
						continue
					}
					h.checkOver(t, "after "+tool, g, 1)
				}
			})
		}
	}
}

// TestOverToolsSignDirsSymlink: a top-level name starting with '+', '-' or '_' is entered only as
// a real directory (lstat()), and below it no symlink is followed (the D-326 rules for a name that
// is not two alphanumerics). Both tools remove every over file of no group in a directory they
// scan, so a link out of the group home would remove files elsewhere.
//
// Input: `hierarchy` and `hierarchy-full`, e2e.test (range 1..300) in the active file, dreaderd
// not started; for each sign s of '+', '-', '_': the symlink "<s>x" at the top of the group home
// to a directory outside it holding the over file and a data file of "<s>x.absent" (not in the
// active file; "<s>x/" is its directory) and junk.txt; the real directory "<s>e2e" holding the
// over file of "<s>e2e.gone" (no such group) and the symlink "sub" to a directory outside holding
// the over file of "<s>e2e.sub.absent" (its directory is "<s>e2e/sub/") and junk.txt. Subtests
// <layout>/doverctl (`-v clean`) and <layout>/dexpireover (`-a -v`). Expected: the tool exits 0;
// every outside file is there, unchanged; the links are still links to their directories; the
// tool reports "Skipping symlink <path>:" for each of the six links; the over file of
// "<s>e2e.gone" is removed with "Group for over file not found, removing <path>" (the real sign
// directory was scanned). Fails on main 40d63ede: the sign directories are not scanned (the
// "<s>e2e.gone" files stay) and no "Skipping symlink" line for any of the links (the outside
// files are kept there too). A copy that enters the sign names but follows them as symlinks
// (stat(), or noLinks 0) removes the outside files of "<s>x.absent" or "<s>e2e.sub.absent".
func TestOverToolsSignDirsSymlink(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tool := range cleanDirsTools {
			t.Run(layout+"/"+tool.name, func(t *testing.T) {
				s, home := overSite(t, map[string]string{"readergrouphash": layout})
				var keep []hierFile
				var links [][2]string // link, target
				var stale []string
				outsideOf := func(group string) string {
					d := t.TempDir()
					keep = append(keep,
						hierFile{filepath.Join(d, "o.0."+group), hierOverFile(group, 1, 500)},
						hierFile{filepath.Join(d, "d.0."+group), bytes.Repeat([]byte("x"), 10)},
						hierFile{filepath.Join(d, "junk.txt"), []byte("not a file of the overview\n")})
					return d
				}
				for _, sign := range []string{"+", "-", "_"} {
					top := filepath.Join(home, sign+"x")
					links = append(links, [2]string{top, outsideOf(sign + "x.absent")})

					d := filepath.Join(home, sign+"e2e")
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
					f := filepath.Join(d, "o.0."+sign+"e2e.gone")
					writeOver(t, f, hierOverFile(sign+"e2e.gone", 1, 500))
					stale = append(stale, f)
					links = append(links, [2]string{filepath.Join(d, "sub"), outsideOf(sign + "e2e.sub.absent")})
				}
				hierWrite(t, keep)
				for _, l := range links {
					if err := os.Symlink(l[1], l[0]); err != nil {
						t.Fatal(err)
					}
				}

				out, err := s.TryRun(tool.args[0], tool.args[1:]...)
				if err != nil {
					t.Errorf("%s: %v", strings.Join(tool.args, " "), err)
				}

				hierCheckKept(t, home, keep)
				for _, l := range links {
					cleanDirsIsLink(t, home, l[0], l[1])
					if n := strings.Count(out, "Skipping symlink "+l[0]+": "); n != 1 {
						t.Errorf("%s: %d \"Skipping symlink %s:\" lines, want 1", tool.name, n, strings.TrimPrefix(l[0], home+"/"))
					}
				}
				hierCheckGone(t, home, out, stale, true)
				if t.Failed() {
					t.Logf("%s:\n%s", strings.Join(tool.args, " "), out)
				}
			})
		}
	}
}

// sdAdminDirs are top-level directories of TestOverToolsSignDirsAdminDirs that neither hierarchy
// layout makes from a group name of RFC 5536 section 3.1.4 (lib HierTopDirName()): a space, a
// '.' after the second character, a '~'; and lost+found, which HierTopDirName() refuses, with no
// group lost+found.* in the active file (lib HierTopDirKnown()).
var sdAdminDirs = []string{"_backup 2026", "backup 2026", "backup.2026", "backup~1", "lost+found"}

// TestOverToolsSignDirsAdminDirs (D-330, the #533 review): a top-level directory is entered only
// when its whole name is one that the hierarchy layout makes, not when its first character fits.
// Both tools remove the files of a directory they scan that are no group's: doverctl clean every
// file it does not parse ("Deleting unknown/stale file"), both an over file of no group ("Group
// for over file not found"), and doverctl then removes the emptied directory. So an
// administrator's directory in the group home such as "_backup 2026" lost its files once D-330
// let '_' start a name, and "backup 2026" already on main (first character alphanumeric).
//
// Input: `hierarchy` and `hierarchy-full`, e2e.test (range 1..300) with its over file
// e2e/o.0.e2e.test, dreaderd not started; the over files of the groups (not in the active file)
// e2e.gone in e2e/, _e2e.gone in _e2e/ and x.e2e.gone in its directory (x.e2e/ with hierarchy,
// x/e2e/ with hierarchy-full); the real directories of sdAdminDirs, each holding notes.txt and
// the over file o.0.e2e.stray of no group. Subtests <layout>/doverctl (`-v clean`) and
// <layout>/dexpireover (`-a -v`). Expected: the tool exits 0; the over files of e2e.gone,
// _e2e.gone and x.e2e.gone are removed with "Group for over file not found, removing <path>";
// e2e.test's over file is unchanged; every file of the sdAdminDirs is there, unchanged, the
// directories are there, and no line of the output names one of them. **Fails** on 78b460bc for
// "_backup 2026" with both tools (its notes.txt, with doverctl, and o.0.e2e.stray removed) and
// for the other four names as on main (lost+found with dexpireover only); on main 40d63ede for
// "backup 2026", "backup.2026" and "backup~1" (pre-existing), and with dexpireover for
// "lost+found": "_backup 2026" is not entered there, nor is "_e2e" (the control _e2e.gone stays,
// the D-330 bug itself).
func TestOverToolsSignDirsAdminDirs(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tool := range cleanDirsTools {
			t.Run(layout+"/"+tool.name, func(t *testing.T) {
				s, home := overSite(t, map[string]string{"readergrouphash": layout})
				xdir := "x.e2e"
				if layout == "hierarchy-full" {
					xdir = filepath.Join("x", "e2e")
				}
				keep := []hierFile{{filepath.Join(home, "e2e", "o.0.e2e.test"), hierOverFile("e2e.test", 1, 500)}}
				var stale []string
				for _, g := range []struct{ name, dir string }{
					{"e2e.gone", "e2e"}, {"_e2e.gone", "_e2e"}, {"x.e2e.gone", xdir},
				} {
					d := filepath.Join(home, g.dir)
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
					f := filepath.Join(d, "o.0."+g.name)
					writeOver(t, f, hierOverFile(g.name, 1, 500))
					stale = append(stale, f)
				}
				for _, name := range sdAdminDirs {
					d := filepath.Join(home, name)
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
					keep = append(keep,
						hierFile{filepath.Join(d, "notes.txt"), []byte("an administrator's notes\n")},
						hierFile{filepath.Join(d, "o.0.e2e.stray"), hierOverFile("e2e.stray", 1, 500)})
				}
				hierWrite(t, keep)

				out, err := s.TryRun(tool.args[0], tool.args[1:]...)
				if err != nil {
					t.Errorf("%s: %v", strings.Join(tool.args, " "), err)
				}

				hierCheckGone(t, home, out, stale, true)
				hierCheckKept(t, home, keep)
				for _, name := range sdAdminDirs {
					d := filepath.Join(home, name)
					if st, err := os.Lstat(d); err != nil || !st.IsDir() {
						t.Errorf("the directory %q is gone: %v", name, err)
					}
					for _, l := range strings.Split(out, "\n") {
						if strings.Contains(l, "/"+name+"/") || strings.HasSuffix(l, "/"+name) {
							t.Errorf("%s reports on %q: %q", tool.name, name, l)
						}
					}
				}
				if t.Failed() {
					t.Logf("%s:\n%s", strings.Join(tool.args, " "), out)
				}
			})
		}
	}
}

// atdGroups are the groups of TestOverToolsActiveGroupTopDirs: the control e2e.test and two groups
// whose top-level directory (the same in both layouts) lib HierTopDirName() refuses: lost+found,
// and foo~bar ('~' is not in RFC 5536 section 3.1.4, but lib ValidGroupName() accepts it, D-342).
var atdGroups = []string{"e2e.test", "lost+found.x", "foo~bar.x"}

// TestOverToolsActiveGroupTopDirs (D-330, the #533 review): a top-level directory that an active
// group lives in is scanned although lib HierTopDirName() refuses its name (lib
// HierTopDirKnown()); an administrator's directory of the same kind that no active group lives in
// is still left alone. 3833fd2a skipped every name HierTopDirName() refuses, so dexpireover no
// longer expired the groups lost+found.x and foo~bar.x (main did: their names start with a
// letter), and doverctl clean no longer cleaned foo~bar/. doverctl clean skips lost+found also on
// main (it removes every file it does not parse), and still does.
//
// Input: `hierarchy` and `hierarchy-full`, the atdGroups (directories e2e/, lost+found/,
// foo~bar/), 12 articles crossposted to all, dexpire.ctl "*:x30:e4", dreaderd stopped; the over
// files of no group o.0.lost+found.gone in lost+found/ and o.0.foo~bar.gone in foo~bar/; the
// real directory foo~baz/ (no group) with notes.txt and the over file o.0.e2e.stray of no group.
// Subtests <layout>/dexpireover: the receive time of the articles 1-4 set to 40 days ago in every
// over file, `dexpireover -a -v`; <layout>/doverctl: `doverctl -v clean`.
// Expected, dexpireover: for every group exactly one "expired 4 NB += 4 ... left 8 ...
// grp=<group>" line and its data file of the base 0 removed ("Deleting stale overview data for");
// both over files of no group removed ("Group for over file not found, removing <path>"); after a
// restart GROUP "211 8 5 12" and OVER 5-12 as before. doverctl: o.0.foo~bar.gone removed with
// "Group for over file not found, removing <path>", o.0.lost+found.gone kept; the groups' files
// kept, unchanged; nothing else reported. Both: every file of foo~baz/ kept, unchanged, and not
// named in the output. **Fails** on 3833fd2a: dexpireover has no "expired" line for lost+found.x
// and foo~bar.x and keeps both over files of no group; doverctl keeps o.0.foo~bar.gone.
func TestOverToolsActiveGroupTopDirs(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tool := range []string{"dexpireover", "doverctl"} {
			t.Run(layout+"/"+tool, func(t *testing.T) {
				want := map[string]string{}
				for _, g := range atdGroups {
					want[g] = strings.SplitN(g, ".", 2)[0] + "/o.0." + g
				}
				h := newHfxSiteOf(t, layout, "*:x30:e4\n", atdGroups, want)

				staleLF := filepath.Join(h.home, "lost+found", "o.0.lost+found.gone")
				staleFB := filepath.Join(h.home, "foo~bar", "o.0.foo~bar.gone")
				writeOver(t, staleLF, hierOverFile("lost+found.gone", 1, 500))
				writeOver(t, staleFB, hierOverFile("foo~bar.gone", 1, 500))
				admin := filepath.Join(h.home, "foo~baz")
				if err := os.Mkdir(admin, 0o755); err != nil {
					t.Fatal(err)
				}
				adminFiles := []hierFile{
					{filepath.Join(admin, "notes.txt"), []byte("an administrator's notes\n")},
					{filepath.Join(admin, "o.0.e2e.stray"), hierOverFile("e2e.stray", 1, 500)},
				}
				hierWrite(t, adminFiles)

				var out string
				if tool == "dexpireover" {
					old := time.Now().Add(-40 * 24 * time.Hour)
					var gone, keep []string
					allowed := map[string]string{}
					for _, g := range h.groups {
						hfxAge(t, h.over(g), []int{1, 2, 3, 4}, old)
						gone = append(gone, h.dataOf(g, 0))
						allowed[h.dataOf(g, 0)] = "Deleting stale overview data for "
						keep = append(keep, h.data(g)[1:]...)
					}
					for _, f := range []string{staleLF, staleFB} {
						allowed[f] = "Group for over file not found, removing "
					}
					snap := hfxSnapshot(t, keep)

					out = h.run(t, "-a", "-v")

					h.checkGone(t, out, "Deleting stale overview data for ", gone)
					h.checkGone(t, out, "Group for over file not found, removing ", []string{staleLF, staleFB})
					h.checkKept(t, "after dexpireover -a", snap)
					// "lost" is one of hfxBad: the expired lines of lost+found.x are checked below
					h.checkReports(t, out, allowed, "grp=lost+found.x")
					for _, g := range h.groups {
						re := regexp.MustCompile(`(?m)^expired 4 +NB \+= 4 +\( *0 can, +0 stale, +4 exprd\) left 8 .* grp=` + regexp.QuoteMeta(g) + `$`)
						if n := len(re.FindAllString(out, -1)); n != 1 {
							t.Errorf("%d \"expired 4 NB += 4 ... left 8\" lines for %s, want 1", n, g)
						}
					}
				} else {
					var keep []string
					for _, g := range h.groups {
						keep = append(keep, append([]string{h.over(g)}, h.data(g)...)...)
					}
					keep = append(keep, staleLF)
					snap := hfxSnapshot(t, keep)
					var err error
					out, err = h.s.TryRun("doverctl", "-v", "clean")
					if err != nil {
						t.Errorf("doverctl -v clean: %v", err)
					}

					h.checkGone(t, out, "Group for over file not found, removing ", []string{staleFB})
					h.checkKept(t, "after doverctl clean", snap)
					tlCheckClean(t, h, "doverctl -v clean", out,
						map[string]string{staleFB: "Group for over file not found, removing "}, nil)
				}
				hierCheckKept(t, h.home, adminFiles)
				for _, l := range strings.Split(out, "\n") {
					if strings.Contains(l, "/foo~baz/") || strings.HasSuffix(l, "/foo~baz") {
						t.Errorf("%s reports on foo~baz: %q", tool, l)
					}
				}
				if t.Failed() {
					t.Logf("%s:\n%s", tool, out)
				}

				if tool == "dexpireover" {
					restartReader(t, h.s)
					for _, g := range h.groups {
						h.checkOver(t, "after dexpireover -a", g, 5)
					}
				}
			})
		}
	}
}

// TestOverToolsRemovedNonRFCGroupDir (D-330, D-342, the #533 review): after the last group of a
// top-level directory whose name lib HierTopDirName() refuses is removed, neither tool enters the
// directory any more (lib HierTopDirKnown() knows only the groups of the active file), so the
// removed group's over and data files there stay; an administrator removes them by hand. The
// test pins that behaviour. Main removed them: it entered every directory whose name starts with
// a letter or digit (doverctl clean all but lost+found).
//
// Input: `hierarchy` and `hierarchy-full`, e2e.gone (in e2e/) and the atdGroups (directories e2e/,
// lost+found/, foo~bar/), 12 articles crossposted to all, dexpire.ctl "*:x30:e4", dreaderd
// stopped, then `dgrpctl rmgroup` e2e.gone, lost+found.x and foo~bar.x. Subtests
// <layout>/dexpireover (`-a -v`) and <layout>/doverctl (`-v clean`); and <layout>/dexpireover-O,
// where instead of rmgroup the last-article time (LMTS) of the three groups is set ten days back
// and `dexpireover -O1 -w * -v` deletes them from the active file ("<group>: stale group
// deleted"; it leaves their files to the next run), then `dexpireover -a -v`. Expected: the over
// file and the four data files of e2e.gone removed with "Group for over file not found, removing
// <path>"; those of lost+found.x and foo~bar.x kept, unchanged, and no output line names
// lost+found/ or foo~bar/; the data files of e2e.test unchanged; nothing else reported. **Fails**
// on main 46b6c659 with dexpireover (both ways) for lost+found.x and foo~bar.x and with doverctl
// for foo~bar.x (their files removed with "Group for over file not found, removing").
func TestOverToolsRemovedNonRFCGroupDir(t *testing.T) {
	groups := append([]string{"e2e.gone"}, atdGroups...)
	removed := map[string]bool{"e2e.gone": true, "lost+found.x": true, "foo~bar.x": true}
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tool := range []string{"dexpireover", "doverctl", "dexpireover-O"} {
			t.Run(layout+"/"+tool, func(t *testing.T) {
				want := map[string]string{}
				for _, g := range groups {
					want[g] = strings.SplitN(g, ".", 2)[0] + "/o.0." + g
				}
				h := newHfxSiteOf(t, layout, "*:x30:e4\n", groups, want)
				if tool == "dexpireover-O" {
					db := filepath.Join(h.s.Dir, "dactive.kp")
					old := fmt.Sprintf("LMTS=%08x", time.Now().Add(-10*24*time.Hour).Unix())
					for _, g := range h.groups {
						if removed[g] {
							h.s.Run(t, "dkp", "-w", db, g, old)
						}
					}
					outO := h.run(t, "-O1", "-w", "*", "-v")
					for _, g := range h.groups {
						if removed[g] && !strings.Contains(outO, g+": stale group deleted\n") {
							t.Errorf("dexpireover -O1 did not delete %s:\n%s", g, outO)
						}
					}
				} else {
					for _, g := range h.groups {
						if removed[g] {
							h.s.Run(t, "dgrpctl", "rmgroup", g)
						}
					}
				}
				var gone, keep []string
				allowed := map[string]string{}
				for _, g := range h.groups {
					files := append([]string{h.over(g)}, h.data(g)...)
					switch {
					case g == "e2e.gone":
						gone = files
						for _, f := range files {
							allowed[f] = "Group for over file not found, removing "
						}
					case removed[g]:
						keep = append(keep, files...)
					default:
						keep = append(keep, h.data(g)...)
					}
				}
				snap := hfxSnapshot(t, keep)

				var out string
				if tool != "doverctl" {
					out = h.run(t, "-a", "-v")
				} else {
					var err error
					out, err = h.s.TryRun("doverctl", "-v", "clean")
					if err != nil {
						t.Errorf("doverctl -v clean: %v", err)
					}
				}

				h.checkGone(t, out, "Group for over file not found, removing ", gone)
				h.checkKept(t, "after "+tool, snap)
				if tool == "doverctl" {
					tlCheckClean(t, h, "doverctl -v clean", out, allowed, nil)
				} else {
					h.checkReports(t, out, allowed)
				}
				for _, l := range strings.Split(out, "\n") {
					for _, d := range []string{"lost+found", "foo~bar"} {
						if strings.Contains(l, "/"+d+"/") || strings.HasSuffix(l, "/"+d) {
							t.Errorf("%s reports on %s: %q", tool, d, l)
						}
					}
				}
				if t.Failed() {
					t.Logf("%s after rmgroup:\n%s", tool, out)
				}
			})
		}
	}
}
