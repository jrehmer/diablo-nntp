package e2e

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Stop at the publication of the replacement index. The distinct exit status
// proves this run reached the checkpoint without relying on process timing.
const interruptResizeRename = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <string.h>
#include <unistd.h>

int rename(const char *from, const char *to)
{
    static int (*real_rename)(const char *, const char *);
    const char *name = strrchr(to, '/');

    if (strcmp(name ? name + 1 : to, "o.0.e2e.test") == 0)
        _exit(77);
    if (!real_rename)
        real_rename = dlsym(RTLD_NEXT, "rename");
    return real_rename(from, to);
}
`

func TestOverviewResizeCleansInterruptedIndex(t *testing.T) {
	so := preloadShim(t, "interrupt-resize-rename", interruptResizeRename)
	for _, opt := range [][]string{{"-a", "-v"}, {"-a", "-v", "-R"}} {
		t.Run(strings.Join(opt, " "), func(t *testing.T) {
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
			out, err := runWith(t, s, "", []string{lockFaultEnv(so)}, "dexpireover", opt...)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 77 {
				t.Fatalf("resize did not reach the rename checkpoint: %v\n%s", err, out)
			}
			if !bytes.Equal(readIndex(index), before) {
				t.Fatal("interrupted resize changed the live index")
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
				t.Fatal("interrupted resize left no staging file")
			}
			replacement := readIndex(staged)
			if len(replacement) <= len(before) || binary.NativeEndian.Uint32(replacement[12:16]) != 1000 {
				t.Fatalf("staging file %s does not contain the resized index", staged)
			}

			// Restore the old policy so cleanup runs without another resize
			// opening the same temporary path.
			s.WriteFile(t, "dexpire.ctl", originalPolicy)
			out = s.Run(t, "dexpireover", "-a", "-v")
			if _, err := os.Lstat(staged); !os.IsNotExist(err) {
				t.Errorf("staging file not removed: %s (%v)\n%s", staged, err, out)
			}
			if !strings.Contains(out, "Removing old temp file: "+staged) {
				t.Errorf("cleanup did not report removing %s\n%s", staged, out)
			}
			if !bytes.Equal(readIndex(index), before) {
				t.Error("cleanup changed the live index")
			}
			restartReader(t, s)
			_, rows := expiryOver(t, s, group, 1, len(ids))
			if missing, count := expiryMissing(rows, 1, ids); count != 0 {
				t.Errorf("accepted articles missing after cleanup: %s", missing)
			}
		})
	}
}
