package e2e

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// waitSpoolClosed waits until no feeder process holds the lock on a spool file of s. A feeder
// child answers QUIT before it closes its spool file, and dcancel leaves a locked one alone.
func waitSpoolClosed(tb testing.TB, s *Site) {
	tb.Helper()
	testkit.WaitFor(tb, 60*time.Second, "the feeder to close its spool files", func() bool {
		files, _ := filepath.Glob(filepath.Join(s.Dir, "spool", "news", "D.*", "B.*"))
		for _, f := range files {
			if st, err := os.Stat(f); err == nil && st.Mode().Perm() != 0 && spoolLockPid(tb, f) != 0 {
				return false
			}
		}
		return true
	})
}

// waitSpoolClosedFor is waitSpoolClosed when args make dcancel or dnocem rewrite spool files.
func waitSpoolClosedFor(tb testing.TB, s *Site, args []string) {
	tb.Helper()
	if slices.Contains(args, "-s") || slices.Contains(args, "-a") {
		waitSpoolClosed(tb, s)
	}
}

// heldDcancel starts dcancel -a for ids. The shim so (renameHoldSource) stops it before a rename,
// so before it puts a rewritten spool file in place. heldDcancel returns once it is there (held
// true) or has ended. finish lets it go on and returns its output and exit status.
func heldDcancel(t *testing.T, s *Site, so string, ids ...string) (held bool, finish func() (string, int)) {
	t.Helper()
	hold := t.TempDir()
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "RENAMEHOLD=" + hold}, "dcancel", "-a")
	if _, err := io.WriteString(in, strings.Join(ids, "\n")+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	ended := false
	testkit.WaitFor(t, 60*time.Second, "dcancel at its rename or ended", func() bool {
		select {
		case err = <-done:
			ended = true
		default:
		}
		return ended || fileExists(filepath.Join(hold, "reached"))
	})
	return !ended, func() (string, int) {
		t.Helper()
		if !ended {
			if werr := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); werr != nil {
				t.Fatal(werr)
			}
			err = <-done
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String(), ee.ExitCode()
		}
		if err != nil {
			t.Fatalf("dcancel: %v\n%s", err, out.String())
		}
		return out.String(), 0
	}
}

// TestDcancelSpoolFileFault (D-284): the lock on the spool file, or the look at it with the lock,
// fails with an error of the system. dcancel cannot know then whether diablo writes to the file or
// another dcancel has replaced it. Expected: exit status 1, dcancel says why, and the file stays as
// it is. Without the look, dcancel could put a copy of a file in place that is no longer the one with
// the name.
func TestDcancelSpoolFileFault(t *testing.T) {
	for _, call := range []string{"fstat", "lock"} {
		t.Run(call, func(t *testing.T) {
			var env []string
			var want string
			s := NewSite(t, SiteOptions{})
			ids := s.Inject(t, "e2e.test", 2)
			waitSpoolClosed(t, s)
			file := onlySpoolFile(t, s)
			old := readSpoolFile(t, file)
			if call == "lock" {
				env, want = []string{lockFaultEnv(lockFaultShim(t)), "LOCKFAULT=enolcknb", "LOCKFAULT_FILE=" + filepath.Base(file)}, "Cannot lock "
			} else {
				env, want = []string{lockFaultEnv(histStatShim(t)), "HISTSTAT=" + file, "HISTSTAT_CALL=fstat", "HISTSTAT_ON=" + file}, "Cannot check "
			}
			out, err := runWith(t, s, ids[1]+"\n", env, "dcancel", "-s")
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(out, want) {
				t.Errorf("dcancel -s: %v, want exit status 1 and %q:\n%s", err, want, out)
			}
			if !bytes.Equal(readSpoolFile(t, file), old) {
				t.Errorf("%s was changed", file)
			}
			expectBodies(t, s, ids...)
		})
	}
}

// expectBodies checks on a new connection that ARTICLE gives each of ids with its own body.
func expectBodies(t *testing.T, s *Site, ids ...string) {
	t.Helper()
	p := s.Peer(t)
	for _, id := range ids {
		if b := fetchBody(t, p, id); !slices.Equal(b, []string{"body of " + id}) {
			t.Errorf("ARTICLE %s: body %q", id, b)
		}
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDcancelSpoolFileInUse (D-284): a connection has stored two articles and stays open, so the
// feeder still has their spool file open. dcancel -a gets the second one and an article that is
// alone in the file of a closed connection. While dcancel runs, the open connection stores a third.
// Expected: the file in use stays as it is and dcancel says so and exits 2; the other file is still
// dealt with (removed); the history has both articles cancelled; the first and the third article
// are readable. Fails before the fix: dcancel puts its copy, made before the third article came,
// in the place of the file, so the third is lost although the peer was told 235.
func TestDcancelSpoolFileInUse(t *testing.T) {
	// Built here: the feeder closes the spool file after 10 quiet seconds, so dcancel has to start soon.
	so := preloadShim(t, "renamehold", renameHoldSource)
	s := NewSite(t, SiteOptions{})
	idle := s.Inject(t, "e2e.test", 1)[0]
	waitSpoolClosed(t, s)
	idleFile := spoolFileOf(t, s, idle)

	p := s.Peer(t)
	first, second, late := msgID(t), msgID(t), msgID(t)
	spoolIhave(t, p, first, "body of "+first)
	spoolIhave(t, p, second, "body of "+second)
	file := spoolFileOf(t, s, second)
	if file == idleFile || file != spoolFileOf(t, s, first) {
		t.Fatal("fixture needs the first two articles in one spool file and the other in another")
	}

	_, finish := heldDcancel(t, s, so, second, idle)
	spoolIhave(t, p, late, "body of "+late)
	out, code := finish()
	t.Logf("dcancel -a (exit %d):\n%s", code, out)
	if code != 2 || !strings.Contains(out, "diablo still writes to it") ||
		!strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
		t.Errorf("exit %d, want 2, the file in use reported and only the other file dealt with", code)
	}
	if exists(idleFile) {
		t.Errorf("%s, not in use, was not removed", idleFile)
	}
	if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), second) {
		t.Errorf("the spool file in use was rewritten: %v", err)
	}
	p.ExpectCmd(430, "STAT %s", second)
	p.ExpectCmd(430, "STAT %s", idle)
	p.ExpectCmd(205, "QUIT")
	expectBodies(t, s, first, late)
}

// TestDcancelSpoolFileLetGo (D-284): the same connection has been quiet until the feeder closed
// the spool file (after 10 seconds). dcancel -a of the second article is stopped before its
// rename, and the connection then stores a third article. Expected: dcancel removes the second
// article and exits 0; the first and the third are readable. Fails before the fix: the feeder
// opens the file again and appends the third article, and the rename drops it.
func TestDcancelSpoolFileLetGo(t *testing.T) {
	so := preloadShim(t, "renamehold", renameHoldSource)
	s := NewSite(t, SiteOptions{})
	p := s.Peer(t)
	first, second, late := msgID(t), msgID(t), msgID(t)
	spoolIhave(t, p, first, "body of "+first)
	spoolIhave(t, p, second, "body of "+second)
	if spoolFileOf(t, s, second) != spoolFileOf(t, s, first) {
		t.Fatal("fixture needs the first two articles in one spool file")
	}
	waitSpoolClosed(t, s)

	held, finish := heldDcancel(t, s, so, second)
	spoolIhave(t, p, late, "body of "+late)
	out, code := finish()
	t.Logf("dcancel -a (exit %d):\n%s", code, out)
	if !held || code != 0 || !strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
		t.Errorf("exit %d, want 0 and one article removed", code)
	}
	if spoolHas(t, s, "body of "+second) {
		t.Errorf("the spool still has %s", second)
	}
	p.ExpectCmd(430, "STAT %s", second)
	p.ExpectCmd(205, "QUIT")
	expectBodies(t, s, first, late)
}
