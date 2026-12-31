package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDexpirecacheDefaultDir: without -d, dexpirecache works on the configured cache
// directory (path_cache) and reads diablo.config given with -C. Before, -d had no default
// (chdir(NULL): "Unable to change to `(null)'") and -C was an unknown option.
func TestDexpirecacheDefaultDir(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	if err := os.MkdirAll(filepath.Join(s.Dir, "spool/cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-v", "-f", "1"},
		{"-v", "-f", "1", "-C", filepath.Join(s.Dir, "diablo.config")},
	} {
		out, err := s.TryRun("dexpirecache", args...)
		if err != nil || !strings.Contains(out, "No need to expire cache") {
			t.Errorf("dexpirecache %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// TestDexpirecacheNoInodeCount (D-299): btrfs has no fixed number of inodes and reports
// f_files and f_ffree as 0. dexpirecache -i read the 0 free inodes as "none free", so at every
// run it removed the oldest empty cache files (articles kept as uncacheable) and symbolic
// links, as if the inodes had run out. Now a file system with f_files 0 leaves the free inodes
// unknown: -i is not applied there (a message says so), while -f still is.
//
// The cache has two cache files with content and three empty files and a symbolic link (what
// -i removes), all an hour old, and a preloaded library answers statfs() as btrfs does.
//   - inodes_unknown: -i 1000, plenty of free space: nothing is removed. Fails before the fix:
//     at least one empty file or link is removed.
//   - space_low: -f 1000 -i 1000, no free blocks: the two cache files go (-f), the empty
//     files and the link stay. Fails before the fix in the same way.
//   - inodes_known: -i 1000 and the library reports 1 Mi inodes, 10 free: -i still applies
//     where the count is known, so at least one empty file or link goes (passes before and
//     after the fix).
//   - space_negative (D-752, FreeBSD only): -1000 blocks available, as UFS reports once root has
//     written into the reserve. With -f the cache files go; without -f nothing does.
func TestDexpirecacheNoInodeCount(t *testing.T) {
	so := preloadShim(t, "statfszero", statfsZeroSource)
	const msg = "reports no inode count: not expiring for -i there"
	for _, tc := range []struct {
		name        string
		args        []string
		env         []string
		markersGone bool // at least one empty file or link removed (else all kept)
		filesGone   bool // both cache files with content removed (else both kept)
		message     bool // the "no inode count" message must be there (else must not)
	}{
		{"inodes_unknown", []string{"-i", "1000"}, nil, false, false, true},
		{"space_low", []string{"-f", "1000", "-i", "1000"}, []string{"STATFSZERO_BAVAIL=0"}, false, true, true},
		{"space_negative", []string{"-f", "1000"}, []string{"STATFSZERO_BAVAIL=-1000", "STATFSZERO_FFREE=1000"}, false, true, false},
		{"space_negative_large", []string{"-f", "2147480000"}, []string{"STATFSZERO_BAVAIL=-1000", "STATFSZERO_FFREE=1000"}, false, true, false},
		{"space_negative_inodes", []string{"-i", "1000"}, []string{"STATFSZERO_BAVAIL=-1000", "STATFSZERO_FFREE=1000"}, false, false, false},
		{"space_negative_no_limit", nil, []string{"STATFSZERO_BAVAIL=-1000", "STATFSZERO_FFREE=1000"}, false, false, false},
		{"inodes_known", []string{"-i", "1000"}, []string{"STATFSZERO_FFREE=10"}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.name, "space_negative") && runtime.GOOS != "freebsd" {
				t.Skip("shown on FreeBSD only, where f_bavail is signed")
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			cache := filepath.Join(s.Dir, "spool", "cache")
			dir := filepath.Join(cache, "00")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			var files, markers []string
			for _, n := range []string{"a1", "a2"} {
				p := filepath.Join(dir, n)
				f, err := os.Create(p)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.Write([]byte(strings.Repeat("article line\r\n", 600)))
				if err == nil {
					err = f.Sync()
				}
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
				files = append(files, p)
			}
			for _, n := range []string{"e1", "e2", "e3"} {
				p := filepath.Join(dir, n)
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
				markers = append(markers, p)
			}
			l := filepath.Join(dir, "l1")
			if err := os.Symlink("e1", l); err != nil {
				t.Fatal(err)
			}
			markers = append(markers, l)
			if tc.filesGone {
				// dexpirecache counts a regular file with no blocks as an empty one
				for _, p := range files {
					if st, err := os.Lstat(p); err != nil || st.Sys().(*syscall.Stat_t).Blocks == 0 {
						t.Skipf("%s shows no blocks on this file system (%v)", p, err)
					}
				}
			}

			mark := filepath.Join(t.TempDir(), "statfs")
			base := s.Env
			s.Env = append(slices.Clone(base), append([]string{lockFaultEnv(so), "STATFSZERO_MARK=" + mark}, tc.env...)...)
			args := append([]string{"-d", cache, "-v"}, tc.args...)
			out, err := s.TryRun("dexpirecache", args...)
			s.Env = base
			if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
				t.Fatalf("the shim was never asked (%v):\n%s", rerr, out)
			}
			if err != nil {
				t.Errorf("dexpirecache %s: %v", strings.Join(args, " "), err)
			}
			if strings.HasPrefix(tc.name, "space_negative") && tc.filesGone {
				n, _ := strconv.ParseInt(tc.args[1], 10, 64) // the 4000 KiB that are missing count too
				if want := fmt.Sprintf("Free Space needed : %d\n", n+4000); !strings.Contains(out, want) {
					t.Errorf("no %q in the output", want)
				}
			}
			gone := func(p string) bool { _, err := os.Lstat(p); return err != nil }
			n := 0
			for _, p := range markers {
				if gone(p) {
					n++
				}
			}
			switch {
			case tc.markersGone && n == 0:
				t.Errorf("no empty file or link removed, want the inode limit applied")
			case !tc.markersGone && n > 0:
				t.Errorf("%d of %d empty files and links removed, want all kept", n, len(markers))
			}
			for _, p := range files {
				if g := gone(p); g != tc.filesGone {
					t.Errorf("cache file %s removed: %v, want %v", filepath.Base(p), g, tc.filesGone)
				}
			}
			if c := strings.Count(out, msg); tc.message && c != 1 {
				t.Errorf("message %q given %d times, want once", msg, c)
			} else if !tc.message && c != 0 {
				t.Errorf("message %q given, want none", msg)
			}
			if t.Failed() {
				t.Logf("dexpirecache %s: err=%v\n%s", strings.Join(args, " "), err, out)
			}
		})
	}
}

// TestDexpirecacheInodeOrder (D-302): dexpirecache -i N should remove the N oldest empty
// cache files and symbolic links (by ctime, oldest first), ties in the order of their names.
// addSLink() kept its sorted list's end at the first entry met in directory order and left out
// every newer entry, and an entry with the same ctime as the list's end was never linked in,
// while a full list kept N+1 entries. So -i N removed only the first entry met and the older
// ones, at most N+1.
//
// In four, one and all the cache has seven empty files and links made in three seconds:
// 00/a1 (empty file) and 01/a2 (link) in the first, 00/b1, 00/b2 and 01/b3 (empty files) in
// the second, 00/c1 (empty file) and 01/c2 (link) in the third. Two cache files with content
// are an hour old, and a preloaded library reports 1 Mi inodes, none free, so that all N
// inodes are needed.
//   - four: -i 4 removes ./00/a1, ./01/a2, ./00/b1, ./00/b2, in that order. Fails before the
//     fix whatever the directory order: 1, 3 or 5 entries are removed (the first met is in
//     the first, second or third second).
//   - one: -i 1 removes ./00/a1 only.
//   - all: -i 10 removes all seven, oldest first.
//   - same: five made in one second instead (00/s1, 00/s2, 00/s5 empty files, 01/s3 a link,
//     01/s4 an empty file): -i 3 removes ./00/s1, ./00/s2, ./00/s5, in the order of the names.
//     Fails before the fix whatever the directory order: one entry is removed (the first met;
//     the others have its ctime and were never linked in).
//
// The two cache files with content stay in each case (-i does not remove them).
func TestDexpirecacheInodeOrder(t *testing.T) {
	so := preloadShim(t, "statfszero", statfsZeroSource)
	threeSeconds := [][]string{{"00/a1", "01/a2"}, {"00/b1", "00/b2", "01/b3"}, {"00/c1", "01/c2"}}
	links := map[string]bool{"01/a2": true, "01/c2": true, "01/s3": true}
	for _, tc := range []struct {
		name   string
		groups [][]string // made one second after another, in each the order of the names
		n      int
	}{
		{"four", threeSeconds, 4},
		{"one", threeSeconds, 1},
		{"all", threeSeconds, 10},
		{"same", [][]string{{"00/s1", "00/s2", "00/s5", "01/s3", "01/s4"}}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := tc.groups
			var order []string // oldest first
			for _, g := range groups {
				order = append(order, g...)
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			cache := filepath.Join(s.Dir, "spool", "cache")
			for _, d := range []string{"00", "01"} {
				if err := os.MkdirAll(filepath.Join(cache, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			old := time.Now().Add(-time.Hour)
			var files []string
			for _, n := range []string{"00/f1", "01/f2"} {
				p := filepath.Join(cache, n)
				f, err := os.Create(p)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.Write([]byte(strings.Repeat("article line\r\n", 600)))
				if err == nil {
					err = f.Sync()
				}
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
				// dexpirecache counts a regular file with no blocks as an empty one
				if st, err := os.Lstat(p); err != nil || st.Sys().(*syscall.Stat_t).Blocks == 0 {
					t.Skipf("%s shows no blocks on this file system (%v)", p, err)
				}
				files = append(files, p)
			}
			// Each group is made just after a whole second; a new file's mtime is its
			// ctime, so the mtimes show that each group shares one ctime second.
			var secs []int64
			for _, g := range groups {
				now := time.Now()
				time.Sleep(now.Truncate(time.Second).Add(time.Second + 100*time.Millisecond).Sub(now))
				for _, n := range g {
					p := filepath.Join(cache, n)
					var err error
					if links[n] {
						err = os.Symlink("f1", p)
					} else {
						err = os.WriteFile(p, nil, 0o644)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				for _, n := range g {
					st, err := os.Lstat(filepath.Join(cache, n))
					if err != nil {
						t.Fatal(err)
					}
					secs = append(secs, st.ModTime().Unix())
				}
			}
			for i, k := 0, 0; i < len(groups); i++ {
				for j := range groups[i] {
					if secs[k+j] != secs[k] || (k > 0 && secs[k] <= secs[k-1]) {
						t.Fatalf("setup: the groups are not in one second each: %v", secs)
					}
				}
				k += len(groups[i])
			}

			mark := filepath.Join(t.TempDir(), "statfs")
			base := s.Env
			s.Env = append(slices.Clone(base), lockFaultEnv(so), "STATFSZERO_MARK="+mark, "STATFSZERO_FFREE=0")
			args := []string{"-d", cache, "-v", "-i", strconv.Itoa(tc.n)}
			out, err := s.TryRun("dexpirecache", args...)
			s.Env = base
			if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
				t.Fatalf("the shim was never asked (%v):\n%s", rerr, out)
			}
			if err != nil {
				t.Errorf("dexpirecache %s: %v", strings.Join(args, " "), err)
			}

			want := order[:min(tc.n, len(order))]
			var removed []string
			for _, l := range strings.Split(out, "\n") {
				if r, ok := strings.CutPrefix(l, "Removing ./"); ok {
					removed = append(removed, r)
				}
			}
			if !slices.Equal(removed, want) {
				t.Errorf("removed %q, want %q", removed, want)
			}
			gone := func(p string) bool { _, err := os.Lstat(p); return err != nil }
			for _, n := range order {
				if g, w := gone(filepath.Join(cache, n)), slices.Contains(want, n); g != w {
					t.Errorf("%s removed: %v, want %v", n, g, w)
				}
			}
			for _, p := range files {
				if gone(p) {
					t.Errorf("cache file %s removed, want kept", filepath.Base(p))
				}
			}
			if t.Failed() {
				t.Logf("dexpirecache %s: err=%v\n%s", strings.Join(args, " "), err, out)
			}
		})
	}
}

// TestDexpirecacheReport (D-303): the statistics at the end of a run. The empty cache files and
// symbolic links that -i removes (removeLinks()), and those addSLink() removes because their
// ctime is more than two days old, were not counted anywhere: a run that removed only those
// said "0 files have been cleaned". And a run that removed no cache file with content printed
// "Oldest removed file was created 0 days 0 hrs 0 min 0 sec ago" and "Newest removed file was
// created 20783 days 0 hrs 13 min 28 sec ago" (on 2026-11-26: newestremoved starts at 0, the
// epoch). Now a line "* N empty files and links removed" counts each entry removed once, and
// the two age lines are printed only when a cache file with content was removed.
//
// The cache has two empty files and a symbolic link (made now), and in all but none two cache
// files with content an hour old. A preloaded library answers statfs() (no free blocks with
// -f, no free inodes of 1 Mi with -i) and in old_* moves time() three days ahead
// (timeShiftSource). Every case fails before the fix, as there was no "empty files and links
// removed" line; inodes, none and old_inodes also because both age lines were printed.
//   - inodes: -i 3: the three entries go; 0 files cleaned, 3 empty files and links removed, no
//     age lines.
//   - space: -f 1000: the two cache files go, the entries stay; 2 files cleaned, 0 empty files
//     and links removed, both age lines (less than a day).
//   - none: -f 1000 with no cache file with content: nothing goes; 0 and 0, no age lines.
//   - old_space: -f 1000, three days on: the cache files go (-f) and so do the entries
//     (addSLink()'s two-day rule, not changed here); 2 cleaned, 3 empty files and links
//     removed, both age lines (3 days).
//   - old_inodes: -i 3, three days on: the two-day rule removes the entries before
//     removeLinks() does; they are counted once: 3.
func TestDexpirecacheReport(t *testing.T) {
	so := preloadShim(t, "statfstime", statfsZeroSource+withMark(timeShiftSource))
	for _, tc := range []struct {
		name        string
		args        []string
		env         []string
		shifted     bool // time() three days ahead
		content     bool // two cache files with content, an hour old
		contentGone bool
		entriesGone bool
		cleaned     int    // "files have been cleaned"
		links       int    // "empty files and links removed"
		ages        string // the age lines must begin so ("" = no age lines)
	}{
		{"inodes", []string{"-i", "3"}, []string{"STATFSZERO_FFREE=0"}, false, true, false, true, 0, 3, ""},
		{"space", []string{"-f", "1000"}, []string{"STATFSZERO_BAVAIL=0"}, false, true, true, false, 2, 0, "0 days "},
		{"none", []string{"-f", "1000"}, []string{"STATFSZERO_BAVAIL=0"}, false, false, false, false, 0, 0, ""},
		{"old_space", []string{"-f", "1000"}, []string{"STATFSZERO_BAVAIL=0"}, true, true, true, true, 2, 3, "3 days "},
		{"old_inodes", []string{"-i", "3"}, []string{"STATFSZERO_FFREE=0"}, true, true, false, true, 0, 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			cache := filepath.Join(s.Dir, "spool", "cache")
			for _, d := range []string{"00", "01"} {
				if err := os.MkdirAll(filepath.Join(cache, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var files []string
			if tc.content {
				old := time.Now().Add(-time.Hour)
				for _, n := range []string{"00/f1", "01/f2"} {
					p := filepath.Join(cache, n)
					f, err := os.Create(p)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.Write([]byte(strings.Repeat("article line\r\n", 600)))
					if err == nil {
						err = f.Sync()
					}
					if cerr := f.Close(); err == nil {
						err = cerr
					}
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(p, old, old); err != nil {
						t.Fatal(err)
					}
					// dexpirecache counts a regular file with no blocks as an empty one
					if st, err := os.Lstat(p); err != nil || st.Sys().(*syscall.Stat_t).Blocks == 0 {
						t.Skipf("%s shows no blocks on this file system (%v)", p, err)
					}
					files = append(files, p)
				}
			}
			var entries []string
			for _, n := range []string{"00/e1", "00/e2", "01/l1"} {
				p := filepath.Join(cache, n)
				var err error
				if n == "01/l1" {
					err = os.Symlink("f2", p)
				} else {
					err = os.WriteFile(p, nil, 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, p)
			}

			tmp := t.TempDir()
			mark := filepath.Join(tmp, "statfs")
			env := append([]string{lockFaultEnv(so), "STATFSZERO_MARK=" + mark}, tc.env...)
			if tc.shifted {
				shift := filepath.Join(tmp, "shift")
				if err := os.WriteFile(shift, []byte("259200\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				env = append(env, "TIMESHIFT_FILE="+shift)
			}
			base := s.Env
			s.Env = append(slices.Clone(base), env...)
			args := append([]string{"-d", cache, "-v"}, tc.args...)
			out, err := s.TryRun("dexpirecache", args...)
			s.Env = base
			if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
				t.Fatalf("the shim was never asked (%v):\n%s", rerr, out)
			}
			if err != nil {
				t.Errorf("dexpirecache %s: %v", strings.Join(args, " "), err)
			}
			if tc.shifted && !strings.Contains(out, "Oldest file found was created 3 days ") {
				t.Fatalf("time() was not moved three days on:\n%s", out)
			}

			gone := func(p string) bool { _, err := os.Lstat(p); return err != nil }
			for _, p := range files {
				if g := gone(p); g != tc.contentGone {
					t.Errorf("cache file %s removed: %v, want %v", filepath.Base(p), g, tc.contentGone)
				}
			}
			for _, p := range entries {
				if g := gone(p); g != tc.entriesGone {
					t.Errorf("entry %s removed: %v, want %v", filepath.Base(p), g, tc.entriesGone)
				}
			}
			for _, want := range []string{
				fmt.Sprintf("* %7d files have been cleaned\n", tc.cleaned),
				fmt.Sprintf("* %7d empty files and links removed\n", tc.links),
			} {
				if !strings.Contains(out, want) {
					t.Errorf("no line %q", strings.TrimSuffix(want, "\n"))
				}
			}
			for _, l := range []string{"Oldest removed file was created ", "Newest removed file was created "} {
				var got []string
				for _, line := range strings.Split(out, "\n") {
					if strings.HasPrefix(line, l) {
						got = append(got, line)
					}
				}
				switch {
				case tc.ages == "" && len(got) > 0:
					t.Errorf("age line printed with no cache file removed: %q", got)
				case tc.ages != "" && (len(got) != 1 || !strings.HasPrefix(got[0], l+tc.ages)):
					t.Errorf("age lines %q, want one beginning %q", got, l+tc.ages)
				}
			}
			if t.Failed() {
				t.Logf("dexpirecache %s: err=%v\n%s", strings.Join(args, " "), err, out)
			}
		})
	}
}

// dexpirecacheBlocks returns st_blocks of the files once ZFS has written them out: until
// then it reports one block per file (about 5 s; fsync() and sync() do not wait for it). The
// last file, 8 KiB that do not compress, is watched until it shows 16 blocks, then all of
// them until two readings half a second apart agree.
func dexpirecacheBlocks(t *testing.T, files []string) []int64 {
	t.Helper()
	read := func() []int64 {
		var out []int64
		for _, p := range files {
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, st.Sys().(*syscall.Stat_t).Blocks)
		}
		return out
	}
	syscall.Sync()
	deadline := time.Now().Add(30 * time.Second)
	for out := read(); ; {
		time.Sleep(500 * time.Millisecond)
		next := read()
		if next[len(next)-1] >= 16 && slices.Equal(out, next) {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("block counts not settled after 30 s: %v, %v", out, next)
		}
		out = next
	}
}

// TestDexpirecacheBlocksTruncate (D-451): with -t, -f counts a truncated cache file as the
// blocks it had less those an empty file keeps (ZFS: one, ext4: none). Before, its blocks
// rounded down to KiB were counted, so on ZFS -f stopped too early. The target is the oldest
// article's credit rounded up to KiB, so on the layouts tested (ZFS, where an empty file keeps
// one block, and tmpfs, where it keeps none) a credit one block off (a missing probe)
// truncates one article more or fewer: on ZFS the two oldest, on tmpfs the oldest only.
func TestDexpirecacheBlocksTruncate(t *testing.T) {
	so := preloadShim(t, "statfszero", statfsZeroSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	cache := filepath.Join(s.Dir, "spool", "cache")
	if err := os.MkdirAll(filepath.Join(cache, "00"), 0o755); err != nil {
		t.Fatal(err)
	}
	small := []byte(strings.Repeat("article line\r\n", 600))
	bodies := [][]byte{small, small, randBytes(8192, 1), randBytes(8192, 2)}
	empty := filepath.Join(s.Dir, "spool", "empty")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var files []string
	for i, body := range bodies {
		p := filepath.Join(cache, "00", fmt.Sprintf("a%d", i))
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Duration(len(bodies)-i) * time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		files = append(files, p)
	}
	blocks := dexpirecacheBlocks(t, append([]string{empty}, files...))
	keep, blocks := blocks[0], blocks[1:]
	kib := max((blocks[0]-keep+1)/2, 1)
	// oldest first, each article counted less what the empty file keeps
	truncated, freed := 0, int64(0)
	for ; freed < 2*kib && truncated < len(files); truncated++ {
		freed += max(blocks[truncated]-keep, 0)
	}
	if freed < 2*kib || truncated == len(files) {
		t.Skipf("block counts %v give no stopping point", blocks)
	}
	t.Logf("st_blocks %v, empty file %d, -f %d: the %d oldest truncated", blocks, keep, kib, truncated)

	mark := filepath.Join(t.TempDir(), "statfs")
	base := s.Env
	s.Env = append(slices.Clone(base), lockFaultEnv(so), "STATFSZERO_MARK="+mark, "STATFSZERO_BAVAIL=0")
	args := []string{"-d", cache, "-v", "-f", strconv.FormatInt(kib, 10), "-t"}
	out, err := s.TryRun("dexpirecache", args...)
	s.Env = base
	if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
		t.Fatalf("the shim was never asked (%v):\n%s", rerr, out)
	}
	if err != nil {
		t.Errorf("dexpirecache %s: %v", strings.Join(args, " "), err)
	}
	for i, p := range files {
		want := int64(len(bodies[i]))
		if i < truncated {
			want = 0
		}
		if st, err := os.Lstat(p); err != nil || st.Size() != want {
			t.Errorf("%s: %v, want it kept at length %d", filepath.Base(p), err, want)
		}
	}
	if t.Failed() {
		t.Logf("dexpirecache %s:\n%s", strings.Join(args, " "), out)
	}
}

// TestDexpirecacheTmpLocked (D-451): a *.tmp is an empty marker of the lazy cache or a cache
// file a reader is still writing, which CreateCache() holds locked until it is renamed.
// dexpirecache now leaves a held *.tmp alone and unlinks only one nobody holds, counting the
// blocks of the file it unlinked; and a *.tmp no longer counts when the candidates are
// pruned, so one left alone cannot stand in for the cache files. Before, a held *.tmp was
// unlinked as well.
//
// live.tmp has 8 KiB, dead.tmp none; the cache file a0 is made newer than both (the
// program's clock runs two hours ahead), and -f 4 (8 blocks) with no free space asks for more
// than the empty files have and less than live.tmp's blocks.
//   - held: the test holds the lock dreaderd takes on live.tmp: it is kept, dead.tmp and a0
//     go. Counted in pruning, live.tmp would push a0 out of the candidates.
//   - replaced: just before dexpirecache opens live.tmp, a preloaded library renames it to
//     live (a reader's commit) and leaves an empty live.tmp in its place (another reader's
//     marker): live is kept, live.tmp, dead.tmp and a0 go. Counted with the size the scan
//     saw, the empty file would have stopped -f before a0.
func TestDexpirecacheTmpLocked(t *testing.T) {
	so := preloadShim(t, "statfstmp", statfsZeroSource+withMark(timeShiftSource)+tmpSwapSource)
	for _, tc := range []struct {
		name       string
		held       bool
		kept, gone []string
	}{
		{"held", true, []string{"live.tmp"}, []string{"dead.tmp", "a0"}},
		{"replaced", false, []string{"live"}, []string{"live.tmp", "dead.tmp", "a0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			dir := filepath.Join(s.Dir, "spool", "cache", "00")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			live, dead, a0 := filepath.Join(dir, "live.tmp"), filepath.Join(dir, "dead.tmp"), filepath.Join(dir, "a0")
			for _, f := range []struct {
				p    string
				body []byte
			}{{live, randBytes(8192, 3)}, {dead, nil}, {a0, []byte(strings.Repeat("article line\r\n", 600))}} {
				if err := os.WriteFile(f.p, f.body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(a0, later, later); err != nil {
				t.Fatal(err)
			}
			t.Logf("st_blocks a0, dead.tmp, live.tmp: %v", dexpirecacheBlocks(t, []string{a0, dead, live}))

			tmp := t.TempDir()
			shift, mark := filepath.Join(tmp, "shift"), filepath.Join(tmp, "statfs")
			if err := os.WriteFile(shift, []byte("7200\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			env := []string{lockFaultEnv(so), "STATFSZERO_MARK=" + mark, "STATFSZERO_BAVAIL=0", "TIMESHIFT_FILE=" + shift}
			if tc.held {
				f, err := os.OpenFile(live, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4} // as hflock()
				if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
					t.Fatal(err)
				}
			} else {
				env = append(env, "TMPSWAP_SUFFIX=/00/live.tmp")
			}
			base := s.Env
			s.Env = append(slices.Clone(base), env...)
			args := []string{"-d", filepath.Dir(dir), "-v", "-f", "4"}
			out, err := s.TryRun("dexpirecache", args...)
			s.Env = base
			if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
				t.Fatalf("the shim was never asked (%v):\n%s", rerr, out)
			}
			if err != nil {
				t.Errorf("dexpirecache %s: %v", strings.Join(args, " "), err)
			}
			for _, n := range tc.kept {
				if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
					t.Errorf("%s: %v, want it kept", n, err)
				}
			}
			for _, n := range tc.gone {
				if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
					t.Errorf("%s kept, want it removed", n)
				}
			}
			if t.Failed() {
				t.Logf("dexpirecache %s:\n%s", strings.Join(args, " "), out)
			}
		})
	}
}

// tmpSwapSource: a matching open() of TMPSWAP_SUFFIX (a *.tmp) first renames
// the file to the name without ".tmp", as a reader's CommitCache() does, and creates an empty
// file in its place, as another reader's CreateCache() does in the lazy cache. If either step
// fails, the program aborts, so the test fails. TMPSWAP_ON_OPEN selects which matching
// open triggers the swap (the first by default).
const tmpSwapSource = `
static int
swap_open(const char *sym, const char *path, int flags, va_list ap)
{
    static int matched, swapped;
    int (*real)(const char *, int, ...) = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, sym);
    const char *w = getenv("TMPSWAP_SUFFIX");
    const char *on_open = getenv("TMPSWAP_ON_OPEN");
    size_t n = strlen(path), m = w != NULL ? strlen(w) : 0;
    mode_t mode = (flags & O_CREAT) ? (mode_t)va_arg(ap, int) : 0;
    char p[4096];
    int fd;

    if (!swapped && m > 4 && n >= m && strcmp(path + n - m, w) == 0 &&
        ++matched == (on_open != NULL ? atoi(on_open) : 1)) {
	swapped = 1;
	snprintf(p, sizeof(p), "%.*s", (int)(n - 4), path);
	/* a swap half done would let the case pass for the wrong reason */
	if (rename(path, p) != 0 || (fd = real(path, O_WRONLY | O_CREAT | O_EXCL, 0644)) < 0)
	    abort();
	close(fd);
    }
    return real(path, flags, mode);
}

int
open(const char *path, int flags, ...)
{
    va_list ap;
    int r;

    va_start(ap, flags);
    r = swap_open("open", path, flags, ap);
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
    r = swap_open("open64", path, flags, ap);
    va_end(ap);
    return r;
}
#endif
`
