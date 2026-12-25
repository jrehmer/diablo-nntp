package e2e

// diablo-ctl run by root, and "dstart run", which it uses. Most of these tests need root: CI
// skips them.

import (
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

// rootSite is a site for diablo-ctl run by root: <site>/adm/diablo-ctl and <site>/dbin.
type rootSite struct {
	*Site
	uid, gid int // the user and group news
	ran      string
}

// note is a line of shell that leaves a file "<name>.<uid>" in the site's log directory.
func (r *rootSite) note(name string) string {
	return ": > '" + r.ran + "/ran." + name + ".'\"$(id -u)\"\n"
}

// uids returns the users that note(name) has seen, and forgets them.
func (r *rootSite) uids(name string) string {
	m, _ := filepath.Glob(filepath.Join(r.ran, "ran."+name+".*"))
	var u []string
	for _, p := range m {
		u = append(u, p[strings.LastIndex(p, ".")+1:])
		_ = os.Remove(p)
	}
	return strings.Join(u, " ")
}

// run runs the diablo-ctl at path (the site's when "") as root with the site's diablo.config.
func (r *rootSite) run(t *testing.T, path string, args ...string) (string, int) {
	t.Helper()
	if path == "" {
		path = filepath.Join(r.Dir, "adm", "diablo-ctl")
	}
	// the directory is owned by root: news must not need it
	return r.runIn(t, t.TempDir(), nil, append([]string{path, "-C", filepath.Join(r.Dir, "diablo.config")}, args...)...)
}

// runIn runs a shell script in a directory, with more environment variables.
func (r *rootSite) runIn(t *testing.T, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("/bin/sh", args...)
	cmd.Dir = dir
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "DIABLO_BIN=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	return runInit(t, cmd)
}

// newRootSite makes the site. The programs dpath, dicmd, drcmd, dkp note who runs them; so do
// diablo and dreaderd, which exit with status 1 then unless real is set. With rootOwns the home,
// adm and dbin are owned by root, as "make install" sets them up, else by news, as in 7.0-REL.
func newRootSite(t *testing.T, rootOwns, real bool, config map[string]string) *rootSite {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: runs diablo-ctl as root")
	}
	s := NewSite(t, SiteOptions{NoStart: true, Config: config})
	ownLoopback(s)
	r := &rootSite{Site: s, ran: filepath.Join(s.Dir, "log")}
	b, err := os.ReadFile(ctlPath(t, s))
	if err != nil {
		t.Fatal(err)
	}
	adm, dbin := filepath.Join(s.Dir, "adm"), filepath.Join(s.Dir, "dbin")
	if err := errors.Join(os.Mkdir(adm, 0o755), os.WriteFile(filepath.Join(adm, "diablo-ctl"), b, 0o755)); err != nil {
		t.Fatal(err)
	}
	repl := map[string]string{}
	for _, p := range []string{"dpath", "dicmd", "drcmd", "dkp", "diablo", "dreaderd"} {
		repl[p] = r.note(p) + "exec '" + filepath.Join(s.Bin, p) + "' \"$@\"\n"
		if (p == "diablo" || p == "dreaderd") && !real {
			repl[p] = r.note(p) + "exit 1\n"
		}
	}
	if err := os.Rename(fakeBin(t, s, repl), dbin); err != nil {
		t.Fatal(err)
	}
	r.uid = giveToNews(t, s)
	st, err := os.Stat(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	r.gid = int(st.Sys().(*syscall.Stat_t).Gid)
	// dstart as a file of its own, not a link to the one that was built
	b, err = os.ReadFile(filepath.Join(s.Bin, "dstart"))
	if err != nil {
		t.Fatal(err)
	}
	dstart := filepath.Join(dbin, "dstart")
	if err := errors.Join(os.Remove(dstart), os.WriteFile(dstart, b, 0o755), os.Chown(dstart, r.uid, r.gid)); err != nil {
		t.Fatal(err)
	}
	if rootOwns {
		for p, mode := range map[string]os.FileMode{s.Dir: 0o775 | os.ModeSticky, adm: 0o755, dbin: 0o755} {
			if err := errors.Join(os.Chown(p, 0, r.gid), os.Chmod(p, mode)); err != nil {
				t.Fatal(err)
			}
		}
		r.programs(t, 0)
	}
	return r
}

// programs changes the owner of the programs that root starts.
func (r *rootSite) programs(t *testing.T, uid int) {
	t.Helper()
	for _, p := range []string{"dstart", "diablo", "dreaderd"} {
		if err := os.Chown(filepath.Join(r.Dir, "dbin", p), uid, r.gid); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDiabloCtlRootOwnersAbove (D-580): the home directory and dbin are owned by root. If a program
// that root starts, or a directory above the site, is owned by news, diablo-ctl works as in 7.0-REL:
// root runs dpath itself. If all are owned by root, news runs it.
func TestDiabloCtlRootOwnersAbove(t *testing.T) {
	check := func(t *testing.T, r *rootSite, when string, asNews bool) {
		t.Helper()
		conf := filepath.Join(r.Dir, "diablo-ctl.conf")
		r.conf(t, conf, "", 0, 0o640)
		want := "0"
		if asNews {
			want = strconv.Itoa(r.uid)
		}
		for _, confArg := range [][]string{nil, {"-f", conf}} {
			for _, c := range []struct {
				action string
				code   int
				text   string
			}{{"start", 1, "diablo did not start (exit status 1)"}, {"status", 3, "diablo is not running"}, {"stop", 0, "diablo is not running"}} {
				r.uids("*")
				out, code := r.run(t, "", append(confArg, c.action, "diablo")...)
				if code != c.code || !strings.Contains(out, c.text) {
					t.Errorf("%s, %v %s: exit %d, want %d and %q\n%s", when, confArg, c.action, code, c.code, c.text, out)
				}
				if u := r.uids("dpath"); u != want {
					t.Errorf("%s, %v %s: dpath run by uid %q, want %s\n%s", when, confArg, c.action, u, want, out)
				}
				if u := r.uids("diablo"); c.action == "start" && u != "0" {
					t.Errorf("%s, %v start: diablo run by uid %q, want 0\n%s", when, confArg, u, out)
				}
			}
		}
	}
	t.Run("programs", func(t *testing.T) {
		r := newRootSite(t, true, false, nil)
		r.programs(t, r.uid) // a change of owners that has come as far as the directories
		check(t, r, "programs owned by news", false)
		for _, p := range []string{"dstart", "diablo", "dreaderd"} {
			r.programs(t, 0)
			if err := os.Chown(filepath.Join(r.Dir, "dbin", p), r.uid, r.gid); err != nil {
				t.Fatal(err)
			}
			check(t, r, p+" owned by news", false)
		}
		r.programs(t, 0)
		check(t, r, "programs owned by root", true)
	})
	t.Run("directory above", func(t *testing.T) {
		r := newRootSite(t, true, false, nil)
		above := filepath.Dir(r.Dir)
		if err := os.Chown(above, r.uid, r.gid); err != nil {
			t.Fatal(err)
		}
		check(t, r, "the directory above owned by news", false)
		if err := os.Chown(above, 0, 0); err != nil {
			t.Fatal(err)
		}
		check(t, r, "the directory above owned by root", true)
	})
}

// conf writes a settings file that notes who reads it, with that owner and mode.
func (r *rootSite) conf(t *testing.T, path, extra string, uid int, mode os.FileMode) {
	t.Helper()
	_ = os.Remove(path) // Linux can refuse to let root write to a file that is owned by news here
	if err := errors.Join(os.WriteFile(path, []byte(r.note("conf")+extra), 0o600), os.Chown(path, uid, r.gid), os.Chmod(path, mode)); err != nil {
		t.Fatal(err)
	}
}

// TestDiabloCtlConfOwner (D-580): root runs diablo-ctl, and the programs and the home directory are
// owned by root. Root reads the settings only from a regular file with one hard link that is owned by
// root and writable only by root. Otherwise start, restart and check are refused, before a daemon is
// started, and for stop and status the user news reads the file. If the programs are owned by news,
// root reads the file as in 7.0-REL.
func TestDiabloCtlConfOwner(t *testing.T) {
	const (
		wrongOwner = "was not read.  It must be owned by root and writable only by root.  Check its contents first, then run: chown root:news "
		wrongType  = "was not read.  It must be a regular file with only one hard link, not a symbolic link.  Put a regular file in its place, then run: chown root:news "
	)
	link := func(t *testing.T, conf string) {
		t.Helper()
		if err := errors.Join(os.Rename(conf, conf+".real"), os.Symlink(conf+".real", conf)); err != nil {
			t.Fatal(err)
		}
	}
	second := func(t *testing.T, conf string) {
		t.Helper()
		if err := os.Link(conf, conf+".second"); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct {
		name     string
		ofNews   bool
		mode     os.FileMode
		change   func(*testing.T, string)
		rootOwns bool
		msg      string // why start, restart and check are refused
	}{
		{"owned by root", false, 0o640, nil, true, ""},
		{"owned by news", true, 0o640, nil, true, wrongOwner},
		{"writable by the group", false, 0o660, nil, true, wrongOwner},
		{"writable by others", false, 0o642, nil, true, wrongOwner},
		{"a symbolic link", false, 0o640, link, true, wrongType},
		{"two hard links", false, 0o640, second, true, wrongType},
		{"owned by news, programs too", true, 0o640, nil, false, ""},
	} {
		t.Run(f.name, func(t *testing.T) {
			r := newRootSite(t, f.rootOwns, false, nil)
			ok := f.msg == ""
			conf := filepath.Join(r.Dir, "diablo-ctl.conf")
			owner := 0
			if f.ofNews {
				owner = r.uid
			}
			r.conf(t, conf, "", owner, f.mode)
			if f.change != nil {
				f.change(t, conf)
			}
			for _, confArg := range [][]string{nil, {"-f", conf}} {
				for _, action := range []string{"start", "restart", "check", "status", "stop"} {
					r.uids("*")
					out, code := r.run(t, "", append(confArg, action, "diablo")...)
					byRoot := action != "status" && action != "stop"
					read := " " + r.uids("conf") + " "
					if got := strings.Contains(read, " 0 "); got != ok {
						t.Errorf("%v %s: root read the settings: %v, want %v\n%s", confArg, action, got, ok, out)
					}
					if refused := byRoot && !ok; strings.Contains(out, "was not read.") != refused || refused && (code != 1 || !strings.Contains(out, f.msg)) {
						t.Errorf("%v %s: exit %d, refused: want %v\n%s", confArg, action, code, refused, out)
					}
					if d := r.uids("diablo"); d != "" && (!byRoot || !ok || action == "check") {
						t.Errorf("%v %s started diablo (uid %s)", confArg, action, d)
					}
				}
			}
		})
	}
}

// TestDiabloCtlRootOnlyStarts (D-580): root runs start, status, restart and stop with a real
// diablo. Root starts only the daemon; every other program, also the trim of the active file, runs
// as the user news. The messages and the exit statuses are the same as when news runs diablo-ctl.
func TestDiabloCtlRootOnlyStarts(t *testing.T) {
	r := newRootSite(t, true, true, nil)
	// without settings diablo has no -p: it is started all the same
	if out, code := r.run(t, "", "-f", "/dev/null", "start"); code != 1 || r.uids("diablo") != "0" || strings.Contains(out, "not used") {
		t.Errorf("-f /dev/null start: exit %d, want 1 from a diablo without options\n%s", code, out)
	}
	conf := filepath.Join(r.Dir, "diablo-ctl.conf")
	r.conf(t, conf, "DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+r.Addr+"'\nDIABLO_STOP_WAIT=15\nDIABLO_DKP_TRIM=yes\n", 0, 0o640)
	t.Cleanup(func() { r.run(t, "", "stop") })
	news := strconv.Itoa(r.uid)
	for _, c := range []struct {
		action string
		code   int
		want   string
		daemon string // who runs diablo
	}{
		{"status", 3, "diablo is not running", ""},
		{"start", 0, "diablo started (pid ", "0"},
		{"start", 0, "diablo is already running (pid ", ""},
		{"status", 0, "diablo is running (pid ", ""},
		{"check", 0, "checks passed", ""},
		{"restart", 0, "diablo stopped", "0"},
		{"stop", 0, "diablo stopped", ""},
	} {
		r.uids("*")
		out, code := r.run(t, "", c.action)
		if code != c.code || !strings.Contains(out, c.want) {
			t.Fatalf("%s: exit %d, want %d and %q\n%s", c.action, code, c.code, c.want, out)
		}
		if u := r.uids("diablo"); u != c.daemon {
			t.Errorf("%s: diablo started by %q, want %q", c.action, u, c.daemon)
		}
		for _, p := range []string{"dpath", "dicmd", "drcmd", "dkp"} {
			if u := r.uids(p); u != "" && u != news {
				t.Errorf("%s: %s was run by uid %s, want news (%s) only", c.action, p, u, news)
			}
		}
	}
}

// TestDiabloCtlRootSiteElsewhere (D-580): path_home in diablo.config is a symbolic link to another
// directory, which is owned by news and has a diablo-ctl.conf. If root runs start, that file is not
// read, and the message says that path_home is not owned by root. The file is also refused when it
// is named with -f, because the link is in the home directory of this site.
func TestDiabloCtlRootSiteElsewhere(t *testing.T) {
	r := newRootSite(t, true, false, nil)
	other := filepath.Join(r.Dir, "run", "other")
	home := filepath.Join(r.Dir, "run", "home")
	if err := errors.Join(os.Mkdir(other, 0o755), os.Chown(other, r.uid, r.gid), os.Symlink(other, home), os.Lchown(home, r.uid, r.gid)); err != nil {
		t.Fatal(err)
	}
	r.conf(t, filepath.Join(other, "diablo-ctl.conf"), "", 0, 0o640)
	r.setHome(t, home)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "path_home in diablo.config is " + home + ", but " + home + " is not owned by root, or other users can write to it.  If " + home + " is the site you want, run diablo-ctl again with: -f " + home + "/diablo-ctl.conf"},
		{[]string{"-f", home + "/diablo-ctl.conf"}, "was not read.  The directory it is in must be owned by root and have mode 755."},
	} {
		for _, action := range []string{"start", "restart", "check"} {
			out, code := r.run(t, "", append(c.args, action)...)
			if code != 1 || !strings.Contains(out, c.want) {
				t.Errorf("%v %s: exit %d, want 1 and %q\n%s", c.args, action, code, c.want, out)
			}
			if u := r.uids("conf") + r.uids("diablo"); u != "" {
				t.Errorf("%v %s: the settings were read or diablo started, by uid %s", c.args, action, u)
			}
		}
	}
}

// setHome changes path_home in diablo.config.
func (r *rootSite) setHome(t *testing.T, home string) {
	t.Helper()
	p := filepath.Join(r.Dir, "diablo.config")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(b), r.Dir+"\n", home+"\n", 1)
	if changed == string(b) {
		t.Fatalf("no path_home %s in diablo.config:\n%s", r.Dir, b)
	}
	// a new file: Linux can refuse to let root write to one that is owned by news here (fs.protected_regular)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	r.WriteFile(t, "diablo.config", changed)
}

// TestDiabloCtlRootOldSite (D-580): a site whose programs are owned by news works as in 7.0-REL when
// root runs it with a diablo-ctl that is not in its adm: root reads its settings and starts diablo,
// and stop works. That diablo-ctl is either a copy in another directory, where only the settings
// name the programs, or the one of another site, whose programs are owned by root.
func TestDiabloCtlRootOldSite(t *testing.T) {
	old := func(t *testing.T, r *rootSite, ctl, extra string) {
		t.Helper()
		conf := filepath.Join(r.Dir, "diablo-ctl.conf")
		r.conf(t, conf, extra, r.uid, 0o640)
		for _, c := range []struct {
			action string
			code   int
			want   string
		}{
			{"check", 0, "diablo: checks passed"},
			{"start", 1, "diablo did not start (exit status 1)"},
			{"status", 3, "diablo is not running"},
			{"stop", 0, "diablo is not running"},
		} {
			r.uids("*")
			out, code := r.run(t, ctl, "-f", conf, c.action, "diablo")
			if code != c.code || !strings.Contains(out, c.want) || strings.Contains(out, "not found\n") {
				t.Errorf("%s: exit %d, want %d and %q\n%s", c.action, code, c.code, c.want, out)
			}
			if u := r.uids("conf"); c.action == "start" && !strings.Contains(" "+u+" ", " 0 ") {
				t.Errorf("%s: the settings were read by uid %q, want root too", c.action, u)
			}
		}
	}
	t.Run("a copy", func(t *testing.T) {
		if _, err := os.Stat("/news/dbin/diablo"); err == nil {
			t.Skip("/news/dbin is there")
		}
		r := newRootSite(t, false, false, nil)
		b, err := os.ReadFile(filepath.Join(r.Dir, "adm", "diablo-ctl"))
		if err != nil {
			t.Fatal(err)
		}
		ctl := filepath.Join(t.TempDir(), "ctl")
		if err := os.WriteFile(ctl, b, 0o755); err != nil {
			t.Fatal(err)
		}
		old(t, r, ctl, "DIABLO_BIN='"+r.Dir+"/dbin'\n")
	})
	t.Run("the diablo-ctl of another site", func(t *testing.T) {
		first := newRootSite(t, true, false, nil)
		r := newRootSite(t, false, false, nil)
		old(t, r, filepath.Join(first.Dir, "adm", "diablo-ctl"), "DIABLO_BIN='"+r.Dir+"/dbin'\n")
	})
}

// TestDiabloCtlRootSignal (D-580): root runs diablo-ctl, and only this process gets SIGTERM while
// the part that runs as the user news waits for a daemon that does not answer. Both end soon.
func TestDiabloCtlRootSignal(t *testing.T) {
	r := newRootSite(t, true, false, nil)
	r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "DIABLO_START_WAIT=60\nDIABLO_PREFLIGHT=no\n", 0, 0o640)
	mark := filepath.Join(r.Dir, "log", "client")
	if err := os.WriteFile(filepath.Join(r.Dir, "dbin", "dicmd"), []byte("#!/bin/sh\necho $$ $PPID > '"+mark+"'\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "restart", "status", "stop"} {
		_ = os.Remove(mark)
		cmd := exec.Command("/bin/sh", filepath.Join(r.Dir, "adm", "diablo-ctl"), "-C", filepath.Join(r.Dir, "diablo.config"), action, "diablo")
		cmd.Dir = "/"
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "DIABLO_BIN=") {
				cmd.Env = append(cmd.Env, e)
			}
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var pids []string
		testkit.WaitFor(t, 20*time.Second, action+": the control client", func() bool {
			b, _ := os.ReadFile(mark)
			pids = strings.Fields(string(b))
			return len(pids) == 2
		})
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Errorf("%s: still there 8 seconds after SIGTERM", action)
			_ = cmd.Process.Kill()
			<-done
		}
		for _, p := range pids {
			pid, _ := strconv.Atoi(p)
			for i := 0; i < 50 && syscall.Kill(pid, 0) == nil; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if syscall.Kill(pid, 0) == nil {
				t.Errorf("%s: process %d, run as news, is still there", action, pid)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
}

// TestDiabloCtlRootSameSite (D-580): the settings in path_home are found when diablo-ctl is
// called through another path to the same site. Root reads them also when news cannot.
func TestDiabloCtlRootSameSite(t *testing.T) {
	r := newRootSite(t, true, false, nil)
	conf := filepath.Join(r.Dir, "diablo-ctl.conf")
	r.conf(t, conf, "", 0, 0o640)
	links := t.TempDir()
	if err := errors.Join(os.Symlink(filepath.Join(r.Dir, "adm"), filepath.Join(links, "adm")), os.Symlink(r.Dir, filepath.Join(links, "news"))); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"adm", "news/adm"} {
		out, _ := r.run(t, filepath.Join(links, p, "diablo-ctl"), "start", "diablo")
		if u := r.uids("conf"); !strings.Contains(" "+u+" ", " 0 ") || r.uids("diablo") != "0" {
			t.Errorf("%s: the settings were read by uid %q\n%s", p, u, out)
		}
	}
	r.setHome(t, filepath.Join(links, "news"))
	if out, _ := r.run(t, "", "start", "diablo"); r.uids("diablo") != "0" || strings.Contains(out, "path_home") {
		t.Errorf("path_home is a symbolic link to the site\n%s", out)
	}
	r.conf(t, conf, "DIABLO_DAEMONS=dreaderd\n", 0, 0o600)
	for _, c := range []struct {
		action, want string
		code         int
	}{{"check", "dreaderd: active file ", 1}, {"status", "dreaderd is not running", 3}, {"stop", "dreaderd is not running", 0}} {
		for _, confArg := range [][]string{nil, {"-f", conf}} {
			out, code := r.run(t, "", append(confArg, c.action)...)
			if code != c.code || !strings.Contains(out, c.want) || strings.Contains(out, "diablo is ") || strings.Contains(out, "warning: ") {
				t.Errorf("%v %s: exit %d, want %d and only %q\n%s", confArg, c.action, code, c.code, c.want, out)
			}
		}
	}
}

// TestDiabloCtlRootOtherPaths (D-580): the rules also apply when diablo-ctl is called through a
// symbolic link in another directory, and when dbin is a symbolic link to another directory that is
// owned by root. With DIABLO_DKP_TRIM an active file that is owned by root is not changed.
func TestDiabloCtlRootOtherPaths(t *testing.T) {
	refused := func(t *testing.T, r *rootSite, path string) {
		t.Helper()
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "", r.uid, 0o640)
		out, code := r.run(t, path, "start")
		if u := r.uids("conf"); code != 1 || strings.Contains(" "+u+" ", " 0 ") || r.uids("diablo") != "" {
			t.Errorf("exit %d, want 1; the settings, owned by news, were read by uid %q\n%s", code, u, out)
		}
	}
	t.Run("called through a symbolic link", func(t *testing.T) {
		r := newRootSite(t, true, false, nil)
		l := filepath.Join(t.TempDir(), "ctl")
		if err := os.Symlink(filepath.Join(r.Dir, "adm", "diablo-ctl"), l); err != nil {
			t.Fatal(err)
		}
		refused(t, r, l)
	})
	t.Run("dbin is a symbolic link", func(t *testing.T) {
		r := newRootSite(t, true, false, nil)
		dir := t.TempDir()
		if err := errors.Join(os.Chmod(filepath.Dir(dir), 0o755), os.Chmod(dir, 0o755),
			os.Rename(filepath.Join(r.Dir, "dbin"), filepath.Join(dir, "dbin")),
			os.Symlink(filepath.Join(dir, "dbin"), filepath.Join(r.Dir, "dbin"))); err != nil {
			t.Fatal(err)
		}
		refused(t, r, "")
	})
	t.Run("only the -f file names the programs", func(t *testing.T) {
		old := newRootSite(t, false, false, nil) // its adm/diablo-ctl finds programs that are owned by news
		r := newRootSite(t, true, false, nil)
		ctl := filepath.Join(old.Dir, "adm", "diablo-ctl")
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, conf := range []string{filepath.Join(r.Dir, "diablo-ctl.conf"), filepath.Join(dir, "x.conf")} {
			extra := "DIABLO_BIN='" + r.Dir + "/dbin'\n"
			r.conf(t, conf, extra, r.uid, 0o640)
			r.uids("*")
			out, code := r.run(t, ctl, "-f", conf, "start", "diablo")
			if u := r.uids("conf"); code != 1 || !strings.Contains(out, "was not read.  It must be owned by root") || u != "" {
				t.Errorf("%s, owned by news: exit %d, read by uid %q\n%s", conf, code, u, out)
			}
			r.conf(t, conf, extra, 0, 0o640)
			r.uids("*")
			out, _ = r.run(t, ctl, "-f", conf, "start", "diablo")
			if u, d := r.uids("dpath"), r.uids("diablo"); u != strconv.Itoa(r.uid) || d != "0" {
				t.Errorf("%s, owned by root: dpath run by %q, diablo by %q, want news and root\n%s", conf, u, d, out)
			}
		}
	})
	t.Run("active file owned by root", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		text := "- a line that dkp -t would drop\n+ another\n"
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		r := newRootSite(t, true, false, map[string]string{"path_server_dactive": file})
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "DIABLO_DKP_TRIM=yes\n", 0, 0o640)
		out, _ := r.run(t, "", "-F", "start")
		if b, _ := os.ReadFile(file); string(b) != text {
			t.Errorf("the file owned by root is now %q\n%s", b, out)
		}
	})
}

// TestDiabloCtlRootReadsFirst (D-580): root reads the settings file, and the parts that run as news
// get the values. So a file that news cannot read leads to the right site too.
func TestDiabloCtlRootReadsFirst(t *testing.T) {
	r := newRootSite(t, true, false, nil)
	ctl := filepath.Join(r.Dir, "adm", "diablo-ctl")
	t.Run("another site", func(t *testing.T) {
		second := newRootSite(t, false, false, nil)
		conf := filepath.Join(second.Dir, "diablo-ctl.conf")
		second.conf(t, conf, "DIABLO_BIN='"+second.Dir+"/dbin'\n", 0, 0o600)
		for action, want := range map[string]int{"status": 3, "stop": 0} {
			r.uids("*")
			second.uids("*")
			out, code := second.run(t, ctl, "-f", conf, action, "diablo")
			if a, b := r.uids("dicmd"), second.uids("dicmd"); code != want || a != "" || b != "0" {
				t.Errorf("%s: exit %d, want %d; dicmd of the first site run by %q, of the second by %q, want only the second by 0\n%s", action, code, want, a, b, out)
			}
		}
	})
	t.Run("a directory for root only", func(t *testing.T) {
		conf := filepath.Join(t.TempDir(), "ctl.conf")
		if err := os.Chmod(filepath.Dir(conf), 0o700); err != nil {
			t.Fatal(err)
		}
		r.conf(t, conf, "DIABLO_BIN='"+r.Dir+"/dbin'\n", 0, 0o600)
		for action, want := range map[string]int{"status": 3, "stop": 0} {
			r.uids("*")
			out, code := r.run(t, "", "-f", conf, action, "diablo")
			if u := r.uids("dicmd"); code != want || u != strconv.Itoa(r.uid) || !strings.Contains(out, "diablo is not running") {
				t.Errorf("%s: exit %d, want %d; dicmd run by %q, want news\n%s", action, code, want, u, out)
			}
		}
		// root must not read this one, and news cannot
		r.conf(t, conf, "", r.uid, 0o600)
		if out, code := r.run(t, "", "-f", conf, "stop", "diablo"); code != 1 || !strings.Contains(out, conf+" was not read.") {
			t.Errorf("stop with a file owned by news that news cannot reach: exit %d, want 1 and the reason\n%s", code, out)
		}
	})
	t.Run("relative paths", func(t *testing.T) {
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "", 0, 0o640)
		for _, env := range [][]string{{"DIABLO_CONFIG_PATH=diablo.config"}, {"DIABLO_CONFIG_PATH=diablo.config", "DIABLO_BIN=./dbin"}} {
			for action, want := range map[string]int{"check": 0, "status": 3} {
				if out, code := r.runIn(t, r.Dir, env, "adm/diablo-ctl", action, "diablo"); code != want {
					t.Errorf("%v %s: exit %d, want %d\n%s", env, action, code, want, out)
				}
			}
		}
	})
	t.Run("a script that news cannot read", func(t *testing.T) {
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "", 0, 0o640)
		b, err := os.ReadFile(ctl)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		closed := filepath.Join(dir, "diablo-ctl")
		if err := errors.Join(os.WriteFile(closed, b, 0o755), os.Chmod(dir, 0o700)); err != nil {
			t.Fatal(err)
		}
		env := []string{"DIABLO_BIN=" + filepath.Join(r.Dir, "dbin")}
		for path, want := range map[string]int{closed: 1, ctl: 3} {
			if out, code := r.runIn(t, "/", env, path, "-C", filepath.Join(r.Dir, "diablo.config"), "status"); code != want {
				t.Errorf("%s status: exit %d, want %d\n%s", path, code, want, out)
			}
		}
	})
	t.Run("the group of the active file", func(t *testing.T) {
		const group = 54321 // news is not in it
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "DIABLO_DKP_TRIM=yes\n", 0, 0o640)
		file, text := filepath.Join(r.Dir, "dactive.kp"), "- a line that dkp -t would drop\n+ another\n"
		if err := errors.Join(os.RemoveAll(file), os.WriteFile(file, []byte(text), 0o660), os.Chown(file, r.uid, group)); err != nil {
			t.Fatal(err)
		}
		out, _ := r.run(t, "", "-F", "start", "diablo")
		st, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(file); st.Sys().(*syscall.Stat_t).Gid != group || string(b) != text || !strings.Contains(out, "dactive.kp was not trimmed.  Its group ID is 54321, and this user is not in that group.  To trim it, run as root: dkp -t ") {
			t.Errorf("the group is %d, want %d; the file is %q, want it as it was, and the reason\n%s", st.Sys().(*syscall.Stat_t).Gid, group, b, out)
		}
		if m, _ := filepath.Glob(file + ".tmp*"); len(m) > 0 {
			t.Errorf("left behind: %v", m)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("options of dreaderd", func(t *testing.T) {
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "", 0, 0o640)
		r.WriteFile(t, "dactive.kp", "")
		body := "#!/bin/sh\n" + r.note("dreaderd") + "case \"$*\" in *alt.config*) echo alt.config is wrong >&2; exit 1 ;; esac\n"
		if err := os.WriteFile(filepath.Join(r.Dir, "dbin", "dreaderd"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		args := []string{ctl, "-C", filepath.Join(r.Dir, "diablo.config"), "check", "dreaderd"}
		if out, code := r.runIn(t, "/", nil, args...); code != 0 {
			t.Errorf("check without options: exit %d, want 0\n%s", code, out)
		}
		r.uids("*")
		args[3] = "restart"
		out, code := r.runIn(t, "/", []string{"DREADERD_OPTS=-C alt.config"}, args...)
		if u := r.uids("dreaderd"); code != 1 || !strings.Contains(out, "restart refused: a check failed; no daemon stopped") || u != strconv.Itoa(r.uid) {
			t.Errorf("restart with options that fail: exit %d, dreaderd run by %q; want 1, refused, and only news\n%s", code, u, out)
		}
	})
}

// TestDiabloCtlRootOtherUser (D-580): the programs are owned by root and DIABLO_USER is not news.
// This is an error for every action, and stop does not say that nothing is running.
func TestDiabloCtlRootOtherUser(t *testing.T) {
	r := newRootSite(t, true, false, nil)
	for _, uid := range []int{0, r.uid} {
		r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "DIABLO_USER=feeder\n", uid, 0o640)
		for _, action := range []string{"start", "stop", "restart", "status", "check"} {
			if uid != 0 && action != "stop" && action != "status" {
				continue // refused for another reason
			}
			out, code := r.run(t, "", action, "diablo")
			if code != 1 || !strings.Contains(out, "Run diablo-ctl as the user feeder.") || strings.Contains(out, "not running") || r.uids("diablo") != "" {
				t.Errorf("settings owned by uid %d, %s: exit %d, want 1 and the user to use\n%s", uid, action, code, out)
			}
		}
	}
}

// TestDiabloCtlRootNohup (D-580): "nohup diablo-ctl restart" by root. The hangup comes while the old
// daemon is being stopped. The new one is started all the same.
func TestDiabloCtlRootNohup(t *testing.T) {
	r := newRootSite(t, true, true, nil)
	r.conf(t, filepath.Join(r.Dir, "diablo-ctl.conf"), "DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+r.Addr+"'\nDIABLO_STOP_WAIT=15\n", 0, 0o640)
	t.Cleanup(func() { r.run(t, "", "stop") })
	if out, code := r.run(t, "", "start"); code != 0 {
		t.Fatalf("start: exit %d\n%s", code, out)
	}
	mark := filepath.Join(r.Dir, "log", "stopping")
	body := "#!/bin/sh\nif [ \"$1\" = exit ]; then : > '" + mark + "'; sleep 2; fi\nexec '" + filepath.Join(r.Bin, "dicmd") + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(r.Dir, "dbin", "dicmd"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `trap '' HUP; exec /bin/sh "$@"`, "sh", filepath.Join(r.Dir, "adm", "diablo-ctl"), "-C", filepath.Join(r.Dir, "diablo.config"), "restart")
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "DIABLO_BIN=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 20*time.Second, "the stop", func() bool { _, err := os.Stat(mark); return err == nil })
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	b, _ := os.ReadFile(out.Name())
	if err != nil || !strings.Contains(string(b), "diablo stopped") || !strings.Contains(string(b), "diablo started") {
		t.Errorf("restart after a hangup: %v, want diablo stopped and started\n%s", err, b)
	}
	if o, code := r.run(t, "", "status"); code != 0 {
		t.Errorf("status after it: exit %d, want 0\n%s", code, o)
	}
}

// TestDkpRootWorksAsOwner (D-580): after root runs "dkp -t" and "dkp -s", the file is owned by the
// same user as before. For a symbolic link dkp works as the user that owns the link. It does not
// open a file that is owned by root and has two hard links.
func TestDkpRootWorksAsOwner(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	uid := giveToNews(t, s)
	db := filepath.Join(s.Dir, "test.kp")
	dkp := func(args ...string) (string, error) {
		out, err := exec.Command(filepath.Join(s.Bin, "dkp"), args...).CombinedOutput()
		return string(out), err
	}
	owner := func(p string) int {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return int(st.Sys().(*syscall.Stat_t).Uid)
	}
	if out, err := dkp("-w", db, "e2e.test", "S=y"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	const group = 54321 // not the primary group of news
	if err := os.Chown(db, uid, group); err != nil {
		t.Fatal(err)
	}
	for _, opt := range []string{"-t", "-s"} {
		if out, err := dkp(opt, db); err != nil {
			t.Fatalf("dkp %s: %v\n%s", opt, err, out)
		}
		if st, err := os.Lstat(db); err != nil || st.Sys().(*syscall.Stat_t).Gid != group {
			t.Errorf("after dkp %s the group of the file is not %d: %v %v", opt, group, st, err)
		}
		if o := owner(db); o != uid {
			t.Errorf("after dkp %s the file is owned by uid %d, want news (%d)", opt, o, uid)
		}
	}
	// news itself, which is not in the group: a setgid directory gives the group to the new file
	st, err := os.Stat(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	newsGid := st.Sys().(*syscall.Stat_t).Gid
	for name, trimmed := range map[string]bool{"inherited": true, "own": false} {
		dir, dirGid := filepath.Join(s.Dir, name), int(newsGid)
		mode := os.FileMode(0o755)
		if trimmed {
			dirGid, mode = group, 0o755|os.ModeSetgid
		}
		file, text := filepath.Join(dir, "test.kp"), "- a dead record\n+ another\n"
		if err := errors.Join(os.Mkdir(dir, 0o755), os.Chown(dir, uid, dirGid), os.Chmod(dir, mode),
			os.WriteFile(file, []byte(text), 0o660), os.Chown(file, uid, group)); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(filepath.Join(s.Bin, "dkp"), "-t", file)
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: newsGid}}
		out, err := cmd.CombinedOutput()
		b, _ := os.ReadFile(file)
		st, serr := os.Stat(file)
		if serr != nil || (err == nil) != trimmed || strings.Contains(string(b), "dead") == trimmed || st.Sys().(*syscall.Stat_t).Gid != group {
			t.Errorf("%s: %v, trimmed: want %v, with the group %d kept: %q %+v\n%s", name, err, trimmed, group, b, st, out)
		}
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("some text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.Dir, "link.kp")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, uid, -1); err != nil {
		t.Fatal(err)
	}
	if out, err := dkp("-t", link); err == nil {
		t.Errorf("dkp -t on a symbolic link owned by news, with a file that news cannot read: no error\n%s", out)
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v %v", st, err)
	}
	name2 := filepath.Join(s.Dir, "second.kp")
	if err := os.Link(other, name2); err != nil {
		t.Fatal(err)
	}
	if out, err := dkp("-t", name2); err == nil || !strings.Contains(out, "is owned by root and has more than one hard link; dkp does not open it") || owner(name2) != 0 {
		t.Errorf("dkp -t on a file owned by root with two hard links: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(other); string(b) != "some text\n" || owner(other) != 0 {
		t.Errorf("the file owned by root changed: %q, uid %d", b, owner(other))
	}
}

// TestDstartRun (D-580): root runs "dstart run". The program runs as the user news and only in the
// group news. No file that root had open is open in it. It has an environment of its own and no
// controlling terminal. Its output and exit status are passed on, and a signal reaches it.
func TestDstartRun(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	uid := giveToNews(t, s)
	dstart := filepath.Join(s.Bin, "dstart")
	extra, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	script := `echo "ids $(id -u) $(id -G)"; env | sort | sed 's/^/env /'; pwd
if ( : <&7 ) 2>/dev/null; then echo "7 is open"; fi
echo to-stderr >&2; exit 5`
	cmd := exec.Command(dstart, "run", "/bin/sh", "-c", script)
	cmd.ExtraFiles = []*os.File{extra, extra, extra, extra, extra} // 3 to 7
	cmd.Env = []string{"DIABLO_X=1", "LC_ALL=C", "PATH=/nowhere", "ENV=/nowhere", "BASH_ENV=/nowhere", "IFS=/", "LD_LIBRARY_PATH=/nowhere", "TMPDIR=/nowhere", "OTHER=1"}
	b, err := cmd.CombinedOutput()
	out := string(b)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 5 {
		t.Errorf("exit: %v, want status 5", err)
	}
	for _, w := range []string{"ids " + strconv.Itoa(uid) + " ", "env DIABLO_X=1\n", "env LC_ALL=C\n", "env PATH=/usr/bin:/bin:/usr/sbin:/sbin\n", "\n/\n", "to-stderr\n"} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in\n%s", w, out)
		}
	}
	for _, w := range []string{"/nowhere", "OTHER", "env ENV", "7 is open"} {
		if strings.Contains(out, w) {
			t.Errorf("%q in\n%s", w, out)
		}
	}
	if g := strings.Fields(strings.SplitN(out, "\n", 2)[0]); len(g) != 3 {
		t.Errorf("want one group: %q", g)
	}

	mark := filepath.Join(s.Dir, "log", "mark")
	cmd = exec.Command(dstart, "run", "/bin/sh", "-c", "trap 'exit 7' TERM; : > '"+mark+"'; while :; do sleep 1; done")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 10*time.Second, "the program", func() bool { _, err := os.Stat(mark); return err == nil })
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Errorf("after SIGTERM: %v, want status 7", err)
	}

	// with HUP ignored at the start (nohup) the program does not end at a hangup
	_ = os.Remove(mark)
	cmd = exec.Command("/bin/sh", "-c", `trap '' HUP; exec "$@"`, "sh", dstart, "run", "/bin/sh", "-c", "trap 'exit 7' HUP; : > '"+mark+"'; sleep 1; sleep 1; exit 5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 10*time.Second, "the program", func() bool { _, err := os.Stat(mark); return err == nil })
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 5 {
		t.Errorf("after an ignored SIGHUP: %v, want status 5", err)
	}

	// a signal that comes right after the fork
	cmd = exec.Command(dstart, "run", "/bin/sh", "-c", "sleep 3; exit 5")
	cmd.Env = append(os.Environ(), lockFaultEnv(preloadShim(t, "forksignal", `#define _GNU_SOURCE
#include <dlfcn.h>
#include <signal.h>
#include <unistd.h>
pid_t fork(void) {
    pid_t (*real)(void) = (pid_t (*)(void))dlsym(RTLD_NEXT, "fork");
    pid_t pid = real();
    if (pid > 0) kill(getpid(), SIGTERM);
    return pid;
}
`)))
	if err := cmd.Run(); !errors.As(err, &ee) || ee.ExitCode() != 128+int(syscall.SIGTERM) {
		t.Errorf("SIGTERM right after the fork: %v, want status %d", err, 128+int(syscall.SIGTERM))
	}
}

// TestDstartRunRefuses (D-580): only root can use "dstart run", also when dstart is set-uid root,
// and only with a full path. Nothing is run otherwise.
func TestDstartRunRefuses(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	refuse := func(t *testing.T, cmd *exec.Cmd, want string) {
		t.Helper()
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 126 || !strings.Contains(string(out), want) || strings.Contains(string(out), "it ran") {
			t.Errorf("%v: %v, want status 126 and %q\n%s", cmd.Args, err, want, out)
		}
	}
	dstart := filepath.Join(s.Bin, "dstart")
	if os.Geteuid() != 0 {
		refuse(t, exec.Command(dstart, "run", "/bin/sh", "-c", "echo it ran"), "can only be used by root")
		return
	}
	refuse(t, exec.Command(dstart, "run", "sh", "-c", "echo it ran"), "full path")
	uid := giveToNews(t, s)
	b, err := os.ReadFile(dstart)
	if err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"suid": 0o755 | os.ModeSetuid, "sgid": 0o755 | os.ModeSetgid, "plain": 0o755} {
		p := filepath.Join(s.Dir, name)
		if err := errors.Join(os.WriteFile(p, b, 0o755), os.Chmod(p, mode)); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(p, "run", "/bin/sh", "-c", "echo it ran")
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
		refuse(t, cmd, "can only be used by root")
	}
}
