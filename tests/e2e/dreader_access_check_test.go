package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dreaderd -t reads dreader.access as a start does and starts nothing, and diablo-ctl uses it
// before a start and a restart (D-535).

// siteFiles returns the files in the home directory, the log directory and the run directory of s.
func siteFiles(t *testing.T, s *Site) map[string]os.FileInfo {
	t.Helper()
	files := map[string]os.FileInfo{}
	for _, dir := range []string{"", "log", "run"} {
		entries, err := os.ReadDir(filepath.Join(s.Dir, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			fi, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			files[filepath.Join(dir, e.Name())] = fi
		}
	}
	return files
}

// TestAccessCheckOption (D-535): dreaderd -t, while the dreaderd of the site runs, says whether a
// start would take dreader.access: the status, the error lines of a start, one line with the
// result. It logs nothing, starts no log program, and leaves the port, the access cache, the pid
// file and the status file of the running dreaderd alone. The checked files are in a directory
// that only the diablo.config of -C names, so what changes in the site is not the work of the
// running dreaderd.
func TestAccessCheckOption(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1"})
	wantVserverGreeting(t, s, "200 ", "greeting before the checks")
	lib := t.TempDir()
	access := filepath.Join(lib, "dreader.access")
	config := filepath.Join(lib, "diablo.config")
	started := filepath.Join(lib, "started")
	prog := pgpvScript(t, lib, "logprog", ": > '"+started+"'\nexec cat > /dev/null")
	if err := os.WriteFile(config, []byte(s.ReadFile(t, "diablo.config")+
		"path_lib\t"+lib+"\npath_generallog\t|"+prog+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := siteFiles(t, s)

	refused := "dreaderd: Errors in dreader.access file - dreaderd would not start\n"
	for _, c := range []struct {
		name, access string // no file when access is empty
		args         []string
		code         int
		want         string
	}{
		{"good", DefaultReaderAccess, nil, 0, "dreaderd: a start would accept " + access + "\n"},
		{"bad", DefaultReaderAccess + "acess 192.0.2.1 rp\n", nil, 1,
			"dreaderd: dreader.access: Invalid access definition : acess in line 13\n" + refused},
		{"long_host_name", DefaultReaderAccess, []string{"-h", strings.Repeat("a", 300)}, 1,
			"dreaderd: diablo.config: value of readerhostname (or hostname, dreaderd -h) is too long (at most 255 characters)\n" + refused},
		{"no_access_line", accessRulesHead, nil, 1, "dreaderd: dreader.access: no access line, and no vserverdef " +
			"with an interface and an accessfile: no client could connect\n" + refused}, // D-567
		{"accessfile_only", vserverAccessDefs("    accessfile %s/access.own\n"), nil, 0, "dreaderd: a start would accept " + access + "\n"},
		{"missing", "", nil, 1, "dreaderd: Unable to open " + access + " (No such file or directory)\n"},
	} {
		os.Remove(access)
		if c.access != "" {
			if err := os.WriteFile(access, []byte(c.access), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(filepath.Join(s.Bin, "dreaderd"),
			append([]string{"-t", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "-C", config}, c.args...)...)
		cmd.Env = append(os.Environ(), s.Env...)
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != c.code || string(out) != c.want {
			t.Errorf("%s: dreaderd -t: exit status %d and %q, want %d and %q", c.name, code, out, c.code, c.want)
		}
	}

	if _, err := os.Stat(started); !os.IsNotExist(err) {
		t.Errorf("dreaderd -t started the log program (%v)", err)
	}
	after := siteFiles(t, s)
	for name := range after {
		if before[name] == nil {
			t.Errorf("%s is new after the checks", name)
		}
	}
	for name, fi := range before {
		if after[name] == nil || !os.SameFile(fi, after[name]) {
			t.Errorf("%s is gone or another file after the checks", name)
		} else if strings.HasPrefix(name, "cache.") && !fi.ModTime().Equal(after[name].ModTime()) {
			t.Errorf("%s was written during the checks", name)
		}
	}
	wantVserverGreeting(t, s, "200 ", "greeting after the checks")
}

// TestAccessCheckNotLogged (D-535): dreaderd -t logs nothing about dreader.access, also when a
// message about diablo.config itself (the old setting path_dnntpspool) has opened the general log
// before: a file, or syslog, where the log then stayed (a preloaded syslog() writes to a file).
func TestAccessCheckNotLogged(t *testing.T) {
	so := preloadShim(t, "syslogfile", syslogFileSource)
	for name, pat := range map[string]string{"file": "%s/general.log", "syslog": "SYSLOG"} {
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: DefaultReaderAccess + "acess 192.0.2.1 rp\n",
			Config: map[string]string{"path_generallog": pat, "path_dnntpspool": "%s/old.ctl"}})
		logf := filepath.Join(s.Dir, "log", "general.log") // where the site's general log is, too
		os.Remove(logf)
		cmd := exec.Command(filepath.Join(s.Bin, "dreaderd"), "-t", "-p", PathHost, "-h", PathHost)
		cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "SYSLOG_FILE="+logf)
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), "acess in line 13") {
			t.Errorf("%s: dreaderd -t: exit status %d and %q, want 1 and the error", name, code, out)
		}
		if log := generalLog(s); !strings.Contains(log, "path_dnntpspool is no longer used") || strings.Contains(log, "access") {
			t.Errorf("%s: want the message about diablo.config in the log and nothing about dreader.access:\n%s", name, log)
		}
	}
}

// TestDiabloCtlAccessCheck (D-535): with an error in dreader.access diablo-ctl restart and check
// print it and have the exit status 1, and the running dreaderd is not stopped. With the error
// corrected both succeed. Without the check restart stopped dreaderd, which then did not start.
// The -C in DREADERD_OPTS is relative to path_home, where diablo-ctl starts dreaderd.
func TestDiabloCtlAccessCheck(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	ownLoopback(s)
	ctlp := ctlPath(t, s)
	host, port, _ := net.SplitHostPort(s.Addr)
	conf := filepath.Join(s.Dir, "diablo-ctl.test.conf")
	s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\n"+
		"DIABLO_DAEMONS='dreaderd'\n"+
		"DREADERD_OPTS='-C diablo.config -p "+PathHost+" -h "+PathHost+" -P ["+host+"]:"+port+"'\n"+
		"DIABLO_STOP_WAIT=15\n")
	t.Cleanup(func() { ctl(t, s, ctlp, conf, "stop") })
	out, code := ctl(t, s, ctlp, conf, "start")
	wantCtl(t, out, code, 0, "start")
	pid := s.ReadFile(t, "log/dreaderd.pid")

	s.WriteFile(t, "dreader.access", DefaultReaderAccess+"acess 192.0.2.1 rp\n")
	const line = "Invalid access definition : acess in line 13"
	out, code = ctl(t, s, ctlp, conf, "restart")
	wantCtl(t, out, code, 1, "restart with an error in dreader.access")
	if !strings.Contains(out, line) || !strings.Contains(out, "no daemon stopped") {
		t.Fatalf("restart does not print the error in dreader.access, or stops dreaderd:\n%s", out)
	}
	if now := s.ReadFile(t, "log/dreaderd.pid"); now != pid {
		t.Errorf("pid file %q after a refused restart, want %q", now, pid)
	}
	wantVserverGreeting(t, s, "200 ", "greeting after a refused restart")
	out, code = ctl(t, s, ctlp, conf, "check")
	wantCtl(t, out, code, 1, "check with an error in dreader.access")
	if !strings.Contains(out, line) {
		t.Errorf("check does not print the error in dreader.access:\n%s", out)
	}

	s.WriteFile(t, "dreader.access", DefaultReaderAccess)
	out, code = ctl(t, s, ctlp, conf, "check")
	wantCtl(t, out, code, 0, "check with the error corrected")
	out, code = ctl(t, s, ctlp, conf, "restart")
	wantCtl(t, out, code, 0, "restart with the error corrected")
	if now := s.ReadFile(t, "log/dreaderd.pid"); now == pid {
		t.Errorf("pid file %q after a restart, want another pid", now)
	}
	wantVserverGreeting(t, s, "200 ", "greeting after the restart")
}
