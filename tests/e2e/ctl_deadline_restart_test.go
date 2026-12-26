package e2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// ctlFixture runs the real script with isolated stand-in control clients and
// daemon launchers. No command here opens a service socket or discovers a host
// daemon. Only the named-master case starts a process with a daemon's name.
// The script does not wait for the exit client but until the daemon is gone:
// DIABLO_STOP_WAIT gives the stand-in for the exit request time to remove the
// marker of its daemon, which can take more than a second on a busy machine. It
// is short only in the tests that wait it out.
type ctlFixture struct{ dir, script, conf string }

func newCtlFixture(t *testing.T) *ctlFixture {
	t.Helper()
	f := &ctlFixture{dir: t.TempDir()}
	f.script = ctlPath(t, &Site{Bin: bin(t)})
	for _, d := range []string{"bin", "log", "queue", "tmp"} {
		if err := os.Mkdir(filepath.Join(f.dir, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.put(t, "diablo.config", "active on\n", 0600)
	for _, name := range []string{"history", "active.diablo", "active.dreaderd", "running.diablo", "running.dreaderd"} {
		f.put(t, name, "", 0600)
	}
	f.put(t, "bin/dpath", `#!/bin/sh
case "$1" in
 home) echo "$CTL_FIXTURE" ;;
 log) echo "$CTL_FIXTURE/log" ;;
 dqueue) echo "$CTL_FIXTURE/queue" ;;
 dhistory) echo "$CTL_FIXTURE/history" ;;
 server_dactive) echo "$CTL_FIXTURE/active.diablo" ;;
 reader_dactive) echo "$CTL_FIXTURE/active.dreaderd" ;;
 *) exit 1 ;;
esac
`, 0700)
	for _, name := range []string{"diablo", "dreaderd"} {
		f.put(t, "bin/"+name, `#!/bin/sh
[ "$1" = -t ] && exit 0 # the check of dreader.access before a start (D-535)
name=${0##*/}
echo "start $name" >>"$CTL_FIXTURE/events"
: >"$CTL_FIXTURE/running.$name"
`, 0700)
	}
	for _, name := range []string{"dicmd", "drcmd"} {
		f.put(t, "bin/"+name, `#!/bin/sh
case ${0##*/} in dicmd) name=diablo ;; drcmd) name=dreaderd ;; esac
echo $$ >"$CTL_FIXTURE/helper.$name.$1"
echo "$1 $name" >>"$CTL_FIXTURE/events"
case "$1" in
 status)
  if [ -f "$CTL_FIXTURE/hang.status.$name" ]; then
   sleep 30 &
   echo $! >"$CTL_FIXTURE/child.$name"
   wait
  fi
  [ -f "$CTL_FIXTURE/running.$name" ] || exit 1
  echo "ready $name"
  echo "second line"
  [ "$name" = dreaderd ] && exit 1
  exit 0 ;;
 exit)
  [ -f "$CTL_FIXTURE/keep.$name" ] || rm -f "$CTL_FIXTURE/running.$name"
  while [ -f "$CTL_FIXTURE/hold.exit.$name" ]; do sleep 1; done
  : >"$CTL_FIXTURE/done.exit.$name" ;;
esac
`, 0700)
	}
	f.put(t, "bin/pgrep", "#!/bin/sh\nexit 1\n", 0700)
	f.conf = filepath.Join(f.dir, "ctl.conf")
	f.put(t, "ctl.conf", "export CTL_FIXTURE="+ctlShellQuote(f.dir)+"\nDIABLO_BIN="+ctlShellQuote(filepath.Join(f.dir, "bin"))+"\nexport PATH="+ctlShellQuote(filepath.Join(f.dir, "bin"))+":$PATH\nDIABLO_USER=$(id -un)\nDIABLO_DAEMONS='diablo dreaderd'\nDIABLO_START_WAIT=2\nDIABLO_STOP_WAIT=8\n", 0600)
	t.Cleanup(func() {
		// A deliberately opaque wrapper leaves a child. We own its recorded
		// PID and remove it here; script cleanup must not signal descendants
		// merely by their name or another site's process group.
		paths, _ := filepath.Glob(filepath.Join(f.dir, "child.*"))
		for _, p := range paths {
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return f
}

func ctlShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func (f *ctlFixture) put(t *testing.T, name, value string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(value), mode); err != nil {
		t.Fatal(err)
	}
}
func (f *ctlFixture) extra(t *testing.T, text string) {
	t.Helper()
	b, err := os.ReadFile(f.conf)
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, "ctl.conf", string(b)+text, 0600)
}
func (f *ctlFixture) run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	argv := append([]string{f.script, "-C", filepath.Join(f.dir, "diablo.config"), "-f", f.conf}, args...)
	cmd := exec.CommandContext(ctx, "/bin/sh", argv...)
	cmd.Env = append(os.Environ(), "TMPDIR="+filepath.Join(f.dir, "tmp"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("script did not finish or retained output pipes: %v\n%s", err, out)
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}
func (f *ctlFixture) helperGone(t *testing.T, daemon, action string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "helper."+daemon+"."+action))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("control helper %d not reaped: %v", pid, err)
	}
	entries, err := os.ReadDir(filepath.Join(f.dir, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary status files left: %v", entries)
	}
}

// Hold a stand-in exit client until diablo-ctl has returned. Releasing it
// models a control socket closing and checks that the client can finish.
func (f *ctlFixture) holdExitClient(t *testing.T, daemon string) func() {
	t.Helper()
	hold := "hold.exit." + daemon
	f.put(t, hold, "", 0600)
	path := filepath.Join(f.dir, hold)
	t.Cleanup(func() { _ = os.Remove(path) })
	return func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		testkit.WaitFor(t, 3*time.Second, daemon+" exit client to finish", func() bool {
			_, err := os.Stat(filepath.Join(f.dir, "done.exit."+daemon))
			return err == nil
		})
	}
}

func TestDiabloCtlStatusDeadline(t *testing.T) {
	for _, daemon := range []string{"diablo", "dreaderd"} {
		t.Run(daemon, func(t *testing.T) {
			f := newCtlFixture(t)
			f.put(t, "hang.status."+daemon, "", 0600)
			out, code := f.run(t, "status", daemon)
			if code != 1 || !strings.Contains(out, "status timed out") || strings.Contains(out, "is not running") {
				t.Fatalf("status: code %d output %q", code, out)
			}
			f.helperGone(t, daemon, "status")
		})
	}
}

func TestDiabloCtlStatusDistinguishesUnavailable(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		f := newCtlFixture(t)
		if err := os.Remove(filepath.Join(f.dir, "running.diablo")); err != nil {
			t.Fatal(err)
		}
		out, code := f.run(t, "status", "diablo")
		if code != 3 || !strings.Contains(out, "is not running") {
			t.Fatalf("stopped status: code %d output %q", code, out)
		}
		f.helperGone(t, "diablo", "status")
	})
	t.Run("scratch_unavailable", func(t *testing.T) {
		f := newCtlFixture(t)
		f.extra(t, "export TMPDIR="+ctlShellQuote(filepath.Join(f.dir, "tmp", "missing"))+"\n")
		out, code := f.run(t, "status", "diablo")
		if code != 1 || !strings.Contains(out, "cannot create or read the temporary reply") || strings.Contains(out, "is not running") {
			t.Fatalf("local status failure: code %d output %q", code, out)
		}
		if _, err := os.Stat(filepath.Join(f.dir, "events")); !os.IsNotExist(err) {
			t.Fatalf("local status failure must precede any control request: %v", err)
		}
	})
}

func TestDiabloCtlStopAndRestartWithoutPIDRefuseStatusTimeout(t *testing.T) {
	for _, action := range []string{"stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			f := newCtlFixture(t)
			f.hangStatus(t, "dreaderd")
			out, code := f.run(t, action, "dreaderd")
			if code != 1 || !strings.Contains(out, "status timed out") ||
				strings.Contains(out, "is not running") || strings.Contains(out, "dreaderd stopped") {
				t.Errorf("%s: code %d output %q", action, code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != "status dreaderd\n" {
				t.Errorf("%s must stop after the failed status request: %q", action, b)
			}
			f.helperGone(t, "dreaderd", "status")
		})
	}
}

func TestDiabloCtlTimeoutAcrossDaemons(t *testing.T) {
	for _, tc := range []struct {
		action        string
		hungDaemon    string
		readerStopped bool
		wantMessage   string
		wantChange    string
	}{
		{"start", "diablo", true, "dreaderd started", "start dreaderd"},
		{"status", "diablo", true, "dreaderd is not running", ""},
		{"stop", "dreaderd", false, "diablo stopped", "exit diablo"},
		{"restart", "dreaderd", false, "", ""},
	} {
		t.Run(tc.action, func(t *testing.T) {
			f := newCtlFixture(t)
			f.hangStatus(t, tc.hungDaemon)
			if tc.readerStopped {
				if err := os.Remove(filepath.Join(f.dir, "running.dreaderd")); err != nil {
					t.Fatal(err)
				}
			}
			out, code := f.run(t, tc.action)
			if code != 1 || !strings.Contains(out, tc.hungDaemon+" status timed out") {
				t.Errorf("%s: code %d output %q", tc.action, code, out)
			}
			if tc.wantMessage != "" && !strings.Contains(out, tc.wantMessage) {
				t.Errorf("%s: missing %q in %q", tc.action, tc.wantMessage, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.action == "restart" && string(b) != "status dreaderd\n" {
				t.Errorf("restart must stop after first unanswered probe: %q", b)
			}
			var changes []string
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "start ") || strings.HasPrefix(line, "exit ") {
					changes = append(changes, line)
				}
			}
			if strings.Join(changes, ",") != tc.wantChange {
				t.Errorf("%s: launch/exit events %q, want %q", tc.action, changes, tc.wantChange)
			}
			if tc.action == "stop" {
				if _, err := os.Stat(filepath.Join(f.dir, "running.diablo")); !os.IsNotExist(err) {
					t.Errorf("feeder is still running after stop: %v", err)
				}
			}
			f.helperGone(t, tc.hungDaemon, "status")
		})
	}
}

func TestDiabloCtlUnknownStatusSkipsOptionalTrim(t *testing.T) {
	f := newCtlFixture(t)
	f.hangStatus(t, "diablo")
	if err := os.Remove(filepath.Join(f.dir, "running.dreaderd")); err != nil {
		t.Fatal(err)
	}
	f.extra(t, "DIABLO_DKP_TRIM=yes\n")
	f.put(t, "bin/dkp", `#!/bin/sh
: >"$CTL_FIXTURE/trim-invoked"
`, 0700)
	out, code := f.run(t, "start", "dreaderd")
	if code != 0 || !strings.Contains(out, "active file not trimmed: daemon status unknown") ||
		!strings.Contains(out, "dreaderd started") {
		t.Errorf("start with optional trim: code %d output %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "trim-invoked")); !os.IsNotExist(err) {
		t.Errorf("optional trim must skip dkp when status is unknown: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "running.dreaderd")); err != nil {
		t.Errorf("reader launcher did not run: %v", err)
	}
	f.helperGone(t, "diablo", "status")
}

// A status reply can arrive from a feeder that has already accepted exit.
// Check all three places that can report a successful start.
func TestDiabloCtlStartWhileExiting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		trim   string
		events string
	}{
		{"initial", "no", "status diablo\n"},
		{"trim", "yes", "status diablo\nstatus diablo\n"},
		{"after-launch", "no", "status diablo\nstart diablo\nstatus diablo\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCtlFixture(t)
			f.extra(t, "DIABLO_DKP_TRIM="+tc.trim+"\n")
			if tc.name != "initial" {
				f.put(t, "absent", "", 0600)
			}
			f.put(t, "bin/dicmd", `#!/bin/sh
echo "$1 diablo" >>"$CTL_FIXTURE/events"
if [ -f "$CTL_FIXTURE/absent" ]; then
 rm -f "$CTL_FIXTURE/absent"
 exit 1
fi
echo "211 Paused=0 Exiting=1 Forks=1 NFds=6 MaxFds=10"
`, 0700)
			out, code := f.run(t, "start", "diablo")
			if code != 1 || !strings.Contains(out, "diablo is still shutting down") {
				t.Errorf("start: got %d and %q, want 1 and a shutdown warning", code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tc.events {
				t.Errorf("events %q, want %q", b, tc.events)
			}
		})
	}
}

func TestDiabloCtlOptionalTrimRechecksSelectedDaemon(t *testing.T) {
	for _, tc := range []struct {
		name        string
		timeout     string
		wantCode    int
		wantMessage string
	}{
		{"timeout", "yes", 1, "diablo status timed out"},
		{"running", "no", 0, "diablo is already running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCtlFixture(t)
			if err := os.Remove(filepath.Join(f.dir, "running.diablo")); err != nil {
				t.Fatal(err)
			}
			f.extra(t, "DIABLO_DKP_TRIM=yes\nexport CTL_RECHECK_TIMEOUT="+tc.timeout+"\n")
			f.put(t, "bin/dkp", `#!/bin/sh
echo dkp >>"$CTL_FIXTURE/events"
`, 0700)
			// Change the answer by request order. The stalled second request
			// is one process, so killing it leaves no sleeper behind.
			f.put(t, "bin/dicmd", `#!/bin/sh
echo "$1 diablo" >>"$CTL_FIXTURE/events"
[ "$1" = status ] || exit 1
if [ ! -f "$CTL_FIXTURE/first-probe" ]; then
 : >"$CTL_FIXTURE/first-probe"
 exit 1
fi
if [ ! -f "$CTL_FIXTURE/helper.diablo.status" ]; then
 echo $$ >"$CTL_FIXTURE/helper.diablo.status"
 [ "$CTL_RECHECK_TIMEOUT" = no ] || exec sleep 30
fi
echo "ready diablo"
`, 0700)
			out, code := f.run(t, "start", "diablo")
			if code != tc.wantCode || !strings.Contains(out, tc.wantMessage) {
				t.Errorf("start: code %d, want %d with %q, output %q", code, tc.wantCode, tc.wantMessage, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != "status diablo\nstatus diablo\n" {
				t.Errorf("expected only the initial probe and trim recheck: %q", b)
			}
			f.helperGone(t, "diablo", "status")
		})
	}
}

// Replace the control client with a single process so a timed-out status
// request leaves no sleeper behind, even when running against the old script.
func (f *ctlFixture) hangStatus(t *testing.T, daemon string) {
	t.Helper()
	client := "dicmd"
	if daemon == "dreaderd" {
		client = "drcmd"
	}
	f.put(t, "bin/"+client, `#!/bin/sh
echo "$1 `+daemon+`" >>"$CTL_FIXTURE/events"
[ "$1" = status ] || exit 0
echo $$ >"$CTL_FIXTURE/helper.`+daemon+`.status"
exec sleep 30
`, 0700)
}

func TestDiabloCtlStatusUsesOneReply(t *testing.T) {
	for _, daemon := range []string{"diablo", "dreaderd"} {
		t.Run(daemon, func(t *testing.T) {
			f := newCtlFixture(t)
			out, code := f.run(t, "status", daemon)
			if code != 0 || !strings.Contains(out, "ready "+daemon) || strings.Contains(out, "second line") {
				t.Fatalf("status: code %d output %q", code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != "status "+daemon+"\n" {
				t.Errorf("status must use one control request: %q", b)
			}
			f.helperGone(t, daemon, "status")
		})
	}
}

func TestDiabloCtlStopDoesNotWaitForControlClient(t *testing.T) {
	for _, daemon := range []string{"diablo", "dreaderd"} {
		t.Run(daemon, func(t *testing.T) {
			f := newCtlFixture(t)
			f.extra(t, "DIABLO_STOP_WAIT=2\n")
			master, done := startSleeper(t, f.dir, daemon)
			f.put(t, "log/"+daemon+".pid", strconv.Itoa(master.Process.Pid), 0600)
			release := f.holdExitClient(t, daemon)
			out, code := f.run(t, "stop", daemon)
			if code != 0 || !strings.Contains(out, "SIGTERM") {
				t.Fatalf("stop: code %d output %q", code, out)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("master still runs")
			}
			release()
		})
	}
}

func TestDiabloCtlStopWithoutPIDExitClient(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		keep bool
		want int
	}{
		{"stopped", []string{"stop", "dreaderd"}, false, 0},
		{"still_running", []string{"stop", "dreaderd"}, true, 1},
		{"restart_stop_failed", []string{"restart"}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCtlFixture(t)
			release := f.holdExitClient(t, "dreaderd")
			if tc.keep {
				f.extra(t, "DIABLO_STOP_WAIT=2\n")
				f.put(t, "keep.dreaderd", "", 0600)
			}
			out, code := f.run(t, tc.args...)
			if code != tc.want || (tc.keep && !strings.Contains(out, "dreaderd still answers")) {
				t.Fatalf("%v: code %d want %d output %q", tc.args, code, tc.want, out)
			}
			release()
			if tc.args[0] == "restart" {
				b, err := os.ReadFile(filepath.Join(f.dir, "events"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(b), "exit diablo") || strings.Contains(string(b), "start ") {
					t.Errorf("restart continued after the reader stop failed: %q", b)
				}
			}
		})
	}
}

func TestDiabloCtlRestartPreflightsAllBeforeStop(t *testing.T) {
	for _, broken := range []string{"diablo", "dreaderd"} {
		t.Run(broken, func(t *testing.T) {
			f := newCtlFixture(t)
			if err := os.Remove(filepath.Join(f.dir, "active."+broken)); err != nil {
				t.Fatal(err)
			}
			out, code := f.run(t, "restart")
			if code != 1 || !strings.Contains(out, "active file") {
				t.Fatalf("restart: code %d output %q", code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "exit ") || strings.Contains(string(b), "start ") {
				t.Errorf("restart changed a daemon before all checks passed: %s", b)
			}
			for _, daemon := range []string{"diablo", "dreaderd"} {
				if _, err := os.Stat(filepath.Join(f.dir, "running."+daemon)); err != nil {
					t.Errorf("%s stopped: %v", daemon, err)
				}
			}
		})
	}
}

func TestDiabloCtlRestartPreflightControls(t *testing.T) {
	for _, bypass := range []string{"checks_pass", "force", "disabled"} {
		t.Run(bypass, func(t *testing.T) {
			f := newCtlFixture(t)
			args := []string{"restart"}
			if bypass != "checks_pass" {
				if err := os.Remove(filepath.Join(f.dir, "active.diablo")); err != nil {
					t.Fatal(err)
				}
				if bypass == "force" {
					args = []string{"-F", "restart"}
				} else {
					f.extra(t, "DIABLO_PREFLIGHT=no\n")
				}
			}
			out, code := f.run(t, args...)
			if code != 0 {
				t.Fatalf("restart: code %d output %q", code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			var events []string
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "exit ") || strings.HasPrefix(line, "start ") {
					events = append(events, line)
				}
			}
			want := "exit dreaderd,exit diablo,start diablo,start dreaderd"
			if strings.Join(events, ",") != want {
				t.Errorf("restart order %v want %s", events, want)
			}
		})
	}
}

// Hold the exit request before it reaches the socket. The old master
// exits on SIGTERM. Only a new daemon can receive the delayed request.
func TestDiabloCtlRestartPendingExit(t *testing.T) {
	f := newCtlFixture(t)
	master, done := startSleeper(t, f.dir, "diablo")
	f.put(t, "log/diablo.pid", strconv.Itoa(master.Process.Pid), 0600)
	f.extra(t, "DIABLO_STOP_WAIT=0\n")
	release := f.holdExitClient(t, "diablo")
	f.put(t, "bin/dicmd", `#!/bin/sh
case "$1" in
 exit)
  while [ -f "$CTL_FIXTURE/hold.exit.diablo" ]; do sleep 1; done
  rm -f "$CTL_FIXTURE/running.diablo"
  : >"$CTL_FIXTURE/done.exit.diablo" ;;
 status)
  [ -f "$CTL_FIXTURE/log/diablo.pid" ] || [ -f "$CTL_FIXTURE/running.diablo" ] || exit 1
  echo "ready diablo" ;;
esac
`, 0700)
	// The pid file represents the original daemon. Keep the running
	// marker for the replacement, created by the fixture launcher.
	if err := os.Remove(filepath.Join(f.dir, "running.diablo")); err != nil {
		t.Fatal(err)
	}
	out, code := f.run(t, "restart", "diablo")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old master still running")
	}
	_, err := os.Stat(filepath.Join(f.dir, "running.diablo"))
	release()
	if !os.IsNotExist(err) || code != 1 || !strings.Contains(out, "exit client is still running") {
		t.Fatalf("restart with an exit request pending: replacement stat %v, code %d, output %q", err, code, out)
	}
}

func TestDiabloCtlRestartContinuesAfterStartupTimeout(t *testing.T) {
	f := newCtlFixture(t)
	f.put(t, "bin/diablo", `#!/bin/sh
echo "start diablo" >>"$CTL_FIXTURE/events"
: >"$CTL_FIXTURE/running.diablo"
: >"$CTL_FIXTURE/hang.status.diablo"
`, 0700)
	out, code := f.run(t, "restart")
	if code != 1 || !strings.Contains(out, "diablo status timed out") ||
		!strings.Contains(out, "dreaderd started") {
		t.Fatalf("restart: code %d output %q", code, out)
	}
	f.helperGone(t, "diablo", "status")
}

// After the launcher returns, one stuck status call must consume the shared
// startup budget rather than block before the script reaches its retry limit.
func TestDiabloCtlStartSharesStatusDeadline(t *testing.T) {
	f := newCtlFixture(t)
	if err := os.Remove(filepath.Join(f.dir, "running.diablo")); err != nil {
		t.Fatal(err)
	}
	f.put(t, "bin/diablo", `#!/bin/sh
: >"$CTL_FIXTURE/hang.status.diablo"
`, 0700)
	out, code := f.run(t, "start", "diablo")
	if code != 1 || !strings.Contains(out, "DIABLO_START_WAIT=2") {
		t.Fatalf("start: code %d output %q", code, out)
	}
	f.helperGone(t, "diablo", "status")
}

// The first post-launch probe must reach the polling sleep, then return
// without a reply. Replace that sleep with a handshake to spend exactly one
// retry tick without depending on how quickly the machine schedules the helper.
func TestDiabloCtlStartRetriesAfterStatusTick(t *testing.T) {
	f := newCtlFixture(t)
	f.extra(t, `sleep() {
 if [ -n "$ctl_status_pid" ] && [ -f "$CTL_FIXTURE/launched" ] &&
    [ ! -f "$CTL_FIXTURE/probe-tick" ]; then
  : >"$CTL_FIXTURE/probe-tick"
  wait "$ctl_status_pid" || :
 else
  command sleep "$@"
 fi
}
`)
	f.put(t, "bin/diablo", `#!/bin/sh
echo "start diablo" >>"$CTL_FIXTURE/events"
: >"$CTL_FIXTURE/launched"
`, 0700)
	f.put(t, "bin/dicmd", `#!/bin/sh
echo "status diablo" >>"$CTL_FIXTURE/events"
[ -f "$CTL_FIXTURE/launched" ] || exit 1
if [ ! -f "$CTL_FIXTURE/first-probe" ]; then
 : >"$CTL_FIXTURE/first-probe"
 while [ ! -f "$CTL_FIXTURE/probe-tick" ]; do :; done
 exit 1
fi
echo "ready diablo"
`, 0700)
	out, code := f.run(t, "start", "diablo")
	if code != 0 || !strings.Contains(out, "diablo started") {
		t.Errorf("start after one status tick: code %d output %q", code, out)
	}
	b, err := os.ReadFile(filepath.Join(f.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "status diablo\nstart diablo\nstatus diablo\nstatus diablo\n" {
		t.Errorf("start must retry the failed post-launch request: %q", b)
	}
}

// The fake client cannot reply before diablo-ctl enters its polling sleep.
// Thus the old kill-at-zero path cannot pass merely by winning a scheduling
// race. A shell function also intercepts sleep when the shell has it built in.
func TestDiabloCtlZeroWaitAllowsOneStatusRequest(t *testing.T) {
	for _, daemon := range []string{"diablo", "dreaderd"} {
		t.Run(daemon, func(t *testing.T) {
			f := newCtlFixture(t)
			f.extra(t, `DIABLO_START_WAIT=0
sleep() {
 : >"$CTL_FIXTURE/probe-tick"
 command sleep "$@"
}
`)
			helper := "dicmd"
			rc := "0"
			if daemon == "dreaderd" {
				helper = "drcmd"
				rc = "1"
			}
			f.put(t, "bin/"+helper, `#!/bin/sh
echo $$ >"$CTL_FIXTURE/helper.`+daemon+`.status"
echo "status `+daemon+`" >>"$CTL_FIXTURE/events"
while [ ! -f "$CTL_FIXTURE/probe-tick" ]; do :; done
echo "ready `+daemon+`"
exit `+rc+`
`, 0700)
			out, code := f.run(t, "status", daemon)
			if code != 0 || !strings.Contains(out, "ready "+daemon) {
				t.Fatalf("zero-wait status: code %d output %q", code, out)
			}
			b, err := os.ReadFile(filepath.Join(f.dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != "status "+daemon+"\n" {
				t.Errorf("zero wait retried status: %q", b)
			}
			f.helperGone(t, daemon, "status")
		})
	}
}

func TestDiabloCtlZeroWaitDoesNotRetryHungStartup(t *testing.T) {
	f := newCtlFixture(t)
	if err := os.Remove(filepath.Join(f.dir, "running.diablo")); err != nil {
		t.Fatal(err)
	}
	f.put(t, "bin/diablo", `#!/bin/sh
echo "start diablo" >>"$CTL_FIXTURE/events"
: >"$CTL_FIXTURE/hang.status.diablo"
`, 0700)
	f.extra(t, "DIABLO_START_WAIT=0\n")
	out, code := f.run(t, "start", "diablo")
	if code != 1 || !strings.Contains(out, "DIABLO_START_WAIT=0") {
		t.Fatalf("zero-wait startup: code %d output %q", code, out)
	}
	b, err := os.ReadFile(filepath.Join(f.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "status diablo\nstart diablo\nstatus diablo\n" {
		t.Errorf("zero wait must make one pre-launch and one post-launch request: %q", b)
	}
	f.helperGone(t, "diablo", "status")
}

func TestDiabloCtlZeroStopWaitWithoutPIDDoesNotHideRunningDaemon(t *testing.T) {
	f := newCtlFixture(t)
	f.put(t, "keep.dreaderd", "", 0600)
	release := f.holdExitClient(t, "dreaderd")
	f.extra(t, "DIABLO_START_WAIT=0\nDIABLO_STOP_WAIT=0\n")
	out, code := f.run(t, "stop", "dreaderd")
	if code != 1 || !strings.Contains(out, "still answers") {
		t.Fatalf("zero-wait stop: code %d output %q", code, out)
	}
	b, err := os.ReadFile(filepath.Join(f.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "status dreaderd\n") != 2 || strings.Count(string(b), "exit dreaderd\n") != 1 {
		t.Errorf("zero stop retried or skipped a control request: %q", b)
	}
	release()
}

// Hold the feeder in its cleanup program past both the stop wait and the
// grace after SIGTERM. The script must report failure and let it finish.
func TestDiabloCtlSlowFeederCleanup(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "cleanup")
	body := `#!/bin/sh
cd "${0%/*}" || exit 1
: > started
n=0
while [ ! -f finish ] && [ "$n" -lt 25 ]; do
    sleep 1
    n=$((n + 1))
done
`
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_shutdown_cleanup": script}})
	// Use stop so even a broken script cannot launch a second daemon.
	s.WriteFile(t, "ctl.conf", "DIABLO_BIN="+ctlShellQuote(s.Bin)+"\nDIABLO_STOP_WAIT=3\n")
	out, code := ctl(t, s, ctlPath(t, s), filepath.Join(s.Dir, "ctl.conf"), "stop", "diablo")
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "started")); err != nil {
		t.Fatalf("cleanup never started: %v, stop output %q", err, out)
	}
	if code != 1 || !strings.Contains(out, "still running after SIGTERM") || strings.Contains(out, "SIGKILL") {
		t.Errorf("stop must leave the feeder finishing cleanup: code %d, output %q", code, out)
	}
	select {
	case <-s.Proc.Done():
	case <-time.After(testkit.Deadline()):
		t.Fatal("feeder did not exit after cleanup was released")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "log", "diablo.pid")); !os.IsNotExist(err) {
		t.Errorf("feeder did not remove its pid file on exit: %v", err)
	}
}
