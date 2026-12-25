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
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	if err := os.Rename(hist, hist+".new"); err != nil {
		t.Fatal(err)
	}
	newHistory(t, s)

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
	if err := os.Rename(hist, hist+".pre-switch"); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 30*time.Second, "a check without a history", func() bool {
		return strings.Contains(out.String(), "New history")
	})
	time.Sleep(2500 * time.Millisecond) // the length of the gap, with more checks in it
	running()
	if fileExists(hist) {
		t.Fatalf("dlockhistory made a file at %s", hist)
	}
	if err := os.Rename(hist+".new", hist); err != nil {
		t.Fatal(err)
	}
	if !waitOpenLock(t, hist) {
		running()
		t.Fatalf("dlockhistory did not open the new history\n%s", out.String())
	}
	running()
}
