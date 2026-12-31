package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// holdCacheMarker takes the same non-blocking lock as CreateCache.
func holdCacheMarker(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
}

// TestDexpirecacheMarkers: with space to spare, -i and the two-day rule
// must both reach empty .tmp files, including markers written by dreaderd.
// An empty file locked by a writer and a nonempty .tmp are not candidates.
func TestDexpirecacheMarkers(t *testing.T) {
	so := preloadShim(t, "statfsmarkers", statfsZeroSource+withMark(timeShiftSource)+tmpSwapSource)
	for _, tc := range []struct {
		name  string
		shift bool
		want  int
	}{
		{"inodes", false, 1},
		{"two_days", true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Config: map[string]string{"readercache": "on"},
				Files:  map[string]string{"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%d\tcache=lazy\n", spool.Port())},
			})
			cache := filepath.Join(s.Dir, "spool", "cache")
			// This comes first by creation time and, on a tie, by name.
			held := filepath.Join(cache, "-busy.tmp")
			if err := os.WriteFile(held, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			holdCacheMarker(t, held)
			r := s.Reader(t)
			for range 3 {
				id := msgID(t)
				head, body := splitArticle(newArticle(id, "e2e.test", "lazy cache", "body"))
				store.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
				r.ExpectCmd(220, "ARTICLE %s", id)
				r.ReadDotLines()
			}
			r.ExpectCmd(205, "QUIT")
			markers := cacheDirState(t, s).tmp
			if len(markers) != 4 {
				t.Fatalf("want three lazy markers and one held file, got %v", markers)
			}
			for _, p := range markers {
				if fi, err := os.Stat(p); err != nil || fi.Size() != 0 {
					t.Fatalf("want an empty marker at %s: %v, %v", p, fi, err)
				}
			}
			full := filepath.Join(cache, "data.tmp")
			if err := os.WriteFile(full, []byte("unfinished"), 0o644); err != nil {
				t.Fatal(err)
			}

			tmp := t.TempDir()
			mark := filepath.Join(tmp, "statfs")
			base := s.Env
			s.Env = append(s.Env, lockFaultEnv(so), "STATFSZERO_MARK="+mark, "STATFSZERO_FFREE=0")
			if tc.shift {
				shift := filepath.Join(tmp, "shift")
				if err := os.WriteFile(shift, []byte("259200\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				s.Env = append(s.Env, "TIMESHIFT_FILE="+shift)
			}
			out, err := s.TryRun("dexpirecache", "-d", cache, "-i", "1")
			s.Env = base
			if err != nil {
				t.Fatalf("dexpirecache: %v\n%s", err, out)
			}
			if b, err := os.ReadFile(mark); err != nil || len(b) == 0 {
				t.Fatalf("statfs shim was not called: %v\n%s", err, out)
			}
			gone := 0
			for _, p := range markers {
				if _, err := os.Stat(p); os.IsNotExist(err) && p != held {
					gone++
				} else if err != nil {
					t.Errorf("marker %s: %v", p, err)
				}
			}
			if gone != tc.want || !strings.Contains(out, fmt.Sprintf("* %7d empty files and links removed\n", tc.want)) {
				t.Errorf("removed %d markers, want %d counted once each\n%s", gone, tc.want, out)
			}
			if b, err := os.ReadFile(full); err != nil || string(b) != "unfinished" {
				t.Errorf("nonempty temporary file: %q, %v", b, err)
			}
		})
	}

	// A second reader creates a new empty marker under the same name
	// after its identity is recorded. Keep both the new marker and the renamed file.
	t.Run("replaced", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			args     []string
			swapOpen string
		}{
			// Swap at removal, after the scan. Otherwise readdir can find
			// the renamed empty file and select it for inode cleanup.
			// With -i the scan itself opens the marker once.
			{"inodes", []string{"-i", "1"}, "2"},
			{"space", []string{"-f", "1"}, "1"},
			{"both", []string{"-i", "1", "-f", "1"}, "2"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := NewSite(t, SiteOptions{NoStart: true})
				cache := filepath.Join(s.Dir, "spool", "cache")
				if err := os.MkdirAll(cache, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(cache, "live.tmp")
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				original, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				// dexpirecache leaves out a file newer than its start, and time() can still give
				// the second before the one in the inode.
				time.Sleep(time.Until(original.ModTime().Truncate(time.Second).Add(1100 * time.Millisecond)))
				s.Env = append(s.Env, lockFaultEnv(so), "STATFSZERO_BAVAIL=0", "STATFSZERO_FFREE=0",
					"TMPSWAP_SUFFIX=/live.tmp", "TMPSWAP_ON_OPEN="+tc.swapOpen)
				out := s.Run(t, "dexpirecache", append([]string{"-d", cache}, tc.args...)...)
				moved, err := os.Stat(filepath.Join(cache, "live"))
				if err != nil || !os.SameFile(original, moved) {
					t.Fatalf("expected the original marker to have been moved: %v\n%s", err, out)
				}
				replacement, err := os.Stat(path)
				if err != nil || replacement.Size() != 0 || os.SameFile(original, replacement) {
					t.Errorf("expected the empty replacement marker to remain: %v\n%s", err, out)
				}
			})
		}
	})
}

// TestAdmReaderMarkers: daily.reader expires only old, empty, unlocked
// cache markers, even when there is no space or inode pressure.
func TestAdmReaderMarkers(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	withAdm(admSource(t))(t, s)
	dir := filepath.Join(s.Dir, "spool", "cache", "00")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []struct {
		name  string
		hours int
		data  string
	}{
		{"00000000.aaaaaaaa.tmp", 120, ""},
		{"00000000.bbbbbbbb.tmp", 120, ""}, // locked
		{"00000000.cccccccc.tmp", 120, "unfinished"},
		{"00000000.dddddddd.tmp", 84, ""}, // only three complete days
		{"other.tmp", 120, ""},
	}
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		if err := os.WriteFile(path, []byte(f.data), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Duration(f.hours) * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	holdCacheMarker(t, filepath.Join(dir, files[1].name))
	runAdm(t, s, "daily.reader")
	if _, err := os.Stat(filepath.Join(dir, files[0].name)); !os.IsNotExist(err) {
		t.Errorf("want old marker removed, stat: %v", err)
	}
	for _, f := range files[1:] {
		if b, err := os.ReadFile(filepath.Join(dir, f.name)); err != nil || string(b) != f.data {
			t.Errorf("want %s kept intact: %q, %v", f.name, b, err)
		}
	}
}
