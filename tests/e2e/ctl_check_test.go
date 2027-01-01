package e2e

// diablo-ctl check and the checks before a start, the dkp trim at start, the pid file after a
// stop; and the init wrappers in samples/init.

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// ownLoopback gives s, a site that is not started, an address no other test process listens on.
// diablo-ctl starts a daemon that opens its port itself, so until then, and after each stop, a
// parallel test could listen on 127.0.0.1 at that port (D-528). Linux only: elsewhere the other
// loopback addresses have to be added to the interface first, and the gap stays.
func ownLoopback(s *Site) {
	if runtime.GOOS == "linux" {
		_, port, _ := net.SplitHostPort(s.Addr)
		s.Addr = fmt.Sprintf("127.1.%d.%d:%s", os.Getpid()>>8&255, os.Getpid()&255, port)
	}
}

// ctlSite writes a site (not started) and a diablo-ctl.conf with extra lines, and returns the
// site, diablo-ctl's path and a function that runs diablo-ctl.
func ctlSite(t *testing.T, config map[string]string, extra string) (*Site, func(args ...string) (string, int)) {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true, Config: config})
	ownLoopback(s)
	ctlp := ctlPath(t, s)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\n"+
		"DIABLO_DAEMONS='diablo'\n"+
		"DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+s.Addr+"'\n"+
		"DIABLO_STOP_WAIT=15\n"+extra)
	t.Cleanup(func() { ctl(t, s, ctlp, conf, "stop") })
	return s, func(args ...string) (string, int) { return ctl(t, s, ctlp, conf, args...) }
}

// skipWithoutPreflight skips the test for an old diablo-ctl, one from before the checks: its
// source has no DIABLO_PREFLIGHT. A diablo-ctl with the checks that has lost its check action
// fails the test.
func skipWithoutPreflight(t *testing.T, s *Site, run func(args ...string) (string, int)) {
	t.Helper()
	b, err := os.ReadFile(ctlPath(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "DIABLO_PREFLIGHT") {
		t.Skip("diablo-ctl is older than the checks (no DIABLO_PREFLIGHT)")
	}
	if out, code := run("check"); code == 2 || strings.Contains(out, "usage:") {
		t.Fatalf("diablo-ctl has DIABLO_PREFLIGHT but no check action: exit %d\n%s", code, out)
	}
}

// TestDiabloCtlChecks: every check, with check and with start.
func TestDiabloCtlChecks(t *testing.T) {
	t.Run("nothing to complain about", func(t *testing.T) {
		s, run := ctlSite(t, nil, "")
		skipWithoutPreflight(t, s, run)
		out, code := run("check")
		wantCtl(t, out, code, 0, "check")
		if !strings.Contains(out, "checks passed") {
			t.Errorf("check: %q, want \"checks passed\"", out)
		}
	})

	t.Run("mounts", func(t *testing.T) {
		s, run := ctlSite(t, nil, "")
		skipWithoutPreflight(t, s, run)
		conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
		b, _ := os.ReadFile(conf)
		os.WriteFile(conf, append(b, []byte("DIABLO_MOUNTS='"+filepath.Join(s.Dir, "no-such-mount")+"'\n")...), 0o644)
		out, code := run("check")
		wantCtl(t, out, code, 1, "check with a missing mount")
		if !strings.Contains(out, "is not mounted") {
			t.Errorf("check: %q, want \"is not mounted\"", out)
		}
		out, code = run("start")
		wantCtl(t, out, code, 1, "start with a missing mount")
		if !strings.Contains(out, "a check failed") || testkit.Listening(s.Addr) {
			t.Errorf("start: %q (listening %v), want a refusal", out, testkit.Listening(s.Addr))
		}
		// the refusal says how to get past it
		if !strings.Contains(out, "-F start") || !strings.Contains(out, "DIABLO_PREFLIGHT=no") {
			t.Errorf("start: %q does not name -F and DIABLO_PREFLIGHT", out)
		}
		out, code = run("-F", "start")
		wantCtl(t, out, code, 0, "start -F")
		if !testkit.Listening(s.Addr) {
			t.Errorf("diablo does not listen after start -F\n%s", out)
		}
	})

	t.Run("preflight off", func(t *testing.T) {
		s, run := ctlSite(t, nil, "DIABLO_PREFLIGHT=no\nDIABLO_MOUNTS='/no/such/mount'\n")
		skipWithoutPreflight(t, s, run)
		if out, code := run("start"); code != 0 || !testkit.Listening(s.Addr) {
			t.Errorf("start with DIABLO_PREFLIGHT=no: exit %d\n%s", code, out)
		}
	})

	t.Run("history", func(t *testing.T) {
		// a missing history is diablo's to create: no failure, only a note when a snapshot exists
		s, run := ctlSite(t, nil, "")
		skipWithoutPreflight(t, s, run)
		os.Remove(filepath.Join(s.Dir, "dhistory"))
		out, code := run("check")
		wantCtl(t, out, code, 0, "check without a history file")
		if strings.Contains(out, "note:") {
			t.Errorf("check without a history file and without a snapshot: %q, want no note", out)
		}
		s.WriteFile(t, "dhistory.snp", "x")
		out, code = run("check")
		wantCtl(t, out, code, 0, "check with a snapshot only")
		if !strings.Contains(out, "note:") {
			t.Errorf("check with a snapshot only: %q, want a note", out)
		}
		out, code = run("start")
		wantCtl(t, out, code, 0, "start without a history file")
		if !testkit.Listening(s.Addr) {
			t.Errorf("diablo makes its own history: not listening\n%s", out)
		}
	})

	t.Run("history required", func(t *testing.T) {
		s, run := ctlSite(t, nil, "DIABLO_REQUIRE_HISTORY=yes\n")
		skipWithoutPreflight(t, s, run)
		os.Remove(filepath.Join(s.Dir, "dhistory"))
		out, code := run("check")
		wantCtl(t, out, code, 1, "check with DIABLO_REQUIRE_HISTORY and no history")
		if !strings.Contains(out, "history file") {
			t.Errorf("check: %q", out)
		}
		s.WriteFile(t, "dhistory", "x")
		out, code = run("check")
		wantCtl(t, out, code, 0, "check with the history file")
	})

	t.Run("active file", func(t *testing.T) {
		s, run := ctlSite(t, map[string]string{"active": "on"}, "DIABLO_ACTIVE_MAXAGE=1\n")
		skipWithoutPreflight(t, s, run)
		os.Remove(filepath.Join(s.Dir, "dactive.kp"))
		out, code := run("check")
		wantCtl(t, out, code, 1, "check with active on and no active file")
		if !strings.Contains(out, "active file") || !strings.Contains(out, "not found") {
			t.Errorf("check: %q", out)
		}
		if !strings.Contains(out, "create it") || !strings.Contains(out, "-F") {
			t.Errorf("check: %q does not say what to do about a missing active file", out)
		}
		s.WriteFile(t, "dactive.kp", "")
		out, code = run("check")
		wantCtl(t, out, code, 0, "check with a fresh active file")
		old := time.Now().Add(-3 * time.Hour)
		if err := os.Chtimes(filepath.Join(s.Dir, "dactive.kp"), old, old); err != nil {
			t.Fatal(err)
		}
		out, code = run("check")
		wantCtl(t, out, code, 1, "check with a stale active file")
		if !strings.Contains(out, "hours old") {
			t.Errorf("check: %q, want \"hours old\"", out)
		}
	})

	t.Run("active off", func(t *testing.T) {
		s, run := ctlSite(t, nil, "")
		skipWithoutPreflight(t, s, run)
		os.Remove(filepath.Join(s.Dir, "dactive.kp"))
		out, code := run("check")
		wantCtl(t, out, code, 0, "check with active off and no active file")
	})

	t.Run("unclean shutdown", func(t *testing.T) {
		s, run := ctlSite(t, nil, "DIABLO_MAX_DOWNTIME=60\n")
		skipWithoutPreflight(t, s, run)
		if err := os.MkdirAll(filepath.Join(s.Dir, "log"), 0o755); err != nil {
			t.Fatal(err)
		}
		s.WriteFile(t, "log/diablo.pid", "999999\n")
		s.WriteFile(t, "log/article.log", "x\n")
		out, code := run("check")
		wantCtl(t, out, code, 0, "check with a pid file and a fresh log")
		old := time.Now().Add(-3 * time.Hour)
		if err := os.Chtimes(filepath.Join(s.Dir, "log", "article.log"), old, old); err != nil {
			t.Fatal(err)
		}
		out, code = run("check")
		wantCtl(t, out, code, 1, "check with a pid file and an old log")
		if !strings.Contains(out, "unclean shutdown") {
			t.Errorf("check: %q", out)
		}
		out, code = run("start")
		wantCtl(t, out, code, 1, "start after an unclean shutdown")
		if testkit.Listening(s.Addr) {
			t.Error("diablo started after an unclean shutdown")
		}
		// D-727: the log was rotated and nothing has written a new one
		alog := filepath.Join(s.Dir, "log", "article.log")
		s.WriteFile(t, "log/article.log.1.gz.tmp", "x") // rot compresses, or was stopped: no copy yet
		for _, copyName := range []string{alog + ".0", alog + ".1.gz"} {
			if err := os.Rename(alog, copyName); err != nil {
				t.Fatal(err)
			}
			out, code = run("check")
			wantCtl(t, out, code, 1, "check with only "+copyName)
			if !strings.Contains(out, "unclean shutdown") {
				t.Errorf("check: %q", out)
			}
			out, code = run("start")
			wantCtl(t, out, code, 1, "start with only "+copyName)
			if testkit.Listening(s.Addr) {
				t.Error("diablo started after an unclean shutdown")
			}
			alog = copyName
		}
		// no log at all (path_artlog is NONE by default): say that nothing was checked
		if err := os.Remove(alog); err != nil {
			t.Fatal(err)
		}
		out, code = run("check")
		wantCtl(t, out, code, 0, "check without an activity log")
		if !strings.Contains(out, "not checked") {
			t.Errorf("check without an activity log: %q, want a note", out)
		}
		os.Remove(filepath.Join(s.Dir, "log", "diablo.pid"))
		out, code = run("check")
		wantCtl(t, out, code, 0, "check without the pid file")
		if strings.Contains(out, "not checked") {
			t.Errorf("check without the pid file: %q", out)
		}
	})
}

// TestDiabloCtlStopRemovesPid: dreaderd leaves its pid file when it exits; diablo-ctl stop
// takes it away, so that a pid file without a process means an unclean shutdown.
func TestDiabloCtlStopRemovesPid(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	ownLoopback(s)
	ctlp := ctlPath(t, s)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	host, port, _ := strings.Cut(s.Addr, ":")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\n"+
		"DIABLO_DAEMONS='dreaderd'\n"+
		"DREADERD_OPTS='-p "+PathHost+" -h "+PathHost+" -P ["+host+"]:"+port+"'\n"+
		"DIABLO_STOP_WAIT=15\n")
	t.Cleanup(func() { ctl(t, s, ctlp, conf, "stop") })
	pidFile := filepath.Join(s.Dir, "log", "dreaderd.pid")

	out, code := ctl(t, s, ctlp, conf, "start")
	wantCtl(t, out, code, 0, "start")
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("no pid file while dreaderd runs: %v", err)
	}
	out, code = ctl(t, s, ctlp, conf, "stop")
	wantCtl(t, out, code, 0, "stop")
	if _, err := os.Stat(pidFile); err == nil {
		t.Errorf("%s is still there after diablo-ctl stop", pidFile)
	}
}

// TestDiabloCtlDkpTrim: DIABLO_DKP_TRIM=yes trims the active file before a start, when no
// daemon of the site runs.
func TestDiabloCtlDkpTrim(t *testing.T) {
	s, run := ctlSite(t, nil, "DIABLO_DKP_TRIM=yes\n")
	skipWithoutPreflight(t, s, run)
	file := filepath.Join(s.Dir, "dactive.kp")
	s.Run(t, "dkp", "-w", file, "keep.this", "S==y")
	s.Run(t, "dkp", "-w", file, "drop.this", "S==y")
	s.Run(t, "dkp", "-w", "-x", file, "drop.this")
	if _, dead, _ := kpRecords(t, file, "drop.this"); len(dead) == 0 {
		t.Fatalf("no deleted record to trim in %s", file)
	}
	out, code := run("start")
	wantCtl(t, out, code, 0, "start with DIABLO_DKP_TRIM")
	if live, _, _ := kpRecords(t, file, "keep.this"); len(live) != 1 {
		t.Errorf("keep.this after the trim: %q, want one live record", live)
	}
	if live, dead, _ := kpRecords(t, file, "drop.this"); len(live) != 0 || len(dead) != 0 {
		t.Errorf("drop.this after the trim: live %q dead %q, want none", live, dead)
	}
	// with the daemon running the file is left alone
	s.Run(t, "dkp", "-w", file, "drop2.this", "S==y")
	s.Run(t, "dkp", "-w", "-x", file, "drop2.this")
	out, code = run("restart")
	wantCtl(t, out, code, 0, "restart")
	run("stop")
}

// TestInitWrappers: the files in samples/init are well formed and call diablo-ctl.
func TestInitWrappers(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	root := filepath.Join(s.Bin, "..", "samples", "init")
	if _, err := os.Stat(root); err != nil {
		t.Skip("no samples/init")
	}
	for _, f := range []string{"freebsd/diablo", "freebsd/dreaderd", "sysv/diablo", "sysv/dreaderd"} {
		p := filepath.Join(root, f)
		if out, err := exec.Command("/bin/sh", "-n", p).CombinedOutput(); err != nil {
			t.Errorf("sh -n %s: %v\n%s", f, err, out)
		}
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), "diablo-ctl") {
			t.Errorf("%s does not call diablo-ctl", f)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode()&0o111 == 0 {
			t.Errorf("%s is not executable", f)
		}
	}
	for _, f := range []string{"smf/diablo.xml", "smf/dreaderd.xml"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Services []struct {
				Name    string `xml:"name,attr"`
				Methods []struct {
					Name string `xml:"name,attr"`
					Exec string `xml:"exec,attr"`
				} `xml:"exec_method"`
			} `xml:"service"`
		}
		if err := xml.Unmarshal(b, &v); err != nil || len(v.Services) != 1 {
			t.Fatalf("%s: %v, %d services", f, err, len(v.Services))
		}
		var start, stop string
		for _, m := range v.Services[0].Methods {
			switch m.Name {
			case "start":
				start = m.Exec
			case "stop":
				stop = m.Exec
			}
		}
		name := strings.TrimSuffix(filepath.Base(f), ".xml")
		if !strings.HasSuffix(start, "diablo-ctl start "+name) || !strings.HasSuffix(stop, "diablo-ctl stop "+name) {
			t.Errorf("%s: start %q stop %q", f, start, stop)
		}
	}
	for _, f := range []string{"systemd/diablo.service", "systemd/dreaderd.service"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".service")
		for _, want := range []string{"ExecStart=/news/adm/diablo-ctl start " + name, "ExecStop=/news/adm/diablo-ctl stop " + name,
			"PIDFile=/news/log/" + name + ".pid", "Type=forking"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s: no %q", f, want)
			}
		}
	}
}

// runInit runs an init script and returns its output and exit status. A start leaves the daemon
// with the script's output pipe open, as in ctl(): without WaitDelay the run waits for the daemon
// to exit, which hung TestInitSysV (seen under ASan, where the daemon starts more slowly).
func runInit(t *testing.T, cmd *exec.Cmd) (string, int) {
	t.Helper()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 3 * time.Second
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatal(err)
	}
	return out.String(), code
}

// TestFeederPortTakenLogged (D-528): diablo detaches before it opens its port, so when that
// fails the reason must be in the log. Input: a listening socket on the site's port, then
// "diablo server" without -d. Expected: "not started: bind: <address>: Address already in use"
// in the general log. Before, nothing was logged and diablo was just not there.
func TestFeederPortTakenLogged(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"path_generallog": "%s/general.log"}})
	ownLoopback(s)
	host, _, _ := net.SplitHostPort(s.Addr)
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0")) // held until the end of the test
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s.Addr = l.Addr().String()
	cmd := exec.Command(filepath.Join(s.Bin, "diablo"), "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
	cmd.Env = append(os.Environ(), s.Env...)
	if out, code := runInit(t, cmd); code != 0 {
		t.Fatalf("diablo: exit %d before it detached\n%s", code, out)
	}
	want := "not started: bind: " + s.Addr + ": Address " // "already in use", with musl "in use"
	testkit.WaitFor(t, 5*time.Second, "the reason in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
}

// TestInitSysV: the SysV script of samples/init starts, checks and stops diablo through
// diablo-ctl, with DIABLO_CTL and DIABLO_CTL_OPTS from /etc/default/diablo replaced by the
// environment.
func TestInitSysV(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	ownLoopback(s)
	script := filepath.Join(s.Bin, "..", "samples", "init", "sysv", "diablo")
	if _, err := os.Stat(script); err != nil {
		t.Skip("no samples/init/sysv")
	}
	ctlp := ctlPath(t, s)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\nDIABLO_DAEMONS='diablo'\n"+
		"DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+s.Addr+"'\nDIABLO_STOP_WAIT=15\n")
	if os.Geteuid() == 0 {
		giveToNews(t, s) // the daemon changes to news and has to write there
	}
	t.Cleanup(func() { ctl(t, s, ctlp, conf, "stop") })
	run := func(arg string) (string, int) {
		cmd := exec.Command("/bin/sh", script, arg)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "DIABLO_CTL="+ctlp, "DIABLO_CTL_OPTS=-C "+filepath.Join(s.Dir, "diablo.config")+" -f "+conf)
		return runInit(t, cmd)
	}
	// /etc/default/diablo would override DIABLO_CTL; a host that has one is not tested
	if _, err := os.Stat("/etc/default/diablo"); err == nil {
		t.Skip("/etc/default/diablo exists")
	}
	if out, code := run("status"); code != 3 {
		t.Fatalf("status before start: exit %d, want 3\n%s", code, out)
	}
	if out, code := run("start"); code != 0 || !testkit.Listening(s.Addr) {
		t.Fatalf("start: exit %d, listening %v\n%s", code, testkit.Listening(s.Addr), out)
	}
	if out, code := run("status"); code != 0 {
		t.Errorf("status: exit %d\n%s", code, out)
	}
	if out, code := run("check"); code != 0 {
		t.Errorf("check: exit %d\n%s", code, out)
	}
	if out, code := run("restart"); code != 0 || !testkit.Listening(s.Addr) {
		t.Errorf("restart: exit %d, listening %v\n%s", code, testkit.Listening(s.Addr), out)
	}
	if out, code := run("stop"); code != 0 || testkit.Listening(s.Addr) {
		t.Errorf("stop: exit %d, listening %v\n%s", code, testkit.Listening(s.Addr), out)
	}
	if out, code := run("bogus"); code != 2 {
		t.Errorf("an unknown action: exit %d, want 2\n%s", code, out)
	}
}

// TestInitRcdFreeBSD: the rc.d script runs with rc.subr (FreeBSD only) against its own site.
func TestInitRcdFreeBSD(t *testing.T) {
	if runtime.GOOS != "freebsd" {
		t.Skip("FreeBSD only (NetBSD has an rc.subr of its own)")
	}
	if _, err := os.Stat("/etc/rc.subr"); err != nil {
		t.Skip("no /etc/rc.subr")
	}
	s := NewSite(t, SiteOptions{NoStart: true})
	script := filepath.Join(s.Bin, "..", "samples", "init", "freebsd", "diablo")
	if _, err := os.Stat(script); err != nil {
		t.Skip("no samples/init/freebsd")
	}
	ctlp := ctlPath(t, s)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\nDIABLO_DAEMONS='diablo'\n"+
		"DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+s.Addr+"'\nDIABLO_STOP_WAIT=15\n")
	if os.Geteuid() == 0 {
		giveToNews(t, s) // the daemon changes to news and has to write there
	}
	t.Cleanup(func() { ctl(t, s, ctlp, conf, "stop") })
	run := func(arg string) (string, int) {
		cmd := exec.Command("/bin/sh", script, arg)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "diablo_ctl="+ctlp,
			"diablo_flags=-C "+filepath.Join(s.Dir, "diablo.config")+" -f "+conf)
		return runInit(t, cmd)
	}
	if out, code := run("onestatus"); code == 0 {
		t.Fatalf("onestatus before start: exit 0\n%s", out)
	}
	if out, code := run("onestart"); code != 0 || !testkit.Listening(s.Addr) {
		t.Fatalf("onestart: exit %d, listening %v\n%s", code, testkit.Listening(s.Addr), out)
	}
	if out, code := run("onestatus"); code != 0 {
		t.Errorf("onestatus: exit %d\n%s", code, out)
	}
	if out, code := run("check"); code != 0 {
		t.Errorf("check: exit %d\n%s", code, out)
	}
	if out, code := run("onestop"); code != 0 || testkit.Listening(s.Addr) {
		t.Errorf("onestop: exit %d, listening %v\n%s", code, testkit.Listening(s.Addr), out)
	}
}

// admScript runs samples/adm/name in the site (DIABLO_BIN, the site's config) and returns its
// output and exit status, or skips the test when the script is not there.
func admScript(t *testing.T, s *Site, name string, args ...string) (string, int) {
	t.Helper()
	p := filepath.Join(s.Bin, "..", "samples", "adm", name)
	if _, err := os.Stat(p); err != nil {
		t.Skipf("no samples/adm/%s", name)
	}
	cmd := exec.Command("/bin/sh", append([]string{p}, args...)...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), s.Env...), "DIABLO_BIN="+s.Bin)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// TestAdmDumphist: dumphist keeps the newest copy of the history as dhistory.snp and the one
// before as dhistory.old.
func TestAdmDumphist(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := filepath.Join(s.Dir, "dhistory")
	s.WriteFile(t, "dhistory", "first")
	if out, code := admScript(t, s, "dumphist"); code != 0 {
		t.Fatalf("dumphist: exit %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(hist + ".snp"); string(b) != "first" {
		t.Fatalf("dhistory.snp: %q, want the history", b)
	}
	s.WriteFile(t, "dhistory", "second")
	if out, code := admScript(t, s, "dumphist"); code != 0 {
		t.Fatalf("second dumphist: exit %d\n%s", code, out)
	}
	snp, _ := os.ReadFile(hist + ".snp")
	old, _ := os.ReadFile(hist + ".old")
	if string(snp) != "second" || string(old) != "first" {
		t.Errorf("dhistory.snp %q, dhistory.old %q; want second and first", snp, old)
	}
	if left, _ := filepath.Glob(hist + ".tmp.*"); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	// .old is the snapshot before, not a link to the newest one: a third run moves both on
	s.WriteFile(t, "dhistory", "third")
	if out, code := admScript(t, s, "dumphist"); code != 0 {
		t.Fatalf("third dumphist: exit %d\n%s", code, out)
	}
	snp, _ = os.ReadFile(hist + ".snp")
	old, _ = os.ReadFile(hist + ".old")
	if string(snp) != "third" || string(old) != "second" {
		t.Errorf("dhistory.snp %q, dhistory.old %q; want third and second", snp, old)
	}
	os.Remove(hist)
	if out, code := admScript(t, s, "dumphist"); code == 0 {
		t.Errorf("dumphist without a history file: exit 0\n%s", out)
	}
}

// TestAdmDumphistDeadHistory (D-728): a copy of a history that dhisexpire has marked dead is not
// kept as the snapshot: diablo would refuse it when it is restored.
func TestAdmDumphistDeadHistory(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := filepath.Join(s.Dir, "dhistory")
	for _, content := range []string{"first", "second"} {
		s.WriteFile(t, "dhistory", content)
		if out, code := admScript(t, s, "dumphist"); code != 0 {
			t.Fatalf("dumphist: exit %d\n%s", code, out)
		}
	}
	// HDEADMAGIC in the byte order of this machine, as dhisexpire writes it
	s.WriteFile(t, "dhistory", string(binary.NativeEndian.AppendUint32(nil, 0xDEADF5E6))+"a history")
	out, code := admScript(t, s, "dumphist")
	if code == 0 || !strings.Contains(out, "is marked dead, no snapshot taken") {
		t.Errorf("dumphist of a dead history: exit %d\n%s", code, out)
	}
	// od cannot read the copy: not known to be alive
	s.WriteFile(t, "dhistory", "third")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "od"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.Env = append(s.Env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, code = admScript(t, s, "dumphist")
	if code != 1 || !strings.Contains(out, "cannot read") {
		t.Errorf("dumphist with a failing od: exit %d, want 1\n%s", code, out)
	}
	for name, want := range map[string]string{".snp": "second", ".old": "first"} {
		if b, _ := os.ReadFile(hist + name); string(b) != want {
			t.Errorf("dhistory%s %q, want %q", name, b, want)
		}
	}
	if left, _ := filepath.Glob(hist + ".tmp.*"); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// TestAdmDumphistInterrupted: a dumphist that is interrupted while it copies the history leaves
// dhistory.snp and dhistory.old as they were, and no temporary file. The copy is made slow by a
// cp on PATH that writes the start of the history and then waits. The test signals the script
// and then stops that cp, so the script gets the signal while it waits for its copy.
func TestAdmDumphistInterrupted(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := filepath.Join(s.Dir, "dhistory")
			s.WriteFile(t, "dhistory", "first")
			if out, code := admScript(t, s, "dumphist"); code != 0 {
				t.Fatalf("dumphist: exit %d\n%s", code, out)
			}
			s.WriteFile(t, "dhistory", "second")
			if out, code := admScript(t, s, "dumphist"); code != 0 {
				t.Fatalf("second dumphist: exit %d\n%s", code, out)
			}

			s.WriteFile(t, "dhistory", "third")
			bin := t.TempDir()
			ready := filepath.Join(bin, "ready")
			realCp, err := exec.LookPath("cp")
			if err != nil {
				t.Fatal(err)
			}
			// the slow cp writes the pids of the script (its parent) and of itself, which then
			// becomes sleep
			slowCp := "#!/bin/sh\n" +
				"case \"$2\" in *dhistory) head -c 3 \"$2\" > \"$3\"; echo $PPID $$ > '" + ready + "'; exec sleep 60;; esac\n" +
				"exec '" + realCp + "' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "cp"), []byte(slowCp), 0o755); err != nil {
				t.Fatal(err)
			}

			p := filepath.Join(s.Bin, "..", "samples", "adm", "dumphist")
			cmd := exec.Command("/bin/sh", p)
			cmd.Dir = t.TempDir()
			cmd.Env = append(append(os.Environ(), s.Env...), "DIABLO_BIN="+s.Bin, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			var cpPid int
			t.Cleanup(func() {
				if cpPid > 0 {
					_ = syscall.Kill(cpPid, syscall.SIGKILL)
				}
			})

			var shPid int
			deadline := time.Now().Add(testkit.Deadline())
			for {
				if b, err := os.ReadFile(ready); err == nil {
					if f := strings.Fields(string(b)); len(f) == 2 {
						shPid, _ = strconv.Atoi(f[0])
						cpPid, _ = strconv.Atoi(f[1])
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("dumphist did not reach the copy")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := syscall.Kill(shPid, sig); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(cpPid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				var ee *exec.ExitError
				if err != nil && !errors.As(err, &ee) {
					t.Fatal(err)
				}
				if err == nil {
					t.Errorf("interrupted dumphist: exit 0")
				}
			case <-time.After(testkit.Deadline()):
				t.Fatal("dumphist did not end after the signal")
			}

			if b, _ := os.ReadFile(hist + ".snp"); string(b) != "second" {
				t.Errorf("dhistory.snp %q after an interrupted copy, want the previous snapshot \"second\"", b)
			}
			if b, _ := os.ReadFile(hist + ".old"); string(b) != "first" {
				t.Errorf("dhistory.old %q after an interrupted copy, want \"first\"", b)
			}
			if left, _ := filepath.Glob(hist + ".tmp.*"); len(left) != 0 {
				t.Errorf("temporary files left: %v", left)
			}
		})
	}
}

// TestAdmHistbackup: histbackup asks a running diablo for the snapshot (path_dumphist), does
// nothing without one, and says so when path_dumphist is not set.
func TestAdmHistbackup(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	out, code := admScript(t, s, "histbackup")
	if code != 0 || !strings.Contains(out, "diablo is not running") {
		t.Errorf("histbackup without diablo: exit %d\n%s", code, out)
	}
	dump := filepath.Join(s.Bin, "..", "samples", "adm", "dumphist")
	s2 := NewSite(t, SiteOptions{Config: map[string]string{"path_dumphist": dump}})
	s2.WriteFile(t, "dhistory", "a history") // diablo makes its own file with the first article
	if out, code := admScript(t, s2, "histbackup"); code != 0 {
		t.Fatalf("histbackup with path_dumphist: exit %d\n%s", code, out)
	}
	testkit.WaitFor(t, testkit.Deadline(), "dhistory.snp", func() bool {
		_, err := os.Stat(filepath.Join(s2.Dir, "dhistory.snp"))
		return err == nil
	})
	s3 := NewSite(t, SiteOptions{})
	out, code = admScript(t, s3, "histbackup")
	if code != 1 || !strings.Contains(out, "path_dumphist") {
		t.Errorf("histbackup without path_dumphist: exit %d, want 1 and a hint\n%s", code, out)
	}
}

// TestAdmHistbackupLongPath: a path_dumphist longer than 127 bytes runs as configured.  diablo
// expanded the path_* settings into 128-byte buffers and cut them to fit, so the command it ran
// named a different file and no snapshot appeared.  The script is reached through symlinks in a
// deep directory (adm for the script, dbin beside it for the binaries it looks for), padded so
// the path is 180 bytes: past the old cut, and the config line stays under its 255 limit.
func TestAdmHistbackupLongPath(t *testing.T) {
	const want = 180
	b := bin(t)
	base := t.TempDir()
	pad := want - len(base) - len("/adm/dumphist") - 2 // two more separators
	if pad < 20 {
		t.Skipf("temporary directory %s is too long to build a %d-byte path", base, want)
	}
	long := filepath.Join(base, strings.Repeat("d", pad/2), strings.Repeat("e", pad-pad/2))
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"adm":  filepath.Join(b, "..", "samples", "adm"),
		"dbin": b,
	} {
		if err := os.Symlink(target, filepath.Join(long, name)); err != nil {
			t.Fatal(err)
		}
	}
	dump := filepath.Join(long, "adm", "dumphist")
	if len(dump) != want {
		t.Fatalf("path_dumphist is %d bytes, want %d", len(dump), want)
	}
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_dumphist": dump}})
	s.WriteFile(t, "dhistory", "a history")
	if out, code := admScript(t, s, "histbackup"); code != 0 {
		t.Fatalf("histbackup with a %d-byte path_dumphist: exit %d\n%s", len(dump), code, out)
	}
	testkit.WaitFor(t, testkit.Deadline(), "dhistory.snp", func() bool {
		_, err := os.Stat(filepath.Join(s.Dir, "dhistory.snp"))
		return err == nil
	})
}

// TestAdmActsync: usage, and nothing to do on a host that is one of the active file servers.
func TestAdmActsync(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	if out, code := admScript(t, s, "actsync"); code != 2 || !strings.Contains(out, "usage:") {
		t.Errorf("actsync without a server: exit %d\n%s", code, out)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Skip(err)
	}
	if out, code := admScript(t, s, "actsync", ","); code != 2 || !strings.Contains(out, "usage:") {
		t.Errorf("actsync with an empty server list: exit %d\n%s", code, out)
	}
	out, code := admScript(t, s, "actsync", "master.example.invalid,"+host)
	if code != 0 || !strings.Contains(out, "nothing to do") {
		t.Errorf("actsync on one of the servers: exit %d\n%s", code, out)
	}
}

// fakeBin returns a directory that has a symlink for every program of the site's dbin, except
// the ones in repl, which are written as the shell scripts given.
func fakeBin(t *testing.T, s *Site, repl map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	ents, err := os.ReadDir(s.Bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if _, ok := repl[e.Name()]; ok {
			continue
		}
		if err := os.Symlink(filepath.Join(s.Bin, e.Name()), filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range repl {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestDiabloCtlConfigErrors (D-140, D-141): a wrong DIABLO_DAEMONS entry or a non-numeric wait or
// age is refused up front, instead of aborting half way or turning a timeout into an endless wait.
func TestDiabloCtlConfigErrors(t *testing.T) {
	for _, c := range []struct{ name, extra, want string }{
		{"unknown daemon", "DIABLO_DAEMONS='diablo foo'\n", "unknown daemon"},
		{"start wait", "DIABLO_START_WAIT=soon\n", "DIABLO_START_WAIT must be a number"},
		{"stop wait", "DIABLO_STOP_WAIT=1x\n", "DIABLO_STOP_WAIT must be a number"},
		{"active age", "DIABLO_ACTIVE_MAXAGE=-1\n", "DIABLO_ACTIVE_MAXAGE must be a number"},
		{"downtime", "DIABLO_MAX_DOWNTIME='1 2'\n", "DIABLO_MAX_DOWNTIME must be a number"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, run := ctlSite(t, nil, c.extra)
			out, code := run("start")
			wantCtl(t, out, code, 1, "start with "+c.name)
			if !strings.Contains(out, c.want) || testkit.Listening(s.Addr) {
				t.Errorf("start: %q (listening %v), want %q and no daemon", out, testkit.Listening(s.Addr), c.want)
			}
		})
	}
}

// TestDiabloCtlOptionsNotGlobbed (D-146): the option strings are split into words but a "*" in one is
// not expanded to the file names of path_home, where diablo-ctl starts the daemon.
func TestDiabloCtlOptionsNotGlobbed(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	args := filepath.Join(t.TempDir(), "args")
	bin := fakeBin(t, s, map[string]string{"diablo": "for a; do echo \"$a\"; done > '" + args + "'\n"})
	for _, n := range []string{"aaa", "bbb"} { // what an expanded "*" would become
		s.WriteFile(t, n, "")
	}
	ctlp := ctlPath(t, s)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+bin+"'\nDIABLO_DAEMONS='diablo'\n"+
		"DIABLO_OPTS='-p * -x'\nDIABLO_PS_PAD=0\nDIABLO_PREFLIGHT=no\nDIABLO_START_WAIT=1\n")
	ctl(t, s, ctlp, conf, "start") // the fake diablo does not stay: this ends with "did not start"
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatalf("the fake diablo was not started: %v", err)
	}
	if want := "-p\n*\n-x\nserver\n"; string(got) != want {
		t.Errorf("arguments of diablo %q, want %q", got, want)
	}
}

// TestDiabloCtlHomeConfBin (D-139): a <path_home>/diablo-ctl.conf that is loaded by itself and names
// other binaries makes the site's paths come from those binaries, not a mix; and binaries that
// are not there are an error.
func TestDiabloCtlHomeConfBin(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	ctlp := ctlPath(t, s)
	run := func() (string, int) {
		cmd := exec.Command("/bin/sh", ctlp, "-C", filepath.Join(s.Dir, "diablo.config"), "status", "diablo")
		cmd.Dir = t.TempDir()
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "DIABLO_BIN=") {
				cmd.Env = append(cmd.Env, e)
			}
		}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), code
	}
	calls := filepath.Join(t.TempDir(), "calls")
	alt := fakeBin(t, s, map[string]string{"dpath": "echo \"$@\" >> '" + calls + "'\nexec '" + filepath.Join(s.Bin, "dpath") + "' \"$@\"\n"})
	s.WriteFile(t, "diablo-ctl.conf", "DIABLO_BIN='"+alt+"'\n")
	if out, code := run(); code != 3 {
		t.Fatalf("status of a stopped diablo: exit %d, want 3\n%s", code, out)
	}
	b, _ := os.ReadFile(calls)
	if !strings.Contains(string(b), "home") || !strings.Contains(string(b), "log") {
		t.Errorf("the paths were not asked of the binaries that diablo-ctl.conf names; their dpath got %q", b)
	}
	s.WriteFile(t, "diablo-ctl.conf", "DIABLO_BIN='"+filepath.Join(t.TempDir(), "nothing")+"'\n")
	if out, code := run(); code != 1 || !strings.Contains(out, "no diablo binaries") {
		t.Errorf("DIABLO_BIN without binaries: exit %d, want 1 and a message\n%s", code, out)
	}
}

// TestAdmHistbackupDicmdFails: when dicmd itself fails, histbackup fails too (cron sees it).
func TestAdmHistbackupDicmdFails(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	p := filepath.Join(s.Bin, "..", "samples", "adm", "histbackup")
	if _, err := os.Stat(p); err != nil {
		t.Skip("no samples/adm/histbackup")
	}
	for _, c := range [][2]string{
		{"echo 'dicmd: broken'; exit 1", "dicmd dumphist failed"},
		{"echo '400 dumphist is already running'", "already running"}, // D-703
	} {
		bin := fakeBin(t, s, map[string]string{"dicmd": "case $1 in status) exit 0;; *) " + c[0] + ";; esac\n"})
		cmd := exec.Command("/bin/sh", p)
		cmd.Dir = t.TempDir()
		cmd.Env = append(append(os.Environ(), s.Env...), "DIABLO_BIN="+bin)
		out, err := cmd.CombinedOutput()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 1 || !strings.Contains(string(out), c[1]) {
			t.Errorf("histbackup with a dicmd that does %q: %v\n%s", c[0], err, out)
		}
	}
}

// TestDiabloCtlStopWithBadSettings: a wrong setting must not keep diablo-ctl from stopping or
// showing the state of a site (start, restart and check refuse, see TestDiabloCtlConfigErrors):
// stop and status warn, use the default, and skip an unknown daemon.
func TestDiabloCtlStopWithBadSettings(t *testing.T) {
	for _, c := range []struct{ name, extra, want string }{
		{"start wait", "DIABLO_START_WAIT=soon\n", "DIABLO_START_WAIT must be a number"},
		{"stop wait", "DIABLO_STOP_WAIT=1x\n", "DIABLO_STOP_WAIT must be a number"},
		{"open files", "DIABLO_NOFILE=abc\n", "DIABLO_NOFILE must be a number"},
		{"unknown daemon", "DIABLO_DAEMONS='diablo foo'\n", "unknown daemon"},
		{"status area", "DIABLO_PS_PAD=wide\n", "DIABLO_PS_PAD must be a number"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, run := ctlSite(t, nil, c.extra)
			out, code := run("start")
			wantCtl(t, out, code, 1, "start with "+c.name)
			if testkit.Listening(s.Addr) {
				t.Fatalf("start with a wrong %s started diablo", c.name)
			}
			out, code = run("status")
			wantCtl(t, out, code, 3, "status with "+c.name) // diablo is not running
			if !strings.Contains(out, "warning: "+c.want) {
				t.Errorf("status: %q, want a warning with %q", out, c.want)
			}
			out, code = run("stop")
			wantCtl(t, out, code, 0, "stop with "+c.name)
		})
	}
	// and a running site is stopped although the file is wrong
	s, run := ctlSite(t, nil, "")
	out, code := run("start")
	wantCtl(t, out, code, 0, "start")
	if !testkit.Listening(s.Addr) {
		t.Fatalf("diablo does not listen after start\n%s", out)
	}
	s.WriteFile(t, "diablo-ctl.test.conf", mustRead(t, filepath.Join(s.Dir, "diablo-ctl.test.conf"))+"DIABLO_STOP_WAIT=forever\n")
	out, code = run("stop")
	wantCtl(t, out, code, 0, "stop with a wrong DIABLO_STOP_WAIT")
	if testkit.Listening(s.Addr) {
		t.Errorf("diablo still listens after stop\n%s", out)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDiabloCtlActiveFileDetails: DIABLO_ACTIVE_MAXAGE=08 is a decimal 8 (the shell reads 08 as a bad
// octal number), and diablo.config says "Active ON" in any letter case, as the daemon accepts it.
func TestDiabloCtlActiveFileDetails(t *testing.T) {
	t.Run("leading zeros", func(t *testing.T) {
		s, run := ctlSite(t, map[string]string{"active": "on"}, "DIABLO_ACTIVE_MAXAGE=08\n")
		skipWithoutPreflight(t, s, run)
		s.WriteFile(t, "dactive.kp", "")
		out, code := run("check")
		wantCtl(t, out, code, 0, "check with DIABLO_ACTIVE_MAXAGE=08")
		old := time.Now().Add(-10 * time.Hour)
		if err := os.Chtimes(filepath.Join(s.Dir, "dactive.kp"), old, old); err != nil {
			t.Fatal(err)
		}
		out, code = run("check")
		wantCtl(t, out, code, 1, "check with a 10 hour old active file and a limit of 08")
		if !strings.Contains(out, "more than 8 hours old") {
			t.Errorf("check: %q, want \"more than 8 hours old\"", out)
		}
	})
	for _, c := range []struct {
		name string
		conf map[string]string
		add  string // appended to diablo.config after the generated "active off"
	}{
		{"value in capitals", map[string]string{"active": "ON"}, ""},
		{"directive in capitals", nil, "Active\tOn\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, run := ctlSite(t, c.conf, "")
			skipWithoutPreflight(t, s, run)
			if c.add != "" {
				f, err := os.OpenFile(filepath.Join(s.Dir, "diablo.config"), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				f.WriteString(c.add)
				f.Close()
			}
			os.Remove(filepath.Join(s.Dir, "dactive.kp"))
			out, code := run("check")
			wantCtl(t, out, code, 1, "check with "+c.name+" and no active file")
			if !strings.Contains(out, "active file") || !strings.Contains(out, "not found") {
				t.Errorf("check: %q", out)
			}
		})
	}
}

// appendConfig adds lines to the site's diablo.config (after the generated "active off").
func appendConfig(t *testing.T, s *Site, lines string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(s.Dir, "diablo.config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(lines); err != nil {
		t.Fatal(err)
	}
}

// TestDiabloCtlActiveFileReading: the "active" line is read as diablo reads it: a comment after the
// value and a CR at the end of the line are not part of it; and a dpath that cannot say where the
// active file is makes check fail instead of skipping the check.
func TestDiabloCtlActiveFileReading(t *testing.T) {
	for _, c := range []struct{ name, add, want string }{
		{"comment", "active\ton#note\n", "not found"},
		{"comment with a space", "active on # the active file\n", "not found"},
		{"CR LF", "active\ton\r\n", "not found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, run := ctlSite(t, nil, "")
			skipWithoutPreflight(t, s, run)
			appendConfig(t, s, c.add)
			os.Remove(filepath.Join(s.Dir, "dactive.kp"))
			out, code := run("check")
			wantCtl(t, out, code, 1, "check with "+c.name)
			if !strings.Contains(out, c.want) {
				t.Errorf("check: %q, want %q", out, c.want)
			}
		})
	}
	t.Run("dpath fails", func(t *testing.T) {
		alt := fakeBin(t, &Site{Bin: bin(t)}, map[string]string{"dpath": "[ \"$1\" = server_dactive ] && exit 1\nexec '" + filepath.Join(bin(t), "dpath") + "' \"$@\"\n"})
		s, run := ctlSite(t, map[string]string{"active": "on"}, "DIABLO_BIN='"+alt+"'\n")
		skipWithoutPreflight(t, s, run)
		out, code := run("check")
		wantCtl(t, out, code, 1, "check with a dpath that cannot name the active file")
		if !strings.Contains(out, "cannot find out the path of the active file") {
			t.Errorf("check: %q", out)
		}
	})
}

// TestDiabloCtlNumbers: a number of 10 digits or more is refused (it wraps or aborts the shell
// arithmetic, or makes a wait that never ends), DIABLO_PS_PAD takes part in the check and its zeros
// do not leave a bare "-s" for the daemon, and restart refuses a wrong setting like start.
func TestDiabloCtlNumbers(t *testing.T) {
	t.Run("too many digits", func(t *testing.T) {
		s, run := ctlSite(t, nil, "DIABLO_STOP_WAIT=99999999999999999999\n")
		out, code := run("start")
		wantCtl(t, out, code, 1, "start with a huge wait")
		if !strings.Contains(out, "too large") || testkit.Listening(s.Addr) {
			t.Errorf("start: %q (listening %v), want \"too large\" and no daemon", out, testkit.Listening(s.Addr))
		}
		out, code = run("stop")
		wantCtl(t, out, code, 0, "stop with a huge wait")
	})
	t.Run("restart refuses", func(t *testing.T) {
		s, run := ctlSite(t, nil, "DIABLO_START_WAIT=soon\n")
		out, code := run("restart")
		wantCtl(t, out, code, 1, "restart with a wrong wait")
		if !strings.Contains(out, "DIABLO_START_WAIT must be a number") || testkit.Listening(s.Addr) {
			t.Errorf("restart: %q (listening %v)", out, testkit.Listening(s.Addr))
		}
	})
	t.Run("status area zeros", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		args := filepath.Join(t.TempDir(), "args")
		bin := fakeBin(t, s, map[string]string{"diablo": "for a; do echo \"$a\"; done > '" + args + "'\n"})
		ctlp := ctlPath(t, s)
		conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
		s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+bin+"'\nDIABLO_DAEMONS='diablo'\n"+
			"DIABLO_OPTS='-p x'\nDIABLO_PS_PAD=00\nDIABLO_PREFLIGHT=no\nDIABLO_START_WAIT=1\n")
		ctl(t, s, ctlp, conf, "start")
		got, err := os.ReadFile(args)
		if err != nil {
			t.Fatalf("the fake diablo was not started: %v", err)
		}
		if want := "-p\nx\nserver\n"; string(got) != want {
			t.Errorf("arguments of diablo %q, want %q (no bare -s)", got, want)
		}
	})
}

// TestDiabloCtlNoKnownDaemon: when DIABLO_DAEMONS has no valid entry at all (a typo, "all"), stop
// and status look at both daemons instead of doing nothing and reporting success.
func TestDiabloCtlNoKnownDaemon(t *testing.T) {
	s, run := ctlSite(t, nil, "")
	out, code := run("start")
	wantCtl(t, out, code, 0, "start")
	if !testkit.Listening(s.Addr) {
		t.Fatalf("diablo does not listen after start\n%s", out)
	}
	s.WriteFile(t, "diablo-ctl.test.conf", mustRead(t, filepath.Join(s.Dir, "diablo-ctl.test.conf"))+"DIABLO_DAEMONS='all'\n")
	out, code = run("status")
	if code == 0 && !strings.Contains(out, "dreaderd") {
		t.Errorf("status with no valid daemon in the list: exit 0 and no word on dreaderd\n%s", out)
	}
	if !strings.Contains(out, "no daemon left in DIABLO_DAEMONS") {
		t.Errorf("status: %q, want a warning", out)
	}
	out, code = run("stop")
	wantCtl(t, out, code, 0, "stop with no valid daemon in the list")
	if testkit.Listening(s.Addr) {
		t.Errorf("diablo still listens: stop did nothing\n%s", out)
	}
	if out, code := run("start"); code != 1 || !strings.Contains(out, "unknown daemon") {
		t.Errorf("start with no valid daemon: exit %d, %q", code, out)
	}
}
