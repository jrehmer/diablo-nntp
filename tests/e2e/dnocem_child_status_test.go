package e2e

// dnocem and the exit statuses of its child processes: gpgv's exit status is part of the
// verdict on a notice, and dnocem gets the exit statuses of gpgv and dcancel whatever SIGCHLD
// handling it was started with.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// goodsigGpgv writes a stand-in gpgv into s's directory that prints a GOODSIG status line whose
// user id holds the issuer's address, then exits with code, and returns its path.
func goodsigGpgv(t *testing.T, s *Site, code int) string {
	t.Helper()
	path := filepath.Join(s.Dir, fmt.Sprintf("gpgv-goodsig-exit%d", code))
	script := fmt.Sprintf("#!/bin/sh\necho '[GNUPG:] GOODSIG 0123456789ABCDEF E2E NoCeM <%s>'\nexit %d\n",
		nocemIssuer, code)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// queueFeederNotice writes a notice for the Message-IDs ids (in e2e.test) with Notice-ID
// noticeID into the queue directory s/nocem/<name> and returns the directory and the file.
func queueFeederNotice(t *testing.T, s *Site, k *nocemKeys, name, noticeID string, ids ...string) (string, string) {
	t.Helper()
	var entries []string
	for _, id := range ids {
		entries = append(entries, id+" e2e.test")
	}
	dir := filepath.Join(s.Dir, "nocem", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: noticeID}, entries...)))
	if err := os.WriteFile(path, []byte(notice), 0o640); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

// ignoreChldSource is a wrapper that runs its arguments with SIGCHLD ignored, which exec keeps.
// A shell cannot do it: dash and bash leave SIGCHLD at its default across exec even after a trap
// with an empty action for CHLD.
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

// ignoreChldWrapper compiles ignoreChldSource and returns the program's path (needs cc; skipped
// with E2E_NO_CC=1, see shimCC).
func ignoreChldWrapper(t *testing.T) string {
	t.Helper()
	cc := shimCC(t)
	wrapper := filepath.Join(t.TempDir(), "ignorechld")
	if err := os.WriteFile(wrapper+".c", []byte(ignoreChldSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-o", wrapper, wrapper+".c").CombinedOutput(); err != nil {
		t.Fatalf("compiling the SIGCHLD wrapper: %v\n%s", err, out)
	}
	return wrapper
}

// runQueueWrapped runs dnocem args... for s through wrapper with a 60 s limit and returns its
// output and exit status (-1 when it was killed at the limit).
func runQueueWrapped(t *testing.T, s *Site, wrapper string, args ...string) (string, int) {
	t.Helper()
	waitSpoolClosedFor(t, s, args)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapper, append([]string{filepath.Join(s.Bin, "dnocem")}, args...)...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	out, err := cmd.CombinedOutput()
	t.Logf("dnocem %s (SIGCHLD ignored at start):\n%s", strings.Join(args, " "), out)
	if ctx.Err() != nil {
		return string(out), -1
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		t.Fatalf("dnocem: %v", err)
	}
	return string(out), 0
}

// expectArticle checks that a new peer connection to s gets code (220 or 430) for ARTICLE id.
func expectArticle(t *testing.T, s *Site, id string, code int) {
	t.Helper()
	p := s.Peer(t)
	got, line := p.Cmd("ARTICLE %s", id)
	if got == 220 {
		p.ReadDotLines()
	}
	if got != code {
		t.Errorf("ARTICLE %s: %s, want %d", id, line, code)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDnocemGpgvGoodsigExitNonzero: a gpgv that prints a GOODSIG status line for the issuer but
// exits 1 gives a notice that is not verified. dnocem -Q -h logs the notice as refused with
// "gpgv exit status 1" and exits 0 (a refusal is not an error), the notice leaves the queue and
// the listed article keeps its history entry (ARTICLE 220).
func TestDnocemGpgvGoodsigExitNonzero(t *testing.T) {
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 1)
	dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[0])

	out, code := runQueue(t, s, "-G", goodsigGpgv(t, s, 1), "-Q", dir, "-h")
	if code != 0 || !strings.Contains(out, "refused: gpgv exit status 1") {
		t.Errorf("dnocem -Q -h, gpgv GOODSIG and exit 1: exit %d, want 0 and %q", code,
			"refused: gpgv exit status 1")
	}
	if exists(path) {
		t.Errorf("the refused notice is still queued")
	}
	expectArticle(t, s, ids[0], 220)
}

// TestDnocemSigchldIgnoredChildStatus: dnocem started with SIGCHLD ignored (through a C wrapper
// the test compiles, which sets SIG_IGN and execs dnocem) gets the exit statuses of its children,
// as when it is started with the default handling.
//   - A stand-in gpgv prints GOODSIG for the issuer and exits 0: dnocem -Q -h -s accepts the
//     notice, which lists the last article of the spool file, and dcancel -s's exit status 0
//     is had: the summary ends in
//     "spool: 1 to dcancel -s" (no ", which failed"), dnocem exits 0, the notice leaves the
//     queue, the spool no longer has the article and ARTICLE gives 430.
//   - The same stand-in exiting 1: the notice is refused ("gpgv exit status 1"), dnocem exits
//     0, the notice leaves the queue, the article stays in the spool (ARTICLE 220).
func TestDnocemSigchldIgnoredChildStatus(t *testing.T) {
	wrapper := ignoreChldWrapper(t)
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 3)

	t.Run("gpgv exit 0 and dcancel -s", func(t *testing.T) {
		dir, path := queueFeederNotice(t, s, k, "feeder-exit0", "e2e-1", ids[2])
		out, code := runQueueWrapped(t, s, wrapper, "-G", goodsigGpgv(t, s, 0), "-Q", dir, "-h", "-s")
		want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s\n"
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("exit %d, want 0 and a summary ending in %q", code, want)
		}
		if strings.Contains(out, "cannot get") || strings.Contains(out, "which failed") {
			t.Errorf("an exit status was not had")
		}
		if exists(path) {
			t.Errorf("the accepted notice is still queued")
		}
		if spoolHas(t, s, "body of "+ids[2]) {
			t.Errorf("the spool still has %s", ids[2])
		}
		expectArticle(t, s, ids[2], 430)
	})

	t.Run("gpgv exit 1", func(t *testing.T) {
		dir, path := queueFeederNotice(t, s, k, "feeder-exit1", "e2e-2", ids[1])
		out, code := runQueueWrapped(t, s, wrapper, "-G", goodsigGpgv(t, s, 1), "-Q", dir, "-h", "-s")
		if code != 0 || !strings.Contains(out, "refused: gpgv exit status 1") {
			t.Errorf("exit %d, want 0 and %q", code, "refused: gpgv exit status 1")
		}
		if exists(path) {
			t.Errorf("the refused notice is still queued")
		}
		if !spoolHas(t, s, "body of "+ids[1]) {
			t.Errorf("the spool lost %s", ids[1])
		}
		expectArticle(t, s, ids[1], 220)
	})
}
