package e2e

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Fail only the installation of this fixture's empty marker.
const cacheMarkerRenameSource = `
#include <dlfcn.h>
#include <errno.h>

int
rename(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");

    if (strcmp(to, "./00/01234567.89abcdef") == 0) {
	fprintf(stderr, "refused marker rename\n");
	errno = ENOSPC;
	return -1;
    }
    return real(from, to);
}
`

// TestDexpirecacheReplace (D-453): keep the article open across -t. Reading
// the descriptor afterwards checks the bytes a mapping would still need,
// without touching a mapping of a file the old program truncated.
func TestDexpirecacheReplace(t *testing.T) {
	for _, tc := range []struct {
		name, fault string
	}{
		{"marker", ""},
		{"rename_failed", cacheMarkerRenameSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			so := preloadShim(t, "cachemarker", statfsZeroSource+tc.fault)
			s := NewSite(t, SiteOptions{NoStart: true})
			cache := filepath.Join(s.Dir, "spool", "cache")
			dir := filepath.Join(cache, "00")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "01234567.89abcdef")
			body := bytes.Repeat([]byte("cached article line\r\n"), 1000)
			if err := os.WriteFile(path, body, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
			// a minute old: time() can be a few milliseconds behind the clock of the file
			// system, and dexpirecache removes no file from a second that is still to come
			old := time.Now().Add(-time.Minute)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			reader, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			before, err := reader.Stat()
			if err != nil {
				t.Fatal(err)
			}

			mark := filepath.Join(s.Dir, "statfs")
			s.Env = append(s.Env, lockFaultEnv(so), "STATFSZERO_MARK="+mark, "STATFSZERO_BAVAIL=0")
			out := s.Run(t, "dexpirecache", "-d", cache, "-f", "1000", "-t")
			if b, err := os.ReadFile(mark); err != nil || len(b) == 0 {
				t.Fatalf("statfs shim not used (%v):\n%s", err, out)
			}
			if !strings.Contains(out, "1 files have been cleaned") {
				t.Errorf("want one cleaned article:\n%s", out)
			}
			if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, body) {
				t.Errorf("open reader got %d bytes (%v), want the original %d bytes", len(got), err, len(body))
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.fault != "" {
				if !strings.Contains(out, "refused marker rename") || len(entries) != 0 {
					t.Errorf("want failed rename, unlink and no temporary file, got %v:\n%s", entries, out)
				}
				return
			}
			after, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || !after.Mode().IsRegular() || after.Size() != 0 || os.SameFile(before, after) {
				t.Errorf("want only a new empty marker, got %v, %v", entries, after)
			}
			a, b := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
			if a.Uid != b.Uid || a.Gid != b.Gid || before.Mode().Perm() != after.Mode().Perm() {
				t.Errorf("marker owner/group/mode %d/%d/%o, want %d/%d/%o", b.Uid, b.Gid, after.Mode().Perm(), a.Uid, a.Gid, before.Mode().Perm())
			}
		})
	}
}

// An overlapping inode scan must not remove another run's temporary
// replacement between creation and rename. A published marker is eligible.
func TestDexpirecachePendingMarker(t *testing.T) {
	so := preloadShim(t, "pendingmarker", statfsZeroSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	cache := t.TempDir()
	for _, name := range []string{".dex.abc123", "01234567.89abcdef"} {
		if err := os.WriteFile(filepath.Join(cache, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mark := filepath.Join(s.Dir, "statfs")
	s.Env = append(s.Env, lockFaultEnv(so), "STATFSZERO_MARK="+mark, "STATFSZERO_FFREE=0")
	out := s.Run(t, "dexpirecache", "-d", cache, "-i", "2")
	if b, err := os.ReadFile(mark); err != nil || len(b) == 0 {
		t.Fatalf("statfs shim not used (%v):\n%s", err, out)
	}
	entries, err := os.ReadDir(cache)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".dex.abc123" {
		t.Fatalf("want only the pending marker, got %v (%v):\n%s", entries, err, out)
	}
}
