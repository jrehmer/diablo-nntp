package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDlockhistoryWaitsForMovedHistory: dlockhistory -s 1 (without -a) has the history open when
// it is moved away, and another history gets its name 2.5 seconds later, so that at least one check
// finds no file there. Expected: dlockhistory still runs, has made no file at the name, and opens
// the other history (it holds the lock of an open history on it). Fails before the fix (D-607):
// dlockhistory ended with exit status 1 as soon as the history was away at a check.
func TestDlockhistoryWaitsForMovedHistory(t *testing.T) {
	checkDlockhistoryReplacement(t, false)
}

// TestDlockhistoryWaitsForEmptyReplacement (D-655): a creator has opened the
// new file but has not yet taken its lock. Leave it empty across a check,
// then let diload initialize that same file. Before the fix the locker exited.
func TestDlockhistoryWaitsForEmptyReplacement(t *testing.T) {
	checkDlockhistoryReplacement(t, true)
}

func checkDlockhistoryReplacement(t *testing.T, empty bool) {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	if !empty {
		if err := os.Rename(hist, hist+".new"); err != nil {
			t.Fatal(err)
		}
		newHistory(t, s)
	}

	cmd := exec.Command(filepath.Join(s.Bin, "dlockhistory"), "-f", "-s", "1", hist)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), sanitizeEnv()...)
	out := &outBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		<-done
	}()
	running := func() {
		t.Helper()
		select {
		case err := <-done:
			done <- err
			t.Fatalf("dlockhistory ended: %v\n%s", err, out.String())
		default:
		}
	}

	if !waitOpenLock(t, hist) {
		running()
		t.Fatalf("dlockhistory did not open the history\n%s", out.String())
	}
	if empty {
		if err := os.WriteFile(hist+".new", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(hist+".new", hist); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Rename(hist, hist+".pre-switch"); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 30*time.Second, "a check that noticed the replacement", func() bool {
		return strings.Contains(out.String(), "New history")
	})
	time.Sleep(2500 * time.Millisecond) // the length of the gap, with more checks in it
	running()
	if empty {
		st, err := os.Stat(hist)
		if err != nil || st.Size() != 0 {
			t.Fatalf("expected an empty replacement, got %v, err %v", st, err)
		}
		s.Run(t, "diload", hist)
	} else {
		if fileExists(hist) {
			t.Fatalf("dlockhistory made a file at %s", hist)
		}
		if err := os.Rename(hist+".new", hist); err != nil {
			t.Fatal(err)
		}
	}
	if !waitOpenLock(t, hist) {
		running()
		t.Fatalf("dlockhistory did not open the new history\n%s", out.String())
	}
	running()
}
