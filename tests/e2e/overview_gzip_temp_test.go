package e2e

// A compressed overview block: a full /tmp while an overview block compressed by dexpireover -z is unpacked ends the
// reader process with SIGBUS. dreaderd gets its own small tmpfs on /tmp in a user namespace.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Only the reader site needs a short basename: testing.T.TempDir includes the
// long subtest name, which can exceed the kernel's Unix-socket path limit.
// Embed the original TB so all process cleanup and failures stay with the test.
type compressedOverviewSiteTB struct {
	testing.TB
	base string
}

func (tb compressedOverviewSiteTB) TempDir() string {
	tb.Helper()
	dir, err := os.MkdirTemp(tb.base, "s-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			tb.Errorf("remove compressed overview site: %v", err)
		}
	})
	return dir
}

func TestCompressedOverviewFullTempKeepsReader(t *testing.T) {
	un, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	// Some Linux hosts install unshare but disallow unprivileged user
	// namespaces. Check that setup on its own, before starting a reader.
	if out, err := exec.Command(un, "-Urm", "true").CombinedOutput(); err != nil {
		t.Skipf("cannot create private user and mount namespaces: %v %s", err, out)
	}
	for _, tc := range []struct {
		name, tmp string // what the namespace does with its own /tmp
		free      bool
	}{
		{"control room in /tmp", "mount -t tmpfs -o size=16m tmpfs /tmp", true},
		{"control /tmp cannot be written", "mount -t tmpfs -o size=16m,mode=0555 tmpfs /tmp", false},
		{"full /tmp", "mount -t tmpfs -o size=64k tmpfs /tmp && { cat /dev/zero > /tmp/fill 2>/dev/null; true; }", false},
		{"full /tmp with readercrash", "mount -t tmpfs -o size=64k tmpfs /tmp && { cat /dev/zero > /tmp/fill 2>/dev/null; true; }", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// the site must stay visible under the new /tmp
			base, err := os.MkdirTemp(filepath.Dir(bin(t)), "gt-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(base); err != nil {
					t.Errorf("remove compressed overview temporary root: %v", err)
				}
			})
			t.Setenv("TMPDIR", base)
			st, spool := spoolStore(t)
			// readercrash: the handler sees which signal it was (blocked while its handler runs) and
			// ends the copy of the process that dreaderd keeps for it
			dir := t.TempDir()
			sig := filepath.Join(dir, "signal")
			cfg := map[string]string{}
			if strings.HasSuffix(tc.name, "readercrash") {
				h := filepath.Join(dir, "crash")
				if err := os.WriteFile(h, []byte("#!/bin/sh\ngrep SigBlk /proc/$1/status > "+sig+"\nkill -9 $1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				cfg["readercrash"] = h
			}
			s := NewReaderSite(compressedOverviewSiteTB{TB: t, base: base}, ReaderOptions{Spool: spool, Config: cfg, Files: map[string]string{"dexpire.ctl": "*:x30:Z1:F1\n"}})
			const arts = 400
			var all [][]string
			for i := range arts {
				all = append(all, newArticle(msgID(t), "e2e.test", fmt.Sprintf("compressed overview %d", i), "body"))
			}
			feedReader(t, s, st, "e2e.test", all...)
			c := s.Reader(t)
			waitCount(t, c, "e2e.test", arts)
			c.Close()
			s.Proc.Stop()
			old := time.Now().Add(-48 * time.Hour)
			filepath.WalkDir(filepath.Join(s.Dir, "spool", "group"), func(p string, d os.DirEntry, err error) error {
				if err == nil && strings.HasPrefix(d.Name(), "data.") {
					os.Chtimes(p, old, old)
				}
				return nil
			})
			out := s.Run(t, "dexpireover", "-a", "-z", "-v")
			var gz []string
			filepath.WalkDir(filepath.Join(s.Dir, "spool", "group"), func(p string, d os.DirEntry, err error) error {
				if err == nil && strings.HasSuffix(p, ".gz") {
					gz = append(gz, filepath.Base(p))
				}
				return nil
			})
			if len(gz) == 0 {
				t.Fatalf("dexpireover -z made no .gz:\n%s", out)
			}
			t.Logf("compressed blocks: %d", len(gz))

			l := listenOn(t, s)
			o := readerProc(s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
			o.Args = append(o.Args, "-b", listenFDArg)
			// root of the namespace for the mount only, then the same user as before (dreaderd as
			// root would change to news)
			o.Args = append([]string{"-Urm", "sh", "-c", tc.tmp + ` && exec "$0" "$@"`, un, "-U",
				"--map-user=" + strconv.Itoa(os.Getuid()), "--map-group=" + strconv.Itoa(os.Getgid()), o.Path}, o.Args...)
			o.Path = un
			s.Proc = startOnListener(t, l, o, s)
			pid := readerPids(t, s, 1)[0]
			mi, _ := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", pid))
			for _, m := range strings.Split(string(mi), "\n") {
				if strings.Contains(m, " /tmp ") {
					t.Logf("mount of the reader process: %s", m)
				}
			}

			other := s.Reader(t)
			other.ExpectCmd(211, "GROUP e2e.test")
			a := s.Reader(t)
			a.ExpectCmd(211, "GROUP e2e.test")
			code, line, err := a.TryCmd("OVER 1-5")
			t.Logf("OVER 1-5: %q (%v)", line, err)
			if err == nil && code == 224 {
				n := len(a.ReadDotLines())
				t.Logf("%d overview lines", n)
				if tc.free && n != 5 {
					t.Errorf("OVER 1-5: %d lines, want 5", n)
				}
			} else if tc.free {
				t.Errorf("OVER 1-5: %q, want 224", line)
			}
			if err != nil {
				t.Errorf("OVER 1-5 of a compressed block: the client was cut off (%v)", err)
			}
			if code, line, err := other.TryCmd("DATE"); err != nil || code != 111 {
				t.Errorf("another client of the reader process was cut off: %q (%v)", line, err)
			}
			time.Sleep(time.Second)
			for _, l := range strings.Split(s.logOutput(), "\n") {
				if strings.Contains(l, "Lost reader") || strings.Contains(l, "signal") || strings.Contains(l, "gz") {
					t.Logf("log: %s", l)
				}
			}
			if b, err := os.ReadFile(sig); err == nil {
				t.Logf("signals blocked in the crashed process (bit 6, 0x40, is SIGBUS, 7): %s", b)
			}
			if strings.Contains(s.logOutput(), "Lost reader process") {
				t.Errorf("the reader process ended")
			}
		})
	}
}
