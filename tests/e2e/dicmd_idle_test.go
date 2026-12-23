package e2e

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDicmdIdle (D-538): diablo's main process serves the control socket itself. A peer that
// connects must get its greeting although a client of that socket sends nothing (within 15 s:
// diablo closes that connection after 5), dicmd waits at its prompt, or nobody reads what
// "dicmd dumpfeed" prints, as with a pager. dicmd then still gives a complete reply. Before,
// diablo stood still until the client was gone.
func TestDicmdIdle(t *testing.T) {
	greeted := func(t *testing.T, s *Site, within time.Duration) {
		t.Helper()
		time.Sleep(time.Second) // the main process has seen the client
		nc, r := dialPeerRaw(t, s)
		if line, err := greetingWithin(nc, r, within); err != nil || !strings.HasPrefix(line, "200 ") {
			t.Errorf("greeting of a peer within %v: %q, %v; want 200", within, line, err)
		}
	}
	// start runs dicmd with pipes; finish closes its input and returns what it printed.
	start := func(t *testing.T, s *Site, args ...string) (in io.WriteCloser, finish func() string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(s.Bin, "dicmd"), args...)
		cmd.Env = append(os.Environ(), s.Env...)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return in, func() string {
			in.Close()
			b, _ := io.ReadAll(out)
			if err := cmd.Wait(); err != nil {
				t.Errorf("dicmd: %v", err)
			}
			return string(b)
		}
	}
	t.Run("silent client", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		dialControl(t, s)
		greeted(t, s, 15*time.Second)
	})
	t.Run("dicmd at its prompt", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		in, finish := start(t, s)
		greeted(t, s, 3*time.Second)
		time.Sleep(6 * time.Second)
		if _, err := io.WriteString(in, "status\nversion\n"); err != nil {
			t.Error(err)
		}
		if out := finish(); !strings.Contains(out, "211 Paused=0") || !strings.Contains(out, "211 DIABLO Version ") {
			t.Errorf("the replies to status and version: %q", out)
		}
	})
	t.Run("reply not read", func(t *testing.T) {
		feeds := DefaultNewsfeeds
		for i := range 300 {
			feeds += queueLabel("l" + strconv.Itoa(i))
		}
		s := NewSite(t, SiteOptions{Newsfeeds: feeds})
		_, finish := start(t, s, "dumpfeed")
		greeted(t, s, 3*time.Second)
		if out := finish(); strings.Count(out, "\nend\n") < 300 {
			t.Errorf("dumpfeed printed %d of 300 labels", strings.Count(out, "\nend\n"))
		}
	})
}
