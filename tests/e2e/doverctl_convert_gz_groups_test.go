package e2e

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// D-407, D-408: with plain `hierarchy` FindGroupDir() (lib/hash.c) leaves a one-character component
// out of the directory, so a group X whose last component has one character and the group X.gz
// have their files in one directory (e2e.x and e2e.x.gz in e2e/, x and x.gz at the top of the group
// home), and "d.<n>.X.gz" is X's compressed data name and X.gz's plain data file at once (D-325).
// `doverctl convert hierarchy crc` took that file for X's compressed block, so when the active file
// listed X before X.gz it moved X.gz's data away with X, and X.gz had no overview afterwards.

// gzgGroups are the groups of the D-407 tests: two pairs X, X.gz and a control, with the directory
// of their files below the group home in plain hierarchy and in hierarchy-full ("" for the top).
var gzgGroups = []struct{ name, hier, full string }{
	{"e2e.test", "e2e", "e2e"},
	{"e2e.x", "e2e", "e2e"},
	{"e2e.x.gz", "e2e", "e2e/x"},
	{"x", "", ""},
	{"x.gz", "", "x"},
}

// gzgPairs maps each X of gzgGroups to its X.gz.
var gzgPairs = map[string]string{"e2e.x": "e2e.x.gz", "x": "x.gz"}

// gzgOrder is the order of the groups in dactive.kp: each X before its X.gz, or after it.
func gzgOrder(xFirst bool) []string {
	if xFirst {
		return []string{"e2e.test", "e2e.x", "x", "e2e.x.gz", "x.gz"}
	}
	return []string{"e2e.test", "e2e.x.gz", "x.gz", "e2e.x", "x"}
}

// gzgActive returns the groups of the site's dactive.kp in the order of their records, and the
// fields of each ("+<sort>.<mod>:<group> NB=... NE=...", lib/kpdb.c).
func gzgActive(t *testing.T, s *Site) ([]string, map[string]map[string]string) {
	t.Helper()
	var order []string
	fields := map[string]map[string]string{}
	for _, l := range strings.Split(s.ReadFile(t, "dactive.kp"), "\n") {
		i := strings.IndexByte(l, ':')
		if !strings.HasPrefix(l, "+") || i < 0 {
			continue
		}
		f := strings.Fields(l[i+1:])
		if len(f) == 0 {
			continue
		}
		order = append(order, f[0])
		fields[f[0]] = map[string]string{}
		for _, kv := range f[1:] {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[f[0]][k] = v
			}
		}
	}
	return order, fields
}

// gzgSetOrder puts the records of dactive.kp in the order given: KPDBWrite() marks a record whose
// size changes as deleted and appends the new one, so NB is written again with one more leading
// zero (the same number) for each group in turn.
func gzgSetOrder(t *testing.T, s *Site, order []string) {
	t.Helper()
	db := filepath.Join(s.Dir, "dactive.kp")
	_, fields := gzgActive(t, s)
	for _, g := range order {
		nb := fields[g]["NB"]
		if nb == "" {
			t.Fatalf("dactive.kp: no NB for %s", g)
		}
		s.Run(t, "dkp", "-w", db, g, "NB=0"+nb)
	}
	if got, _ := gzgActive(t, s); !slices.Equal(got, order) {
		t.Fatalf("dactive.kp order %q, want %q", got, order)
	}
}

// newGzgSite is a reader site with the gzgGroups (readergrouphash layout, dexpire.ctl "*:x30:e4"),
// fed with hfxArts articles crossposted to all of them (data files of the bases 0, 4, 8, 12) and
// stopped; dgrpctl listgrouphashfile must give each group its directory of gzgGroups.
func newGzgSite(t *testing.T, layout string) *hfxSite {
	t.Helper()
	var groups []string
	want := map[string]string{}
	for _, g := range gzgGroups {
		groups = append(groups, g.name)
		d := g.hier
		if layout == "hierarchy-full" {
			d = g.full
		}
		want[g.name] = filepath.Join(d, "o.0."+g.name)
	}
	return newHfxSiteOf(t, layout, "*:x30:e4\n", groups, want)
}

// gzgConvert runs `doverctl -v convert <layout> crc`; ok says whether it must exit 0.
func gzgConvert(t *testing.T, h *hfxSite, ok bool) string {
	t.Helper()
	out, err := h.s.TryRun("doverctl", "-v", "convert", h.layout, "crc")
	if ok && err != nil {
		t.Errorf("doverctl -v convert %s crc: %v", h.layout, err)
	} else if !ok && err == nil {
		t.Errorf("doverctl -v convert %s crc exits 0", h.layout)
	}
	return out
}

// gzgCrcFiles checks that every file below the group home is a crc over or data file (in a
// directory of two hex digits) or one of left (paths below the group home, left in the old layout)
// and that there are want files, gz of them with a .gz name (a compressed data block).
func gzgCrcFiles(t *testing.T, h *hfxSite, want, gz int, left ...string) {
	t.Helper()
	re := regexp.MustCompile(`^[0-9a-f]{2}/(over|data)\.[0-9]+\.[0-9a-f]{8}\.[0-9a-f]{8}(\.[0-9]+)?(\.gz)?$`)
	files := filesBelow(t, h.home)
	n := 0
	for _, f := range files {
		if slices.Contains(left, f) {
			continue
		}
		if !re.MatchString(f) {
			t.Errorf("after the conversion: %s is no crc over or data file", f)
		}
		if strings.HasSuffix(f, ".gz") {
			n++
		}
	}
	if len(files) != want || n != gz {
		t.Errorf("after the conversion: %d files below the group home, %d .gz, want %d and %d: %q", len(files), n, want, gz, files)
	}
}

// gzgSwitch sets readergrouphash to crc and starts dreaderd again.
func gzgSwitch(t *testing.T, h *hfxSite) {
	t.Helper()
	gpSetHash(t, h, h.layout, "crc")
	restartReader(t, h.s)
}

// gzgOverPart checks GROUP g ("211 <n> <nb> 12") and that OVER first-last gives the lines of those
// articles from before the conversion.
func gzgOverPart(t *testing.T, h *hfxSite, when, g string, nb, first, last int) {
	t.Helper()
	line, over := h.overAfter(t, g, first, last)
	if want := fmt.Sprintf("211 %d %d %d ", hfxArts-nb+1, nb, hfxArts); !strings.HasPrefix(line, want) {
		t.Errorf("%s: GROUP %s: %q, want %q", when, g, line, want)
		return
	}
	if want := h.before[g][first-1 : last]; !slices.Equal(over, want) {
		t.Errorf("%s: OVER %d-%d of %s:\n got %q\nwant %q", when, first, last, g, over, want)
	}
}

// gzgLine is what doverctl -v prints for a group X whose .gz data file names are those of X.gz.
func gzgLine(x string) string {
	return x + ": its .gz data file names are the plain data files of the group " + gzgPairs[x] + " (D-325)\n"
}

// gzgGzip is b compressed with gzip.
func gzgGzip(b []byte) []byte {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	w.Write(b)
	w.Close()
	return z.Bytes()
}

// TestDoverctlConvertHierGzGroups (D-407): `doverctl convert hierarchy crc` with the groups X and
// X.gz of a pair (e2e.x and e2e.x.gz, x and x.gz) moves "d.<n>.X.gz" with X.gz as its plain data,
// and with X as its compressed data only when X alone reads it, judged from both groups' ranges, so
// that the result does not depend on the order of the active file.
//
// Input: newGzgSite (12 articles crossposted to e2e.test, e2e.x, e2e.x.gz, x and x.gz, data files
// of the bases 0, 4, 8, 12 for each), the records of dactive.kp put in the order of the subtest
// (x_first: e2e.x before e2e.x.gz and x before x.gz; gz_first: the other way), then `doverctl -v
// convert <layout> crc`, readergrouphash set to crc and dreaderd started. Subtests:
//   - hierarchy/x_first, hierarchy/gz_first: exit 0, "Converted <group>" for all five, the -v line
//     "<X>: its .gz data file names are the plain data files of the group <X.gz> (D-325)" for e2e.x
//     and x; below the group home only the 25 crc files (5 per group, no .gz name); GROUP "211 12 1
//     12" and OVER 1-12 of every group as before. **Fails** on main 44a374d3 with x_first: e2e.x and
//     x move the four "d.<n>.X.gz" files as their compressed data (data.<n>.<hash>.gz in crc), OVER
//     1-12 of e2e.x.gz and x.gz differs; gz_first fails there only for the -v line.
//   - hierarchy-full/x_first (control: X.gz in X/, the names never meet): the same, without the
//     D-325 line. Passes on main too.
//   - hierarchy/gzip_block/{x_first,gz_first}: X's plain data file of base 4 replaced by its gzip at
//     "d.4.X.gz" (X.gz's plain data name, in the range of both; as a dexpireover -z from before D-318
//     left it, X.gz has lost that block): the file can be X's compressed data and X.gz's plain data.
//     Expected: exit 1, for each of the four pair groups "Cannot convert <group>: <d.4.X.gz> is the
//     plain data file of the group <X.gz> and the compressed data of <X> for a block of the articles
//     of both, <X> has no plain data file <d.4.X> for it (D-325), and the file holds gzip data: whose
//     it is cannot be told, nothing moved" with the hint to decompress it, "Converted e2e.test", the
//     files of the pair groups unchanged; after doing what the hint says (decompress to d.4.X, remove
//     d.4.X.gz) a second run exits 0 and converts them, and after the switch OVER 1-12 of e2e.test,
//     e2e.x and x is as before, OVER 1-3 and 8-12 of e2e.x.gz and x.gz too. **Fails** on main: no
//     refusal, the gzip moves with X.
//   - hierarchy/gzip_old/{x_first,gz_first} (go-while's #568 review, F3): X.gz's first article
//     number set to 8 (NB=8, its block 4 removed), X's plain data file of base 0 replaced by its gzip
//     at "d.0.X.gz": a block of X's range only, so X alone reads it. Expected: exit 0, no refusal,
//     all five converted, "-v" "<d.0.X.gz>: compressed data of <X>, in no block of the articles of
//     <X.gz> (D-325), moved with <X>", 21 crc files with 2 .gz (X's block 0); after the switch OVER
//     1-12 of e2e.x and x as before (block 0 read from the gzip), GROUP "211 5 8 12" and OVER 8-12 of
//     e2e.x.gz and x.gz. **Fails** on #568 at 85d6ec27 (each group's own range: X refused, X.gz
//     converted) and on main with x_first (X moves X.gz's blocks 8 and 12 as its .gz).
//   - hierarchy/no_plain/{x_first,gz_first}: X's plain data file of base 4 removed, "d.4.X.gz" is
//     X.gz's plain data (no gzip): no refusal, exit 0, 23 crc files, OVER 1-12 of e2e.x.gz and x.gz
//     as before, OVER 1-3 and 8-12 of e2e.x and x. **Fails** on main with x_first (X moves X.gz's
//     data of base 4: OVER 4-7 of e2e.x.gz and x.gz missing), and with a refusal whenever X has no
//     plain data file of the block (the gzip check left out).
//   - hierarchy/dual_old/{x_first,gz_first} (#568 r2, first finding): as gzip_old, but X keeps its
//     plain data file of base 0 beside the gzip: exit 0, the gzip moved with X as its second copy
//     (the -v line above), 23 crc files with 2 .gz, nothing left in the old layout. **Fails** on
//     23cc79f7: X moves only its plain file, and d.0.X.gz stays in the old layout, unreported.
//   - hierarchy/stale_old/{x_first,gz_first} (the same finding): X.gz NB=8, "d.0.X.gz" left as
//     X.gz's old plain data (no gzip), X keeps its plain file: exit 0, both converted, the file stays
//     in the old layout, unchanged, and is named: "<d.0.X.gz>: not moved, it stays in the old
//     layout: neither <X> nor <X.gz> reads it (<X.gz> has no article in that block) (D-325); check
//     it before you remove the old directories or run clean". **Fails** on 23cc79f7: no such line.
func TestDoverctlConvertHierGzGroups(t *testing.T) {
	for _, tc := range []struct {
		layout, setup string
		xFirst        bool
	}{
		{"hierarchy", "", true},
		{"hierarchy", "", false},
		{"hierarchy-full", "", true},
		{"hierarchy", "gzip_block", true},
		{"hierarchy", "gzip_block", false},
		{"hierarchy", "gzip_old", true},
		{"hierarchy", "gzip_old", false},
		{"hierarchy", "no_plain", true},
		{"hierarchy", "no_plain", false},
		{"hierarchy", "dual_old", true},
		{"hierarchy", "dual_old", false},
		{"hierarchy", "stale_old", true},
		{"hierarchy", "stale_old", false},
	} {
		name := tc.layout
		if tc.setup != "" {
			name += "/" + tc.setup
		}
		if tc.xFirst {
			name += "/x_first"
		} else {
			name += "/gz_first"
		}
		t.Run(name, func(t *testing.T) {
			h := newGzgSite(t, tc.layout)
			files := 5 * len(gzgGroups)
			base := 4 // the block of X that the setup changes
			old := tc.setup == "gzip_old" || tc.setup == "dual_old" || tc.setup == "stale_old"
			if old {
				base = 0
			}
			plain := map[string][]byte{} // X -> its plain data file of that block, removed
			var left []string            // files that stay in the old layout (stale_old)
			for x, xgz := range gzgPairs {
				if tc.setup == "" {
					continue
				}
				p := h.dataOf(x, base)
				if tc.layout != "hierarchy" || p+".gz" != h.dataOf(xgz, base) {
					t.Fatalf("test setup: %s.gz is not the data file %s of %s", h.rel(p), h.rel(h.dataOf(xgz, base)), xgz)
				}
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				switch tc.setup {
				case "gzip_block", "gzip_old":
					writeOver(t, p+".gz", gzgGzip(b))
				case "dual_old": // X keeps its plain file, and a compressed copy of it
					writeOver(t, p+".gz", gzgGzip(b))
				case "stale_old": // d.0.X.gz stays X.gz's old plain data, of no article of it now
					left = append(left, h.rel(p+".gz"))
				}
				if tc.setup != "dual_old" && tc.setup != "stale_old" {
					plain[x] = b
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
					files--
				}
				if old {
					// X.gz keeps the articles 8-12: its block 4 is gone, its block 0 is X's
					// gzip (gzip_old, dual_old) or its own old plain data (stale_old)
					h.s.Run(t, "dgrpctl", "adjust", xgz, "NB", "=8")
					if err := os.Remove(h.dataOf(xgz, 4)); err != nil {
						t.Fatal(err)
					}
				}
			}
			snapLeft := map[string][]byte{}
			for _, f := range left {
				snapLeft[f] = hfxSnapshot(t, []string{filepath.Join(h.home, f)})[filepath.Join(h.home, f)]
			}
			gzgSetOrder(t, h.s, gzgOrder(tc.xFirst))

			switch tc.setup {
			case "", "no_plain", "gzip_old", "dual_old", "stale_old":
				out := gzgConvert(t, h, true)
				if strings.Contains(out, "Cannot") {
					t.Errorf("doverctl reports a failure")
				}
				for _, g := range h.groups {
					if !strings.Contains(out, "Converted "+g+"\n") {
						t.Errorf("no \"Converted %s\"", g)
					}
				}
				for x, xgz := range gzgPairs {
					if said := strings.Contains(out, gzgLine(x)); said != (tc.layout == "hierarchy") {
						t.Errorf("D-325 line for %s printed %v, want %v", x, said, !said)
					}
					s0 := h.rel(h.dataOf(x, 0) + ".gz")
					moved := s0 + ": compressed data of " + x + ", in no block of the articles of " + xgz + " (D-325), moved with " + x + "\n"
					if said := strings.Contains(out, moved); said != (tc.setup == "gzip_old" || tc.setup == "dual_old") {
						t.Errorf("line %q printed %v", moved, said)
					}
					stays := s0 + ": not moved, it stays in the old layout: neither " + x + " nor " + xgz + " reads it (" + xgz +
						" has no article in that block) (D-325); check it before you remove the old directories or run clean\n"
					if said := strings.Contains(out, stays); said != (tc.setup == "stale_old") {
						t.Errorf("line %q printed %v", stays, said)
					}
				}
				gz := 0
				switch tc.setup {
				case "gzip_old":
					// e2e.test 5; X its over file and blocks 0 (.gz), 4, 8, 12; X.gz 8 and 12
					files, gz = 5+8*len(gzgPairs), len(gzgPairs)
				case "dual_old":
					// X also block 0 plain
					files, gz = 5+9*len(gzgPairs), len(gzgPairs)
				case "stale_old":
					// as gzip_old with X's block 0 plain, and X.gz's old d.0.X.gz left
					files = 5 + 8*len(gzgPairs) + len(left)
				}
				gzgCrcFiles(t, h, files, gz, left...)
				for f, b := range snapLeft {
					if got, err := os.ReadFile(filepath.Join(h.home, f)); err != nil || !bytes.Equal(got, b) {
						t.Errorf("%s, left in the old layout, gone or changed: %v", f, err)
					}
				}
				if t.Failed() {
					t.Logf("doverctl -v convert %s crc:\n%s", tc.layout, out)
				}
				gzgSwitch(t, h)
				for _, g := range h.groups {
					_, isX := plain[g]
					switch {
					case tc.setup == "no_plain" && isX:
						gzgOverPart(t, h, "after the conversion", g, 1, 1, 3)
						gzgOverPart(t, h, "after the conversion", g, 1, 8, hfxArts)
					case old && strings.HasSuffix(g, ".gz"):
						gzgOverPart(t, h, "after the conversion", g, 8, 8, hfxArts)
					default:
						h.checkOver(t, "after the conversion", g, 1)
					}
				}

			case "gzip_block":
				var pairFiles []string
				for x, xgz := range gzgPairs {
					for _, g := range []string{x, xgz} {
						pairFiles = append(pairFiles, h.over(g))
						for _, f := range h.data(g) {
							if hfxExists(f) {
								pairFiles = append(pairFiles, f)
							}
						}
					}
				}
				snap := hfxSnapshot(t, pairFiles)

				out := gzgConvert(t, h, false)
				for x, xgz := range gzgPairs {
					z := h.rel(h.dataOf(x, 4) + ".gz")
					p := h.rel(h.dataOf(x, 4))
					for _, g := range []string{x, xgz} {
						want := "Cannot convert " + g + ": " + z + " is the plain data file of the group " + xgz +
							" and the compressed data of " + x + " for a block of the articles of both, " + x +
							" has no plain data file " + p + " for it (D-325), and the file holds gzip data: whose it is cannot be told, nothing moved\n" +
							"  if it is the compressed data of " + x + ", decompress it to " + p +
							" and remove it, then run convert again\n"
						if !strings.Contains(out, want) {
							t.Errorf("no refusal of %s: %q", g, want)
						}
						if strings.Contains(out, "Converted "+g+"\n") {
							t.Errorf("%s converted", g)
						}
					}
				}
				if !strings.Contains(out, "Converted e2e.test\n") {
					t.Errorf("e2e.test not converted")
				}
				h.checkKept(t, "after the refusal", snap)
				if t.Failed() {
					t.Logf("doverctl -v convert %s crc:\n%s", tc.layout, out)
				}

				// what the hint says: the gzip is X's block, decompressed to d.4.X
				for x, b := range plain {
					writeOver(t, h.dataOf(x, 4), b)
					if err := os.Remove(h.dataOf(x, 4) + ".gz"); err != nil {
						t.Fatal(err)
					}
				}
				out = gzgConvert(t, h, true)
				for x, xgz := range gzgPairs { // e2e.test moved in the first run
					for _, g := range []string{x, xgz} {
						if !strings.Contains(out, "Converted "+g+"\n") {
							t.Errorf("second run: no \"Converted %s\"", g)
						}
					}
				}
				gzgCrcFiles(t, h, 5*len(gzgGroups)-len(gzgPairs), 0)
				if t.Failed() {
					t.Logf("second doverctl -v convert %s crc:\n%s", tc.layout, out)
				}
				gzgSwitch(t, h)
				for _, g := range h.groups {
					if strings.HasSuffix(g, ".gz") {
						gzgOverPart(t, h, "after the conversion", g, 1, 1, 3)
						gzgOverPart(t, h, "after the conversion", g, 1, 8, hfxArts)
					} else {
						h.checkOver(t, "after the conversion", g, 1)
					}
				}
			}
		})
	}
}

// TestDoverctlConvertHierGzGroupsHint (D-408): `doverctl convert crc hierarchy` with e2e.x and
// e2e.x.gz, whose names of base 0 meet in plain hierarchy: e2e/d.0.e2e.x.gz is e2e.x's compressed
// data name and e2e.x.gz's plain data file (D-325). A compressed block of e2e.x cannot be moved
// there, so e2e.x is refused, in either order, also with -n; before, the group listed second was
// refused, and the hint called the file at that name a copy left by a stopped `convert -m` to
// remove, which would remove the other group's data. When e2e.x's block is plain, its .gz name is
// only e2e.x.gz's plain data file, as always in that layout: no refusal. A file already at
// e2e.x.gz's new name gets a hint that says only what is shown (go-while's #568 review, F1, F2).
//
// Input: a crc site, e2e.x and e2e.x.gz (range 1..10) in the order of the subtest, each with its
// over file; e2e.x.gz with data.0.<hash> ("data of e2e.x.gz", or as the case says), e2e.x with
// data.0.<hash> ("data of e2e.x") or as the case says; `doverctl -v convert crc hierarchy`. Cases,
// each in both orders:
//   - gz_block: e2e.x has only data.0.<hash>.gz (gzip of its data). `-n` first: exit 1 with the
//     refusal below and nothing moved; then for real: exit 1, e2e.x.gz converted, "Cannot convert
//     e2e.x: its data block <crc>.gz is compressed, and in plain hierarchy its compressed data name
//     e2e/d.0.e2e.x.gz is the plain data file name of the group e2e.x.gz (D-325), nothing moved" and
//     "  keep the block plain: decompress <crc>.gz to <crc> and remove <crc>.gz, then run convert
//     again"; after doing so a second run converts e2e.x. **Fails** on main 44a374d3: `-n` exits 0
//     (nothing reserves the name), the real run refuses the group listed second with "may be a copy
//     of ... remove the copy"; on 85d6ec27 x_first moves e2e.x's .gz to e2e/d.0.e2e.x.gz.
//   - dual: e2e.x has data.0.<hash> and data.0.<hash>.gz holding other data: e2e.x refused, the hint
//     "the block has two files, <crc> and <crc>.gz, both of e2e.x, and dreaderd reads <crc>: they
//     may differ, so compare them (...); then move <crc>.gz out of the group home (keep it if they
//     differ) and run convert again", no "decompress"; e2e.x's files unchanged; after moving the
//     .gz away a second run converts e2e.x with its plain data. **Fails** on 85d6ec27 with x_first:
//     e2e.x moves both, and e2e.x.gz's hint says to decompress onto e2e/d.0.e2e.x.
//   - plain: both plain: exit 0, both converted. **Fails** on main with gz_first: "Cannot convert
//     e2e.x: another file is at e2e/d.0.e2e.x.gz".
//   - copy: e2e/d.0.e2e.x.gz already holds a copy of e2e.x.gz's data.0.<hash> (a convert -m stopped
//     before it removed the source), e2e.x plain: e2e.x converted, e2e.x.gz refused with "  e2e/d.0.
//     e2e.x.gz is a copy of <crc> (the same bytes), left by a convert -m stopped before it removed
//     <crc>: remove the copy e2e/d.0.e2e.x.gz and run convert again"; after that a second run
//     converts it. **Fails** on main (gz_first: e2e.x refused too) and on 85d6ec27 (the hint says it
//     may be e2e.x's data and to decompress it).
//   - foreign: e2e/d.0.e2e.x.gz holds other text: e2e.x.gz refused with "... is no gzip data and not
//     a copy of the group's own data file, ...: whose it is cannot be told; do not remove it, and
//     move it out of the group home once you know whose it is, ..."; the file unchanged.
//   - x_gzip_left: e2e/d.0.e2e.x.gz holds gzip data (e2e.x's compressed copy left by an earlier
//     run), e2e.x plain: e2e.x converted; e2e.x.gz refused; x_first (e2e/d.0.e2e.x is there by then):
//     "... which has the plain data file e2e/d.0.e2e.x of this block, read by dreaderd for it (D-325):
//     do not remove it, and do not decompress it onto e2e/d.0.e2e.x, ..."; gz_first (e2e.x not
//     converted yet): "... which is not converted yet (D-325), and it is no copy of <crc>.gz: do not
//     remove it and do not decompress it here; ..."; e2e/d.0.e2e.x keeps e2e.x's data. **Fails** on
//     85d6ec27: "if it is, decompress it to e2e/d.0.e2e.x" also where that file is there.
//   - gz_copied: e2e.x.gz's block is compressed (data.0.<hash>.gz only), and a convert -m stopped
//     between its two unlinks left e2e/d.0.e2e.x.gz (the plain file) and e2e/d.0.e2e.x.gz.gz (a copy
//     of the .gz): e2e.x.gz refused with "e2e/d.0.e2e.x.gz.gz has the bytes of <crc>.gz: a convert -m
//     stopped before it removed <crc>.gz copied this block, and e2e/d.0.e2e.x.gz should be the plain
//     file of the same copy, which dreaderd reads before e2e/d.0.e2e.x.gz.gz: check that ... holds
//     this group's data of the block; if it does, remove <crc>.gz ...; if not, move ... out of the
//     group home and remove e2e/d.0.e2e.x.gz.gz, the copy, ..."; after removing <crc>.gz a second
//     run converts it.
//   - gz_copied_other (#568 r2, second finding): the same with unrelated data in e2e/d.0.e2e.x.gz:
//     the same hint; after moving that file out and removing the .gz copy a second run converts
//     e2e.x.gz from <crc>.gz. **Fails** on 23cc79f7: "... are the group's own block ...: remove
//     <crc>.gz".
//   - x_gz_copied (#568 r2, third finding): e2e.x has only <crc>.gz and e2e/d.0.e2e.x.gz is a copy of
//     it (a convert -m of an earlier version): both refused, e2e.x with "keep the block plain:
//     decompress ..." (the old layout) and e2e.x.gz with "... is a copy of <crc>.gz (the same bytes),
//     the compressed data of the group e2e.x, which is still at its old name, ...: keep <crc>.gz,
//     move the copy out of the group home, ..."; after doing both a second run converts both.
//     **Fails** on 23cc79f7: e2e.x.gz's hint says to decompress the copy to e2e/d.0.e2e.x as well.
//   - x_moved_gz: e2e.x converted earlier (its over file in e2e/) and its block compressed at
//     e2e/d.0.e2e.x.gz: e2e.x.gz refused with "... which is converted and has no plain data file
//     e2e/d.0.e2e.x of this block (D-325): if it is the compressed data of e2e.x, decompress it to
//     e2e/d.0.e2e.x and remove it, ..."; after that a second run converts e2e.x.gz.
//   - renamed: e2e.x.gz's block has both files, and a convert stopped between its two renames left
//     the plain file at e2e/d.0.e2e.x.gz: e2e.x.gz refused with "... is no gzip data, so not the
//     compressed data of the group e2e.x (D-325): it may be the group's own plain data file, ...; if
//     it is, move it back to <crc> and run convert again"; after that a second run converts it.
func TestDoverctlConvertHierGzGroupsHint(t *testing.T) {
	type hintCase struct {
		name   string
		xFirst bool
	}
	var cases []hintCase
	for _, n := range []string{"gz_block", "dual", "plain", "copy", "foreign", "x_gzip_left", "gz_copied",
		"gz_copied_other", "renamed", "x_gz_copied", "x_moved_gz"} {
		cases = append(cases, hintCase{n, true}, hintCase{n, false})
	}
	for _, tc := range cases {
		name := tc.name + "/gz_first"
		if tc.xFirst {
			name = tc.name + "/x_first"
		}
		t.Run(name, func(t *testing.T) {
			s, home := overSite(t, nil)
			order := []string{"e2e.x", "e2e.x.gz"}
			if !tc.xFirst {
				order = []string{"e2e.x.gz", "e2e.x"}
			}
			for _, g := range order {
				hierGroupRange(t, s, g, "1", "10")
			}
			xData := []byte("data of e2e.x\x00")
			gzData := []byte("data of e2e.x.gz\x00")
			at := func(rel string) string { return filepath.Join(home, rel) }
			shared := "e2e/d.0.e2e.x.gz" // e2e.x's compressed and e2e.x.gz's plain data name
			xPlain := "e2e/d.0.e2e.x"
			if err := os.MkdirAll(at("e2e"), 0o755); err != nil {
				t.Fatal(err)
			}
			crc := map[string]string{} // group -> <dir>/data.0.<hash>
			for _, g := range order {
				dir, hash := groupFiles(t, s, g)
				if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
					t.Fatal(err)
				}
				crc[g] = filepath.Join(dir, "data.0."+hash)
				if g == "e2e.x" && tc.name == "x_moved_gz" {
					// e2e.x was converted by an earlier run: its over file is in e2e/
					writeOver(t, at("e2e/o.0.e2e.x"), overHead(g))
					continue
				}
				writeOver(t, filepath.Join(home, dir, "over.0."+hash), overHead(g))
			}
			cx, cg := crc["e2e.x"], crc["e2e.x.gz"]
			switch tc.name {
			case "gz_block", "x_gz_copied":
				writeOver(t, at(cx+".gz"), gzgGzip(xData))
			case "dual":
				writeOver(t, at(cx), xData)
				writeOver(t, at(cx+".gz"), gzgGzip([]byte("older data of e2e.x\x00")))
			case "x_moved_gz":
			default:
				writeOver(t, at(cx), xData)
			}
			switch tc.name {
			case "gz_copied", "gz_copied_other":
				writeOver(t, at(cg+".gz"), gzgGzip(gzData))
				writeOver(t, at(shared+".gz"), gzgGzip(gzData))
				if tc.name == "gz_copied" {
					writeOver(t, at(shared), gzData)
				} else {
					writeOver(t, at(shared), []byte("unrelated older data\x00"))
				}
			case "renamed":
				writeOver(t, at(cg+".gz"), gzgGzip(gzData))
				writeOver(t, at(shared), gzData)
			default:
				writeOver(t, at(cg), gzData)
			}
			switch tc.name {
			case "copy":
				writeOver(t, at(shared), gzData)
			case "foreign":
				writeOver(t, at(shared), []byte("not overview data\n"))
			case "x_gzip_left":
				writeOver(t, at(shared), gzgGzip([]byte("older data of e2e.x\x00")))
			case "x_gz_copied": // a convert -m of an earlier version copied e2e.x's .gz there
				writeOver(t, at(shared), gzgGzip(xData))
			case "x_moved_gz": // and moved e2e.x's .gz there
				writeOver(t, at(shared), gzgGzip(xData))
			}
			before := treeSnapshot(t, home)
			convert := func(args ...string) (string, error) {
				return s.TryRun("doverctl", append(append([]string{"-v"}, args...), "convert", "crc", "hierarchy")...)
			}
			checkFile := func(when, rel string, want []byte) {
				t.Helper()
				if want == nil {
					if hfxExists(at(rel)) {
						t.Errorf("%s: %s is there", when, rel)
					}
				} else if b, err := os.ReadFile(at(rel)); err != nil || !bytes.Equal(b, want) {
					t.Errorf("%s: %s: %v, %q, want %q", when, rel, err, b, want)
				}
			}

			if tc.name == "plain" {
				out, err := convert()
				if err != nil || strings.Contains(out, "Cannot") {
					t.Errorf("doverctl -v convert crc hierarchy: %v", err)
				}
				for _, g := range order {
					if !strings.Contains(out, "Converted "+g+"\n") {
						t.Errorf("%s not converted", g)
					}
				}
				checkFile("after the conversion", xPlain, xData)
				checkFile("after the conversion", shared, gzData)
				if t.Failed() {
					t.Logf("doverctl -v convert crc hierarchy:\n%s", out)
				}
				return
			}

			// the refusals: group -> message and hint; the groups converted in the first run
			refused := map[string]string{}
			xMsg := "its data block " + cx + ".gz is compressed, and in plain hierarchy its compressed data name " + shared + " is the plain data file name of the group e2e.x.gz (D-325)"
			xKeepPlain := "keep the block plain: decompress " + cx + ".gz to " + cx + " and remove " + cx + ".gz, then run convert again"
			gzMsg := "another file is at " + shared + ", not replaced"
			gzCopied := shared + ".gz has the bytes of " + cg + ".gz: a convert -m stopped before it removed " + cg + ".gz copied this block, and " +
				shared + " should be the plain file of the same copy, which dreaderd reads before " + shared + ".gz: check that " + shared +
				" holds this group's data of the block; if it does, remove " + cg + ".gz and run convert again; if not, move " + shared +
				" out of the group home and remove " + shared + ".gz, the copy, then run convert again"
			switch tc.name {
			case "gz_block":
				refused["e2e.x"] = xMsg + ", nothing moved\n  " + xKeepPlain
			case "dual":
				refused["e2e.x"] = xMsg + ", nothing moved\n  the block has two files, " + cx + " and " + cx + ".gz, both of e2e.x, and dreaderd reads " + cx +
					": they may differ, so compare them (gzip -dc " + cx + ".gz | cmp - " + cx + "); then move " + cx +
					".gz out of the group home (keep it if they differ) and run convert again"
			case "copy":
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is a copy of " + cg + " (the same bytes), left by a convert -m stopped before it removed " + cg + ": remove the copy " + shared + " and run convert again"
			case "foreign":
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is no gzip data and not a copy of the group's own data file, and in plain hierarchy it is also the compressed data name of the group e2e.x (D-325): whose it is cannot be told; do not remove it, and move it out of the group home once you know whose it is, then run convert again"
			case "x_gzip_left":
				if tc.xFirst {
					refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is gzip data, and in plain hierarchy it is also the compressed data name of the group e2e.x, which has the plain data file " + xPlain + " of this block, read by dreaderd for it (D-325): do not remove it, and do not decompress it onto " + xPlain + ", as the two may differ; compare them and move it out of the group home once you know it is not needed, then run convert again"
				} else {
					refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is gzip data, and in plain hierarchy it is also the compressed data name of the group e2e.x, which is not converted yet (D-325), and it is no copy of " + cx + ".gz: do not remove it and do not decompress it here; compare it with the data of e2e.x of this block in the old layout, and move it out of the group home once you know it is not needed, then run convert again"
				}
			case "gz_copied", "gz_copied_other":
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + gzCopied
			case "renamed":
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is no gzip data, so not the compressed data of the group e2e.x (D-325): it may be the group's own plain data file, left there by a convert stopped between the moves of the plain and the .gz file of the block; if it is, move it back to " + cg + " and run convert again"
			case "x_gz_copied":
				refused["e2e.x"] = xMsg + ", nothing moved\n  " + xKeepPlain
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is a copy of " + cx + ".gz (the same bytes), the compressed data of the group e2e.x, which is still at its old name, left by a convert -m stopped before it removed it (D-325): keep " + cx + ".gz, move the copy out of the group home, and run convert again; e2e.x itself is converted once that block is plain, as its own message says"
			case "x_moved_gz":
				refused["e2e.x.gz"] = gzMsg + ", nothing moved\n  " + shared + " is gzip data, and in plain hierarchy it is also the compressed data name of the group e2e.x, which is converted and has no plain data file " + xPlain + " of this block (D-325): if it is the compressed data of e2e.x, decompress it to " + xPlain + " and remove it, then run convert again"
			}

			if tc.name == "gz_block" {
				// -n refuses the same group: nothing reserves the names of the group checked first
				out, err := convert("-n")
				want := "Cannot convert e2e.x: " + refused["e2e.x"] + "\n"
				if err == nil || !strings.Contains(out, want) {
					t.Errorf("doverctl -n: %v, refusal %q printed: %v\n%s", err, want, strings.Contains(out, want), out)
				}
				if after := treeSnapshot(t, home); !maps.Equal(before, after) {
					t.Errorf("doverctl -n changed the tree")
				}
			}
			out, err := convert()
			if err == nil {
				t.Errorf("doverctl -v convert crc hierarchy exits 0")
			}
			for g, text := range refused {
				if want := "Cannot convert " + g + ": " + text + "\n"; !strings.Contains(out, want) {
					t.Errorf("no refusal %q", want)
				}
				if strings.Contains(out, "Converted "+g+"\n") {
					t.Errorf("%s converted", g)
				}
			}
			if strings.Contains(out, "remove the copy and") {
				t.Errorf("doverctl prints the copy hint of main")
			}
			for _, g := range []string{"e2e.x", "e2e.x.gz"} {
				if _, ok := refused[g]; !ok && tc.name != "x_moved_gz" && !strings.Contains(out, "Converted "+g+"\n") {
					t.Errorf("%s not converted", g)
				}
			}
			// the refused groups' files, and what was at e2e.x.gz's new names, unchanged
			after := treeSnapshot(t, home)
			var keep []string
			if _, ok := refused["e2e.x"]; ok {
				keep = append(keep, cx, cx+".gz")
			}
			if _, ok := refused["e2e.x.gz"]; ok {
				keep = append(keep, cg, cg+".gz", shared, shared+".gz")
			}
			for _, rel := range keep {
				if b, ok := before["/"+rel]; ok {
					if a, ok := after["/"+rel]; !ok || a != b {
						t.Errorf("after the refusal: %s gone or changed", rel)
					}
				}
			}
			if t.Failed() {
				t.Logf("doverctl -v convert crc hierarchy:\n%s", out)
			}

			// what the hints say, then a second run
			moveOut := func(rel, to string) {
				if err := os.Rename(at(rel), filepath.Join(s.Dir, to)); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "gz_block":
				writeOver(t, at(cx), xData)
				os.Remove(at(cx + ".gz"))
			case "dual":
				moveOut(cx+".gz", "kept.gz")
			case "copy":
				os.Remove(at(shared))
			case "gz_copied":
				os.Remove(at(cg + ".gz"))
			case "gz_copied_other":
				moveOut(shared, "kept")
				os.Remove(at(shared + ".gz"))
			case "renamed":
				if err := os.Rename(at(shared), at(cg)); err != nil {
					t.Fatal(err)
				}
			case "x_gz_copied":
				writeOver(t, at(cx), xData)
				os.Remove(at(cx + ".gz"))
				moveOut(shared, "kept")
			case "x_moved_gz":
				writeOver(t, at(xPlain), xData)
				os.Remove(at(shared))
			default: // foreign, x_gzip_left: the admin moves the file out
				moveOut(shared, "kept")
			}
			out, err = convert()
			if err != nil || strings.Contains(out, "Cannot") {
				t.Errorf("second run: %v\n%s", err, out)
			}
			for g := range refused {
				if !strings.Contains(out, "Converted "+g+"\n") {
					t.Errorf("second run: %s not converted\n%s", g, out)
				}
			}
			checkFile("after the second run", xPlain, xData)
			switch tc.name {
			case "gz_copied", "renamed":
				checkFile("after the second run", shared, gzData)
				checkFile("after the second run", shared+".gz", gzgGzip(gzData))
			case "gz_copied_other":
				checkFile("after the second run", shared, nil)
				checkFile("after the second run", shared+".gz", gzgGzip(gzData))
			default:
				checkFile("after the second run", shared, gzData)
			}
		})
	}
}

// TestDoverctlConvertHierGzGroupsClean (D-407, #568 r3): `doverctl convert hierarchy crc clean`
// with a file that the conversion leaves in the old layout and names (neither X nor X.gz reads
// it). The old hierarchy directory of ab.x and ab.x.gz is "ab", a name of a crc bucket, so the
// clean of the same command entered it and removed the file it had just told the admin to check.
//
// Input: a reader site with e2e.test, ab.x and ab.x.gz (plain hierarchy: ab.x and ab.x.gz in ab/),
// 12 articles crossposted, ab.x.gz's first article number set to 8 and its data file of base 4
// removed, ab/d.0.ab.x.gz left as ab.x.gz's old plain data (articles of no group now), ab.x with
// its plain data file of base 0; the active file in both orders; `doverctl convert hierarchy crc
// clean` with the default verbosity. Expected: "ab/d.0.ab.x.gz: not moved, it stays in the old
// layout: ..." and "Clean skipped: the conversion left 1 file(s) in the old layout that no group
// reads, named above, and clean could remove them; check them, then run clean", exit 1, the file
// still holds its bytes; after readergrouphash crc and a restart OVER 1-12 of e2e.test and ab.x
// and 8-12 of ab.x.gz as before. **Fails** on d19f9909: the clean removes ab/d.0.ab.x.gz, exit 0.
func TestDoverctlConvertHierGzGroupsClean(t *testing.T) {
	for _, xFirst := range []bool{true, false} {
		name := "gz_first"
		order := []string{"e2e.test", "ab.x.gz", "ab.x"}
		if xFirst {
			name, order = "x_first", []string{"e2e.test", "ab.x", "ab.x.gz"}
		}
		t.Run(name, func(t *testing.T) {
			want := map[string]string{"e2e.test": "e2e/o.0.e2e.test", "ab.x": "ab/o.0.ab.x", "ab.x.gz": "ab/o.0.ab.x.gz"}
			h := newHfxSiteOf(t, "hierarchy", "*:x30:e4\n", []string{"e2e.test", "ab.x", "ab.x.gz"}, want)
			left := h.dataOf("ab.x", 0) + ".gz"
			if left != h.dataOf("ab.x.gz", 0) {
				t.Fatalf("test setup: %s is not the data file %s of ab.x.gz", h.rel(left), h.rel(h.dataOf("ab.x.gz", 0)))
			}
			h.s.Run(t, "dgrpctl", "adjust", "ab.x.gz", "NB", "=8")
			if err := os.Remove(h.dataOf("ab.x.gz", 4)); err != nil {
				t.Fatal(err)
			}
			snap := hfxSnapshot(t, []string{left})
			gzgSetOrder(t, h.s, order)

			out, err := h.s.TryRun("doverctl", "convert", "hierarchy", "crc", "clean")
			if err == nil {
				t.Errorf("doverctl convert hierarchy crc clean exits 0")
			}
			for _, l := range []string{
				"ab/d.0.ab.x.gz: not moved, it stays in the old layout: neither ab.x nor ab.x.gz reads it (ab.x.gz has no article in that block) (D-325); check it before you remove the old directories or run clean\n",
				"Clean skipped: the conversion left 1 file(s) in the old layout that no group reads, named above, and clean could remove them; check them, then run clean\n",
			} {
				if !strings.Contains(out, l) {
					t.Errorf("no line %q", l)
				}
			}
			h.checkKept(t, "after convert and clean", snap)
			if t.Failed() {
				t.Logf("doverctl convert hierarchy crc clean:\n%s", out)
			}
			gzgSwitch(t, h)
			h.checkOver(t, "after the conversion", "e2e.test", 1)
			h.checkOver(t, "after the conversion", "ab.x", 1)
			gzgOverPart(t, h, "after the conversion", "ab.x.gz", 8, 8, hfxArts)
		})
	}
}

// TestDoverctlConvertHierGzGroupsIter (D-408, #568 r3): the hint for a copy of X's compressed file
// at X.gz's new name compares it with X's old file of the iteration that the conversion would
// find. It took X's ITER from the active file, so with X's files at another iteration a copy was
// called "no copy of <name of ITER>".
//
// Input: a crc site, e2e.x with ITER=000001 in the active file but its over file and compressed
// data file of base 0 at the crc names of iteration 0 (no over file at iteration 1: the conversion
// skips it), e2e/d.0.e2e.x.gz a copy of that compressed file, e2e.x.gz with a plain data file;
// `doverctl -v convert crc hierarchy`, both orders. Expected: exit 1, e2e.x.gz refused with "...
// which is not converted yet (D-325); whose it is could not be established, as the old files of
// e2e.x are not shown to be at its iteration number 1: do not remove it and do not decompress it
// here; ...", no "no copy of"; then ITER set to 000000 (the iteration of its files): e2e.x refused
// with "keep the block plain: ..." and e2e.x.gz with "... is a copy of <crc>.gz (the same bytes)
// ...", and after doing both a third run converts both. **Fails** on d19f9909: "... and it is no
// copy of <crc>.1.gz: ...".
func TestDoverctlConvertHierGzGroupsIter(t *testing.T) {
	for _, xFirst := range []bool{true, false} {
		name := "gz_first"
		order := []string{"e2e.x.gz", "e2e.x"}
		if xFirst {
			name, order = "x_first", []string{"e2e.x", "e2e.x.gz"}
		}
		t.Run(name, func(t *testing.T) {
			s, home := overSite(t, nil)
			for _, g := range order {
				hierGroupRange(t, s, g, "1", "10")
			}
			at := func(rel string) string { return filepath.Join(home, rel) }
			xData := []byte("data of e2e.x\x00")
			gzData := []byte("data of e2e.x.gz\x00")
			shared := "e2e/d.0.e2e.x.gz"
			crc := map[string]string{}
			for _, g := range order {
				dir, hash := groupFiles(t, s, g)
				if err := os.MkdirAll(at(dir), 0o755); err != nil {
					t.Fatal(err)
				}
				writeOver(t, at(filepath.Join(dir, "over.0."+hash)), overHead(g))
				crc[g] = filepath.Join(dir, "data.0."+hash)
			}
			cx, cg := crc["e2e.x"], crc["e2e.x.gz"]
			if err := os.MkdirAll(at("e2e"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeOver(t, at(cx+".gz"), gzgGzip(xData))
			writeOver(t, at(shared), gzgGzip(xData))
			writeOver(t, at(cg), gzData)
			db := filepath.Join(s.Dir, "dactive.kp")
			// a write that changes a record's size moves it to the end: put the order back
			reorder := func() {
				t.Helper()
				_, fields := gzgActive(t, s)
				for _, g := range order {
					s.Run(t, "dkp", "-w", db, g, "NB=0"+fields[g]["NB"])
				}
				got, _ := gzgActive(t, s)
				if i, j := slices.Index(got, order[0]), slices.Index(got, order[1]); i < 0 || j < 0 || i > j {
					t.Fatalf("dactive.kp order %q, want %q in that order", got, order)
				}
			}
			s.Run(t, "dkp", "-w", db, "e2e.x", "ITER=000001")
			reorder()
			convert := func() string {
				out, _ := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy")
				return out
			}

			out := convert()
			want := "Cannot convert e2e.x.gz: another file is at " + shared + ", not replaced, nothing moved\n  " + shared +
				" is gzip data, and in plain hierarchy it is also the compressed data name of the group e2e.x, which is not converted yet (D-325); whose it is could not be established, as the old files of e2e.x are not shown to be at its iteration number 1: do not remove it and do not decompress it here; compare it with the data of e2e.x of this block in the old layout, and move it out of the group home once you know it is not needed, then run convert again\n"
			if !strings.Contains(out, want) || strings.Contains(out, "no copy of") {
				t.Errorf("first run: no %q, or a \"no copy of\" line", want)
			}
			if b, err := os.ReadFile(at(shared)); err != nil || !bytes.Equal(b, gzgGzip(xData)) {
				t.Errorf("first run: %s gone or changed: %v", shared, err)
			}
			if t.Failed() {
				t.Logf("first doverctl -v convert crc hierarchy:\n%s", out)
			}

			// the iteration of e2e.x's files: now the copy is shown, and one way is given
			s.Run(t, "dkp", "-w", db, "e2e.x", "ITER=000000")
			reorder()
			out = convert()
			for _, w := range []string{
				"Cannot convert e2e.x: its data block " + cx + ".gz is compressed, and in plain hierarchy its compressed data name " + shared +
					" is the plain data file name of the group e2e.x.gz (D-325), nothing moved\n  keep the block plain: decompress " + cx + ".gz to " + cx + " and remove " + cx + ".gz, then run convert again\n",
				"Cannot convert e2e.x.gz: another file is at " + shared + ", not replaced, nothing moved\n  " + shared + " is a copy of " + cx +
					".gz (the same bytes), the compressed data of the group e2e.x, which is still at its old name, left by a convert -m stopped before it removed it (D-325): keep " + cx + ".gz, move the copy out of the group home, and run convert again; e2e.x itself is converted once that block is plain, as its own message says\n",
			} {
				if !strings.Contains(out, w) {
					t.Errorf("second run: no %q", w)
				}
			}
			if t.Failed() {
				t.Logf("second doverctl -v convert crc hierarchy:\n%s", out)
			}
			writeOver(t, at(cx), xData)
			os.Remove(at(cx + ".gz"))
			if err := os.Rename(at(shared), filepath.Join(s.Dir, "kept")); err != nil {
				t.Fatal(err)
			}
			out, err := s.TryRun("doverctl", "-v", "convert", "crc", "hierarchy")
			if err != nil || !strings.Contains(out, "Converted e2e.x\n") || !strings.Contains(out, "Converted e2e.x.gz\n") {
				t.Errorf("third run: %v\n%s", err, out)
			}
			for f, w := range map[string][]byte{"e2e/d.0.e2e.x": xData, shared: gzData} {
				if b, err := os.ReadFile(at(f)); err != nil || !bytes.Equal(b, w) {
					t.Errorf("after the third run: %s: %v, %q, want %q", f, err, b, w)
				}
			}
		})
	}
}
