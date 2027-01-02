package e2e

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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
	type result struct {
		out string
		err error
	}
	dicmd := func(cmd string) <-chan result {
		c := make(chan result, 1)
		go func() {
			out, err := s.TryRun("dicmd", cmd)
			c <- result{out, err}
		}()
		return c
	}
	check := func(c <-chan result, want string) {
		t.Helper()
		if r := <-c; r.err != nil || strings.TrimSpace(r.out) != want {
			t.Errorf("dicmd returned %q, %v, want %q and success", r.out, r.err, want)
		}
	}
	start := func() <-chan result {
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
	case r := <-first:
		t.Fatalf("dicmd dumphist returned while the program runs: %q, %v", r.out, r.err)
	default:
	}
	touch("release")
	check(first, "")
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
	check(last, "")
	check(exit, "211 Exiting\n200 Operation Complete")
	if !exists("done") {
		t.Error("the dumphist program did not end")
	}
}

// A readonly reply is independent of a dump accepted in the same pass.
// A later pause, on the other hand, must wait for the copy to finish.
func TestDicmdDumphistPause(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "dump")
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	script := "#!/bin/sh\ncd '" + dir + "' || exit 2\n: > started\nn=0\n" +
		"while [ ! -f release ] && [ $n -lt 20 ]; do sleep 1; n=$((n+1)); done\n"
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_dumphist": prog}})
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o644) })
	// The first connection has no command yet. Queue the second before
	// letting the server handle the first, so both are ready together.
	r := dialControl(t, s)
	d := dialControl(t, s)
	if _, err := d.Write([]byte("dumphist\n")); err != nil {
		t.Fatal(err)
	}
	if out, err := controlCommand(r, "readonly"); err != nil || !strings.Contains(out, "Operation Complete") {
		t.Fatalf("readonly returned %q, %v", out, err)
	}
	testkit.WaitFor(t, testkit.Deadline(), "dump started", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	s.Dicmd(t, "go")
	dump := bufio.NewReader(d)
	d.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if b, err := dump.Peek(1); !os.IsTimeout(err) {
		t.Errorf("dump completed with readonly: %q, %v", b, err)
	}

	p := dialControl(t, s)
	if _, err := p.Write([]byte("pause\n")); err != nil {
		t.Fatal(err)
	}
	pause := bufio.NewReader(p)
	p.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	if line, err := pause.ReadString('\n'); line != "200 Pause, count 1.\n" || err != nil {
		t.Fatalf("pause returned %q, %v", line, err)
	}
	p.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if b, err := pause.Peek(1); !os.IsTimeout(err) {
		t.Errorf("pause completed during the dump: %q, %v", b, err)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	d.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	p.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	if line, err := dump.ReadString('\n'); line != ".\n" || err != nil {
		t.Errorf("dump final reply %q, %v", line, err)
	}
	for _, want := range []string{"200 Operation Complete\n", ".\n"} {
		if line, err := pause.ReadString('\n'); line != want || err != nil {
			t.Fatalf("pause returned %q, %v, want %q", line, err, want)
		}
	}
	s.Dicmd(t, "go")
}

// TestDicmdGoEndsWaitingPause: two "dicmd pause" wait for a running dumphist (D-754). The first
// "dicmd go" leaves the counter at 1, and both wait on. The second brings it to 0: both return,
// with a 400 line and exit status 1, as the pause was never in place. A rebuild of the host cache
// that began meanwhile holds copies of their connections: diablo.hosts is a named pipe, so that
// rebuild waits until the test opens the other end. The next pause works.
func TestDicmdGoEndsWaitingPause(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "dump")
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	script := "#!/bin/sh\ncd '" + dir + "' || exit 2\n: > started\nn=0\n" +
		"while [ ! -f release ] && [ $n -lt 120 ]; do sleep 1; n=$((n+1)); done\n"
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_dumphist": prog}})
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o644) })
	type result struct {
		out string
		err error
	}
	dicmd := func(cmd string) <-chan result {
		c := make(chan result, 1)
		go func() {
			out, err := s.TryRun("dicmd", cmd)
			c <- result{out, err}
		}()
		return c
	}
	paused := func(want string) {
		t.Helper()
		testkit.WaitFor(t, testkit.Deadline(), want, func() bool {
			return strings.Contains(s.Dicmd(t, "status"), want+" ")
		})
	}

	dump := dicmd("dumphist")
	testkit.WaitFor(t, testkit.Deadline(), "the dumphist program", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	first := dicmd("pause")
	paused("Paused=1")
	second := dicmd("pause")
	paused("Paused=2")

	s.Dicmd(t, "go")
	paused("Paused=1")
	select {
	case r := <-first:
		t.Errorf("the first pause returned with the counter at 1: %q, %v", r.out, r.err)
	case r := <-second:
		t.Errorf("the second pause returned with the counter at 1: %q, %v", r.out, r.err)
	case <-time.After(1500 * time.Millisecond): // more than one pass of the main loop
	}

	// diablo looks for a changed diablo.hosts every 10 s
	hosts := filepath.Join(s.Dir, "diablo.hosts")
	rebuilds := func() int { return strings.Count(generalLog(s), "Rebuilding host cache") }
	before := rebuilds()
	if err := syscall.Mkfifo(hosts, 0o644); err != nil {
		t.Fatal(err)
	}
	endRebuild := func() {
		f, err := os.OpenFile(hosts, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		_ = os.Remove(hosts)
		if err == nil {
			f.Close()
		}
	}
	t.Cleanup(endRebuild)
	testkit.WaitFor(t, 40*time.Second, "a rebuild of the host cache", func() bool { return rebuilds() > before })

	s.Dicmd(t, "go")
	for i, c := range []<-chan result{first, second} {
		want := []string{"200 Pause, count 1.\n", "200 Pause, count 2.\n"}[i] +
			"400 Ended by go before it was complete\n"
		select {
		case r := <-c:
			var ee *exec.ExitError
			if r.out != want || !errors.As(r.err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("pause %d ended by go: %q, %v, want %q and exit status 1", i+1, r.out, r.err, want)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("pause %d still waits 5 s after the go that ended it", i+1)
		}
	}
	endRebuild()
	if g := s.Peer(t).Greeting; !strings.HasPrefix(g, "200") {
		t.Errorf("greeting after the last go: %q, want 200, not paused", g)
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := <-dump; r.err != nil {
		t.Errorf("dicmd dumphist: %q, %v", r.out, r.err)
	}
	if out := s.Dicmd(t, "pause"); !strings.Contains(out, "200 Operation Complete") {
		t.Errorf("the next pause: %q, want it complete", out)
	}
	s.Dicmd(t, "go")
}
