package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDoverctlCleanKeepsOverviewTemporaries (D-353) stops the real publisher
// at a data rename. -R holds the index lock and has already removed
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
		for _, mode := range []string{"rewrite", "compress", "reblock"} {
			t.Run(site.name+"/"+mode, func(t *testing.T) {
				const articles = 12
				policy := "*:x30:e4:F1:Z1\n"
				if mode == "reblock" {
					policy = "*:x30:e8:F1\n"
				}
				s, _, home := hierFullReader(t, []string{site.group},
					map[string]string{"dexpire.ctl": policy})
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
				} else if mode == "reblock" {
					// When d.8 is ready, d.4 has its final name but the index
					// still says eight articles per file.
					s.WriteFile(t, "dexpire.ctl", "*:x30:e4:F1\n")
					target = filepath.Join(dir, "d.8."+site.group)
					destinations = []string{target, index}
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

				published := filepath.Join(dir, "d.4."+site.group)
				if mode == "reblock" {
					if _, err := os.Stat(published); err != nil {
						t.Fatalf("missing published data at the checkpoint: %v", err)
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
				if mode == "reblock" {
					if _, err := os.Stat(published); err != nil {
						t.Errorf("clean removed published data %s: %v\n%s", published, err, cleanOut)
					}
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

// TestDexpireoverMaintenanceWait holds the lock as clean would during unlink.
// A worker must give up at its lock limit before it can change any data.
func TestDexpireoverMaintenanceWait(t *testing.T) {
	const group = "e2e.test"
	s, _, home := hierFullReader(t, []string{group}, map[string]string{"dexpire.ctl": "*:x30:e4:F1\n"})
	expiryFeed(t, s, group, 12)
	before := readOver(t, s, group, 12)
	if len(before) != 12 {
		t.Fatalf("before expiry: got %d rows, want 12", len(before))
	}
	s.Proc.Stop()
	lock, err := os.OpenFile(filepath.Join(home, "dexpireover.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(lock.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dexpireover"), "-R", "-l1")
	cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(out, []byte("dexpireover.lock")) {
		t.Fatalf("expected lock failure and exit 1, got %v (%v)\n%s", err, ctx.Err(), out)
	}
	if elapsed < 800*time.Millisecond || elapsed > 4*time.Second {
		t.Errorf("-l1 returned after %v, expected about one second", elapsed)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	restartReader(t, s)
	if after := readOver(t, s, group, 12); !slices.Equal(after, before) {
		t.Errorf("OVER changed during lock contention: %q != %q", after, before)
	}
	s.Proc.Stop()
	s.Run(t, "dexpireover", "-R", "-l1")
	restartReader(t, s)
	if after := readOver(t, s, group, 12); !slices.Equal(after, before) {
		t.Errorf("OVER changed after lock contention and retry: %q != %q", after, before)
	}
}

// An existing group carried over from crc can use all 255 bytes for its
// index name. ResizeGroup then uses .r0. instead of adding a leading dot.
func TestDoverctlCleanShortResizeName(t *testing.T) {
	group := strings.Repeat("y", 251)
	s := NewReaderSite(t, ReaderOptions{
		SpoolAddr: "127.0.0.1:1",
		Groups:    []string{group},
		NoStart:   true,
	})
	s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\thierarchy-full\n")
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	index := filepath.Join(home, "o.0."+group)
	temp := filepath.Join(home, ".r0."+group)
	other := filepath.Join(home, ".r0."+strings.Repeat("x", 251))
	body := overHead(group)
	for _, path := range []string{index, temp, other} {
		writeOver(t, path, body)
	}
	out := s.Run(t, "doverctl", "-v", "clean")
	if _, err := os.Lstat(temp); !os.IsNotExist(err) {
		t.Errorf("abandoned resize file remains (%v)\n%s", err, out)
	}
	for _, path := range []string{index, other} {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
			t.Errorf("clean changed %s (%v)\n%s", path, err, out)
		}
	}
}

// A rewrite can remove a block after clean lists it. Pause at remove()
// to get the same ENOENT without depending on the order of two scans.
func TestDoverctlCleanDataGone(t *testing.T) {
	so := preloadShim(t, "cleandatagone", coRemoveGateSource)
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	index := filepath.Join(home, "e2e", "o.0.e2e.test")
	data := filepath.Join(home, "e2e", "d.4.e2e.test")
	header := overHead("e2e.test")
	writeOver(t, index, header)
	writeOver(t, data, []byte("misaligned"))
	gates := t.TempDir()
	held, resume := filepath.Join(gates, "held"), filepath.Join(gates, "go")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
		"REMOVEGATE_MATCH="+filepath.Base(data), "REMOVEGATE_HELD="+held, "REMOVEGATE_GO="+resume)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitMarker(held, 10*time.Second) {
		t.Error("clean did not reach remove for the stale block")
	} else if err := os.Remove(data); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(resume, nil, 0o600); err != nil {
		cancel()
		t.Error(err)
	}
	if err := cmd.Wait(); err != nil || strings.Contains(out.String(), "Unable to remove") ||
		strings.Contains(out.String(), "Deleting stale overview data") {
		t.Fatalf("clean reported removal of an already absent block: %v\n%s", err, out.String())
	}
	if got, err := os.ReadFile(index); err != nil || !bytes.Equal(got, header) {
		t.Errorf("clean changed the live index: %v", err)
	}
}

// TestDoverctlCleanDataStdoutStalled pauses the debug line about a stale
// data file. A rewrite must be able to take the index lock while it waits.
func TestDoverctlCleanDataStdoutStalled(t *testing.T) {
	so := preloadShim(t, "datastdouthold", strings.ReplaceAll(stdoutHoldSource, "bad file header", "artBase="))
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	index := filepath.Join(home, "e2e", "o.0.e2e.test")
	data := filepath.Join(home, "e2e", "d.4.e2e.test")
	writeOver(t, index, overHead("e2e.test"))
	writeOver(t, data, []byte("misaligned"))
	f, err := os.OpenFile(index, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hold := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-d", "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "STDOUTHOLD_DIR="+hold)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	held := expiryEventually(10, func() bool { _, err := os.Stat(filepath.Join(hold, "held")); return err == nil })
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 4, Len: 4}
	lockErr := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk)
	if lockErr == nil {
		lk.Type = syscall.F_UNLCK
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
			t.Error(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o600); err != nil {
		cancel()
		t.Error(err)
	}
	if err := cmd.Wait(); err != nil || !held {
		t.Fatalf("clean at the debug line: held=%v, err=%v\n%s", held, err, out.String())
	}
	if lockErr != nil {
		t.Errorf("index lock unavailable while clean printed the stale block: %v", lockErr)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Errorf("stale data file remains: %v", err)
	}
}
