package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDnocemSpoolFailureSummary (D-424): when dcancel -s fails, dnocem's summary line says how
// many Message-IDs it handed to dcancel and that dcancel failed, with its exit status:
// "spool: 1 to dcancel -s, which failed (exit 1)". The history part reports the history
// alone. Before, the line said "spool: 0 to dcancel -s" (as if nothing had been handed over) and
// "history: ..., errors" though every history update had worked. Here dcancel -s stops at a
// damaged spool header of the third article in the file (as in D-108's test), after it left the
// listed first article out of its copy; the notice stays queued (exit 1), as before.
func TestDnocemSpoolFailureSummary(t *testing.T) {
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 3)

	// Articles are ASCII, so the magic bytes of a spool header (0xff 0x99) occur only in headers.
	spool := spoolFileOf(t, s, ids[2])
	b, err := os.ReadFile(spool)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(b, []byte(ids[2]))
	start := bytes.LastIndex(b[:at], []byte{0xff, 0x99})
	if start <= 0 {
		t.Fatalf("no spool header of a later article before %s in %s", ids[2], spool)
	}
	b[start] = 0 // Magic1: dcancel stops with "Invalid article header"
	if err := os.WriteFile(spool, b, 0o644); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
		nocemText(nocemFields{}, ids[0]+" e2e.test")))), 0o640); err != nil {
		t.Fatal(err)
	}
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
	if !strings.Contains(out, "Invalid article header") {
		t.Fatalf("dcancel -s did not stop at the damaged spool header")
	}
	want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s, which failed (exit 1)"
	if code != 1 || !strings.Contains(out, want) {
		t.Errorf("dnocem -Q -h -s with dcancel -s failing: exit %d, want 1 and %q", code, want)
	}
	if g := generalLog(s); !strings.Contains(g, want) {
		t.Errorf("general log has no summary line with %q", want)
	}
	if !exists(path) {
		t.Errorf("the notice left the queue though dcancel -s failed")
	}
}

// ignoreChldSource is a wrapper that runs its arguments with SIGCHLD ignored. A shell cannot do
// it: dash and bash leave SIGCHLD at its default across exec even after a trap with an empty
// action for CHLD.
const ignoreChldSource = `#include <signal.h>
#include <unistd.h>

int
main(int ac, char **av)
{
    (void)ac;
    signal(SIGCHLD, SIG_IGN);
    execv(av[1], av + 1);
    return 127;
}
`

// TestDnocemSpoolExitStatusUnknown (D-424): dnocem started with SIGCHLD ignored, which exec keeps
// (as when diablo runs so and starts dnocem): the system reaps dcancel and waitpid() fails with
// ECHILD, so dcancel's exit status cannot be had. That counts as a failure: dnocem logs "cannot
// get its exit status", the summary says "spool: 1 to dcancel -s, which failed" without an exit
// code, dnocem exits 1 and the notice stays queued. Before, the unset status was read as exit 0:
// the summary said "spool: 1 to dcancel -s", dnocem exited 0 and the notice left the queue.
func TestDnocemSpoolExitStatusUnknown(t *testing.T) {
	cc := shimCC(t)
	wdir := t.TempDir()
	wrapper := filepath.Join(wdir, "ignorechld")
	if err := os.WriteFile(wrapper+".c", []byte(ignoreChldSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-o", wrapper, wrapper+".c").CombinedOutput(); err != nil {
		t.Fatalf("compiling the SIGCHLD wrapper: %v\n%s", err, out)
	}

	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 2)
	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
		nocemText(nocemFields{}, ids[0]+" e2e.test")))), 0o640); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapper, filepath.Join(s.Bin, "dnocem"), "-G", k.gpgv, "-Q", dir, "-h", "-s")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	b, err := cmd.CombinedOutput()
	out := string(b)
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("dnocem: %v\n%s", err, out)
	}
	t.Logf("dnocem with SIGCHLD ignored (exit %d):\n%s", code, out)
	if !strings.Contains(out, "cannot get its exit status") {
		t.Errorf("dnocem did not log that dcancel's exit status could not be had")
	}
	if !strings.Contains(out, "spool: 1 to dcancel -s, which failed\n") {
		t.Errorf("summary: want \"spool: 1 to dcancel -s, which failed\" with no exit code")
	}
	if code != 1 {
		t.Errorf("dnocem -Q -h -s with dcancel's status unknown: exit %d, want 1", code)
	}
	if !exists(path) {
		t.Errorf("the notice left the queue though dcancel's exit status is unknown")
	}
}
