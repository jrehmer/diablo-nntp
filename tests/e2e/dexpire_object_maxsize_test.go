package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// maxsizeDir is a spool directory made by TestDexpireMaxsizeSpooldirs: slot 1 is the newest
// 10-minute slot, slot 2 the one before it and so on. sub is the N.xx directory it lies in;
// "" puts it where diablo would: N.xx by its time with spooldirs, else the spool object itself.
type maxsizeDir struct {
	slot int
	kb   int // thousands of bytes
	sub  string
}

// maxsizeSlots returns directories of kb thousand bytes in the slots 1 to n.
func maxsizeSlots(n, kb int) []maxsizeDir {
	var dirs []maxsizeDir
	for i := 1; i <= n; i++ {
		dirs = append(dirs, maxsizeDir{slot: i, kb: kb})
	}
	return dirs
}

// TestDexpireMaxsizeSpooldirs (D-576): maxsize in dspool.ctl says how much space a spool object
// may use. With spooldirs N dexpire compared it with each N.xx directory by itself, so the
// object could grow to N times maxsize.
//
// Spool 01 gets directories of known sizes in successive 10-minute slots; keep names the slots
// that must be left after dexpire -a: the oldest directories go first, whichever N.xx they are
// in, until the whole object is within maxsize, and the newest directory of each N.xx stays.
// Spool 02, with the same options, holds two older directories and is within its maxsize:
// nothing may go there. dexpire -n must remove nothing and announce what -a then removes.
func TestDexpireMaxsizeSpooldirs(t *testing.T) {
	removed := regexp.MustCompile(`(?m)^(\d+ files .* \(\d+ directories\)) removed`)
	for _, c := range []struct {
		name      string
		spooldirs int
		limits    string
		dirs      []maxsizeDir
		keep      []int
		passes    bool // all passes, with 10 seconds between them, as from cron
	}{
		// controls, the same before and after the fix
		{"no_spooldirs", 0, "maxsize 1m", maxsizeSlots(6, 300), []int{1, 2, 3}, false},
		{"within_maxsize", 2, "maxsize 1m", maxsizeSlots(3, 300), []int{1, 2, 3}, false},
		{"newest_of_each_stays", 4, "maxsize 100k", maxsizeSlots(8, 300), []int{1, 2, 3, 4}, false},
		{"keeptime_goes_on", 2, "maxsize 1m\n    keeptime 1h", []maxsizeDir{{2, 100, ""}, {3, 100, ""}, {4, 100, ""}, {12, 100, ""}, {13, 100, ""}}, []int{2, 3, 4}, false},
		// the whole object counts
		{"spooldirs_2", 2, "maxsize 1m", maxsizeSlots(6, 300), []int{1, 2, 3}, true},
		{"spooldirs_4", 4, "maxsize 2m", maxsizeSlots(20, 300), []int{1, 2, 3, 4, 5, 6}, false},
		{"expiremethod_dirsize", 2, "maxsize 1m\n    expiremethod dirsize", maxsizeSlots(6, 300), []int{1, 2, 3}, false},
		// the oldest go first, although they are in the smaller N.xx
		{"oldest_of_all_first", 2, "maxsize 1m", []maxsizeDir{
			{1, 280, "N.00"}, {4, 280, "N.00"}, {5, 280, "N.00"}, {6, 280, "N.00"},
			{2, 100, "N.01"}, {7, 100, "N.01"}, {8, 100, "N.01"}, {9, 100, "N.01"},
		}, []int{1, 2, 4, 5}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := "    " + c.limits + "\n"
			if c.spooldirs > 0 {
				opts += fmt.Sprintf("    spooldirs %d\n", c.spooldirs)
			}
			now := time.Now().Unix() / 60 / 10 // the 10-minute slot
			mk := func(tb testing.TB, base string, d maxsizeDir) {
				gmt := (now - int64(d.slot)) * 10 // diablo names a directory by its minute
				sub := d.sub
				if sub == "" && c.spooldirs > 0 {
					sub = fmt.Sprintf("N.%02x", (gmt/10)%int64(c.spooldirs))
				}
				p := filepath.Join(base, sub, fmt.Sprintf("D.%08x", gmt))
				if err := os.MkdirAll(p, 0o755); err != nil {
					tb.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(p, "B.0001"), make([]byte, d.kb*1000), 0o644); err != nil {
					tb.Fatal(err)
				}
			}
			s := NewSite(t, SiteOptions{
				NoStart: true,
				SpoolCtl: "spool 01\n" + opts + "end\nspool 02\n" + strings.Replace(opts, "keeptime 1h", "keeptime 1d", 1) +
					"end\nmetaspool m\n    spool 01\n    spool 02\nend\nexpire * m\n",
				Setup: func(tb testing.TB, s *Site) {
					for _, d := range c.dirs {
						mk(tb, filepath.Join(s.Dir, "spool", "news", "P.01"), d)
					}
					// older than all of spool 01, and in the same N.xx: only one is the newest there
					mk(tb, filepath.Join(s.Dir, "spool", "news", "P.02"), maxsizeDir{slot: 30, kb: 40})
					mk(tb, filepath.Join(s.Dir, "spool", "news", "P.02"), maxsizeDir{slot: 34, kb: 40})
				},
			})
			// left returns the slots of the directories that spool nn still has, newest first
			left := func(nn string) []int {
				slots := []int{}
				for _, f := range filesBelow(t, filepath.Join(s.Dir, "spool", "news", nn)) {
					var gmt int64
					if _, err := fmt.Sscanf(filepath.Base(filepath.Dir(f)), "D.%x", &gmt); err != nil {
						t.Fatalf("%s: unexpected file %s", nn, f)
					}
					slots = append(slots, int(now-gmt/10))
				}
				slices.Sort(slots)
				return slots
			}
			before := left("P.01")

			dry := s.Run(t, "dexpire", "-n", "-h0", "-v")
			if got := left("P.01"); !slices.Equal(got, before) {
				t.Errorf("dexpire -n changed the spool: slots %v, before %v\n%s", got, before, dry)
			}
			args := []string{"-a", "-h0", "-v"}
			if !c.passes {
				args = append(args, "-O1")
			}
			out := s.Run(t, "dexpire", args...)
			if got := left("P.01"); !slices.Equal(got, c.keep) {
				t.Errorf("spool 01 (%s, spooldirs %d) has the slots %v after dexpire -a, want %v", strings.Fields(c.limits)[1], c.spooldirs, got, c.keep)
			}
			if got, want := left("P.02"), []int{30, 34}; !slices.Equal(got, want) {
				t.Errorf("spool 02 is within its limits, but has the slots %v after dexpire -a, want %v", got, want)
			}
			d, a := removed.FindStringSubmatch(dry), removed.FindStringSubmatch(out)
			if d == nil || a == nil || d[1] != a[1] {
				t.Errorf("dexpire -n announced %q, dexpire -a did %q", d, a)
			}
			if t.Failed() {
				t.Logf("dexpire %s:\n%s", strings.Join(args, " "), out)
			}
		})
	}
}

// TestDexpireMaxsizeSpooldirsOwnSize (D-576): the size of a spool directory as dexpire counts it
// has two parts, the articles and the directory itself (st_size, 4096 bytes on ext4). Four
// directories lie by turns in N.00 and N.01, so large that three of them just fit in maxsize.
// Only the oldest may go. When the removal takes off the articles alone, the total stays
// too high by the size of the removed directory, and the oldest one of the other N.xx goes too.
func TestDexpireMaxsizeSpooldirsOwnSize(t *testing.T) {
	const maxsize = 1 << 20
	slot := time.Now().Unix() / 60 / 10
	dirs := make([]string, 4) // oldest first
	s := NewSite(t, SiteOptions{
		NoStart:  true,
		SpoolCtl: "spool 01\n    maxsize 1m\n    spooldirs 2\nend\nmetaspool m\n    spool 01\nend\nexpire * m\n",
		Setup: func(tb testing.TB, s *Site) {
			for i := range dirs {
				gmt := (slot - 10 + int64(i)) * 10
				dirs[i] = filepath.Join(s.Dir, "spool", "news", "P.01", fmt.Sprintf("N.%02x", (gmt/10)%2), fmt.Sprintf("D.%08x", gmt))
				if err := os.MkdirAll(dirs[i], 0o755); err != nil {
					tb.Fatal(err)
				}
				f := filepath.Join(dirs[i], "B.0001")
				if err := os.WriteFile(f, nil, 0o644); err != nil {
					tb.Fatal(err)
				}
				fi, err := os.Stat(dirs[i])
				if err != nil {
					tb.Fatal(err)
				}
				if fi.Size() < 2 || fi.Size() > maxsize/3 {
					tb.Skipf("a directory with one file has a size of %d bytes here", fi.Size())
				}
				if err := os.Truncate(f, maxsize/3-fi.Size()); err != nil {
					tb.Fatal(err)
				}
			}
		},
	})
	dry := s.Run(t, "dexpire", "-n", "-h0", "-v")
	if want := "(1 directories) removed"; !strings.Contains(dry, want) {
		t.Errorf("dexpire -n does not say %q:\n%s", want, dry)
	}
	out := s.Run(t, "dexpire", "-a", "-h0", "-v", "-O1")
	for i, d := range dirs {
		if _, err := os.Stat(d); (err == nil) != (i > 0) {
			t.Errorf("directory %d of 4, oldest first: %v; only the oldest has to go", i+1, err)
		}
	}
	if t.Failed() {
		t.Logf("dexpire -a -h0 -v -O1:\n%s", out)
	}
}
