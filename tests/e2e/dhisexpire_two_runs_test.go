package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDhisexpireTwoRuns: a second dhisexpire -a starts while the first one copies the history (the
// library of TestDhisexpirePartialLastRecord holds that one at a record that a crash cut off). It waits
// (D-269), and then the history is another one: it ends with exit status 1 and the reason, and has
// made and changed nothing. That of the first run is in place and alive, the backup is the old one.
// When the first run had no -a, the history is still the old one, but marked dead.
func TestDhisexpireTwoRuns(t *testing.T) {
	so := preloadShim(t, "partial", partialReadSource)
	for _, tc := range []struct {
		name    string
		install bool // the first run has -a
		symlink bool
		reason  string
	}{
		{"install", true, false, "was replaced or moved away meanwhile"},
		{"without -a", false, false, "bad magic"},
		{"name is a symbolic link", true, true, "was replaced or moved away meanwhile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			id := addRecord(t, s, hist)
			f, err := os.OpenFile(hist, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			f.Close()
			keep := keepHistory(t, hist)
			if tc.symlink {
				if err := os.Remove(hist); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(keep, hist); err != nil {
					t.Fatal(err)
				}
			}

			hold := t.TempDir()
			args := []string{hist, hist + ".a"}
			if tc.install {
				args = append([]string{"-a"}, args...)
			}
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "PARTIAL_HOLD=" + hold}, "dhisexpire", args...)
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to read the end of the history", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			if err := os.WriteFile(hist+".b", []byte("another file"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd2, in2, out2, done2 := histCmd(t, s, nil, "dhisexpire", "-a", hist, hist+".b")
			in2.Close()
			if err := waitLockWaiter(cmd2.Process.Pid, done2); err != nil {
				t.Errorf("the second dhisexpire does not wait for the first: %v", err)
			}
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Errorf("the first dhisexpire: %v\n%s", err, out.String())
			}
			if got := lateExitStatus(t, <-done2); got != 1 || !strings.Contains(out2.String(), tc.reason) {
				t.Errorf("the second dhisexpire: exit status %d, want 1 and %q\n%s", got, tc.reason, out2.String())
			}
			if b, err := os.ReadFile(hist + ".b"); err != nil || string(b) != "another file" {
				t.Errorf("the second run has touched its output name (%v)", err)
			}
			name := hist
			if tc.install {
				wantNewHistory(t, hist, keep)
				old, err := os.Stat(keep)
				if err != nil {
					t.Fatal(err)
				}
				if bak, err := os.Stat(hist + ".bak"); err != nil || !os.SameFile(old, bak) {
					t.Errorf("the backup is not the old history (%v)", err)
				}
			} else {
				name += ".a"
			}
			if _, found := histExp(t, s, name, id); !found {
				t.Errorf("%s is not in %s", id, name)
			}
		})
	}
}

// TestDhisexpireUpdateWaits (D-269): dhisexpire -a is held in the sync of the new history, when it has
// copied the first record. A dhisctl -e of that record waits, while a new record is added at once.
// Afterwards the record is expired in the history in use: the new one, or the old one when the sync
// fails. A dexpire that comes meanwhile waits too; with the new history in place it says so. Fails
// before the fix: dhisctl did not wait, and the record was live in the new history.
func TestDhisexpireUpdateWaits(t *testing.T) {
	so := preloadShim(t, "latebackup", lateBackupSource)
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("syncfails=%t", fail), func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news"), 0o755); err != nil {
				t.Fatal(err)
			}
			hist := newHistory(t, s)
			addSecond := openHistWriter(t, s, hist)
			const first = "056789ab.0cdef012"
			st, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			run := &lateBackup{hold: t.TempDir()}
			env := []string{lockFaultEnv(so), "LATEBAK_HOLD=" + run.hold, "LATEBAK_AT=sync",
				"LATEBAK_SYNC=" + strconv.FormatInt(st.Size(), 10), "LATEBAK_SYNCFILE=" + hist + ".new"}
			if fail {
				env = append(env, "LATEBAK_SYNCFAIL=1")
			}
			cmd, in, out, done := histCmd(t, s, env, "dhisexpire", "-a", hist)
			in.Close()
			run.cmd, run.out, run.done = cmd, out, done
			if !run.held(t) {
				out, err := run.wait(t)
				t.Fatalf("dhisexpire did not sync the new history: %v\n%s", err, out)
			}
			upd, uin, uout, udone := histCmd(t, s, nil, "dhisctl", "-e", hist, first)
			uin.Close()
			if err := waitLockWaiter(upd.Process.Pid, udone); err != nil {
				t.Errorf("dhisctl does not wait for dhisexpire: %v\n%s", err, uout.String())
			}
			exp, ein, eout, edone := histCmd(t, s, nil, "dexpire", "-a", "-h1")
			ein.Close()
			if err := waitLockWaiter(exp.Process.Pid, edone); err != nil {
				t.Errorf("dexpire does not wait for dhisexpire: %v\n%s", err, eout.String())
			}
			second := addSecond()
			run.release(t)
			output, err := run.wait(t)
			if got := lateExitStatus(t, err); (got != 0) != fail {
				t.Fatalf("dhisexpire: exit status %d\n%s", got, output)
			}
			if err := <-udone; err != nil {
				t.Errorf("dhisctl: %v\n%s", err, uout.String())
			}
			got := lateExitStatus(t, <-edone)
			if replaced := strings.Contains(eout.String(), "was replaced (by dhisexpire)"); !fail && (got != 1 || !replaced) || fail && replaced {
				t.Errorf("dexpire: exit status %d\n%s", got, eout.String())
			}
			if exp, found := histExp(t, s, hist, first); !found || exp&expfExpired == 0 {
				t.Errorf("the record is not expired in the history in use (found %t, exp %#x)", found, exp)
			}
			if _, found := histExp(t, s, hist, second); !found {
				t.Errorf("%s is not in the history", second)
			}
		})
	}
}

// TestDhisexpireUpdateTimeout (D-269): a program that changes records does not end. dhisexpire waits
// ten times as long as -w says and ends with exit status 1. It has made and changed nothing.
func TestDhisexpireUpdateTimeout(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	release := holdHistLock(t, hist, 12, 4)
	defer release()
	_, in, out, done := histCmd(t, s, nil, "dhisexpire", "-w", "1", "-a", hist)
	in.Close()
	if got := lateExitStatus(t, <-done); got != 1 || !strings.Contains(out.String(), "Timed out waiting for another dhisexpire") {
		t.Errorf("exit status %d, want 1 and a timeout\n%s", got, out.String())
	}
	if fileExists(hist+".new") || markedDead(t, hist) {
		t.Errorf("a new history was made or the old one is marked dead\n%s", out.String())
	}
}
