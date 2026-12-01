package e2e

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// D-348: hierDirClass() (util/dexpireover.c) and HierDirClass() (util/doverctl.c) decide whether
// a hierarchy file in a directory is the file of the group its name names (D-336): its directory
// in the configured layout (the file is the group's), in the other hierarchy layout only (left
// alone), or neither (the file of no group, removed). They compare the paths below the group home
// and then the directories by stat(). A stat() that failed for another reason than "not there"
// (EACCES through a directory without search permission, ELOOP, EIO) gave "neither", and the
// caller removed the group's live files as "Group for over file not found". Such a failure now
// means "cannot tell": the file is taken as the group's, as before D-336.

// hduGroups are the groups of these tests with hierarchy-full: o.1.2 has its files in o/1/, and
// o.1.2.gz in o/1/2/, which the test makes a symlink to o/1/ through a directory without search
// permission.
var hduGroups = []string{"e2e.test", "o.1.2", "o.1.2.gz"}

// hduSite is a reader site with the hduGroups (`readergrouphash hierarchy-full`, dexpire.ctl
// "*:x30:e4"), fed with hfxArts articles crossposted to all of them and stopped. Then the files
// of o.1.2.gz are moved from o/1/2/ to o/1/, and o/1/2 becomes the symlink
// "<parent>/hduUnsearchable/../<home>/o/1", whose directory hduUnsearchable (beside the group
// home) has mode 000: stat() of o/1/2 fails with EACCES, while o/1 is reached as before. It skips
// when running as root (stat() succeeds anyway). The returned function gives the search
// permission back (also at cleanup); h.dirs of o.1.2.gz is o/1, where its files are.
func hduSite(t *testing.T) (*hfxSite, func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root: stat() through a directory without search permission succeeds")
	}
	h := newHfxSiteOf(t, "hierarchy-full", "*:x30:e4\n", hduGroups, map[string]string{
		"e2e.test": "e2e/o.0.e2e.test",
		"o.1.2":    "o/1/o.0.o.1.2",
		"o.1.2.gz": "o/1/2/o.0.o.1.2.gz",
	})
	home, err := filepath.EvalSymlinks(h.home)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(h.home, "o/1/2")
	o1 := filepath.Join(h.home, "o/1")
	ents, err := os.ReadDir(link)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if err := os.Rename(filepath.Join(link, e.Name()), filepath.Join(o1, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	lk := filepath.Join(filepath.Dir(home), "hduUnsearchable")
	if err := os.Mkdir(lk, 0o755); err != nil {
		t.Fatal(err)
	}
	// not filepath.Join: the ".." must stay, so that the lookup goes through lk
	if err := os.Symlink(lk+"/../"+filepath.Base(home)+"/o/1", link); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(link); err != nil || !st.IsDir() {
		t.Fatalf("symlink %s: %v", h.rel(link), err)
	}
	restore := func() {
		if err := os.Chmod(lk, 0o755); err != nil {
			t.Error(err)
		}
	}
	if err := os.Chmod(lk, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	if _, err := os.Stat(link); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("stat(%s) with %s not searchable: %v, want EACCES", h.rel(link), lk, err)
	}
	h.dirs["o.1.2.gz"] = o1
	return h, restore
}

// hduFiles are the over and data files of every hduGroup.
func hduFiles(h *hfxSite) []string {
	var files []string
	for _, g := range h.groups {
		files = append(files, append([]string{h.over(g)}, h.data(g)...)...)
	}
	return files
}

// hduCheck fails unless out (of tool) has the D-348 -v line for o.1.2.gz's files in o/1 and no
// line that reports a removal or a problem; the "Unable to stat" of the link o/1/2 passes.
func hduCheck(t *testing.T, h *hfxSite, tool, out string) {
	t.Helper()
	want := "cannot check whether " + filepath.Join(h.home, "o/1") + " is the directory of o.1.2.gz ("
	if !strings.Contains(out, want) {
		t.Errorf("%s: no line %q...): taken as its own", tool, want)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "cannot check whether ") || strings.HasPrefix(l, "Unable to stat(") && strings.HasSuffix(l, "1/2)") {
			continue
		}
		for _, b := range append([]string{"Deleting", "Removing", "Removed", "removing"}, hfxBad...) {
			if strings.Contains(l, b) {
				t.Errorf("%s reports: %s", tool, l)
				break
			}
		}
	}
}

// TestDexpireoverHierDirStatFails: `dexpireover -a` does not remove a group's files when it
// cannot stat() the group's directory (D-348).
//
// Input: hduSite (hierarchy-full, groups e2e.test, o.1.2 and o.1.2.gz, 12 articles to all; the
// files of o.1.2.gz moved to o/1/, o/1/2 a symlink to o/1 through a directory without search
// permission), dreaderd stopped; `dexpireover -a -v`. Expected: "cannot check whether <home>/o/1
// is the directory of o.1.2.gz (<strerror(EACCES)>): taken as its own", every over and data file
// of the three groups still there and the data files unchanged, no line that reports a removal or
// a problem; after the permission is given back and dreaderd is started, GROUP "211 12 1 12" and
// OVER 1-12 as before for every group. Fails on main 83ff7871: "Group for over file not found,
// removing <home>/o/1/o.0.o.1.2.gz", and o.1.2.gz has no overview after the restart.
func TestDexpireoverHierDirStatFails(t *testing.T) {
	h, restore := hduSite(t)
	var data []string
	for _, g := range h.groups {
		data = append(data, h.data(g)...)
	}
	snap := hfxSnapshot(t, data)

	out := h.run(t, "-a", "-v")

	hduCheck(t, h, "dexpireover -a -v", out)
	for _, f := range hduFiles(h) {
		if !hfxExists(f) {
			t.Errorf("after dexpireover -a: %s is gone", h.rel(f))
		}
	}
	h.checkKept(t, "after dexpireover -a", snap)
	if t.Failed() {
		t.Logf("dexpireover -a -v:\n%s", out)
	}
	restore()
	restartReader(t, h.s)
	for _, g := range h.groups {
		h.checkOver(t, "after dexpireover -a", g, 1)
	}
}

// TestDoverctlCleanHierDirStatFails: `doverctl clean` does not remove a group's files when it
// cannot stat() the group's directory (D-348).
//
// Input: hduSite as in TestDexpireoverHierDirStatFails, dreaderd stopped; `doverctl -v clean`.
// Expected: the same "cannot check whether ... taken as its own" line, every over and data file of
// the three groups unchanged, no line that reports a removal or a problem but "Unable to stat" of
// the link; then OVER 1-12 of every group as before after a restart. Fails on main 83ff7871:
// "Group for over file not found, removing <home>/o/1/o.0.o.1.2.gz".
func TestDoverctlCleanHierDirStatFails(t *testing.T) {
	h, restore := hduSite(t)
	snap := hfxSnapshot(t, hduFiles(h))

	out, err := h.s.TryRun("doverctl", "-v", "clean")
	if err != nil {
		t.Errorf("doverctl -v clean: %v", err)
	}

	hduCheck(t, h, "doverctl -v clean", out)
	h.checkKept(t, "after doverctl clean", snap)
	if t.Failed() {
		t.Logf("doverctl -v clean:\n%s", out)
	}
	restore()
	restartReader(t, h.s)
	for _, g := range h.groups {
		h.checkOver(t, "after doverctl clean", g, 1)
	}
}
