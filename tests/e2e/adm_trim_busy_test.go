package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

func TestAdmBiweeklyAtrimBusy(t *testing.T) {
	s := NewSite(t, SiteOptions{Setup: withAdm(admSource(t))})
	s.Inject(t, "e2e.test", 1)
	file := strings.TrimSpace(s.Run(t, "dpath", "server_dactive"))
	s.Run(t, "dkp", "-w", file, "drop.this", "S==y")
	s.Run(t, "dkp", "-w", "-x", file, "drop.this")
	if _, dead, _ := kpRecords(t, file, "drop.this"); len(dead) == 0 {
		t.Fatal("no deleted record to trim")
	}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	fail := func(message string, args ...string) {
		t.Helper()
		out, err := s.TryRun("dkp", args...)
		if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || !strings.Contains(out, message) {
			t.Fatalf("dkp %v: %v, want exit 1 with %q: %s", args, err, message, out)
		}
	}
	// Hold the same four bytes as a KPDB user. Closing any descriptor
	// for this file in this process would release the lock.
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lock := syscall.Flock_t{Type: syscall.F_RDLCK, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	fail("Unable to exclusively lock", "-t", file)
	out := runAdm(t, s, "biweekly.atrim")
	if !strings.Contains(out, "Trim skipped: "+file+" is busy") ||
		!strings.Contains(out, "dhisexpire exit status 0, dkp exit status 0") {
		t.Fatalf("busy active file: %s", out)
	}
	lock.Type = syscall.F_UNLCK
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Fatalf("busy file changed or unreadable: %v", err)
	}
	s.Run(t, "dkp", "-t", "-B", file)
	if _, dead, _ := kpRecords(t, file, "drop.this"); len(dead) != 0 {
		t.Fatal("free file was not trimmed")
	}
	fail("Unable to open", "-t", "-B", s.Dir)
	fail("Usage:", "-B", file)
}

func TestDiabloCtlNewHistory(t *testing.T) {
	s, run := ctlSite(t, map[string]string{"msgidhash": "siphash"}, "DIABLO_REQUIRE_HISTORY=yes\n")
	hist := filepath.Join(s.Dir, "dhistory")
	if err := os.Remove(hist); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	out, code := run("start")
	wantCtl(t, out, code, 1, "start with a required missing history")
	if !strings.Contains(out, "on a new site only, set DIABLO_REQUIRE_HISTORY=no") ||
		!strings.Contains(out, "when the first peer connects") ||
		!strings.Contains(out, "configured msgidhash") || strings.Contains(out, "diload") {
		t.Errorf("wrong new-site instructions: %s", out)
	}
	if _, err := os.Stat(hist); !os.IsNotExist(err) {
		t.Fatalf("expected no history after refusal: %v", err)
	}
	const conf = "diablo-ctl.test.conf"
	s.WriteFile(t, conf, strings.Replace(s.ReadFile(t, conf), "DIABLO_REQUIRE_HISTORY=yes", "DIABLO_REQUIRE_HISTORY=no", 1))
	out, code = run("start")
	wantCtl(t, out, code, 0, "first start with the history guard off")
	testkit.WaitFor(t, testkit.Deadline(), "dhosts.cache", func() bool {
		_, err := os.Stat(filepath.Join(s.Dir, "dhosts.cache"))
		return err == nil
	})
	if _, err := os.Stat(hist); !os.IsNotExist(err) {
		t.Fatalf("expected no history before the first peer connects: %v", err)
	}
	peer := s.Peer(t)
	defer peer.Close()
	if !strings.HasPrefix(peer.Greeting, "200 ") {
		t.Fatalf("peer greeting after diablo-ctl start: %q", peer.Greeting)
	}
	// dhisctl can create a missing history itself, so check the file first.
	info, err := os.Stat(hist)
	if err != nil {
		t.Fatalf("history after the first peer connects: %v", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		t.Fatalf("expected an initialized history file, got mode %v and size %d", info.Mode(), info.Size())
	}
	if header := s.Run(t, "dhisctl", "-h", hist); !strings.Contains(header, "MsgIdHash : siphash\n") {
		t.Fatalf("wrong new history method: %s", header)
	}
	peer.ExpectCmd(205, "QUIT")
}
