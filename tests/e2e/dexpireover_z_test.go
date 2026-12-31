package e2e

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// compressTwoSite is a reader that was fed 12 articles of e2e.test (four data files, e4) and is
// stopped. dexpire.ctl lets -z compress the two older files: F1 keeps the two newest plain, and all
// four are made two hours old for Z1. plain are the names of the data files below the group home,
// oldest articles first; restore writes the given ones back as they were, without their .gz.
func compressTwoSite(t *testing.T) (s *Site, home string, plain []string, restore func(names ...string)) {
	t.Helper()
	st, spool := spoolStore(t)
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "e2e.*:x30:e4:F1:Z1\n"}})
	var arts [][]string
	for n := 1; n <= 12; n++ {
		arts = append(arts, newArticle(msgID(t), "e2e.test", fmt.Sprintf("compress %02d", n), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	c := s.Reader(t)
	waitCount(t, c, "e2e.test", 12)
	c.Close()
	s.Proc.Stop()

	home = strings.TrimSpace(s.Run(t, "dpath", "group"))
	data := map[string][]byte{}
	for n := 0; n <= 12; n += 4 {
		m, _ := filepath.Glob(filepath.Join(home, "*", fmt.Sprintf("data.%d.*", n)))
		if len(m) != 1 {
			t.Fatalf("data file %d: %q, want one name", n, m)
		}
		b, err := os.ReadFile(m[0])
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimPrefix(m[0], home)
		data[name] = b
		plain = append(plain, name)
	}
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	restore = func(names ...string) {
		t.Helper()
		for _, n := range names {
			f := filepath.Join(home, n)
			if err := os.Remove(f + ".gz"); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, data[n], 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(f, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	restore(plain...)
	return s, home, plain, restore
}

// compressState is treeSnapshot of the group home and the content of dactive.kp.
func compressState(t *testing.T, s *Site, home string) map[string]string {
	t.Helper()
	m := treeSnapshot(t, home)
	b, err := os.ReadFile(filepath.Join(s.Dir, "dactive.kp"))
	if err != nil {
		t.Fatal(err)
	}
	m["dactive.kp"] = string(b)
	return m
}

// compressDiffer are the names whose content is not the same in a and b, or that one lacks.
func compressDiffer(a, b map[string]string) (names []string) {
	all := maps.Clone(a)
	maps.Copy(all, b)
	for _, n := range slices.Sorted(maps.Keys(all)) {
		x, inA := a[n]
		y, inB := b[n]
		if inA != inB || x != y {
			names = append(names, n)
		}
	}
	return names
}

// TestDexpireoverCompressAlone (D-374): `dexpireover -z` without another action compresses what
// `-y -z` compresses and changes nothing else.
// Input: compressTwoSite; `-y -z` as the pattern, then the two files it compressed are put back and
// the expire time is set to about a second, so that an expire takes all 12 articles (shown with
// `-y -n`). Then `-z -n` and `-z`, both without -y.
// Expected: -z -n: exit status 0, "2 files would be compressed", no file changed. -z: exit status
// 0, "Compressed 2 files", the group home as after `-y -z`: the two older data files are .gz files
// with the same content, the over file, the two newer data files and dactive.kp are unchanged.
// Last, dactive.kp gets the mark of a sort that is due, which the first program to open it does: -z -n
// and -z leave NB, NE, CTS and LMTS of the group as they are then too.
// Fails before the fix: both runs print the usage text and exit 1.
func TestDexpireoverCompressAlone(t *testing.T) {
	s, home, plain, restore := compressTwoSite(t)
	before := compressState(t, s, home)

	out := s.Run(t, "dexpireover", "-y", "-z")
	want := compressState(t, s, home)
	for _, n := range plain[:2] {
		zr, err := gzip.NewReader(bytes.NewReader([]byte(want[n+".gz"])))
		if err != nil {
			t.Fatalf("dexpireover -y -z: %s.gz: %v\n%s", n, err, out)
		}
		if b, err := io.ReadAll(zr); err != nil || string(b) != before[n] {
			t.Fatalf("dexpireover -y -z: %s.gz does not hold the data of the plain file (%v)", n, err)
		}
	}
	changed := []string{"/dexpireover.lock", plain[0], plain[0] + ".gz", plain[1], plain[1] + ".gz"}
	slices.Sort(changed)
	if got := compressDiffer(before, want); !slices.Equal(got, changed) {
		t.Fatalf("dexpireover -y -z changed %q, want %q:\n%s", got, changed, out)
	}

	restore(plain[:2]...)
	s.WriteFile(t, "dexpire.ctl", "e2e.*:x0.00002:e4:F1:Z1\n")
	testkit.WaitFor(t, testkit.Deadline(), "12 articles that -y would expire", func() bool {
		return strings.Contains(s.Run(t, "dexpireover", "-y", "-n"), "expired 12 ")
	})
	before = compressState(t, s, home)

	out, err := s.TryRun("dexpireover", "-z", "-n")
	if err != nil || !strings.Contains(out, "2 files would be compressed") {
		t.Errorf("dexpireover -z -n: %v, want exit status 0 and \"2 files would be compressed\":\n%s", err, out)
	}
	if got := compressDiffer(before, compressState(t, s, home)); len(got) != 0 {
		t.Errorf("dexpireover -z -n changed %q", got)
	}

	out, err = s.TryRun("dexpireover", "-z")
	if err != nil || !strings.Contains(out, "Compressed 2 files") {
		t.Errorf("dexpireover -z: %v, want exit status 0 and \"Compressed 2 files\":\n%s", err, out)
	}
	if got := compressDiffer(want, compressState(t, s, home)); len(got) != 0 {
		t.Errorf("after dexpireover -z these files are not as after -y -z: %q\n%s", got, out)
	}

	fields := kpFields(t, s, "e2e.test")
	for _, args := range [][]string{{"-z", "-n"}, {"-z"}} {
		restore(plain[:2]...)
		kp := s.ReadFile(t, "dactive.kp")
		s.WriteFile(t, "dactive.kp", kp[:26]+"0FFFFFFF"+kp[34:]) // the count of appends since the last sort
		if out, err := s.TryRun("dexpireover", args...); err != nil {
			t.Errorf("dexpireover %q with a sort due: %v\n%s", args, err, out)
		}
		if kp = s.ReadFile(t, "dactive.kp"); kp[26:34] != "00000000" {
			t.Errorf("dexpireover %q did not sort dactive.kp: %q", args, kp[:34])
		}
		got := kpFields(t, s, "e2e.test")
		for _, f := range []string{"NB", "NE", "CTS", "LMTS"} {
			if got[f] != fields[f] {
				t.Errorf("dexpireover %q with a sort due: %s is %q, want %q", args, f, got[f], fields[f])
			}
		}
	}
}

// TestDexpireoverCompressDryRunNameTaken (D-411): with -n, a data file that cannot be compressed
// because its .gz name is taken is reported as the real run reports it, and not counted.
// Input: compressTwoSite, with a .gz file beside the oldest data file; `-y -z -n`, then `-y -z -v`.
// Expected: both print the same lines for the data files, "Unable to compress" for the oldest one
// among them. -n: exit status 0, "1 files would be compressed", no file changed. Without -n: exit
// status 1, "Compressed 1 files", "Compression failed for 1 files", the oldest file and its .gz
// unchanged.
// Fails before the fix: -n has no "Unable to compress" line and says "2 files would be compressed".
func TestDexpireoverCompressDryRunNameTaken(t *testing.T) {
	s, home, plain, _ := compressTwoSite(t)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte("in the way"))
	w.Close()
	if err := os.WriteFile(filepath.Join(home, plain[0]+".gz"), gz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	before := compressState(t, s, home)
	perFile := func(out string) (lines []string) {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "Overview ") || strings.HasPrefix(l, "Unable to compress ") {
				lines = append(lines, l)
			}
		}
		return lines
	}
	unable := "Unable to compress " + home + plain[0]

	dry, err := s.TryRun("dexpireover", "-y", "-z", "-n")
	if err != nil || !slices.Contains(perFile(dry), unable) || !strings.Contains(dry, "1 files would be compressed") {
		t.Errorf("dexpireover -y -z -n: %v, want exit status 0, %q and \"1 files would be compressed\":\n%s", err, unable, dry)
	}
	if got := compressDiffer(before, compressState(t, s, home)); len(got) != 0 {
		t.Errorf("dexpireover -y -z -n changed %q", got)
	}

	out, err := s.TryRun("dexpireover", "-y", "-z", "-v")
	if err == nil || !strings.Contains(out, "Compressed 1 files") || !strings.Contains(out, "Compression failed for 1 files") {
		t.Errorf("dexpireover -y -z -v: %v, want exit status 1, one file compressed and one failed:\n%s", err, out)
	}
	if d, r := perFile(dry), perFile(out); !slices.Equal(d, r) {
		t.Errorf("the lines for the data files differ:\nwith -n    %q\nwithout -n %q", d, r)
	}
	changed := []string{"/dexpireover.lock", plain[1], plain[1] + ".gz"}
	slices.Sort(changed)
	if got := compressDiffer(before, compressState(t, s, home)); !slices.Equal(got, changed) {
		t.Errorf("dexpireover -y -z -v changed %q, want %q", got, changed)
	}
}

// TestDexpireoverCompressDryRunSkipsStale (D-617): data.0 expires now, is already
// below the first article number, or falls below it when the index shrinks to eight
// slots. Only data.4 should count for compression. Before the fix both files count.
func TestDexpireoverCompressDryRunSkipsStale(t *testing.T) {
	for _, scenario := range []string{"expires_now", "already_stale", "shrink"} {
		t.Run(scenario, func(t *testing.T) {
			s, home, plain, restore := compressTwoSite(t)
			mode := "-y"
			if scenario == "shrink" {
				mode = "-a"
				s.WriteFile(t, "dexpire.ctl", "e2e.*:x30:e4:i8:j8:F1:Z1\n")
			} else {
				s.WriteFile(t, "dexpire.ctl", "e2e.*:x1:e4:F1:Z1\n")
				hfxAge(t, overFilePath(t, s), []int{1, 2, 3}, time.Now().Add(-48*time.Hour))
				if scenario == "already_stale" {
					s.Run(t, "dexpireover", "-y", "-NB")
					restore(plain[0])
				}
			}
			before := compressState(t, s, home)

			dry := s.Run(t, "dexpireover", mode, "-z", "-n")
			if !slices.Contains(strings.Split(dry, "\n"), "1 files would be compressed") {
				t.Errorf("dexpireover %s -z -n: want one file to be compressed:\n%s", mode, dry)
			}
			if got := compressDiffer(before, compressState(t, s, home)); len(got) != 0 {
				t.Errorf("dexpireover %s -z -n changed %q", mode, got)
			}

			out := s.Run(t, "dexpireover", mode, "-z")
			if !slices.Contains(strings.Split(out, "\n"), "Compressed 1 files") {
				t.Errorf("dexpireover %s -z: want one compressed file:\n%s", mode, out)
			}
			after := compressState(t, s, home)
			for _, name := range []string{plain[0], plain[0] + ".gz", plain[1]} {
				if _, ok := after[name]; ok {
					t.Errorf("dexpireover %s -z left %q on disk", mode, name)
				}
			}
			for _, name := range plain[2:] {
				if got, ok := after[name]; !ok || got != before[name] {
					t.Errorf("dexpireover %s -z changed protected data file %q", mode, name)
				}
				if _, ok := after[name+".gz"]; ok {
					t.Errorf("dexpireover %s -z compressed protected data file %q", mode, name)
				}
			}
			zr, err := gzip.NewReader(bytes.NewReader([]byte(after[plain[1]+".gz"])))
			if err != nil {
				t.Fatalf("read surviving compressed data file: %v\n%s", err, out)
			}
			defer zr.Close()
			if got, err := io.ReadAll(zr); err != nil || string(got) != before[plain[1]] {
				t.Errorf("compressed data does not match %q: %v", plain[1], err)
			}
		})
	}
}

// TestDexpireoverCompressDryRunGrowth (D-617): when 40 articles make an index
// of 32 slots grow, the oldest data files still count for compression.
func TestDexpireoverCompressDryRunGrowth(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "e2e.*:x30:e4:a32:j512:F1:Z1\n"}})
	var arts [][]string
	for n := 1; n <= 40; n++ {
		arts = append(arts, newArticle(msgID(t), "e2e.test", fmt.Sprintf("growth %02d", n), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	s.Proc.Stop()

	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	var plain []string
	old := time.Now().Add(-3 * time.Hour)
	for n := 0; n <= 40; n += 4 {
		m, err := filepath.Glob(filepath.Join(home, "*", fmt.Sprintf("data.%d.*", n)))
		if err != nil || len(m) != 1 {
			t.Fatalf("data file %d: %q (%v), want one name", n, m, err)
		}
		if err := os.Chtimes(m[0], old, old); err != nil {
			t.Fatal(err)
		}
		plain = append(plain, strings.TrimPrefix(m[0], home))
	}
	before := compressState(t, s, home)
	dry := s.Run(t, "dexpireover", "-a", "-z", "-n")
	if !slices.Contains(strings.Split(dry, "\n"), "9 files would be compressed") {
		t.Errorf("dexpireover -a -z -n: want nine files to be compressed:\n%s", dry)
	}
	if got := compressDiffer(before, compressState(t, s, home)); len(got) != 0 {
		t.Fatalf("dexpireover -a -z -n changed %q", got)
	}

	out := s.Run(t, "dexpireover", "-a", "-z")
	if !slices.Contains(strings.Split(out, "\n"), "Compressed 9 files") {
		t.Errorf("dexpireover -a -z: want nine compressed files:\n%s", out)
	}
	after := compressState(t, s, home)
	for i, name := range plain {
		data, isPlain := after[name]
		_, isGzip := after[name+".gz"]
		if i < 9 {
			if isPlain || !isGzip {
				t.Errorf("dexpireover -a -z: want %q replaced by its gzip file", name)
			}
		} else if !isPlain || isGzip || data != before[name] {
			t.Errorf("dexpireover -a -z: want protected data file %q unchanged", name)
		}
	}

	// No 33 overwrote slot 1. Growth copies only 9 through 40, so the
	// old slot must not protect d.0 once a receipt proves the gap is old.
	for _, tc := range []struct {
		name string
		want int
	}{
		{"old_receipt", 1},
		{"fresh_receipt", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, index := overviewGapSite(t, "*:x30:e4:a32:j512:F1:Z1")
			feedOverviewGap(t, s, 1, 10, 40)
			s.Proc.Stop()
			if tc.name == "old_receipt" {
				hfxAge(t, index, []int{40}, time.Now().Add(-48*time.Hour))
			}
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			first := filepath.Join(filepath.Dir(index), "d.0.e2e.test")
			second := filepath.Join(filepath.Dir(index), "d.8.e2e.test")
			ageFile(t, first)
			ageFile(t, second)
			before := compressState(t, s, home)
			dry := s.Run(t, "dexpireover", "-a", "-z", "-n")
			if !slices.Contains(strings.Split(dry, "\n"), fmt.Sprintf("%d files would be compressed", tc.want)) {
				t.Errorf("dexpireover -a -z -n: want %d files to be compressed:\n%s", tc.want, dry)
			}
			if got := compressDiffer(before, compressState(t, s, home)); len(got) != 0 {
				t.Fatalf("dexpireover -a -z -n changed %q", got)
			}

			out := s.Run(t, "dexpireover", "-a", "-z")
			if !slices.Contains(strings.Split(out, "\n"), fmt.Sprintf("Compressed %d files", tc.want)) {
				t.Errorf("dexpireover -a -z: want %d compressed files:\n%s", tc.want, out)
			}
			after := compressState(t, s, home)
			for _, path := range []string{first, second} {
				name := strings.TrimPrefix(path, home)
				_, plain := after[name]
				_, gz := after[name+".gz"]
				wantGzip := path == second || tc.want == 2
				if plain || gz != wantGzip {
					t.Errorf("%s: plain=%t gzip=%t, want plain=false gzip=%t", name, plain, gz, wantGzip)
				}
			}
		})
	}
}
