package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestDoverctlCleanKeepsOverviewTemporaries (D-353) stops the real publisher
// at its first data rename. -R holds the index lock and has already removed
// the old data. -z holds the original data lock, and has copied that old data
// file's mtime to the temporary gzip. Clean must leave both publishers' files
// alone, while still removing abandoned copies when no writer owns them.
func TestDoverctlCleanKeepsOverviewTemporaries(t *testing.T) {
	shim := preloadShim(t, "hold-overview-publication", interruptOverviewRename)
	for _, site := range []struct {
		name, group, dir string
	}{
		{"top", "e2etop", ""},
		{"subdirectory", "e2e.test", "e2e"},
	} {
		for _, mode := range []string{"rewrite", "compress"} {
			t.Run(site.name+"/"+mode, func(t *testing.T) {
				const articles = 12
				s, _, home := hierFullReader(t, []string{site.group},
					map[string]string{"dexpire.ctl": "*:x30:e4:F1:Z1\n"})
				expiryFeed(t, s, site.group, articles)
				before := readOver(t, s, site.group, articles)
				if len(before) != articles {
					t.Fatalf("before expiry: OVER returned %d rows, want %d", len(before), articles)
				}
				s.Proc.Stop()

				dir := filepath.Join(home, site.dir)
				index := filepath.Join(dir, "o.0."+site.group)
				data := filepath.Join(dir, "d.0."+site.group)
				target := data
				args := []string{"-R", "-v"}
				destinations := []string{data, index}
				if mode == "compress" {
					// e4/F1 with 12 articles makes base 0 eligible once it is old.
					old := time.Now().Add(-24 * time.Hour)
					if err := os.Chtimes(data, old, old); err != nil {
						t.Fatalf("age overview data: %v", err)
					}
					target += ".gz"
					args = []string{"-y", "-z", "-v"}
					destinations = []string{target}
				}
				resume := pauseOverviewRename(t, s, shim, filepath.Base(target), args...)
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Fatalf("publication target %s already exists or cannot be checked: %v", target, err)
				}
				if mode == "compress" {
					if _, err := os.Stat(data); err != nil {
						t.Fatalf("original data missing before gzip publication: %v", err)
					}
				}

				type stagedFile struct {
					path, destination string
					info              os.FileInfo
					data              []byte
				}
				var staged []stagedFile
				for _, destination := range destinations {
					path := filepath.Join(dir, "."+filepath.Base(destination))
					info, err := os.Lstat(path)
					if err != nil {
						t.Fatalf("inspect staging path %s at the rename checkpoint: %v", path, err)
					}
					body, err := os.ReadFile(path)
					if err != nil || len(body) == 0 || !info.Mode().IsRegular() {
						t.Fatalf("staging path %s is not a nonempty regular file: %v", path, err)
					}
					staged = append(staged, stagedFile{path, destination, info, body})
				}

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean")
				cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
				cleanOut, err := cmd.CombinedOutput()
				cancel()
				if err != nil {
					t.Errorf("doverctl clean with a paused publisher: %v\n%s", err, cleanOut)
				}
				for _, file := range staged {
					after, err := os.Lstat(file.path)
					if err != nil || !os.SameFile(file.info, after) {
						t.Errorf("clean removed or replaced live temporary file %s: %v\n%s", file.path, err, cleanOut)
						continue
					}
					if got, err := os.ReadFile(file.path); err != nil || !bytes.Equal(got, file.data) {
						t.Errorf("clean changed live temporary file %s: %v\n%s", file.path, err, cleanOut)
					}
				}
				if out, err := resume(); err != nil {
					t.Fatalf("publish overview after concurrent clean: %v\n%s", err, out)
				}

				// Recreate the same temporary files as abandoned leftovers, using
				// their real contents from the checkpoint. There is no writer now.
				old := time.Now().Add(-24 * time.Hour)
				for _, file := range staged {
					if _, err := os.Lstat(file.path); !os.IsNotExist(err) {
						t.Fatalf("temporary path remains after publication: %s (%v)", file.path, err)
					}
					if err := os.WriteFile(file.path, file.data, 0o600); err != nil {
						t.Fatalf("create abandoned temporary file: %v", err)
					}
					if err := os.Chtimes(file.path, old, old); err != nil {
						t.Fatalf("age abandoned temporary file: %v", err)
					}
				}
				out := s.Run(t, "doverctl", "-v", "clean")
				for _, file := range staged {
					if _, err := os.Lstat(file.path); !os.IsNotExist(err) {
						t.Errorf("clean kept abandoned temporary file %s (%v)\n%s", file.path, err, out)
					}
					if got, err := os.ReadFile(file.destination); err != nil || !bytes.Equal(got, file.data) {
						t.Errorf("published file %s differs from the staged data: %v", file.destination, err)
					}
				}
				if mode == "compress" {
					if _, err := os.Lstat(data); !os.IsNotExist(err) {
						t.Errorf("original plain data remains after gzip publication: %s (%v)", data, err)
					}
				}
				restartReader(t, s)
				if after := readOver(t, s, site.group, articles); !slices.Equal(after, before) {
					t.Errorf("OVER changed after expiry and clean:\nbefore %q\nafter %q", before, after)
				}
			})
		}
	}
}
