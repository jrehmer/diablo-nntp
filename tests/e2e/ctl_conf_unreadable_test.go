package e2e

// diablo-ctl with a diablo-ctl.conf that it cannot read, and the user the init samples name.

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// TestDiabloCtlConfUnreadable (D-580): a diablo-ctl.conf in path_home that is there but cannot be
// read stops start, restart and check, before any daemon is started: without its settings they
// would use the default daemon without options. stop and status warn and look at both daemons, or
// only at the one that is named. When the file is named with -f, every action ends with an error.
func TestDiabloCtlConfUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	s := NewSite(t, SiteOptions{NoStart: true})
	ctlp := ctlPath(t, s)
	started := filepath.Join(t.TempDir(), "started")
	daemon := "echo x >> '" + started + "'\nexit 1\n"
	bin := fakeBin(t, s, map[string]string{"diablo": daemon, "dreaderd": daemon})
	s.WriteFile(t, "diablo-ctl.conf", "DIABLO_DAEMONS='dreaderd'\n")
	conf := filepath.Join(s.Dir, "diablo-ctl.conf")
	if err := os.Chmod(conf, 0); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command("/bin/sh", append([]string{ctlp, "-C", filepath.Join(s.Dir, "diablo.config")}, args...)...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "DIABLO_BIN="+bin)
		return runInit(t, cmd)
	}
	want := conf + " is not readable by user "
	for _, action := range []string{"start", "restart", "check"} {
		out, code := run(action)
		if code != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d, want 1 and %q\n%s", action, code, want, out)
		}
		if _, err := os.Stat(started); err == nil {
			t.Errorf("%s started a daemon without the settings of diablo-ctl.conf", action)
			_ = os.Remove(started)
		}
	}
	for action, wantCode := range map[string]int{"status": 3, "stop": 0} {
		out, code := run(action)
		if code != wantCode || !strings.Contains(out, "warning: "+want) {
			t.Errorf("%s: exit %d, want %d and a warning\n%s", action, code, wantCode, out)
		}
		for _, d := range []string{"diablo", "dreaderd"} {
			if !strings.Contains(out, "diablo-ctl: "+d+" is not running") {
				t.Errorf("%s did not look at %s\n%s", action, d, out)
			}
		}
		out, code = run(action, "diablo")
		if code != wantCode || !strings.Contains(out, "warning: "+want) || !strings.Contains(out, "diablo-ctl: diablo is not running") || strings.Contains(out, "dreaderd is") {
			t.Errorf("%s diablo: exit %d, want %d, a warning and only diablo\n%s", action, code, wantCode, out)
		}
	}
	for _, action := range []string{"start", "restart", "check", "status", "stop"} {
		out, code := run("-f", conf, action)
		if code != 1 || !strings.Contains(out, conf) || strings.Contains(out, "is not running") {
			t.Errorf("-f %s: exit %d, want 1 and only an error\n%s", action, code, out)
		}
		if _, err := os.Stat(started); err == nil {
			t.Errorf("-f %s started a daemon", action)
			_ = os.Remove(started)
		}
	}
}

// TestDiabloCtlFileLimit (D-580): DIABLO_NOFILE is higher than the hard limit for open files that
// diablo-ctl has. start does not start the daemon and says what to do. restart, also with -F, does
// not ask a daemon that runs to exit. A lower number is set for the daemon.
func TestDiabloCtlFileLimit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can raise its hard limit")
	}
	s := NewSite(t, SiteOptions{NoStart: true})
	ctlp := ctlPath(t, s)
	started, runs, asked := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "asked")
	bin := fakeBin(t, s, map[string]string{
		"diablo": "ulimit -n > '" + started + "'\nexit 1\n",
		// a diablo that runs while the file "runs" is there, until it is asked to exit
		"dicmd": "case $1 in exit) echo x > '" + asked + "'; rm -f '" + runs + "' ;; esac\ntest -f '" + runs + "' && echo 211 running\n",
	})
	run := func(number string, args ...string) (string, int) {
		s.WriteFile(t, "diablo-ctl.conf", "DIABLO_NOFILE="+number+"\nDIABLO_PREFLIGHT=no\n")
		cmd := exec.Command("/bin/sh", append([]string{"-c", `ulimit -n 256 && exec /bin/sh "$@"`, "sh",
			ctlp, "-C", filepath.Join(s.Dir, "diablo.config")}, append(args, "diablo")...)...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "DIABLO_BIN="+bin)
		return runInit(t, cmd)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	want := "diablo-ctl: diablo not started: the limit for open files cannot be set to 600000 (DIABLO_NOFILE).\n" +
		"diablo-ctl: The user " + u.Username + " can set at most 256 here.\n" +
		"diablo-ctl: Use a lower number, or raise the limit of the service: see DIABLO_NOFILE in samples/init/README.\n"
	refused := want + "diablo-ctl: restart refused: a check failed; no daemon stopped\n"
	for _, c := range []struct {
		args []string
		runs bool
		want string
	}{
		{[]string{"start"}, false, want},
		{[]string{"restart"}, false, refused},
		{[]string{"restart"}, true, refused},
		{[]string{"-F", "restart"}, true, refused},
	} {
		_ = os.Remove(runs)
		if c.runs {
			if err := os.WriteFile(runs, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if out, code := run("600000", c.args...); code != 1 || out != c.want {
			t.Errorf("%v: exit %d, want 1 and\n%s\ngot\n%s", c.args, code, c.want, out)
		}
		if b, err := os.ReadFile(started); err == nil {
			t.Errorf("%v started diablo with the limit %s", c.args, b)
			_ = os.Remove(started)
		}
		if _, err := os.Stat(asked); err == nil {
			t.Errorf("%v asked the running diablo to exit", c.args)
			_ = os.Remove(asked)
		}
	}
	// the number can be set: start sets it, and restart asks the running diablo to exit first
	for _, action := range []string{"start", "restart"} {
		_ = os.Remove(runs)
		if action == "restart" {
			if err := os.WriteFile(runs, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, _ := run("200", action)
		if b, err := os.ReadFile(started); strings.TrimSpace(string(b)) != "200" {
			t.Errorf("DIABLO_NOFILE=200: %s started diablo with the limit %q (%v)\n%s", action, b, err, out)
		}
		_ = os.Remove(started)
		if _, err := os.Stat(asked); (err == nil) != (action == "restart") {
			t.Errorf("DIABLO_NOFILE=200: %s asked diablo to exit: %v\n%s", action, err == nil, out)
		}
	}
}

// TestInitRunsAsNews (D-580): the systemd units and the SMF manifests start the daemons as news,
// with the right to open a port below 1024 and no other.
func TestInitRunsAsNews(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	root := filepath.Join(s.Bin, "..", "samples", "init")
	if _, err := os.Stat(root); err != nil {
		t.Skip("no samples/init")
	}
	for f, lines := range map[string][]string{
		"systemd/%s.service": {"\nUser=news\n", "\nGroup=news\n", "\nAmbientCapabilities=CAP_NET_BIND_SERVICE\n"},
		"smf/%s.xml":         {`<method_credential user="news" group="news" privileges="basic,net_privaddr"/>`},
	} {
		for _, d := range []string{"diablo", "dreaderd"} {
			p := filepath.Join(root, strings.Replace(f, "%s", d, 1))
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range lines {
				if strings.Count(string(b), l) != 1 {
					t.Errorf("%s: want one %q", p, strings.TrimSpace(l))
				}
			}
		}
	}
}
