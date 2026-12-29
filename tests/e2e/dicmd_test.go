package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDicmdConfig: "dicmd config" applies a runtime setting and reports it, and rejects a
// path_ setting, which is read only at startup. Before 6-CUR-20261024-BWH it also reported
// "Set" for settings it had not applied.
func TestDicmdConfig(t *testing.T) {
	s := NewSite(t, SiteOptions{})

	out := s.Dicmd(t, "config", "maxconnect", "17")
	if !strings.Contains(out, "Set 'maxconnect' to '17'") {
		t.Errorf("dicmd config maxconnect 17: %q, want Set 'maxconnect' to '17'", out)
	}
	if out := s.Dicmd(t, "config", "maxconnect"); !strings.Contains(out, "17") {
		t.Errorf("dicmd config maxconnect after setting it: %q, want 17", out)
	}

	out = s.Dicmd(t, "config", "path_dumphist", "/bin/true")
	if strings.Contains(out, "Set '") || !strings.Contains(out, "Invalid") {
		t.Errorf("dicmd config path_dumphist /bin/true: %q, want it rejected as Invalid", out)
	}
}

// TestDicmdConfigRejectArtsWithBareCR: the config dump labels the setting
// rejectartswithbarecr with its own name. Before, it printed it as "rejectartswithnul".
func TestDicmdConfigRejectArtsWithBareCR(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	out := s.Dicmd(t, "config", "rejectartswithbarecr")
	if !strings.Contains(out, "rejectartswithbarecr:") || strings.Contains(out, "rejectartswithnul") {
		t.Errorf("dicmd config rejectartswithbarecr: %q, want a rejectartswithbarecr: line only", out)
	}
}

// TestDicmdDumphistBackground: diablo goes on with its work while the dumphist program runs,
// dicmd dumphist returns when the program has ended, a second one is refused meanwhile, a failed
// program is logged, and dicmd exit waits for a running one. The program waits for a file the
// test writes, so what is answered before that was answered during the run.
func TestDicmdDumphistBackground(t *testing.T) {
	dir := t.TempDir()
	file := func(n string) string { return filepath.Join(dir, n) }
	exists := func(n string) bool { _, err := os.Stat(file(n)); return err == nil }
	touch := func(n string) {
		if err := os.WriteFile(file(n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(names ...string) {
		for _, n := range names {
			if err := os.Remove(file(n)); err != nil {
				t.Fatal(err)
			}
		}
	}
	prog := file("dump")
	script := "#!/bin/sh\ncd '" + dir + "' || exit 2\n[ -f fail ] && exit 1\n: > started\nn=0\n" +
		"while [ ! -f release ] && [ $n -lt 20 ]; do sleep 1; n=$((n+1)); done\n: > done\n"
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_dumphist": prog}})
	dicmd := func(cmd string) chan string {
		c := make(chan string, 1)
		go func() {
			out, err := s.TryRun("dicmd", cmd)
			if err != nil {
				out += err.Error()
			}
			c <- out
		}()
		return c
	}
	start := func() chan string {
		c := dicmd("dumphist")
		testkit.WaitFor(t, testkit.Deadline(), "the dumphist program", func() bool { return exists("started") })
		return c
	}

	first := start()
	s.Dicmd(t, "stats")
	s.Peer(t)
	if exists("done") {
		t.Fatal("dicmd stats and a new peer were answered only after the dumphist program ended")
	}
	if out := s.Dicmd(t, "dumphist"); !strings.Contains(out, "already running") {
		t.Errorf("second dicmd dumphist: %q, want it refused as already running", out)
	}
	select {
	case out := <-first:
		t.Fatalf("dicmd dumphist returned while the program runs: %q", out)
	default:
	}
	touch("release")
	<-first
	if !exists("done") {
		t.Error("dicmd dumphist returned before the program ended")
	}

	// the next one runs once the child of the one before has ended, just after its reply
	touch("fail")
	testkit.WaitFor(t, testkit.Deadline(), "a dumphist after the first one", func() bool {
		return !strings.Contains(s.Dicmd(t, "dumphist"), "already running")
	})
	testkit.WaitFor(t, testkit.Deadline(), "the failure in the log", func() bool {
		return strings.Contains(s.logOutput(), "dumphist "+prog+" failed")
	})

	remove("fail", "release", "started", "done")
	last := start()
	exit := dicmd("exit")
	// the child must not hold the listen socket
	testkit.WaitFor(t, testkit.Deadline(), "the listen socket to close", func() bool { return !testkit.Listening(s.Addr) })
	select {
	case <-s.Proc.Done():
		t.Fatal("diablo exited while the dumphist program ran")
	case <-time.After(time.Second):
	}
	touch("release")
	select {
	case <-s.Proc.Done():
	case <-time.After(testkit.Deadline()):
		t.Fatal("diablo did not exit after the dumphist program ended")
	}
	<-last
	<-exit
	if !exists("done") {
		t.Error("the dumphist program did not end")
	}
}
