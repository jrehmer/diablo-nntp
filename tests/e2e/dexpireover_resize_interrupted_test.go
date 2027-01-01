package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Stop or pause immediately before publishing the selected overview file.
const interruptOverviewRename = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

int rename(const char *from, const char *to)
{
    static int (*real_rename)(const char *, const char *);
    const char *name = strrchr(to, '/');
    const char *target = getenv("OVERVIEW_RENAME_TARGET");

    if (!real_rename)
        real_rename = dlsym(RTLD_NEXT, "rename");
    if (target && strcmp(name ? name + 1 : to, target) == 0) {
        const char *ready = getenv("OVERVIEW_RENAME_READY");
        const char *release = getenv("OVERVIEW_RENAME_RELEASE");
        int fd;

        if (!ready)
            _exit(77);
        if (!release || (fd = open(ready, O_CREAT|O_EXCL|O_WRONLY, 0600)) < 0)
            _exit(78);
        close(fd);
        for (int n = 0; n < 6000; ++n) {
            if (access(release, F_OK) == 0)
                return real_rename(from, to);
            usleep(10000);
        }
        _exit(79);
    }
    return real_rename(from, to);
}
`

func pauseOverviewRename(t *testing.T, s *Site, so, target string, args ...string) func() (string, error) {
	t.Helper()
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dexpireover"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
		"OVERVIEW_RENAME_TARGET="+target, "OVERVIEW_RENAME_READY="+ready, "OVERVIEW_RENAME_RELEASE="+release)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waited bool
	var waitErr error
	resume := func() (string, error) {
		if !waited {
			waited = true
			releaseErr := os.WriteFile(release, nil, 0o600)
			if releaseErr != nil {
				cancel()
			}
			waitErr = errors.Join(releaseErr, cmd.Wait())
			cancel()
		}
		return out.String(), waitErr
	}
	t.Cleanup(func() { _, _ = resume() })
	if !expiryEventually(15, func() bool { _, err := os.Stat(ready); return err == nil }) {
		out, err := resume()
		t.Fatalf("dexpireover did not reach the rename checkpoint for %s: %v\n%s", target, err, out)
	}
	return resume
}

// runConcurrentExpiry runs dexpireover beside another one that has the index of a group locked:
// it leaves that group out and says so (exit status 1).
func runConcurrentExpiry(s *Site) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dexpireover"), "-a", "-v", "-l1")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() == 1 && bytes.Contains(out, []byte("1 group(s) left out")) {
		err = nil
	}
	return string(out), err
}

func runResizeCleanupWhilePaused(t *testing.T, s *Site, dir string) string {
	t.Helper()

	// The data-file scan waits on the publisher's index lock without a
	// timeout. Park the fixture's data file while testing the staged-index
	// cleanup, then restore it before the publisher resumes.
	data := filepath.Join(dir, "d.0.e2e.test")
	parked := filepath.Join(dir, "held-data")
	if err := os.Rename(data, parked); err != nil {
		t.Fatal(err)
	}
	out, err := runConcurrentExpiry(s)
	if restoreErr := os.Rename(parked, data); restoreErr != nil {
		t.Fatalf("restore overview data: %v", restoreErr)
	}
	if err != nil {
		t.Fatalf("concurrent cleanup: %v\n%s", err, out)
	}
	return out
}

func TestOverviewResizeCleansInterruptedIndex(t *testing.T) {
	so := preloadShim(t, "interrupt-resize-rename", interruptOverviewRename)
	for _, tc := range []struct {
		name string
		args []string
		live bool
	}{
		{"-a -v", []string{"-a", "-v"}, false},
		{"-a -v -R", []string{"-a", "-v", "-R"}, false},
		{"overlapping cleanup", []string{"-a", "-v"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const group = "e2e.test"
			const originalPolicy = "*:x30:a512:i512:j512\n"
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: []string{group},
				Config: map[string]string{"readergrouphash": "hierarchy"},
				Files:  map[string]string{"dexpire.ctl": originalPolicy},
			})
			ids := expiryFeed(t, s, group, 10)
			s.Proc.Stop()
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			dir := filepath.Join(home, "e2e")
			index := filepath.Join(dir, "o.0.e2e.test")
			readIndex := func(path string) []byte {
				t.Helper()
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			before := readIndex(index)
			if len(before) < 16 || binary.NativeEndian.Uint32(before[12:16]) != 512 {
				t.Fatal("setup: initial index does not have 512 slots")
			}
			s.WriteFile(t, "dexpire.ctl", "*:x30:a512:i1000:j1000\n")
			var resume func() (string, error)
			if tc.live {
				resume = pauseOverviewRename(t, s, so, filepath.Base(index), tc.args...)
			} else {
				out, err := runWith(t, s, "", []string{lockFaultEnv(so), "OVERVIEW_RENAME_TARGET=" + filepath.Base(index)}, "dexpireover", tc.args...)
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 77 {
					t.Fatalf("resize did not reach the rename checkpoint: %v\n%s", err, out)
				}
			}
			if !bytes.Equal(readIndex(index), before) {
				t.Fatal("resize changed the live index before publication")
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			staged := ""
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".") {
					if staged != "" {
						t.Fatalf("more than one staging file: %s and %s", staged, entry.Name())
					}
					staged = filepath.Join(dir, entry.Name())
				}
			}
			if staged == "" {
				t.Fatal("resize left no staging file at the rename checkpoint")
			}
			replacement := readIndex(staged)
			if len(replacement) <= len(before) || binary.NativeEndian.Uint32(replacement[12:16]) != 1000 {
				t.Fatalf("staging file %s does not contain the resized index", staged)
			}

			if tc.live {
				out := runResizeCleanupWhilePaused(t, s, dir)
				if !strings.Contains(out, "over file in use, skipped grp="+group) {
					t.Errorf("concurrent run did not skip the locked index\n%s", out)
				}
				if data, err := os.ReadFile(staged); err != nil || !bytes.Equal(data, replacement) {
					t.Errorf("concurrent cleanup changed or removed staging file %s: %v\n%s", staged, err, out)
				}
				if !bytes.Equal(readIndex(index), before) {
					t.Error("concurrent cleanup changed the live index")
				}
				out, err := resume()
				if err != nil {
					t.Fatalf("publish resized index: %v\n%s", err, out)
				}
				if data := readIndex(index); len(data) <= len(before) || binary.NativeEndian.Uint32(data[12:16]) != 1000 {
					t.Fatalf("publisher did not install the resized index\n%s", out)
				}
				if _, err := os.Lstat(staged); !os.IsNotExist(err) {
					t.Errorf("staging path remains after publication: %s (%v)", staged, err)
				}
			} else {
				// Restore the old policy so cleanup runs without another resize
				// opening the same temporary path.
				s.WriteFile(t, "dexpire.ctl", originalPolicy)
				out := s.Run(t, "dexpireover", "-a", "-v")
				if _, err := os.Lstat(staged); !os.IsNotExist(err) {
					t.Errorf("staging file not removed: %s (%v)\n%s", staged, err, out)
				}
				if !strings.Contains(out, "Removing old temp file: "+staged) {
					t.Errorf("cleanup did not report removing %s\n%s", staged, out)
				}
				if !bytes.Equal(readIndex(index), before) {
					t.Error("cleanup changed the live index")
				}
			}
			restartReader(t, s)
			_, rows := expiryOver(t, s, group, 1, len(ids))
			if missing, count := expiryMissing(rows, 1, ids); count != 0 {
				t.Errorf("accepted articles missing after cleanup: %s", missing)
			}
		})
	}
}

// A rewrite holds the index lock while replacing its data files. Pause it after
// removing the original data and let an ordinary expiry scan the directory.
// Its cleanup must leave the rewrite's staged data for publication.
func TestOverviewRewriteKeepsDataDuringExpiry(t *testing.T) {
	so := preloadShim(t, "interrupt-rewrite-rename", interruptOverviewRename)
	const group = "e2e.test"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{group},
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a512:i512:j512\n"},
	})
	ids := expiryFeed(t, s, group, 10)
	_, rows := expiryOver(t, s, group, 1, len(ids))
	if missing, count := expiryMissing(rows, 1, ids); count != 0 {
		t.Fatalf("accepted articles missing before rewrite: %s", missing)
	}
	s.Proc.Stop()

	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	data := filepath.Join(home, "e2e", "d.0.e2e.test")
	if _, err := os.Stat(data); err != nil {
		t.Fatalf("setup: original overview data: %v", err)
	}
	resume := pauseOverviewRename(t, s, so, filepath.Base(data), "-R", "-v")
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Fatalf("original data still present at the rename checkpoint (stat error %v)", err)
	}

	cleanupOut, err := runConcurrentExpiry(s)
	if err != nil {
		t.Fatalf("concurrent expiry: %v\n%s", err, cleanupOut)
	}
	if !strings.Contains(cleanupOut, "over file in use, skipped grp="+group) {
		t.Errorf("concurrent expiry did not encounter the locked index\n%s", cleanupOut)
	}

	rewriteOut, err := resume()
	if err != nil {
		t.Errorf("publish rewritten overview: %v\n%s\nconcurrent expiry:\n%s", err, rewriteOut, cleanupOut)
	}
	restartReader(t, s)
	_, rows = expiryOver(t, s, group, 1, len(ids))
	if missing, count := expiryMissing(rows, 1, ids); count != 0 {
		t.Errorf("accepted articles missing after rewrite and concurrent expiry: %s", missing)
	}
}
