package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// setReaderHash sets readergrouphash in the site's diablo.config, in place of any line of it.
func setReaderHash(t *testing.T, s *Site, method string) {
	t.Helper()
	var keep []string
	for _, l := range strings.Split(s.ReadFile(t, "diablo.config"), "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == "readergrouphash" {
			continue
		}
		keep = append(keep, l)
	}
	s.WriteFile(t, "diablo.config", strings.TrimRight(strings.Join(keep, "\n"), "\n")+"\nreadergrouphash\t"+method+"\n")
}

// activeIter returns the ITER field of the one live record of group in the active file db
// ("" when the record has none); it fails the test when the group has not exactly one.
func activeIter(t *testing.T, db, group string) string {
	t.Helper()
	live, _, _ := kpRecords(t, db, group)
	if len(live) != 1 {
		t.Fatalf("%s: %d live records in dactive.kp, want 1: %q", group, len(live), live)
	}
	for _, f := range strings.Fields(live[0]) {
		if v, ok := strings.CutPrefix(f, "ITER="); ok {
			return v
		}
	}
	return ""
}

// iterName turns the over file name of iteration 0 that cleanDirsOver gives (crc:
// <dir>/over.0.<hash>, md5: <dir>/<hash>.0.o.<bits>.0) into the name of iteration iter.
func iterName(t *testing.T, over string, iter int) string {
	t.Helper()
	if iter == 0 {
		return over
	}
	dir, base := filepath.Split(over)
	if strings.HasPrefix(base, "over.0.") {
		return fmt.Sprintf("%s%s.%d", dir, base, iter)
	}
	if h, rest, ok := strings.Cut(base, ".0.o."); ok {
		return fmt.Sprintf("%s%s.%d.o.%s", dir, h, iter, rest)
	}
	t.Fatalf("%q is no crc or md5 over file name", over)
	return ""
}

// overGroup returns the group name in the header of the over file path.
func overGroup(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("over file %s: %v", path, err)
		return ""
	}
	if len(b) < 16+256 {
		t.Errorf("over file %s: %d bytes, no header", path, len(b))
		return ""
	}
	name, _, _ := bytes.Cut(b[16:16+256], []byte{0})
	return string(name)
}

// TestDoverctlConvertIterCollision (D-317): with crc and md5 the file names of two groups whose
// name hash is the same differ only by the iteration (ITER in dactive.kp, the suffix of the
// name; none for 0). The hierarchy layouts have the group name in the file name and no
// iteration, so after `convert <hash> hierarchy` both groups can have ITER 0: the second one was
// made on the hierarchy spool (its record has no ITER), or its ITER was set to 0 as such a group
// has it. Collisions also differ between crc and md5, so two groups with ITER 0 in crc can
// collide in md5. `convert hierarchy <hash>` (or crc to md5) moved the second group's files onto
// the first group's names with rename(), which replaced them.
//
// Input: "e2e.*:x30:e4" (four articles per data file), the first group fed six articles and the
// second five (data files of the bases 0 and 4 each), dreaderd stopped for every doverctl run.
// Cases: the crc colliders, from crc to hierarchy and back, with the second group's ITER (1, as
// dreaderd gave it) set to 0, and with the second group made and fed on the hierarchy spool;
// e2e.m0015 and e2e.m0021 (one hash with `md5-32:2/256`, not with crc), from crc to md5-32:2/256
// in one step, and from md5-32:2/256 to hierarchy and back with the second ITER set to 0.
// Expected: the conversion back exits 0 and prints "ITER of <second> raised from 0 to 1: <first's
// over file> is taken" (and nothing for the first); the second group's record has ITER=000001
// (one live record); the over file of iteration 0 names the first group and the one of iteration
// 1 the second; after a dreaderd restart with the new readergrouphash OVER of both groups gives
// the lines they had before. **Fails** on 40d63ede: the second group's files replace the first's
// (the over file of iteration 0 names the second group, there is none of iteration 1, ITER stays
// 0, and OVER of the first group gives no lines).
func TestDoverctlConvertIterCollision(t *testing.T) {
	const md5Short = "md5-32:2/256"
	for _, tc := range []struct {
		name     string
		start    string // readergrouphash at the start
		end      string // readergrouphash at the end
		a, b     string // the group that keeps its name, the one whose ITER goes up
		viaHier  bool   // start -> hierarchy -> end; else start -> end
		bOnHier  bool   // b is made and fed on the hierarchy spool (no ITER field)
		bIterWas string // b's ITER after the feed in the start layout
	}{
		{"crc_hierarchy_crc_iter_reset", "crc", "crc", crcCollideA, crcCollideB, true, false, "000001"},
		{"crc_hierarchy_crc_made_on_hierarchy", "crc", "crc", crcCollideA, crcCollideB, true, true, ""},
		{"crc_to_md5", "crc", md5Short, md5CollidePopulated, md5CollideEmpty1, false, false, ""},
		{"md5_hierarchy_md5_iter_reset", md5Short, md5Short, md5CollidePopulated, md5CollideEmpty1, true, false, "000001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := fakeserver.NewStore()
			st.AddGroup(tc.a, "convert iter test group")
			st.AddGroup(tc.b, "convert iter test group")
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			groups := []string{tc.a, tc.b}
			if tc.bOnHier {
				groups = groups[:1]
			}
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
				Config: map[string]string{"readergrouphash": tc.start},
				Files:  map[string]string{"dexpire.ctl": "e2e.*:x30:e4\n"}})
			db := filepath.Join(s.Dir, "dactive.kp")
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			counts := map[string]int{tc.a: 6, tc.b: 5}
			before := map[string][]string{}
			feed := func(g string) {
				for i := 1; i <= counts[g]; i++ {
					feedReader(t, s, st, g, newArticle(msgID(t), g, fmt.Sprintf("convert iter %s %d", g, i), "body"))
				}
				before[g] = readOver(t, s, g, counts[g])
				if len(before[g]) != counts[g] {
					t.Fatalf("OVER of %s: %d lines, want %d", g, len(before[g]), counts[g])
				}
			}
			feed(tc.a)
			if !tc.bOnHier {
				feed(tc.b)
			}
			if !tc.bOnHier {
				if got := activeIter(t, db, tc.b); got != tc.bIterWas {
					t.Fatalf("test setup: ITER of %s after the feed in %s is %q, want %q", tc.b, tc.start, got, tc.bIterWas)
				}
			}
			s.Proc.Stop()

			// the two groups have one over file name in the end layout
			setReaderHash(t, s, tc.end)
			overA, overB := cleanDirsOver(t, s, tc.a), cleanDirsOver(t, s, tc.b)
			if overA != overB {
				t.Fatalf("test setup: %s and %s have different over file names with %s: %s and %s", tc.a, tc.b, tc.end, overA, overB)
			}

			var all strings.Builder
			convert := func(src, dst string) string {
				t.Helper()
				out, err := s.TryRun("doverctl", "-v", "convert", src, dst)
				all.WriteString(out)
				if err != nil {
					t.Errorf("doverctl -v convert %s %s: %v", src, dst, err)
				}
				return out
			}
			src := tc.start
			if tc.viaHier {
				convert(tc.start, "hierarchy")
				setReaderHash(t, s, "hierarchy")
				if tc.bOnHier {
					restartReader(t, s)
					s.Run(t, "dgrpctl", "newgroup", tc.b, "y")
					feed(tc.b)
					s.Proc.Stop()
					if got := activeIter(t, db, tc.b); got != "" {
						t.Fatalf("test setup: %s made on the hierarchy spool has ITER=%s", tc.b, got)
					}
				} else if o := dkpRun(t, "", "-w", db, tc.b, "ITER=000000"); strings.Contains(o, "rror") {
					t.Fatalf("dkp -w ITER: %s", o)
				}
				src = "hierarchy"
			}
			out := convert(src, tc.end)
			if want := fmt.Sprintf("ITER of %s raised from 0 to 1: %s is taken\n", tc.b, overA); !strings.Contains(out, want) {
				t.Errorf("doverctl convert %s %s: no %q", src, tc.end, want)
			}
			if strings.Contains(out, "ITER of "+tc.a+" ") {
				t.Errorf("doverctl convert %s %s changed the ITER of %s, the first group", src, tc.end, tc.a)
			}
			if got := activeIter(t, db, tc.b); got != "000001" {
				t.Errorf("ITER of %s after the conversion: %q, want 000001", tc.b, got)
			}
			if got := activeIter(t, db, tc.a); got != "" && got != "000000" {
				t.Errorf("ITER of %s after the conversion: %q, want none or 000000", tc.a, got)
			}
			if g := overGroup(t, filepath.Join(home, overA)); g != tc.a {
				t.Errorf("over file %s (iteration 0) names %q, want %s", overA, g, tc.a)
			}
			if g := overGroup(t, filepath.Join(home, iterName(t, overA, 1))); g != tc.b {
				t.Errorf("over file %s (iteration 1) names %q, want %s", iterName(t, overA, 1), g, tc.b)
			}

			setReaderHash(t, s, tc.end)
			restartReader(t, s)
			for _, g := range []string{tc.a, tc.b} {
				c := s.Reader(t)
				c.ExpectCmd(211, "GROUP %s", g)
				code, line := c.Cmd("OVER 1-%d", counts[g])
				var after []string
				if code == 224 {
					after = c.ReadDotLines()
				}
				c.Close()
				if !slices.Equal(after, before[g]) {
					t.Errorf("OVER 1-%d of %s after the conversion (%q):\n%q\nbefore:\n%q", counts[g], g, line, after, before[g])
				}
			}
			if t.Failed() {
				t.Logf("doverctl output:\n%s", all.String())
			}
		})
	}
}

// TestDoverctlConvertDestTaken (D-317): convert does not replace a file at a destination name.
// A file at the over file name of the group's iteration in the new layout is taken as another
// group's, and the group gets the next free iteration (as dreaderd does); a file at a data file
// name only (the over file name is free) stops the conversion of the group before any of its
// files moves (every new name is checked first, also with -n), exit 1.
//
// Input: e2e.test (articles 1..300) with the hierarchy files o.0.e2e.test, d.0.e2e.test and
// d.256.e2e.test. Cases: a regular file at the crc data name data.256.<hash> (data.0.<hash> is
// free), `doverctl -n -v convert hierarchy crc` and `doverctl -v convert hierarchy crc`, then
// the file removed and the conversion run again; a regular file at the crc over name
// over.0.<hash>, `doverctl -n -v convert hierarchy crc`, then without -n.
// Expected (data name), with and without -n: exit 1, "Cannot convert e2e.test: another file is at
// <dir>/data.256.<hash>, not replaced, nothing moved", no "Converted e2e.test", the file there and
// all three files of the group unchanged at their hierarchy names (d.0.e2e.test too), nothing at
// data.0.<hash> or over.0.<hash>, no ITER; the second run converts the group with all three
// files. (Over name) -n: "ITER of e2e.test would be raised from 0 to 1: <dir>/over.0.<hash> is
// taken", nothing moved, no ITER; then exit 0, "ITER of e2e.test raised from 0 to 1", the files
// at the names of iteration 1 with their bytes, ITER=000001, the file at over.0.<hash>
// unchanged. **Fails** on 40d63ede: the file at the data name, or at the over name, is replaced
// by the group's file, and exit 0; **fails** on a76d14ca (data name): -n exits 0 and prints
// "Converted e2e.test", and the run without -n moves d.0.e2e.test to data.0.<hash> before it
// stops at data.256.<hash>.
func TestDoverctlConvertDestTaken(t *testing.T) {
	type file struct {
		path string
		data []byte
	}
	setup := func(t *testing.T) (s *Site, home, dir, hash string, src []file) {
		s, home = overSite(t, nil)
		dir, hash = groupFiles(t, s, "e2e.test")
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		src = []file{
			{filepath.Join(home, "e2e", "o.0.e2e.test"), overHead("e2e.test")},
			{filepath.Join(home, "e2e", "d.0.e2e.test"), []byte("data of base 0")},
			{filepath.Join(home, "e2e", "d.256.e2e.test"), []byte("data of base 256")},
		}
		for _, f := range src {
			writeOver(t, f.path, f.data)
		}
		return s, home, dir, hash, src
	}
	check := func(t *testing.T, f file, what string) {
		t.Helper()
		got, err := os.ReadFile(f.path)
		if err != nil {
			t.Errorf("%s %s: %v", what, f.path, err)
		} else if !bytes.Equal(got, f.data) {
			t.Errorf("%s %s was changed: %q, want %q", what, f.path, got, f.data)
		}
	}

	t.Run("data_name", func(t *testing.T) {
		s, home, dir, hash, src := setup(t)
		db := filepath.Join(s.Dir, "dactive.kp")
		stray := file{filepath.Join(home, dir, "data.256."+hash), []byte("a file of no group, not to be replaced")}
		writeOver(t, stray.path, stray.data)

		for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
			out, err := s.TryRun("doverctl", append(args, "convert", "hierarchy", "crc")...)
			if err == nil {
				t.Errorf("doverctl %v convert hierarchy crc exits 0 with a file at a destination name", args)
			}
			if want := fmt.Sprintf("Cannot convert e2e.test: another file is at %s/data.256.%s, not replaced, nothing moved\n", dir, hash); !strings.Contains(out, want) {
				t.Errorf("doverctl %v: no %q", args, want)
			}
			if strings.Contains(out, "Converted e2e.test") {
				t.Errorf("doverctl %v: the group is reported converted", args)
			}
			check(t, stray, "the file at the destination name")
			for _, f := range src {
				check(t, f, "the group's file at its hierarchy name")
			}
			for _, n := range []string{"data.0." + hash, "over.0." + hash} {
				if _, err := os.Lstat(filepath.Join(home, dir, n)); err == nil {
					t.Errorf("doverctl %v: %s/%s exists, the group was half moved", args, dir, n)
				}
			}
			if got := activeIter(t, db, "e2e.test"); got != "" {
				t.Errorf("ITER of e2e.test: %q, want none", got)
			}
			if t.Failed() {
				t.Logf("doverctl %v convert hierarchy crc:\n%s", args, out)
				return
			}
		}

		if err := os.Remove(stray.path); err != nil {
			t.Fatal(err)
		}
		out := s.Run(t, "doverctl", "-v", "convert", "hierarchy", "crc")
		if !strings.Contains(out, "Converted e2e.test\n") {
			t.Errorf("the second run did not convert e2e.test:\n%s", out)
		}
		for i, n := range []string{"over.0." + hash, "data.0." + hash, "data.256." + hash} {
			check(t, file{filepath.Join(home, dir, n), src[i].data}, "after the second run")
		}
	})

	t.Run("over_name", func(t *testing.T) {
		s, home, dir, hash, src := setup(t)
		db := filepath.Join(s.Dir, "dactive.kp")
		stray := file{filepath.Join(home, dir, "over.0."+hash), overHead("e2e.other.group")}
		writeOver(t, stray.path, stray.data)
		taken := dir + "/over.0." + hash

		out := s.Run(t, "doverctl", "-n", "-v", "convert", "hierarchy", "crc")
		if want := "ITER of e2e.test would be raised from 0 to 1: " + taken + " is taken\n"; !strings.Contains(out, want) {
			t.Errorf("doverctl -n: no %q:\n%s", want, out)
		}
		for _, f := range src {
			check(t, f, "after -n")
		}
		if got := activeIter(t, db, "e2e.test"); got != "" {
			t.Errorf("ITER of e2e.test after -n: %q, want none", got)
		}

		out, err := s.TryRun("doverctl", "-v", "convert", "hierarchy", "crc")
		if err != nil {
			t.Errorf("doverctl -v convert hierarchy crc: %v", err)
		}
		if want := "ITER of e2e.test raised from 0 to 1: " + taken + " is taken\n"; !strings.Contains(out, want) {
			t.Errorf("no %q", want)
		}
		if !strings.Contains(out, "Converted e2e.test\n") {
			t.Errorf("e2e.test not converted")
		}
		check(t, stray, "the file at the over name of iteration 0")
		for i, n := range []string{"over.0." + hash + ".1", "data.0." + hash + ".1", "data.256." + hash + ".1"} {
			check(t, file{filepath.Join(home, dir, n), src[i].data}, "iteration 1")
		}
		if got := activeIter(t, db, "e2e.test"); got != "000001" {
			t.Errorf("ITER of e2e.test: %q, want 000001", got)
		}
		if t.Failed() {
			t.Logf("doverctl -v convert hierarchy crc:\n%s", out)
		}
	})
}

// filesWithBytes returns the files below dir (filesBelow) with their bytes, by path relative to dir.
func filesWithBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, f := range filesBelow(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		m[f] = string(b)
	}
	return m
}

// convertCheckSite is a reader site with readergrouphash src and "e2e.*:x30:e4" (four articles
// per data file) whose group was fed six articles (data blocks 0 and 4), dreaderd stopped; with
// gz, block 0 is compressed to its .gz name (the plain one removed). It returns the site, the
// active file, the group home and OVER 1-6 before.
func convertCheckSite(t *testing.T, group, src string, gz bool) (s *Site, db, home string, before []string) {
	t.Helper()
	st := fakeserver.NewStore()
	st.AddGroup(group, "convert check test group")
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{group},
		Config: map[string]string{"readergrouphash": src},
		Files:  map[string]string{"dexpire.ctl": "e2e.*:x30:e4\n"}})
	db = filepath.Join(s.Dir, "dactive.kp")
	home = strings.TrimSpace(s.Run(t, "dpath", "group"))
	for i := 1; i <= 6; i++ {
		feedReader(t, s, st, group, newArticle(msgID(t), group,
			fmt.Sprintf("convert check %d %s", i, strings.Repeat("x", 120)), "body"))
	}
	before = readOver(t, s, group, 6)
	if len(before) != 6 {
		t.Fatalf("OVER of %s: %d lines, want 6", group, len(before))
	}
	s.Proc.Stop()
	if gz {
		plain := filepath.Join(home, filepath.Dir(cleanDirsOver(t, s, group)), "d.0."+group)
		b, err := os.ReadFile(plain)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) < 256 {
			t.Fatalf("test setup: %s has %d bytes, dreaderd reads a .gz data file of 256 or more", plain, len(b))
		}
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		w.Write(b)
		w.Close()
		writeOver(t, plain+".gz", z.Bytes())
		if err := os.Remove(plain); err != nil {
			t.Fatal(err)
		}
	}
	return s, db, home, before
}

// TestDoverctlConvertCheckFirst (D-317, the #537 r1 review): convert checks every new name of a
// group (the over file and each data block it has, the plain and the .gz name of each) before
// the first of its files moves, also with -n. A file at one of them that is not the
// group's own stops the group with nothing moved; a stop at a later name left the data files
// moved before it in the new layout and the over file in the old one, so that dreaderd with the
// old readergrouphash missed them and a second run stopped at the same name again. A data block's
// plain and .gz names count together: dreaderd's MakeOverHFile() opens the plain name first and
// the .gz name only when there is no plain file, so a group whose block is compressed, moved next
// to another plain file, would read that file.
//
// Input: "e2e.*:x30:e4", e2e.test fed six articles (data blocks 0 and 4) with readergrouphash
// <src>, dreaderd stopped, another file at one name of the group in <dst>; `doverctl -n -v
// convert <src> <dst>`, then `doverctl -v convert <src> <dst>`. Cases: data_name (hierarchy to
// crc, a file at data.4.<hash>, data.0.<hash> free); over_hierarchy and over_hierarchy_full (crc
// to hierarchy or hierarchy-full, a file at e2e/o.0.e2e.test, where ConvertIter() does not run);
// gz_shadow (hierarchy to crc, block 0 compressed to d.0.e2e.test.gz before, a plain file at
// data.0.<hash>, whose .gz name is free); gz_shadow_symlink (the same with a symlink at
// data.0.<hash> to a regular file outside the group home: nothing is moved onto that name, so
// the move does not replace the link, #537 r2); gz_name_symlink (hierarchy to crc, plain blocks,
// a symlink to an outside file at data.4.<hash>.gz). Expected, both runs: exit 1, "Cannot
// convert e2e.test: another file is at <name>, not replaced, nothing moved", no "Converted
// e2e.test", every file below the group home as it was (with the other file; nothing at
// data.0.<hash>.gz in gz_shadow), the symlink still to its target and the target unchanged, the
// ITER as it was; then dreaderd started with <src> gives OVER 1-6 as before the conversion.
// **Fails** on a76d14ca: in data_name -n exits 0 with "Converted e2e.test" and the run without
// it moves d.0.e2e.test before it stops (OVER of articles 1-3 is then gone); in the over cases
// both data files move before the over move fails; in gz_shadow both runs exit 0 and
// d.0.e2e.test.gz goes to data.0.<hash>.gz next to the other plain file. **Fails** on 65152d48
// in the two symlink cases: both runs exit 0 and the group moves next to the link (dreaderd with
// crc would read the link's target as block 0 in gz_shadow_symlink). A symlink at a name a file
// is moved onto is replaced: TestDoverctlConvertSymlinkReplaced.
func TestDoverctlConvertCheckFirst(t *testing.T) {
	const group = "e2e.test"
	for _, tc := range []struct {
		name     string
		src, dst string
		gz       bool                               // block 0 compressed before the conversion
		link     bool                               // the other file is a symlink to a file outside the group home
		other    func(t *testing.T, s *Site) string // the name of the other file, below the group home
	}{
		{"data_name", "hierarchy", "crc", false, false, func(t *testing.T, s *Site) string {
			dir, hash := groupFiles(t, s, group)
			return dir + "/data.4." + hash
		}},
		{"over_hierarchy", "crc", "hierarchy", false, false, func(t *testing.T, s *Site) string {
			return cleanDirsOver(t, s, group)
		}},
		{"over_hierarchy_full", "crc", "hierarchy-full", false, false, func(t *testing.T, s *Site) string {
			return cleanDirsOver(t, s, group)
		}},
		{"gz_shadow", "hierarchy", "crc", true, false, func(t *testing.T, s *Site) string {
			dir, hash := groupFiles(t, s, group)
			return dir + "/data.0." + hash
		}},
		{"gz_shadow_symlink", "hierarchy", "crc", true, true, func(t *testing.T, s *Site) string {
			dir, hash := groupFiles(t, s, group)
			return dir + "/data.0." + hash
		}},
		{"gz_name_symlink", "hierarchy", "crc", false, true, func(t *testing.T, s *Site) string {
			dir, hash := groupFiles(t, s, group)
			return dir + "/data.4." + hash + ".gz"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, home, before := convertCheckSite(t, group, tc.src, tc.gz)
			iterBefore := activeIter(t, db, group)

			setReaderHash(t, s, tc.dst)
			other := tc.other(t, s)
			if err := os.MkdirAll(filepath.Join(home, filepath.Dir(other)), 0o755); err != nil {
				t.Fatal(err)
			}
			var outside hierFile
			if tc.link {
				outside = hierFile{filepath.Join(t.TempDir(), "outside"), []byte("a file outside the group home, not the group's data\n")}
				writeOver(t, outside.path, outside.want)
				if err := os.Symlink(outside.path, filepath.Join(home, other)); err != nil {
					t.Fatal(err)
				}
			} else {
				writeOver(t, filepath.Join(home, other), overHead("e2e.other.group"))
			}
			files := filesWithBytes(t, home)

			for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
				out, err := s.TryRun("doverctl", append(args, "convert", tc.src, tc.dst)...)
				if err == nil {
					t.Errorf("doverctl %v convert %s %s exits 0 with a file at %s", args, tc.src, tc.dst, other)
				}
				if want := "Cannot convert " + group + ": another file is at " + other + ", not replaced, nothing moved\n"; !strings.Contains(out, want) {
					t.Errorf("doverctl %v: no %q", args, want)
				}
				if strings.Contains(out, "Converted "+group) {
					t.Errorf("doverctl %v: %s reported converted", args, group)
				}
				if got := filesWithBytes(t, home); !maps.Equal(got, files) {
					t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", args, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(files)))
				}
				if got := activeIter(t, db, group); got != iterBefore {
					t.Errorf("doverctl %v: ITER of %s %q, was %q", args, group, got, iterBefore)
				}
				if tc.link {
					if l, err := os.Readlink(filepath.Join(home, other)); err != nil || l != outside.path {
						t.Errorf("doverctl %v: %s is %q (%v), want the symlink to %s", args, other, l, err, outside.path)
					}
					hierCheckKept(t, "", []hierFile{outside})
				}
				if t.Failed() {
					t.Logf("doverctl %v convert %s %s:\n%s", args, tc.src, tc.dst, out)
				}
			}

			setReaderHash(t, s, tc.src)
			restartReader(t, s)
			c := s.Reader(t)
			c.ExpectCmd(211, "GROUP %s", group)
			code, line := c.Cmd("OVER 1-6")
			var after []string
			if code == 224 {
				after = c.ReadDotLines()
			}
			c.Close()
			if !slices.Equal(after, before) {
				t.Errorf("OVER 1-6 with %s after the refused conversion (%q):\n%q\nbefore:\n%q", tc.src, line, after, before)
			}
		})
	}
}

// TestDoverctlConvertSymlinkReplaced (#537 r2, the control of the symlink cases of
// TestDoverctlConvertCheckFirst; D-332): a symlink at a name of the new layout that a file of
// the group is moved onto is replaced by that file and not followed, with rename() and with -m
// (MoveFile()); the check before the first move takes it as free there, as MoveGroupFile() does.
//
// Input: convertCheckSite (hierarchy, block 0 as d.0.e2e.test.gz, block 4 plain), readergrouphash
// crc, a symlink to a regular file outside the group home at each name the group's files move
// onto: over.0.<hash>, data.0.<hash>.gz and data.4.<hash> (data.0.<hash> and data.4.<hash>.gz
// free). `doverctl -n -v [-m] convert hierarchy crc`, then without -n. Cases: rename, copy (-m).
// Expected: -n exits 0 with "Converted e2e.test", the links unchanged; then exit 0, "Converted
// e2e.test", no "Cannot", each of the three names a regular file with the bytes of the group's
// file, nothing at the other two names or the hierarchy names, the outside files unchanged, and
// after a restart with crc OVER 1-6 as before. Passes on 65152d48 too: it fails for a check that
// takes every symlink at a new name as another file.
func TestDoverctlConvertSymlinkReplaced(t *testing.T) {
	const group = "e2e.test"
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"rename", nil},
		{"copy", []string{"-m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, home, before := convertCheckSite(t, group, "hierarchy", true)
			hdir := filepath.Join(home, filepath.Dir(cleanDirsOver(t, s, group)))
			srcBytes := map[string][]byte{}
			for _, n := range []string{"o.0." + group, "d.0." + group + ".gz", "d.4." + group} {
				b, err := os.ReadFile(filepath.Join(hdir, n))
				if err != nil {
					t.Fatal(err)
				}
				srcBytes[n] = b
			}

			setReaderHash(t, s, "crc")
			dir, hash := groupFiles(t, s, group)
			cdir := filepath.Join(home, dir)
			if err := os.MkdirAll(cdir, 0o755); err != nil {
				t.Fatal(err)
			}
			moved := map[string]string{ // crc name -> hierarchy name of the file moved onto it
				"over.0." + hash:         "o.0." + group,
				"data.0." + hash + ".gz": "d.0." + group + ".gz",
				"data.4." + hash:         "d.4." + group,
			}
			outside := t.TempDir()
			var keep []hierFile
			for _, n := range slices.Sorted(maps.Keys(moved)) {
				f := hierFile{filepath.Join(outside, n), []byte("outside file, must stay as it is: " + n + "\n")}
				keep = append(keep, f)
				writeOver(t, f.path, f.want)
				if err := os.Symlink(f.path, filepath.Join(cdir, n)); err != nil {
					t.Fatal(err)
				}
			}

			nArgs := append(append([]string{"-n", "-v"}, tc.args...), "convert", "hierarchy", "crc")
			out, err := s.TryRun("doverctl", nArgs...)
			if err != nil || !strings.Contains(out, "Converted "+group+"\n") {
				t.Errorf("doverctl %v: %v, want exit 0 and %s converted:\n%s", nArgs, err, group, out)
			}
			for _, f := range keep {
				if l, err := os.Readlink(filepath.Join(cdir, filepath.Base(f.path))); err != nil || l != f.path {
					t.Errorf("after -n: %s is %q (%v), want the symlink to %s", filepath.Base(f.path), l, err, f.path)
				}
			}

			args := append(append([]string{"-v"}, tc.args...), "convert", "hierarchy", "crc")
			out, err = s.TryRun("doverctl", args...)
			if err != nil || !strings.Contains(out, "Converted "+group+"\n") || strings.Contains(out, "Cannot") {
				t.Errorf("doverctl %v: %v, want exit 0 and %s converted:\n%s", args, err, group, out)
			}
			for n, from := range moved {
				p := filepath.Join(cdir, n)
				if m, err := rtsMode(p); err != nil || !m.IsRegular() {
					t.Errorf("%s/%s after the conversion: mode %v (%v), want a regular file", dir, n, m, err)
				} else if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, srcBytes[from]) {
					t.Errorf("%s/%s after the conversion: not the bytes of %s (%v)", dir, n, from, err)
				}
			}
			for _, p := range []string{filepath.Join(cdir, "data.0."+hash), filepath.Join(cdir, "data.4."+hash+".gz"),
				filepath.Join(hdir, "o.0."+group), filepath.Join(hdir, "d.0."+group+".gz"), filepath.Join(hdir, "d.4."+group)} {
				if _, err := os.Lstat(p); err == nil {
					t.Errorf("%s exists after the conversion", strings.TrimPrefix(p, home+"/"))
				}
			}
			hierCheckKept(t, outside, keep)

			restartReader(t, s)
			c := s.Reader(t)
			c.ExpectCmd(211, "GROUP %s", group)
			code, line := c.Cmd("OVER 1-6")
			var after []string
			if code == 224 {
				after = c.ReadDotLines()
			}
			c.Close()
			if !slices.Equal(after, before) {
				t.Errorf("OVER 1-6 with crc after the conversion (%q):\n%q\nbefore:\n%q", line, after, before)
			}
		})
	}
}

// dirReadFails tells whether read() of a directory fails on this system (EISDIR on Linux,
// FreeBSD with vfs.read_dirs=0); on NetBSD it succeeds, so a directory at a source name does
// not make a copy of it fail.
func dirReadFails(t *testing.T) bool {
	t.Helper()
	fd, err := syscall.Open(t.TempDir(), syscall.O_RDONLY, 0)
	if err != nil {
		return true
	}
	_, err = syscall.Read(fd, make([]byte, 512))
	syscall.Close(fd)
	return err != nil
}

// TestDoverctlConvertGzPair (#537 r3): a data block can have both a plain and a .gz file (e.g.
// after an interrupted dexpireover -z); convert moves both, and they move all or nothing. The
// plain file moved first, and when the move of the .gz file failed (with -m a failed copy, which
// keeps the source; without it a failed rename()), the plain file stayed at its new name and the
// .gz one at the old. Every later run then refused the group: the block has only the .gz file in
// the old layout, so the moved plain file counted as another file at the plain name
// (ConvertAltFree()), until the admin moved it back by hand. Now a failed second copy removes
// the first (its source is still there), and a failed second rename renames the first back.
//
// Input: convertCheckSite (hierarchy, plain blocks 0 and 4), block 0 also compressed to
// d.0.e2e.test.gz (the plain file kept), readergrouphash crc; `doverctl -v [-m] convert hierarchy
// crc` with the .gz move made to fail, then the obstacle removed and the same run again. Cases:
// copy (-m, d.0.e2e.test.gz mode 0, as in TestDoverctlConvertCopyFailure; not as root), copy_dir
// (-m, d.0.e2e.test.gz an empty directory: the copy's read fails, also as root; skipped where
// read() of a directory succeeds (NetBSD), dirReadFails()), rename (no -m,
// d.0.e2e.test.gz an empty directory and a symlink to an outside file at data.0.<hash>.gz: a
// directory is not renamed onto a non-directory, ENOTDIR); the obstacle removed: mode 0644, or
// the directory replaced by the .gz file. Expected: the first run exits 1 with "Cannot move
// <old .gz> -> <new .gz>" ("Cannot rename ... (" without -m), no "Converted e2e.test", every file
// below the group home as it was (both files of block 0 at their old names, nothing at
// data.0.<hash>, the over file and block 4 in the old layout, the symlink in place); the second
// run exits 0 with "Converted e2e.test" and no "Cannot", the over file and data.0.<hash>,
// data.0.<hash>.gz and data.4.<hash> with the bytes of the old files, nothing left at the
// hierarchy names, and after a restart with crc OVER 1-6 as before. **Fails** on 7c328eb0: after
// the first run d.0.e2e.test is at data.0.<hash>, and the second run exits 1 with "Cannot convert
// e2e.test: another file is at <dir>/data.0.<hash>, not replaced, nothing moved".
func TestDoverctlConvertGzPair(t *testing.T) {
	const group = "e2e.test"
	for _, tc := range []struct {
		name string
		args []string
		dir  bool // d.0.e2e.test.gz an empty directory in the first run (else mode 0)
		link bool // a symlink at data.0.<hash>.gz
	}{
		{"copy", []string{"-m"}, false, false},
		{"copy_dir", []string{"-m"}, true, false},
		{"rename", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.dir && os.Geteuid() == 0 {
				t.Skip("root can read any file")
			}
			if tc.dir && tc.args != nil && !dirReadFails(t) {
				t.Skip("read() of a directory succeeds on this system, so a directory at the .gz name does not make the copy fail")
			}
			s, _, home, before := convertCheckSite(t, group, "hierarchy", false)
			hrel := filepath.Dir(cleanDirsOver(t, s, group))
			hdir := filepath.Join(home, hrel)
			plain := filepath.Join(hdir, "d.0."+group)
			b, err := os.ReadFile(plain)
			if err != nil {
				t.Fatal(err)
			}
			var z bytes.Buffer
			w := gzip.NewWriter(&z)
			w.Write(b)
			w.Close()
			gz := plain + ".gz"
			writeOver(t, gz, z.Bytes())
			srcBytes := map[string][]byte{}
			for _, n := range []string{"o.0." + group, "d.0." + group, "d.0." + group + ".gz", "d.4." + group} {
				if srcBytes[n], err = os.ReadFile(filepath.Join(hdir, n)); err != nil {
					t.Fatal(err)
				}
			}

			setReaderHash(t, s, "crc")
			dir, hash := groupFiles(t, s, group)
			cdir := filepath.Join(home, dir)
			var outside hierFile
			if tc.link {
				if err := os.MkdirAll(cdir, 0o755); err != nil {
					t.Fatal(err)
				}
				outside = hierFile{filepath.Join(t.TempDir(), "outside"), []byte("outside file, must stay as it is\n")}
				writeOver(t, outside.path, outside.want)
				if err := os.Symlink(outside.path, filepath.Join(cdir, "data.0."+hash+".gz")); err != nil {
					t.Fatal(err)
				}
			}
			var files map[string]string
			if tc.dir {
				if err := os.Remove(gz); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(gz, 0o755); err != nil {
					t.Fatal(err)
				}
				files = filesWithBytes(t, home)
			} else {
				files = filesWithBytes(t, home)
				if err := os.Chmod(gz, 0); err != nil {
					t.Fatal(err)
				}
			}

			args := append(append([]string{"-v"}, tc.args...), "convert", "hierarchy", "crc")
			out, err := s.TryRun("doverctl", args...)
			if err == nil {
				t.Errorf("doverctl %v exits 0 although the .gz file could not be moved", args)
			}
			srcGz, dstGz := hrel+"/d.0."+group+".gz", dir+"/data.0."+hash+".gz"
			want := "Cannot move " + srcGz + " -> " + dstGz + "\n"
			if tc.args == nil {
				want = "Cannot rename " + srcGz + " -> " + dstGz + " ("
			}
			if !strings.Contains(out, want) {
				t.Errorf("doverctl %v: no %q", args, want)
			}
			if strings.Contains(out, "Converted "+group) {
				t.Errorf("doverctl %v: %s reported converted", args, group)
			}
			if tc.dir {
				if err := os.Remove(gz); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chmod(gz, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := filesWithBytes(t, home); !maps.Equal(got, files) {
				t.Errorf("doverctl %v: the files below the group home changed:\n%q\nbefore:\n%q", args, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(files)))
			}
			if tc.link {
				if l, err := os.Readlink(filepath.Join(cdir, "data.0."+hash+".gz")); err != nil || l != outside.path {
					t.Errorf("doverctl %v: data.0.<hash>.gz is %q (%v), want the symlink to %s", args, l, err, outside.path)
				}
				hierCheckKept(t, "", []hierFile{outside})
			}
			if t.Failed() {
				t.Logf("doverctl %v (the .gz move failing):\n%s", args, out)
			}
			if tc.dir {
				writeOver(t, gz, srcBytes["d.0."+group+".gz"])
			}

			out, err = s.TryRun("doverctl", args...)
			if err != nil || !strings.Contains(out, "Converted "+group+"\n") || strings.Contains(out, "Cannot") {
				t.Errorf("doverctl %v after the obstacle is gone: %v, want exit 0 and %s converted:\n%s", args, err, group, out)
			}
			for n, from := range map[string]string{
				"over.0." + hash:         "o.0." + group,
				"data.0." + hash:         "d.0." + group,
				"data.0." + hash + ".gz": "d.0." + group + ".gz",
				"data.4." + hash:         "d.4." + group,
			} {
				p := filepath.Join(cdir, n)
				if m, err := rtsMode(p); err != nil || !m.IsRegular() {
					t.Errorf("%s/%s after the conversion: mode %v (%v), want a regular file", dir, n, m, err)
				} else if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, srcBytes[from]) {
					t.Errorf("%s/%s after the conversion: not the bytes of %s (%v)", dir, n, from, err)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(hdir, "*")); len(left) != 0 {
				t.Errorf("files left in the old layout after the second run: %q", left)
			}
			if tc.link {
				hierCheckKept(t, "", []hierFile{outside})
			}

			restartReader(t, s)
			c := s.Reader(t)
			c.ExpectCmd(211, "GROUP %s", group)
			code, line := c.Cmd("OVER 1-6")
			var after []string
			if code == 224 {
				after = c.ReadDotLines()
			}
			c.Close()
			if !slices.Equal(after, before) {
				t.Errorf("OVER 1-6 with crc after the conversion (%q):\n%q\nbefore:\n%q", line, after, before)
			}
		})
	}
}

// convertWithin runs a program of the site as Site.TryRun does, but kills it after d; killed
// tells whether it was.
func convertWithin(s *Site, d time.Duration, name string, args ...string) (out string, killed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, name), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	cmd.WaitDelay = 3 * time.Second
	err = cmd.Run()
	return b.String(), ctx.Err() != nil, err
}

// TestDoverctlConvertTopRange (#537 r2): the last data block of a group's range can be the top
// block of artno_t (long long, LL_MAX 9223372036854775807): with 256 entries per data file and
// NE 9223372036854775806 or LL_MAX its base is 9223372036854775552, and the base after it is
// above LL_MAX. ConvertDataTaken() computed the next base as artBase + 256, which overflows
// (negative in practice), so its loop (artNo <= endNo) did not end; the move loop of
// ConvertHash() counted artNo up to endNo, which does not end when endNo is LL_MAX. Both now stop
// after the block that holds endNo.
//
// Input: overSite (crc) with e2e.test NB=NE=<n>, the hierarchy files o.0.e2e.test (256 entries
// per data file) and d.9223372036854775552.e2e.test; `doverctl -n -v convert hierarchy crc`, then
// `doverctl -v convert hierarchy crc`, each killed after 20 s. Cases: n 9223372036854775806 and
// 9223372036854775807. Expected: each run ends within 20 s with exit 0 and "Converted e2e.test";
// after -n both files where they were; then both at over.0.<hash> and
// data.9223372036854775552.<hash> with their bytes, nothing at the hierarchy names. **Fails** on
// 65152d48: -n is killed after 20 s in both cases (ConvertDataTaken()); with only
// ConvertDataTaken() fixed, the run with 9223372036854775807 is killed (the move loop).
func TestDoverctlConvertTopRange(t *testing.T) {
	const top = "9223372036854775552" // LL_MAX &^ 255
	for _, n := range []string{"9223372036854775806", "9223372036854775807"} {
		t.Run(n, func(t *testing.T) {
			s, home := overSite(t, nil)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+n)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+n)
			if live, _, _ := kpRecords(t, filepath.Join(s.Dir, "dactive.kp"), "e2e.test"); len(live) != 1 ||
				!strings.Contains(live[0], "NB="+n) || !strings.Contains(live[0], "NE="+n) {
				t.Fatalf("test setup: the record of e2e.test is %q, want NB=NE=%s", live, n)
			}
			dir, hash := groupFiles(t, s, "e2e.test")
			src := []hierFile{
				{filepath.Join(home, "e2e", "o.0.e2e.test"), overHead("e2e.test")},
				{filepath.Join(home, "e2e", "d."+top+".e2e.test"), []byte("data of the top block")},
			}
			hierWrite(t, src)
			for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
				a := append(args, "convert", "hierarchy", "crc")
				out, killed, err := convertWithin(s, 20*time.Second, "doverctl", a...)
				if killed {
					t.Fatalf("doverctl %v did not end within 20 s (killed):\n%s", a, out)
				}
				if err != nil || !strings.Contains(out, "Converted e2e.test\n") {
					t.Errorf("doverctl %v: %v, want exit 0 and e2e.test converted:\n%s", a, err, out)
				}
				if args[0] == "-n" {
					hierCheckKept(t, home, src)
				}
			}
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, dir, "over.0."+hash), src[0].want},
				{filepath.Join(home, dir, "data."+top+"."+hash), src[1].want},
			})
			for _, f := range src {
				if _, err := os.Lstat(f.path); err == nil {
					t.Errorf("%s is still there after the conversion", strings.TrimPrefix(f.path, home+"/"))
				}
			}
		})
	}
}

// TestDoverctlConvertCleanAfterRefusal (D-317, #537 r4): `doverctl convert <src> <dst> clean`
// ran clean after the conversion whatever it did. A group that convert refused keeps its files
// in the old layout, and clean, which looks files up in the new layout, found no group for them
// and removed them ("Group for over file not found, removing") with their data files.
//
// Input: e2e.test (articles 1..300) with the crc files over.0.<hash>, data.0.<hash> and
// data.256.<hash>, and an over file of e2e.test at its hierarchy name e2e/o.0.e2e.test (as a
// dreaderd that ran with readergrouphash hierarchy makes it); `doverctl -v convert crc hierarchy
// clean`, and the same with -n. Expected, both: exit 1, "Cannot convert e2e.test: another file is
// at ...", "Clean skipped: the conversion failed, ...", nothing removed, every file below the
// group home unchanged. Control: the file at the hierarchy name removed, `doverctl -v convert crc
// hierarchy clean` exits 0, converts the group (its three files at their hierarchy names with
// their bytes) and does not skip clean. **Fails** on 13ead85a: clean runs, the crc files of
// e2e.test are removed (with -n reported as removed).
func TestDoverctlConvertCleanAfterRefusal(t *testing.T) {
	for _, args := range [][]string{{"-v"}, {"-n", "-v"}} {
		t.Run(strings.Join(args, ""), func(t *testing.T) {
			s, home := overSite(t, nil)
			dir, hash := groupFiles(t, s, "e2e.test")
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			crc := []hierFile{
				{filepath.Join(home, dir, "over.0."+hash), overHead("e2e.test")},
				{filepath.Join(home, dir, "data.0."+hash), []byte("data of base 0")},
				{filepath.Join(home, dir, "data.256."+hash), []byte("data of base 256")},
			}
			hierWrite(t, crc)
			stray := filepath.Join(home, "e2e", "o.0.e2e.test")
			writeOver(t, stray, overHead("e2e.test"))
			before := filesWithBytes(t, home)

			a := append(slices.Clone(args), "convert", "crc", "hierarchy", "clean")
			out, err := s.TryRun("doverctl", a...)
			if err == nil {
				t.Errorf("doverctl %v exits 0 after a refused group", a)
			}
			if !strings.Contains(out, "Cannot convert e2e.test: another file is at ") {
				t.Errorf("doverctl %v: e2e.test not refused", a)
			}
			if !strings.Contains(out, "Clean skipped: the conversion failed, ") {
				t.Errorf("doverctl %v: no \"Clean skipped\" line", a)
			}
			if strings.Contains(out, "removing") {
				t.Errorf("doverctl %v: clean removed files after the refusal", a)
			}
			if after := filesWithBytes(t, home); !maps.Equal(after, before) {
				t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", a, after, before)
			}
			if t.Failed() {
				t.Logf("doverctl %v:\n%s", a, out)
				return
			}
			if args[0] == "-n" {
				return
			}

			// control: without the other file the conversion has no failure, and clean runs
			if err := os.Remove(stray); err != nil {
				t.Fatal(err)
			}
			out, err = s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
			if err != nil || !strings.Contains(out, "Converted e2e.test\n") || strings.Contains(out, "Clean skipped") {
				t.Errorf("doverctl -v convert crc hierarchy clean without the other file: %v, want exit 0, e2e.test converted, clean run:\n%s", err, out)
			}
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, "e2e", "o.0.e2e.test"), crc[0].want},
				{filepath.Join(home, "e2e", "d.0.e2e.test"), crc[1].want},
				{filepath.Join(home, "e2e", "d.256.e2e.test"), crc[2].want},
			})
		})
	}
}

// TestDoverctlConvertCleanWildcard (D-317, #537 r1 F2 of the wave-2 review): `-w <wild> convert
// <src> <dst> clean` converts only the groups -w names, and the clean in the same command looks
// up every file in the new layout: the files of the other groups, still in the old layout,
// belong to no group there and were removed. The clean is now skipped with -w.
//
// Input: e2e.test and e2e.other (range 1..300 each), each with its crc over file (its header)
// and data file of base 0; `doverctl -v -w e2e.test convert crc hierarchy clean`. Expected:
// exit 1, "Converted e2e.test", "Clean skipped: -w limited the conversion", e2e.test's files at
// its hierarchy names, e2e.other's crc files unchanged. **Fails** on d7777a36: exit 0, the clean
// removes e2e.other's crc files.
func TestDoverctlConvertCleanWildcard(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test", "e2e.other"}, NoStart: true})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	files := map[string][]hierFile{}
	for _, g := range []string{"e2e.test", "e2e.other"} {
		s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
		s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
		dir, hash := groupFiles(t, s, g)
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		files[g] = []hierFile{
			{filepath.Join(home, dir, "over.0."+hash), overHead(g)},
			{filepath.Join(home, dir, "data.0."+hash), []byte("data of base 0 of " + g)},
		}
		hierWrite(t, files[g])
	}

	out, err := s.TryRun("doverctl", "-v", "-w", "e2e.test", "convert", "crc", "hierarchy", "clean")
	if err == nil {
		t.Errorf("doverctl -w e2e.test convert crc hierarchy clean exits 0, want 1 (clean skipped)")
	}
	for _, want := range []string{"Converted e2e.test\n", "Clean skipped: -w limited the conversion, "} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q", want)
		}
	}
	hierCheckKept(t, home, append(slices.Clone(files["e2e.other"]),
		hierFile{filepath.Join(home, "e2e", "o.0.e2e.test"), files["e2e.test"][0].want},
		hierFile{filepath.Join(home, "e2e", "d.0.e2e.test"), files["e2e.test"][1].want}))
	if t.Failed() {
		t.Logf("doverctl -v -w e2e.test convert crc hierarchy clean:\n%s", out)
	}
}

// copyKillSource is an LD_PRELOAD library: the first write() to a file opened O_CREAT|O_EXCL
// whose path holds "over.0." (the copy of a crc over file, at its name or at its temporary name)
// writes half of the bytes and kills the process, as a kill or a crash during the copy would.
const copyKillSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <signal.h>
#include <stdarg.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

static int overFd = -1;

static int
open_note(const char *name, const char *path, int flags, va_list ap)
{
    int (*real)(const char *, int, ...) = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, name);
    mode_t mode = 0;
    int fd;

    if (flags & O_CREAT)
	mode = (mode_t)va_arg(ap, int);
    fd = real(path, flags, mode);
    if (fd >= 0 && (flags & O_CREAT) && (flags & O_EXCL) && strstr(path, "over.0.") != NULL)
	overFd = fd;
    return fd;
}

int
open(const char *path, int flags, ...)
{
    va_list ap;
    int r;

    va_start(ap, flags);
    r = open_note("open", path, flags, ap);
    va_end(ap);
    return r;
}

#ifdef __linux__	/* glibc with _FILE_OFFSET_BITS=64 */
int
open64(const char *path, int flags, ...)
{
    va_list ap;
    int r;

    va_start(ap, flags);
    r = open_note("open64", path, flags, ap);
    va_end(ap);
    return r;
}
#endif

ssize_t
write(int fd, const void *buf, size_t n)
{
    static ssize_t (*real)(int, const void *, size_t);

    if (real == NULL)
	real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
    if (fd >= 0 && fd == overFd && n > 1) {
	real(fd, buf, n / 2);
	kill(getpid(), SIGKILL);
    }
    return real(fd, buf, n);
}
`

// TestDoverctlConvertCopyKilled (D-317, #537 r1 F3 of the wave-2 review): `convert -m` copied a
// file straight to its new name. Killed while it copied the over file (the data files already
// copied and their sources removed), it left a partial over file at the new name; with a crc or
// md5 destination a second run took that for another group's file, raised the group's ITER and
// moved the over file to the next iteration, so the data files the first run had moved stayed
// at the names of the old iteration, where dreaderd does not look. The copy is now written to
// "." and the name and renamed into place when complete.
//
// Input: e2e.test with the hierarchy files e2e/o.0.e2e.test (header and 10 slots) and
// e2e/d.0.e2e.test; `doverctl -v -m convert hierarchy crc` with copyKillSource preloaded (killed
// in the copy of the over file), then the same without it. Expected: the first run is killed;
// the second exits 0 with "Converted e2e.test" and no "ITER of" line, e2e.test has no ITER, its
// over and data file are at over.0.<hash> and data.0.<hash> with their bytes, nothing is left at
// the hierarchy names or at the temporary name .over.0.<hash>. **Fails** on d7777a36: the second
// run prints "ITER of e2e.test raised from 0 to 1: <dir>/over.0.<hash> is taken", ITER=000001.
func TestDoverctlConvertCopyKilled(t *testing.T) {
	so := preloadShim(t, "copykill", copyKillSource)
	s, home := overSite(t, nil)
	db := filepath.Join(s.Dir, "dactive.kp")
	dir, hash := groupFiles(t, s, "e2e.test")
	src := []hierFile{
		{filepath.Join(home, "e2e", "o.0.e2e.test"), append(overHead("e2e.test"), make([]byte, 32*10)...)},
		{filepath.Join(home, "e2e", "d.0.e2e.test"), []byte("data of base 0")},
	}
	hierWrite(t, src)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "-m", "convert", "hierarchy", "crc")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so))
	out, err := cmd.CombinedOutput()
	ws, ok := syscall.WaitStatus(0), false
	if cmd.ProcessState != nil {
		ws, ok = cmd.ProcessState.Sys().(syscall.WaitStatus)
	}
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("test setup: doverctl -m convert was not killed in the copy of the over file (%v, or the shim does not load):\n%s", err, out)
	}

	out2, err := s.TryRun("doverctl", "-v", "-m", "convert", "hierarchy", "crc")
	if err != nil || !strings.Contains(out2, "Converted e2e.test\n") || strings.Contains(out2, "ITER of") {
		t.Errorf("second doverctl -v -m convert hierarchy crc: %v, want exit 0, e2e.test converted, no ITER line", err)
	}
	if got := activeIter(t, db, "e2e.test"); got != "" {
		t.Errorf("ITER of e2e.test: %q, want none", got)
	}
	hierCheckKept(t, home, []hierFile{
		{filepath.Join(home, dir, "over.0."+hash), src[0].want},
		{filepath.Join(home, dir, "data.0."+hash), src[1].want},
	})
	for _, p := range []string{src[0].path, src[1].path, filepath.Join(home, dir, ".over.0."+hash)} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is still there", strings.TrimPrefix(p, home+"/"))
		}
	}
	if t.Failed() {
		t.Logf("first run:\n%s\nsecond run:\n%s", out, out2)
	}
}

// TestDoverctlConvertLongGroupHierarchy (D-317 with D-334, #537 r1 F4 of the wave-2 review): a
// group name of 230 to 255 characters is valid on a crc or md5 spool, but some of its file names
// in the hierarchy layouts are longer than 255 characters (d.256.<group> of a name of 250). The
// check of every new name before the first move took lstat()'s ENAMETOOLONG as a free name, so
// convert moved block 0 and stopped at block 256 with the over file in the old layout (-n
// reported the group converted). The group is now refused before anything moves.
//
// Input: "e2e." and 246 letters (250 characters), range 1..300, its crc over file and the data
// files of the bases 0 and 256; `doverctl -n -v convert crc hierarchy`, then without -n.
// Expected: exit 1, "Cannot convert <group>: name of 250 characters, readergrouphash hierarchy
// allows at most 229, nothing moved", no "Converted", every file below the group home unchanged.
// **Fails** on d7777a36: -n exits 0 with "Converted"; without -n the data file of base 0 moves
// and the rename of the one of base 256 fails.
func TestDoverctlConvertLongGroupHierarchy(t *testing.T) {
	long := "e2e." + strings.Repeat("a", 246)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{long}, NoStart: true})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	s.Run(t, "dgrpctl", "adjust", long, "NB", "=1")
	s.Run(t, "dgrpctl", "adjust", long, "NE", "=300")
	dir, hash := groupFiles(t, s, long)
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	hierWrite(t, []hierFile{
		{filepath.Join(home, dir, "over.0."+hash), overHead(long)},
		{filepath.Join(home, dir, "data.0."+hash), []byte("data of base 0")},
		{filepath.Join(home, dir, "data.256."+hash), []byte("data of base 256")},
	})
	before := filesWithBytes(t, home)

	for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
		a := append(slices.Clone(args), "convert", "crc", "hierarchy")
		out, err := s.TryRun("doverctl", a...)
		if err == nil {
			t.Errorf("doverctl %v exits 0", a)
		}
		if want := "Cannot convert " + long + ": name of 250 characters, readergrouphash hierarchy allows at most 229, nothing moved\n"; !strings.Contains(out, want) {
			t.Errorf("doverctl %v: no %q", a, want)
		}
		if strings.Contains(out, "Converted ") {
			t.Errorf("doverctl %v reports the group converted", a)
		}
		if after := filesWithBytes(t, home); !maps.Equal(after, before) {
			t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", a, after, before)
		}
		if t.Failed() {
			t.Logf("doverctl %v:\n%s", a, out)
			return
		}
	}
}

// TestDoverctlConvertGzPairSplit (D-317, #537 r1 F6 of the wave-2 review): a convert stopped
// between the two renames of a block that has both a plain and a .gz file (SIGKILL, a crash, a
// fourth signal) leaves the plain file at its new name and the .gz file at its old one. Every
// later run refuses the group with "another file is at <plain new name>", which read as a
// foreign file; it now also says that the file may be the group's own and where it goes back.
//
// Input: e2e.test with the hierarchy files e2e/o.0.e2e.test and e2e/d.0.e2e.test.gz, and its
// plain file of block 0 at the crc name data.0.<hash>; `doverctl -v convert hierarchy crc`, then
// the plain file moved back to e2e/d.0.e2e.test and the same run again. Expected: exit 1, the
// refusal line, and "<dir>/data.0.<hash> may be the group's own plain data file, ... move it back
// to e2e/d.0.e2e.test and run convert again", every file unchanged; then exit 0, "Converted
// e2e.test", the three files at their crc names with their bytes. **Fails** on d7777a36: no line
// that says the file may be the group's own.
func TestDoverctlConvertGzPairSplit(t *testing.T) {
	s, home := overSite(t, nil)
	dir, hash := groupFiles(t, s, "e2e.test")
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	over := overHead("e2e.test")
	plain, gz := []byte("plain data of block 0"), []byte("compressed data of block 0")
	split := filepath.Join(home, dir, "data.0."+hash)
	hierWrite(t, []hierFile{
		{filepath.Join(home, "e2e", "o.0.e2e.test"), over},
		{filepath.Join(home, "e2e", "d.0.e2e.test.gz"), gz},
		{split, plain},
	})
	before := filesWithBytes(t, home)

	out, err := s.TryRun("doverctl", "-v", "convert", "hierarchy", "crc")
	if err == nil {
		t.Errorf("doverctl -v convert hierarchy crc exits 0 with the block split")
	}
	rel := dir + "/data.0." + hash
	for _, want := range []string{
		"Cannot convert e2e.test: another file is at " + rel + ", not replaced, nothing moved\n",
		"  " + rel + " may be the group's own plain data file, left there by a convert stopped between the moves of the plain and the .gz file of the block: then move it back to e2e/d.0.e2e.test and run convert again\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q", want)
		}
	}
	if after := filesWithBytes(t, home); !maps.Equal(after, before) {
		t.Errorf("the files below the group home were changed:\n%q\nbefore:\n%q", after, before)
	}
	if t.Failed() {
		t.Logf("doverctl -v convert hierarchy crc:\n%s", out)
		return
	}

	// as the line says: the plain file back to its old name, and the run again
	if err := os.Rename(split, filepath.Join(home, "e2e", "d.0.e2e.test")); err != nil {
		t.Fatal(err)
	}
	out, err = s.TryRun("doverctl", "-v", "convert", "hierarchy", "crc")
	if err != nil || !strings.Contains(out, "Converted e2e.test\n") {
		t.Errorf("doverctl -v convert hierarchy crc after the move back: %v, want exit 0 and e2e.test converted:\n%s", err, out)
	}
	hierCheckKept(t, home, []hierFile{
		{filepath.Join(home, dir, "over.0."+hash), over},
		{split, plain},
		{split + ".gz", gz},
	})
}

// unlinkKillSource is an LD_PRELOAD library: an unlink() of a path that holds $KILL_UNLINK kills
// the process before it removes anything, as a kill or a crash at that point would.
const unlinkKillSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

int
unlink(const char *path)
{
    static int (*real)(const char *);
    const char *k = getenv("KILL_UNLINK");

    if (real == NULL)
	real = (int (*)(const char *))dlsym(RTLD_NEXT, "unlink");
    if (k != NULL && *k != 0 && path != NULL && strstr(path, k) != NULL)
	kill(getpid(), SIGKILL);
    return real(path);
}
`

// TestDoverctlConvertCopyKilledBeforeUnlink (D-317, #537 check L2): `convert -m` copies the over
// file last, renames the copy into place and then removes the source. Killed between the two,
// it left the complete copy at the new name and the source in place; with a crc or md5
// destination a second run took the copy for another file, raised ITER and moved the over file
// to the next iteration, so the data files the first run had moved stayed behind. A file at a
// new over name whose header names the group is now refused, nothing moved.
//
// Input: e2e.test with e2e/o.0.e2e.test and e2e/d.0.e2e.test; `doverctl -v -m convert hierarchy
// crc` with unlinkKillSource killing it at the unlink of e2e/o.0.e2e.test; then the same run
// without it; then the copy removed and the run again. Expected: the second run exits 1 with
// "Cannot convert e2e.test: the over file <dir>/over.0.<hash> at a new name names the group",
// no "ITER of" line, the files unchanged; the third exits 0, "Converted e2e.test", no ITER, both
// files at their crc names of iteration 0 with their bytes. **Fails** on abacbd2e: the second
// run raises ITER to 1 ("ITER of e2e.test raised from 0 to 1").
func TestDoverctlConvertCopyKilledBeforeUnlink(t *testing.T) {
	so := preloadShim(t, "unlinkkill", unlinkKillSource)
	s, home := overSite(t, nil)
	db := filepath.Join(s.Dir, "dactive.kp")
	dir, hash := groupFiles(t, s, "e2e.test")
	src := []hierFile{
		{filepath.Join(home, "e2e", "o.0.e2e.test"), append(overHead("e2e.test"), make([]byte, 32*10)...)},
		{filepath.Join(home, "e2e", "d.0.e2e.test"), []byte("data of base 0")},
	}
	hierWrite(t, src)
	copyOver := filepath.Join(home, dir, "over.0."+hash)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "-m", "convert", "hierarchy", "crc")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "KILL_UNLINK=o.0.e2e.test")
	out, err := cmd.CombinedOutput()
	ws, ok := syscall.WaitStatus(0), false
	if cmd.ProcessState != nil {
		ws, ok = cmd.ProcessState.Sys().(syscall.WaitStatus)
	}
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("test setup: doverctl -m convert was not killed at the unlink of the over file (%v, or the shim does not load):\n%s", err, out)
	}
	if b, err := os.ReadFile(copyOver); err != nil || !bytes.Equal(b, src[0].want) {
		t.Fatalf("test setup: no complete copy of the over file at %s after the kill (%v)", copyOver, err)
	}
	before := filesWithBytes(t, home)

	out2, err := s.TryRun("doverctl", "-v", "-m", "convert", "hierarchy", "crc")
	want := "Cannot convert e2e.test: the over file " + dir + "/over.0." + hash + " at a new name names the group"
	if err == nil || !strings.Contains(out2, want) || strings.Contains(out2, "ITER of") {
		t.Errorf("second run: %v, want exit 1, %q and no ITER line", err, want)
	}
	if after := filesWithBytes(t, home); !maps.Equal(after, before) {
		t.Errorf("the second run changed the files below the group home:\n%q\nbefore:\n%q", after, before)
	}
	if t.Failed() {
		t.Logf("first run:\n%s\nsecond run:\n%s", out, out2)
		return
	}

	// as the line says: the copy removed, and the run again
	if err := os.Remove(copyOver); err != nil {
		t.Fatal(err)
	}
	out3, err := s.TryRun("doverctl", "-v", "-m", "convert", "hierarchy", "crc")
	if err != nil || !strings.Contains(out3, "Converted e2e.test\n") || strings.Contains(out3, "ITER of") {
		t.Errorf("third run: %v, want exit 0, e2e.test converted, no ITER line:\n%s", err, out3)
	}
	if got := activeIter(t, db, "e2e.test"); got != "" {
		t.Errorf("ITER of e2e.test: %q, want none", got)
	}
	hierCheckKept(t, home, []hierFile{
		{copyOver, src[0].want},
		{filepath.Join(home, dir, "data.0."+hash), src[1].want},
	})
	for _, f := range src {
		if _, err := os.Lstat(f.path); err == nil {
			t.Errorf("%s is still there", strings.TrimPrefix(f.path, home+"/"))
		}
	}
}

// TestDoverctlConvertIterWindowMoved (D-317 with D-319, #537 check L1): a group B whose files are
// at iteration 1 above a colliding group A's file at iteration 0, while B's ITER is still 0 (a
// dreaderd killed before its ITER write). convert's walk goes up from B's ITER past A's file, as
// dreaderd does; but when A came first in dactive.kp, A's file had already been moved away by
// the same run, the walk found no file at iteration 0 and skipped B, and the clean of `convert ...
// clean` then removed B's old-layout files. The walk now goes on past the names this run moved.
//
// Input: crcCollideA (range 1..300, ITER 0, over file and data file of base 0 at the crc names of
// iteration 0) and crcCollideB (range 1..300, no ITER, its over file and data file of base 0 at
// the crc names of iteration 1), A first in dactive.kp; `doverctl -v convert crc hierarchy
// clean`. Expected: exit 0, "Converted" for both, each group's two files at its hierarchy names
// with their bytes. **Fails** on abacbd2e: B is skipped and the clean removes B's crc files.
func TestDoverctlConvertIterWindowMoved(t *testing.T) {
	const a, b = crcCollideA, crcCollideB
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{}, NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	for _, g := range []string{a, b} {
		s.Run(t, "dgrpctl", "newgroup", g, "y")
		s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
		s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
	}
	if order := activeOrder(t, db); len(order) != 2 || order[0] != a {
		t.Fatalf("test setup: records in dactive.kp: %q, want %s first", order, a)
	}
	over := cleanDirsOver(t, s, a)
	if o := cleanDirsOver(t, s, b); o != over {
		t.Fatalf("test setup: %s and %s have different over file names: %s and %s", a, b, over, o)
	}
	if err := os.MkdirAll(filepath.Join(home, filepath.Dir(over)), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]hierFile{}
	for i, g := range []string{a, b} {
		o := iterName(t, over, i)
		files[g] = []hierFile{
			{filepath.Join(home, o), overHead(g)},
			{filepath.Join(home, iterDataName(o)), []byte("data of base 0 of " + g)},
		}
		hierWrite(t, files[g])
	}

	out, err := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
	if err != nil || !strings.Contains(out, "Converted "+a+"\n") || !strings.Contains(out, "Converted "+b+"\n") {
		t.Errorf("doverctl -v convert crc hierarchy clean: %v, want exit 0 and both groups converted", err)
	}
	setReaderHash(t, s, "hierarchy")
	for _, g := range []string{a, b} {
		hierOver := cleanDirsOver(t, s, g)
		hierCheckKept(t, home, []hierFile{
			{filepath.Join(home, hierOver), files[g][0].want},
			{filepath.Join(home, filepath.Dir(hierOver), "d.0."+g), files[g][1].want},
		})
	}
	if t.Failed() {
		t.Logf("doverctl -v convert crc hierarchy clean:\n%s", out)
	}
}

// TestDoverctlConvertIterWindowEarlierRun (D-317 with D-319, #537 L5): as
// TestDoverctlConvertIterWindowMoved, but A is moved by an earlier run that then stopped (here
// `-w A`), so the later run does not know that the gap at B's ITER was A's file: B was skipped
// quietly and the clean of `convert ... clean` removed B's crc files, exit 0. The walk now looks
// a few iterations above a gap and refuses a group with an over file of its own there.
//
// Input: as TestDoverctlConvertIterWindowMoved; `doverctl -v -w A convert crc hierarchy`, then
// `doverctl -v convert crc hierarchy clean`, then B's ITER set to 000001 with dkp and the second
// command again. Expected: the second command exits 1 with "Cannot convert B: no over file at
// iteration 0, but <name of iteration 1> above it names the group" and "Clean skipped", B's crc
// files unchanged; the third converts B but skips clean with exit 1 because A's source
// is gone. Both groups' files are then at their hierarchy names. **Fails** on
// 10f66c96: the second command exits 0 and the clean removes B's crc files.
func TestDoverctlConvertIterWindowEarlierRun(t *testing.T) {
	const a, b = crcCollideA, crcCollideB
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{}, NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	for _, g := range []string{a, b} {
		s.Run(t, "dgrpctl", "newgroup", g, "y")
		s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
		s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
	}
	over := cleanDirsOver(t, s, a)
	if o := cleanDirsOver(t, s, b); o != over {
		t.Fatalf("test setup: %s and %s have different over file names: %s and %s", a, b, over, o)
	}
	if err := os.MkdirAll(filepath.Join(home, filepath.Dir(over)), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]hierFile{}
	for i, g := range []string{a, b} {
		o := iterName(t, over, i)
		files[g] = []hierFile{
			{filepath.Join(home, o), overHead(g)},
			{filepath.Join(home, iterDataName(o)), []byte("data of base 0 of " + g)},
		}
		hierWrite(t, files[g])
	}

	if out, err := s.TryRun("doverctl", "-v", "-w", a, "convert", "crc", "hierarchy"); err != nil || !strings.Contains(out, "Converted "+a+"\n") {
		t.Fatalf("test setup: doverctl -v -w %s convert crc hierarchy: %v:\n%s", a, err, out)
	}
	out, err := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
	want := "Cannot convert " + b + ": no over file at iteration 0, but " + iterName(t, over, 1) + " above it names the group"
	if err == nil || !strings.Contains(out, want) || !strings.Contains(out, "Clean skipped: the conversion failed") {
		t.Errorf("doverctl -v convert crc hierarchy clean: %v, want exit 1, %q and the clean skipped", err, want)
	}
	hierCheckKept(t, home, files[b])
	if t.Failed() {
		t.Logf("doverctl -v convert crc hierarchy clean:\n%s", out)
		return
	}

	// as the line says: B's ITER set, and the command again
	if o := dkpRun(t, "", "-w", db, b, "ITER=000001"); strings.Contains(o, "rror") {
		t.Fatalf("dkp -w ITER: %s", o)
	}
	out, err = s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
	if !conversionExitOne(err) || !strings.Contains(out, "Converted "+b+"\n") ||
		!strings.Contains(out, "Skipping "+a+": source over file ") ||
		!strings.Contains(out, "Clean skipped: a nonempty group") || strings.Contains(out, "Scanning group directories") {
		t.Errorf("after the ITER fix: %v, want exit 1, %s converted and clean skipped:\n%s", err, b, out)
	}
	setReaderHash(t, s, "hierarchy")
	for _, g := range []string{a, b} {
		hierOver := cleanDirsOver(t, s, g)
		hierCheckKept(t, home, []hierFile{
			{filepath.Join(home, hierOver), files[g][0].want},
			{filepath.Join(home, filepath.Dir(hierOver), "d.0."+g), files[g][1].want},
		})
	}
}

// TestDoverctlConvertIterGapUnreadable (D-317, #537 L5 follow-up by chatgpt-1): the look-ahead
// above a gap at a group's ITER refused the group only for an over file that names it; a file
// there whose header could not be read (a read error, a short or bad header) was passed, the
// group skipped with no failure, and the clean of `convert ... clean` removed its old-layout
// files. Such a file now refuses the group too.
//
// Input: e2e.test (range 1..300, ITER 0), no file at its crc over name of iteration 0, a 10-byte
// file at the over name of iteration 1 and a data file of base 0 of iteration 1; `doverctl -v
// convert crc hierarchy clean`. Expected: exit 1, "Cannot convert e2e.test: no over file at
// iteration 0, and the owner of <dir>/over.0.<hash>.1 above it cannot be told (10 bytes, shorter than
// a header", "Clean skipped: the conversion failed", both files unchanged. **Fails** on 6136f7cf:
// exit 0, the clean removes both files.
func TestDoverctlConvertIterGapUnreadable(t *testing.T) {
	s, home := overSite(t, nil)
	dir, hash := groupFiles(t, s, "e2e.test")
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []hierFile{
		{filepath.Join(home, dir, "over.0."+hash+".1"), []byte("short over")},
		{filepath.Join(home, dir, "data.0."+hash+".1"), []byte("data of base 0")},
	}
	hierWrite(t, files)

	out, err := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
	want := "Cannot convert e2e.test: no over file at iteration 0, and the owner of " + dir + "/over.0." + hash + ".1 above it cannot be told (10 bytes, shorter than a header"
	if err == nil || !strings.Contains(out, want) || !strings.Contains(out, "Clean skipped: the conversion failed") {
		t.Errorf("doverctl -v convert crc hierarchy clean: %v, want exit 1, %q and the clean skipped:\n%s", err, want, out)
	}
	hierCheckKept(t, home, files)
}

// statEIOSource is an LD_PRELOAD library: stat() of a path that holds $STAT_EIO fails with EIO.
const statEIOSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdlib.h>
#include <string.h>

static int
hit(const char *path)
{
    const char *k = getenv("STAT_EIO");

    return k != NULL && *k != 0 && path != NULL && strstr(path, k) != NULL;
}

int
stat(const char *path, void *st)
{
    static int (*real)(const char *, void *);

    if (hit(path)) {
	errno = EIO;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(const char *, void *))dlsym(RTLD_NEXT, "stat");
    return real(path, st);
}

#ifdef __linux__	/* glibc with _FILE_OFFSET_BITS=64 */
int
stat64(const char *path, void *st)
{
    static int (*real)(const char *, void *);

    if (hit(path)) {
	errno = EIO;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(const char *, void *))dlsym(RTLD_NEXT, "stat64");
    return real(path, st);
}
#endif

#ifdef __NetBSD__	/* <sys/stat.h> renames stat() to __stat50; "stat" is the old ABI */
int
__stat50(const char *path, void *st)
{
    static int (*real)(const char *, void *);

    if (hit(path)) {
	errno = EIO;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(const char *, void *))dlsym(RTLD_NEXT, "__stat50");
    return real(path, st);
}
#endif

#ifdef __GLIBC__	/* glibc before 2.33: stat() calls __xstat() */
int
__xstat(int ver, const char *path, void *st)
{
    static int (*real)(int, const char *, void *);

    if (hit(path)) {
	errno = EIO;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(int, const char *, void *))dlsym(RTLD_NEXT, "__xstat");
    return real(ver, path, st);
}

int
__xstat64(int ver, const char *path, void *st)
{
    static int (*real)(int, const char *, void *);

    if (hit(path)) {
	errno = EIO;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(int, const char *, void *))dlsym(RTLD_NEXT, "__xstat64");
    return real(ver, path, st);
}
#endif
`

// TestDoverctlConvertIterGapStatError (D-317, #537 L5 follow-up by chatgpt-1): the look-ahead
// above a gap at a group's ITER took every stat() error on a candidate over file as "no file";
// only ENOENT and ENOTDIR mean that. Another error (here EIO, from statEIOSource) now refuses the
// group as a counted failure, with the error in the line, so the clean is skipped.
//
// Input: e2e.test (range 1..300, ITER 0), no file at its crc over name of iteration 0, an over
// file (header of e2e.other) and a data file at the names of iteration 1, whose over name gives
// EIO to stat(); `doverctl -v convert crc hierarchy clean`. Expected: exit 1, "Cannot convert
// e2e.test: no over file at iteration 0, and the owner of <dir>/over.0.<hash>.1 above it cannot
// be told (", "Clean skipped: the conversion failed", both files unchanged. **Fails** on
// fdc8dab5: exit 0, the clean removes the files.
func TestDoverctlConvertIterGapStatError(t *testing.T) {
	so := preloadShim(t, "stateio", statEIOSource)
	s, home := overSite(t, nil)
	dir, hash := groupFiles(t, s, "e2e.test")
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	over1 := "over.0." + hash + ".1"
	files := []hierFile{
		{filepath.Join(home, dir, over1), overHead("e2e.other")},
		{filepath.Join(home, dir, "data.0."+hash+".1"), []byte("data of base 0")},
	}
	hierWrite(t, files)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "convert", "crc", "hierarchy", "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "STAT_EIO="+over1)
	b, err := cmd.CombinedOutput()
	out := string(b)
	want := "Cannot convert e2e.test: no over file at iteration 0, and the owner of " + dir + "/" + over1 + " above it cannot be told ("
	if err == nil || !strings.Contains(out, want) || strings.Contains(out, want+"a header") || !strings.Contains(out, "Clean skipped: the conversion failed") {
		t.Errorf("doverctl -v convert crc hierarchy clean with EIO on %s: %v, want exit 1, %q with the stat error and the clean skipped:\n%s", over1, err, want, out)
	}
	hierCheckKept(t, home, files)
}

// doverctlStatEIO runs doverctl with args and statEIOSource (built as so) preloaded: stat() of
// a path that holds key fails with EIO.
func doverctlStatEIO(t *testing.T, s *Site, so, key string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "STAT_EIO="+key)
	b, err := cmd.CombinedOutput()
	return string(b), err
}

// TestDoverctlConvertOverStatError (D-317, #537): convert looked for the group's over file at
// the name of its iteration number with stat() and took every error as "no file": with EIO the
// group was skipped as one with nothing to convert, no failure was counted, and the clean of
// `convert ... clean` removed its old-layout files. Only ENOENT and ENOTDIR mean no file now;
// another error refuses the group as a counted failure, so the clean is skipped.
//
// Input: e2e.test (range 1..300, ITER 2) with its crc over file (header of e2e.test) and data
// file of base 0 at the names of iteration 2, a preloaded stat() (statEIOSource) that gives EIO
// for the over name; `doverctl -v convert crc hierarchy clean`. ITER 2 and not 0: the shim
// matches a part of the path, and the over name of iteration 0 (or 1) is a part of the names of
// the higher iterations (1 to 16, or 10 to 17) that the look-ahead above a gap stats, which
// would refuse the group there. Expected: exit 1, "Cannot convert e2e.test: cannot stat the over
// file <dir>/over.0.<hash>.2 (<EIO text>), nothing moved", "Clean skipped: the conversion
// failed", no "Converted e2e.test", both files unchanged. **Fails** on c9ca7ce6: exit 0, the
// group skipped, the clean runs and removes the files.
func TestDoverctlConvertOverStatError(t *testing.T) {
	so := preloadShim(t, "stateio", statEIOSource)
	s, home := overSite(t, nil)
	db := filepath.Join(s.Dir, "dactive.kp")
	if o := dkpRun(t, "", "-w", db, "e2e.test", "ITER=000002"); strings.Contains(o, "rror") {
		t.Fatalf("dkp -w ITER: %s", o)
	}
	dir, hash := groupFiles(t, s, "e2e.test")
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	over2 := "over.0." + hash + ".2"
	files := []hierFile{
		{filepath.Join(home, dir, over2), overHead("e2e.test")},
		{filepath.Join(home, dir, "data.0."+hash+".2"), []byte("data of base 0")},
	}
	hierWrite(t, files)

	out, err := doverctlStatEIO(t, s, so, over2, "-v", "convert", "crc", "hierarchy", "clean")
	want := "Cannot convert e2e.test: cannot stat the over file " + dir + "/" + over2 + " ("
	if err == nil || !strings.Contains(out, want) || !strings.Contains(out, "Clean skipped: the conversion failed") ||
		strings.Contains(out, "Converted e2e.test") {
		t.Errorf("doverctl -v convert crc hierarchy clean with EIO on %s: %v, want exit 1, %q with the stat error and the clean skipped:\n%s", over2, err, want, out)
	}
	hierCheckKept(t, home, files)
}

// TestDoverctlConvertDataStatError (D-317, #537): convert looked for each plain data file of the
// group with stat() and took every error as "no file": with EIO the block was not moved, the
// group's over file was, "Converted" was printed with no failure counted, and the clean of
// `convert ... clean` removed the data file left at its old-layout name. Only ENOENT and ENOTDIR
// mean no file now; another error refuses the group as a counted failure before the block moves.
//
// Input: e2e.test (range 1..300, ITER 0) with its crc over file (header of e2e.test) and plain
// data file of base 0 data.0.<hash>, a preloaded stat() (statEIOSource) that gives EIO for
// data.0.<hash> (and its .gz name, where no file is); `doverctl -v convert crc hierarchy
// clean`. Expected: exit 1, "Cannot convert e2e.test: cannot stat the data file
// <dir>/data.0.<hash> (<EIO text>), it and the over file <dir>/over.0.<hash> not moved",
// "Clean skipped: the conversion failed", no "Converted e2e.test", both files unchanged at their
// crc names. **Fails** on c9ca7ce6: exit 0, "Converted e2e.test" with only the over file
// moved, the clean removes the data file.
func TestDoverctlConvertDataStatError(t *testing.T) {
	so := preloadShim(t, "stateio", statEIOSource)
	s, home := overSite(t, nil)
	dir, hash := groupFiles(t, s, "e2e.test")
	if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	data := "data.0." + hash
	files := []hierFile{
		{filepath.Join(home, dir, "over.0."+hash), overHead("e2e.test")},
		{filepath.Join(home, dir, data), []byte("data of base 0")},
	}
	hierWrite(t, files)

	out, err := doverctlStatEIO(t, s, so, data, "-v", "convert", "crc", "hierarchy", "clean")
	want := "Cannot convert e2e.test: cannot stat the data file " + dir + "/" + data + " ("
	if err == nil || !strings.Contains(out, want) ||
		!strings.Contains(out, "), it and the over file "+dir+"/over.0."+hash+" not moved") ||
		!strings.Contains(out, "Clean skipped: the conversion failed") || strings.Contains(out, "Converted e2e.test") {
		t.Errorf("doverctl -v convert crc hierarchy clean with EIO on %s: %v, want exit 1, %q with the stat error and the clean skipped:\n%s", data, err, want, out)
	}
	hierCheckKept(t, home, files)
}

// TestDoverctlConvertGzStatError (D-317, #537): as TestDoverctlConvertDataStatError for the .gz
// file of a data block: with EIO from stat() it was taken as no file, the block moved without it
// (the plain file alone, or nothing), the over file moved, and the clean of `convert ... clean`
// removed the .gz file left at its old-layout name. Another error than ENOENT or ENOTDIR now
// refuses the group before the block moves.
//
// Input: e2e.test (range 1..300, ITER 0) with its crc over file (header of e2e.test) and, as
// block 0, data.0.<hash>.gz (case gz) or data.0.<hash> and data.0.<hash>.gz (case plain_gz, the
// block moves whole), a preloaded stat() (statEIOSource) that gives EIO for data.0.<hash>.gz
// only; `doverctl -v convert crc hierarchy clean`. Expected: exit 1, "Cannot convert e2e.test:
// cannot stat the data file <dir>/data.0.<hash>.gz (<EIO text>), it and the over file
// <dir>/over.0.<hash> not moved", "Clean skipped: the conversion failed", no "Converted
// e2e.test", every file unchanged at its crc name, nothing at e2e/d.0.e2e.test. **Fails** on
// c9ca7ce6: exit 0, "Converted e2e.test" (plain_gz: the plain file moved alone), the clean
// removes the .gz file.
func TestDoverctlConvertGzStatError(t *testing.T) {
	so := preloadShim(t, "stateio", statEIOSource)
	for _, tc := range []struct {
		name  string
		plain bool // data.0.<hash> there too
	}{
		{"gz", false},
		{"plain_gz", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, nil)
			dir, hash := groupFiles(t, s, "e2e.test")
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			gz := "data.0." + hash + ".gz"
			files := []hierFile{
				{filepath.Join(home, dir, "over.0."+hash), overHead("e2e.test")},
				{filepath.Join(home, dir, gz), []byte("compressed data of base 0")},
			}
			if tc.plain {
				files = append(files, hierFile{filepath.Join(home, dir, "data.0."+hash), []byte("plain data of base 0")})
			}
			hierWrite(t, files)

			out, err := doverctlStatEIO(t, s, so, gz, "-v", "convert", "crc", "hierarchy", "clean")
			want := "Cannot convert e2e.test: cannot stat the data file " + dir + "/" + gz + " ("
			if err == nil || !strings.Contains(out, want) ||
				!strings.Contains(out, "), it and the over file "+dir+"/over.0."+hash+" not moved") ||
				!strings.Contains(out, "Clean skipped: the conversion failed") || strings.Contains(out, "Converted e2e.test") {
				t.Errorf("doverctl -v convert crc hierarchy clean with EIO on %s: %v, want exit 1, %q with the stat error and the clean skipped:\n%s", gz, err, want, out)
			}
			hierCheckKept(t, home, files)
			if _, err := os.Lstat(filepath.Join(home, "e2e", "d.0.e2e.test")); err == nil {
				t.Errorf("e2e/d.0.e2e.test is there: the block was moved by half")
			}
		})
	}
}

// TestDoverctlConvertGzPairCopies (D-317, #537 check L4): `convert -m` copies both files of a
// block that has a plain and a .gz file, then removes the plain source, then the .gz one. Killed
// while it copied the .gz file, it leaves the complete plain copy at its new name with both
// sources in place; killed between the two removals, both copies at the new names and the .gz
// source. The refusal of the next run said only "another file is at <name>", or (the second
// state) told the admin to move the plain file back, after which the run was refused at the .gz
// name. The refusal now adds a line that names the right fix.
//
// Input: e2e.test with e2e/o.0.e2e.test, hierarchy to crc. Cases: copy_plain (e2e/d.0.e2e.test,
// e2e/d.0.e2e.test.gz and a copy of the plain one at data.0.<hash>); copies_both
// (e2e/d.0.e2e.test.gz, and data.0.<hash> and data.0.<hash>.gz). `doverctl -v convert hierarchy
// crc`: exit 1, "another file is at <dir>/data.0.<hash>" and the line (copy_plain: "... may be a
// copy of e2e/d.0.e2e.test left by a convert -m stopped before it removed it: then remove the
// copy"; copies_both: "... may be the group's own block, copied by a convert -m stopped before it
// removed e2e/d.0.e2e.test.gz: then remove e2e/d.0.e2e.test.gz"); after that is done the same run
// exits 0 with the three files at their crc names. **Fails** on abacbd2e: no line (copy_plain),
// the line says to move the plain file back (copies_both).
func TestDoverctlConvertGzPairCopies(t *testing.T) {
	plain, gz := []byte("plain data of block 0"), []byte("compressed data of block 0")
	for _, tc := range []struct {
		name      string
		srcPlain  bool   // e2e/d.0.e2e.test still there
		dstGz     bool   // data.0.<hash>.gz copied
		hint, fix string // fix: the file to remove, relative to the group home ("" = the plain copy)
	}{
		{"copy_plain", true, false, "may be a copy of e2e/d.0.e2e.test left by a convert -m stopped before it removed it: then remove the copy and run convert again", ""},
		{"copies_both", false, true, "may be the group's own block, copied by a convert -m stopped before it removed e2e/d.0.e2e.test.gz: then remove e2e/d.0.e2e.test.gz and run convert again", "e2e/d.0.e2e.test.gz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, nil)
			dir, hash := groupFiles(t, s, "e2e.test")
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			over := overHead("e2e.test")
			dst := filepath.Join(home, dir, "data.0."+hash)
			files := []hierFile{
				{filepath.Join(home, "e2e", "o.0.e2e.test"), over},
				{filepath.Join(home, "e2e", "d.0.e2e.test.gz"), gz},
				{dst, plain},
			}
			if tc.srcPlain {
				files = append(files, hierFile{filepath.Join(home, "e2e", "d.0.e2e.test"), plain})
			}
			if tc.dstGz {
				files = append(files, hierFile{dst + ".gz", gz})
			}
			hierWrite(t, files)

			out, err := s.TryRun("doverctl", "-v", "convert", "hierarchy", "crc")
			if err == nil || !strings.Contains(out, "another file is at "+dir+"/data.0."+hash+", not replaced") || !strings.Contains(out, tc.hint) {
				t.Errorf("doverctl -v convert hierarchy crc: %v, want exit 1, the refusal and %q", err, tc.hint)
			}
			if t.Failed() {
				t.Logf("doverctl -v convert hierarchy crc:\n%s", out)
				return
			}
			fix := dst
			if tc.fix != "" {
				fix = filepath.Join(home, tc.fix)
			}
			if err := os.Remove(fix); err != nil {
				t.Fatal(err)
			}
			out, err = s.TryRun("doverctl", "-v", "convert", "hierarchy", "crc")
			if err != nil || !strings.Contains(out, "Converted e2e.test\n") {
				t.Errorf("doverctl -v convert hierarchy crc after the fix: %v, want exit 0 and e2e.test converted:\n%s", err, out)
			}
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, dir, "over.0."+hash), over},
				{dst, plain},
				{dst + ".gz", gz},
			})
		})
	}
}

// iterDataName turns an over file name of a crc or md5 layout (iterName) into the name of the
// data file of base 0 of the same iteration: crc <dir>/over.0.<hash>[.<iter>] gives
// <dir>/data.0.<hash>[.<iter>], md5 <dir>/<hash>.<iter>.o.<bits>.0 gives <hash>.<iter>.d.<bits>.0.
func iterDataName(over string) string {
	dir, base := filepath.Split(over)
	if b, ok := strings.CutPrefix(base, "over."); ok {
		return dir + "data." + b
	}
	return dir + strings.Replace(base, ".o.", ".d.", 1)
}

// TestDoverctlConvertRerunOtherGroup (D-317, #537 r4, and #537 r1 F1 of the wave-2 review):
// convert took the group's files in a crc or md5 source at the names of the ITER in dactive.kp.
// After a run that raised a group's ITER for the new layout (a collision there), a second run
// (the first stopped, or refused another group, or used -w) looks for the group's files at the
// old names of the raised ITER, and these can be the files of another group with the same old
// hash: convert moved them to the group's new names (13ead85a), then refused the group with exit
// 1 (d7777a36), though it had nothing left to convert. convert now goes up from ITER past the over
// files whose header names another group, as dreaderd's OpenOverInfo() does: a group with no file
// of its own there is skipped, and its own files above (e.g. left by a dreaderd killed before its
// ITER write, D-319) are converted.
//
// Input: two groups X and Y with one file name hash in the source layout, both with ITER=000001
// in dactive.kp (X's raised by an earlier run, its files moved already) and Y's over file (header
// of Y) and data file of base 0 at the source names of iteration 1; `doverctl -n -v -w X convert
// <src> hierarchy`, then without -n. Cases: crc (crcCollideA, crcCollideB), md5-32:2/256
// (e2e.m0021, e2e.m0015), and crc_own_above: X's over file (header of X) and data file of base 0
// at the names of iteration 2. In the first two cases, check the missing destination first
// (exit 1: no over file of X in either layout), then put X's over file at its hierarchy
// name as a previous run would have done. Expected: exit 0, no "Cannot convert"; without
// X's own source files, no "Converted X" and every file below the group home unchanged.
// With them, "Converted X", -n changes nothing, then X's two files at X's hierarchy
// names and Y's unchanged. In both cases X's ITER
// unchanged. Control: `doverctl -v -w Y convert <src> hierarchy` exits 0 and moves Y's two files
// to Y's hierarchy names. **Fails** on 13ead85a: Y's files moved to X's hierarchy names; **fails**
// on d7777a36: exit 1, "Cannot convert X: the over file <name> names the group Y, nothing moved".
func TestDoverctlConvertRerunOtherGroup(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		x, y      string
		own       bool // X's own files at iteration 2, above Y's
	}{
		{"crc", "crc", crcCollideA, crcCollideB, false},
		{"md5", "md5-32:2/256", md5CollideEmpty1, md5CollidePopulated, false},
		{"crc_own_above", "crc", crcCollideA, crcCollideB, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{tc.x, tc.y},
				Config: map[string]string{"readergrouphash": tc.src}, NoStart: true})
			db := filepath.Join(s.Dir, "dactive.kp")
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			for _, g := range []string{tc.x, tc.y} {
				s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
				s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
				if o := dkpRun(t, "", "-w", db, g, "ITER=000001"); strings.Contains(o, "rror") {
					t.Fatalf("dkp -w ITER: %s", o)
				}
			}
			overX, overY := cleanDirsOver(t, s, tc.x), cleanDirsOver(t, s, tc.y)
			if overX != overY {
				t.Fatalf("test setup: %s and %s have different over file names with %s: %s and %s", tc.x, tc.y, tc.src, overX, overY)
			}
			over1 := iterName(t, overY, 1)
			if err := os.MkdirAll(filepath.Join(home, filepath.Dir(over1)), 0o755); err != nil {
				t.Fatal(err)
			}
			yFiles := []hierFile{
				{filepath.Join(home, over1), overHead(tc.y)},
				{filepath.Join(home, iterDataName(over1)), []byte("data of base 0 of " + tc.y)},
			}
			hierWrite(t, yFiles)
			var xFiles []hierFile
			if tc.own {
				over2 := iterName(t, overY, 2)
				xFiles = []hierFile{
					{filepath.Join(home, over2), overHead(tc.x)},
					{filepath.Join(home, iterDataName(over2)), []byte("data of base 0 of " + tc.x)},
				}
				hierWrite(t, xFiles)
			} else {
				// Y's source file does not establish a source for the selected X.
				original := filesWithBytes(t, home)
				for _, opts := range [][]string{{"-n"}, nil} {
					out, err := s.TryRun("doverctl", append(opts, "-w", tc.x, "convert", tc.src, "hierarchy")...)
					if !conversionExitOne(err) || !strings.Contains(out, "Conversion failed: no selected nonempty group") ||
						!maps.Equal(filesWithBytes(t, home), original) || activeIter(t, db, tc.x) != "000001" {
						t.Fatalf("missing X in both layouts: want exit 1 and no changes, got %v\n%s", err, out)
					}
				}
				setReaderHash(t, s, "hierarchy")
				dst := filepath.Join(home, cleanDirsOver(t, s, tc.x))
				setReaderHash(t, s, tc.src)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				writeOver(t, dst, overHead(tc.x))
			}
			before := filesWithBytes(t, home)

			for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
				a := append(slices.Clone(args), "-w", tc.x, "convert", tc.src, "hierarchy")
				out, err := s.TryRun("doverctl", a...)
				if err != nil {
					t.Errorf("doverctl %v: %v, want exit 0", a, err)
				}
				if strings.Contains(out, "Cannot convert") {
					t.Errorf("doverctl %v refuses a group", a)
				}
				if got := strings.Contains(out, "Converted "+tc.x+"\n"); got != tc.own {
					t.Errorf("doverctl %v: %s reported converted: %v, want %v", a, tc.x, got, tc.own)
				}
				if (!tc.own || args[0] == "-n") && !maps.Equal(filesWithBytes(t, home), before) {
					t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", a, filesWithBytes(t, home), before)
				}
				if got := activeIter(t, db, tc.x); got != "000001" {
					t.Errorf("ITER of %s: %q, want 000001", tc.x, got)
				}
				if t.Failed() {
					t.Logf("doverctl %v:\n%s", a, out)
					return
				}
			}
			if tc.own {
				// X's own files moved to X's hierarchy names, Y's left alone
				setReaderHash(t, s, "hierarchy")
				hierOver := cleanDirsOver(t, s, tc.x)
				hierCheckKept(t, home, append(slices.Clone(yFiles),
					hierFile{filepath.Join(home, hierOver), xFiles[0].want},
					hierFile{filepath.Join(home, filepath.Dir(hierOver), "d.0."+tc.x), xFiles[1].want}))
				return
			}

			// control: the group the files name converts them
			out, err := s.TryRun("doverctl", "-v", "-w", tc.y, "convert", tc.src, "hierarchy")
			if err != nil || !strings.Contains(out, "Converted "+tc.y+"\n") {
				t.Errorf("doverctl -v -w %s convert %s hierarchy: %v, want exit 0 and %s converted:\n%s", tc.y, tc.src, err, tc.y, out)
			}
			setReaderHash(t, s, "hierarchy")
			hierOver := cleanDirsOver(t, s, tc.y)
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, hierOver), yFiles[0].want},
				{filepath.Join(home, filepath.Dir(hierOver), "d.0."+tc.y), yFiles[1].want},
			})
		})
	}
}

// TestDoverctlConvertNeverFedCollision (D-317, #537 r1 F1 of the wave-2 review): a group that
// was never fed has no over file and keeps ITER 0 (dreaderd writes ITER only once the group has
// an over file). With a crc or md5 source whose hash it shares with a fed group of ITER 0, its
// over file name holds the fed group's file: convert refused it ("the over file <name> names the
// group <fed>"), exit 1, with -n in both orders of dactive.kp and without -n when it came first.
// It now goes up from ITER past that file, as dreaderd does, finds no file and skips the group.
//
// Input: the fed group (range 1..300) with its over file (its header) and the data file of base 0
// at the source names of iteration 0, the never-fed group made with dgrpctl newgroup only, in
// both orders in dactive.kp; `doverctl -n -v convert <src> hierarchy`, then without -n. Cases:
// crc (crcCollideA fed, crcCollideB not), md5-32:2/256 (e2e.m0015 fed, e2e.m0021 not). Expected:
// exit 0 in both runs, no "Cannot convert", "Converted <fed>"; -n changes nothing; then the fed
// group's two files at its hierarchy names, nothing left at the source names. **Fails** on
// d7777a36: exit 1, "Cannot convert <never fed>: the over file <name> names the group <fed>,
// nothing moved" (with -n in every case, without -n with the never-fed group first).
func TestDoverctlConvertNeverFedCollision(t *testing.T) {
	for _, tc := range []struct {
		name, src  string
		fed, never string
		neverFirst bool
	}{
		{"crc_never_fed_first", "crc", crcCollideA, crcCollideB, true},
		{"crc_fed_first", "crc", crcCollideA, crcCollideB, false},
		{"md5_never_fed_first", "md5-32:2/256", md5CollidePopulated, md5CollideEmpty1, true},
		{"md5_fed_first", "md5-32:2/256", md5CollidePopulated, md5CollideEmpty1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{},
				Config: map[string]string{"readergrouphash": tc.src}, NoStart: true})
			db := filepath.Join(s.Dir, "dactive.kp")
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			newFed := func() {
				s.Run(t, "dgrpctl", "newgroup", tc.fed, "y")
				s.Run(t, "dgrpctl", "adjust", tc.fed, "NB", "=1")
				s.Run(t, "dgrpctl", "adjust", tc.fed, "NE", "=300")
			}
			if tc.neverFirst {
				s.Run(t, "dgrpctl", "newgroup", tc.never, "y")
				newFed()
			} else {
				newFed()
				s.Run(t, "dgrpctl", "newgroup", tc.never, "y")
			}
			if order := activeOrder(t, db); len(order) != 2 || (order[0] == tc.never) != tc.neverFirst {
				t.Fatalf("test setup: records in dactive.kp: %q, never-fed group first: %v", order, tc.neverFirst)
			}
			over := cleanDirsOver(t, s, tc.fed)
			if o := cleanDirsOver(t, s, tc.never); o != over {
				t.Fatalf("test setup: %s and %s have different over file names with %s: %s and %s", tc.fed, tc.never, tc.src, over, o)
			}
			if err := os.MkdirAll(filepath.Join(home, filepath.Dir(over)), 0o755); err != nil {
				t.Fatal(err)
			}
			src := []hierFile{
				{filepath.Join(home, over), overHead(tc.fed)},
				{filepath.Join(home, iterDataName(over)), []byte("data of base 0 of " + tc.fed)},
			}
			hierWrite(t, src)
			before := filesWithBytes(t, home)

			for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
				a := append(slices.Clone(args), "convert", tc.src, "hierarchy")
				out, err := s.TryRun("doverctl", a...)
				if err != nil || strings.Contains(out, "Cannot convert") || !strings.Contains(out, "Converted "+tc.fed+"\n") {
					t.Errorf("doverctl %v: %v, want exit 0, no refusal, %s converted", a, err, tc.fed)
				}
				if args[0] == "-n" && !maps.Equal(filesWithBytes(t, home), before) {
					t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", a, filesWithBytes(t, home), before)
				}
				if t.Failed() {
					t.Logf("doverctl %v:\n%s", a, out)
					return
				}
			}
			setReaderHash(t, s, "hierarchy")
			hierOver := cleanDirsOver(t, s, tc.fed)
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, hierOver), src[0].want},
				{filepath.Join(home, filepath.Dir(hierOver), "d.0."+tc.fed), src[1].want},
			})
			for _, f := range src {
				if _, err := os.Lstat(f.path); err == nil {
					t.Errorf("%s is still at its source name", strings.TrimPrefix(f.path, home+"/"))
				}
			}
		})
	}
}

// treeState returns the files below dir (filesBelow) with their mode, size and, where they can
// be read, their bytes: the state of a tree that holds a file of mode 000.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, f := range filesBelow(t, dir) {
		fi, err := os.Lstat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		v := fmt.Sprintf("%v %d", fi.Mode(), fi.Size())
		if b, err := os.ReadFile(filepath.Join(dir, f)); err == nil {
			v += " " + string(b)
		}
		m[f] = v
	}
	return m
}

// TestDoverctlConvertUnreadableSource (D-317, #537 r5): the check of the source over file's
// header (TestDoverctlConvertRerunOtherGroup) moved the file when the header could not be read:
// a file the converting user cannot open, a file shorter than a header, a header of an unknown
// version or byte order were taken as a header without a name (version 1), and the files of
// another group at the group's old names went to the group's new names. Nothing tells whose such
// a file is, so it is not moved.
//
// Input: as in TestDoverctlConvertRerunOtherGroup (crc case): crcCollideA (X) and crcCollideB
// (Y), both ITER=000001, a data file of base 0 and an over file at the crc names of iteration 1;
// `doverctl -n -v -w X convert crc hierarchy`, then without -n. Cases: mode_000 (Y's over file,
// mode 000; skipped as root, who can read it), short (10 bytes), unknown_version (Y's header
// with version 5). Expected, both runs: exit 1, "Cannot convert X: cannot read the over file
// <name> (...), nothing moved", no "Converted X", every file below the group home as it was
// (mode, size, bytes), X's ITER 000001. Control version1: a header of version 1 (no group name)
// is moved as before: exit 0, "Converted X", both files at X's hierarchy names. The same for an
// empty over file and one of zero bytes (#537 r1 F5 of the wave-2 review: the state an
// interrupted dreaderd set-up leaves, which dreaderd sets up again; no overview in it).
// **Fails** on 08e6dbb5: the three cases exit 0 and the files move to X's hierarchy names;
// **fails** on d7777a36: empty and zero_filled exit 1 ("cannot read the over file").
func TestDoverctlConvertUnreadableSource(t *testing.T) {
	const x, y = crcCollideA, crcCollideB
	header := func(version uint32) []byte {
		b := overHead(y)
		binary.NativeEndian.PutUint32(b[0:], version)
		return b
	}
	for _, tc := range []struct {
		name  string
		over  []byte
		mode  os.FileMode
		moved bool // the control: a header of version 1 is moved as before
	}{
		{"mode_000", overHead(y), 0, false},
		{"short", []byte("short over"), 0o644, false},
		{"unknown_version", header(5), 0o644, false},
		{"version1", header(1), 0o644, true},
		{"empty", []byte{}, 0o644, true},
		{"zero_filled", make([]byte, 16+256+4+32*10), 0o644, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0 && os.Geteuid() == 0 {
				t.Skip("root can read a file of mode 000")
			}
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{x, y}, NoStart: true})
			db := filepath.Join(s.Dir, "dactive.kp")
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			for _, g := range []string{x, y} {
				s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
				s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
				if o := dkpRun(t, "", "-w", db, g, "ITER=000001"); strings.Contains(o, "rror") {
					t.Fatalf("dkp -w ITER: %s", o)
				}
			}
			dir, hash := groupFiles(t, s, x)
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			over1 := dir + "/over.0." + hash + ".1"
			data := []byte("data of base 0")
			writeOver(t, filepath.Join(home, over1), tc.over)
			writeOver(t, filepath.Join(home, dir, "data.0."+hash+".1"), data)
			if err := os.Chmod(filepath.Join(home, over1), tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(home, over1), 0o644) })
			before := treeState(t, home)

			for _, args := range [][]string{{"-n", "-v"}, {"-v"}} {
				a := append(slices.Clone(args), "-w", x, "convert", "crc", "hierarchy")
				out, err := s.TryRun("doverctl", a...)
				if tc.moved {
					if err != nil || !strings.Contains(out, "Converted "+x+"\n") {
						t.Errorf("doverctl %v: %v, want exit 0 and %s converted", a, err, x)
					}
				} else {
					if err == nil {
						t.Errorf("doverctl %v exits 0", a)
					}
					if want := fmt.Sprintf("Cannot convert %s: cannot read the over file %s (", x, over1); !strings.Contains(out, want) {
						t.Errorf("doverctl %v: no %q", a, want)
					}
					if strings.Contains(out, "Converted "+x) {
						t.Errorf("doverctl %v: %s is reported converted", a, x)
					}
				}
				if (!tc.moved || args[0] == "-n") && !maps.Equal(treeState(t, home), before) {
					t.Errorf("doverctl %v changed the files below the group home:\n%q\nbefore:\n%q", a, treeState(t, home), before)
				}
				if got := activeIter(t, db, x); got != "000001" {
					t.Errorf("ITER of %s: %q, want 000001", x, got)
				}
				if t.Failed() {
					t.Logf("doverctl %v:\n%s", a, out)
					return
				}
			}
			if tc.moved {
				setReaderHash(t, s, "hierarchy")
				hierOver := cleanDirsOver(t, s, x)
				hierCheckKept(t, home, []hierFile{
					{filepath.Join(home, hierOver), tc.over},
					{filepath.Join(home, filepath.Dir(hierOver), "d.0."+x), data},
				})
			}
		})
	}
}

// TestDoverctlConvertReadOnlySource (D-317, #537 r6; pre-existing on main 40d63ede): convert
// took the number of articles per data file (the header's oh_DataEntries) with getDataEntries(),
// which opened the over file O_RDWR and took 256 when that failed. For a read-only over file
// (mode 0444 in a writable directory, convert run as a user who is not root) whose header says
// 64, convert looked only at the blocks of a 256-article layout: of the blocks 0 and 64 of the
// range 1..128 it moved block 0 and the over file, reported the group converted, and left block
// 64 at its old name, where the clean of the same command removed it. The header is now read
// O_RDONLY, once, and gives the block size.
//
// Input: e2e.test with NB=1 NE=128, the crc files over.0.<hash> (header of e2e.test with 64
// data entries), data.0.<hash> and data.64.<hash>; `doverctl -v convert crc hierarchy clean`.
// Cases: readonly (the over file mode 0444; skipped as root, who can open it for writing) and
// writable (0644, the control, which passes on 71678eef too). Expected: exit 0, "Converted
// e2e.test", no "Clean skipped", e2e/o.0.e2e.test, e2e/d.0.e2e.test and e2e/d.64.e2e.test with
// their bytes, nothing left at the crc names. **Fails** on 71678eef (readonly): data.64.<hash>
// is not moved and clean removes it, d.64.e2e.test is missing, exit 0.
func TestDoverctlConvertReadOnlySource(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"readonly", 0o444},
		{"writable", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0o444 && os.Geteuid() == 0 {
				t.Skip("root can open a file of mode 0444 for writing")
			}
			s, home := overSite(t, nil)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=128")
			dir, hash := groupFiles(t, s, "e2e.test")
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			over := overHead("e2e.test")
			binary.NativeEndian.PutUint32(over[16+256:], 64)
			src := []hierFile{
				{filepath.Join(home, dir, "over.0."+hash), over},
				{filepath.Join(home, dir, "data.0."+hash), []byte("data of base 0")},
				{filepath.Join(home, dir, "data.64."+hash), []byte("data of base 64")},
			}
			hierWrite(t, src)
			if err := os.Chmod(src[0].path, tc.mode); err != nil {
				t.Fatal(err)
			}

			out, err := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy", "clean")
			if err != nil || !strings.Contains(out, "Converted e2e.test\n") || strings.Contains(out, "Clean skipped") {
				t.Errorf("doverctl -v convert crc hierarchy clean: %v, want exit 0, e2e.test converted, clean run", err)
			}
			hierCheckKept(t, home, []hierFile{
				{filepath.Join(home, "e2e", "o.0.e2e.test"), src[0].want},
				{filepath.Join(home, "e2e", "d.0.e2e.test"), src[1].want},
				{filepath.Join(home, "e2e", "d.64.e2e.test"), src[2].want},
			})
			for _, f := range src {
				if _, err := os.Lstat(f.path); err == nil {
					t.Errorf("%s is still at its crc name", strings.TrimPrefix(f.path, home+"/"))
				}
			}
			if t.Failed() {
				t.Logf("doverctl -v convert crc hierarchy clean:\n%s", out)
			}
		})
	}
}
