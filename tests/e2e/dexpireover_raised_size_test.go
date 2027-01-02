package e2e

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// raisedSizeData matches the name of an overview data file in the crc, hierarchy and md5-32/32
// layouts and catches the article number it starts at.
var raisedSizeData = regexp.MustCompile(`^(?:data|d)\.(\d+)\.|\.d\.32\.(\d+)(?:\.gz)?$`)

// raisedSizeFiles are the overview data files below the group home, and the article number each
// one starts at.
func raisedSizeFiles(t *testing.T, home string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if f := raisedSizeData.FindStringSubmatch(d.Name()); f != nil {
			m[p] = f[1] + f[2]
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestDexpireoverRaisedFileSizeOldGz (D-758): after "e" (articles per data file) is raised,
// `dexpireover -a -R -z` removes the old compressed file that a new data file replaces.
// Input: 40 articles in each group, dexpire.ctl "*:x30:e4:F0:Z0", `dexpireover -z` compresses the
// files from 0 to 36 (the files of e2e.x.gz stay plain: their names end in ".gz" already). Then NB
// is set to 30 and e to 16: the first new file starts at 16, below the old file of 28 where the
// removal began. Then `-a -R -z -d2` and `-z`.
// Expected: both exit 0 without "Unable to compress", OVER 30-40 gives the rows of before after
// each of them, and where the group is rewritten only the data files from 16 and from 32 are left,
// compressed but for e2e.x.gz. The rewrite removes no file from 20 or from 24: the scan removes
// those. e2e.x and e2e.x.gz share a directory with "hierarchy" and are not rewritten (D-325); with
// "hierarchy-full" both are.
// Fails before the fix: "Unable to compress" and exit status 1 in every case that is rewritten.
func TestDexpireoverRaisedFileSizeOldGz(t *testing.T) {
	for _, tc := range []struct {
		name, layout string
		groups       []string
		rewritten    bool
	}{
		{"crc", "crc", []string{"e2e.test"}, true},
		{"md5", "md5-32/32", []string{"e2e.test"}, true},
		{"hierarchy", "hierarchy", []string{"e2e.test"}, true},
		{"pair-hierarchy", "hierarchy", []string{"e2e.x", "e2e.x.gz"}, false},
		{"pair-hierarchy-full", "hierarchy-full", []string{"e2e.x", "e2e.x.gz"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: tc.groups,
				Config: map[string]string{"readergrouphash": tc.layout},
				Files:  map[string]string{"dexpire.ctl": "*:x30:e4:F0:Z0\n"},
			})
			expiryFeed(t, s, strings.Join(tc.groups, ","), 40)
			rows := map[string][]string{}
			for _, g := range tc.groups {
				rows[g] = readOver(t, s, g, 40)
				if len(rows[g]) != 40 {
					t.Fatalf("%s: OVER returned %d rows, want 40", g, len(rows[g]))
				}
			}
			s.Proc.Stop()

			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			var want, between []string
			for name, from := range raisedSizeFiles(t, home) {
				if from == "20" || from == "24" {
					between = append(between, name)
				}
				if from == "16" || from == "32" {
					// -z takes the files of e2e.x.gz for compressed ones already
					if !strings.HasSuffix(name, ".gz") {
						name += ".gz"
					}
					want = append(want, name)
				}
			}
			slices.Sort(want)
			if len(want) != 2*len(tc.groups) {
				t.Fatalf("data files from 16 and 32: %q", want)
			}
			expireOver(t, s, "-z", "-v")
			for _, g := range tc.groups {
				s.Run(t, "dgrpctl", "adjust", g, "NB", "=30")
			}
			s.WriteFile(t, "dexpire.ctl", "*:x30:e16:F0:Z0\n")

			for _, args := range [][]string{{"-a", "-R", "-z", "-v", "-d2"}, {"-z", "-v"}} {
				out := expireOver(t, s, args...)
				if strings.Contains(out, "Unable to compress") {
					t.Errorf("dexpireover %q reports \"Unable to compress\"", args)
				}
				if args[0] == "-a" {
					for _, g := range tc.groups {
						if !tc.rewritten && !strings.Contains(out, gpLine(g)) {
							t.Errorf("no %q", gpLine(g))
						}
					}
					for _, name := range between {
						if strings.Contains(out, "Remove: "+name+"\n") {
							t.Errorf("the rewrite removes %s", name)
						}
					}
				}
				restartReader(t, s)
				c := s.Reader(t)
				for _, g := range tc.groups {
					c.ExpectCmd(211, "GROUP %s", g)
					c.ExpectCmd(224, "OVER 30-40")
					if got := c.ReadDotLines(); !slices.Equal(got, rows[g][29:]) {
						t.Errorf("after dexpireover %q, OVER 30-40 of %s:\nbefore %q\nafter  %q", args, g, rows[g][29:], got)
					}
				}
				c.ExpectCmd(205, "QUIT")
				s.Proc.Stop()
			}

			if !tc.rewritten {
				return
			}
			var got []string
			for name := range raisedSizeFiles(t, home) {
				got = append(got, name)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("data files: %q, want %q", got, want)
			}
		})
	}
}
