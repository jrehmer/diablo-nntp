package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// configureDir returns the top of the source tree, where ./configure is: above this package, or
// above DIABLO_BIN. It skips where neither has it (a test program copied to another host).
func configureDir(t *testing.T) string {
	t.Helper()
	for _, d := range []string{filepath.Join("..", ".."), filepath.Dir(bin(t))} {
		if _, err := os.Stat(filepath.Join(d, "configure")); err == nil {
			if d, err = filepath.Abs(d); err == nil {
				return d
			}
		}
	}
	t.Skip("no ./configure here")
	return ""
}

// configureDry runs ./configure -n (which changes nothing) with cc as the compiler, and the
// options args; it returns the output and whether the exit status is 0.
func configureDry(t *testing.T, cc string, args ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{filepath.Join(configureDir(t), "configure"), "-n"}, args...)...)
	cmd.Env = append(os.Environ(), "CC="+cc, "TMPDIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		t.Fatal(err)
	}
	return string(out), err == nil
}

// configureLine returns the line of ./configure's output that starts with prefix.
func configureLine(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// ccWrapper writes a compiler for ./configure: sh is run before the real one gets the arguments.
func ccWrapper(t *testing.T, sh string) string {
	t.Helper()
	cc := filepath.Join(t.TempDir(), "cc")
	if err := os.WriteFile(cc, []byte("#!/bin/sh\n"+sh+"exec "+shimCC(t)+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return cc
}

// TestConfigureDbOff (D-519): ./configure says in its line about the option db that the reject
// database is not checked, whether Berkeley DB is not there (a compiler that fails for the
// probe) or the option is turned off. It said "db: not found, off" only. --with-db stops
// without the library, and with it there is no such line.
func TestConfigureDbOff(t *testing.T) {
	rest := []string{"--without-canlock", "--without-cdb", "--without-pam", "--without-perl", "--without-radius"}
	noDb := ccWrapper(t, "for a in \"$@\"; do case $a in */db.c) exit 1 ;; esac; done\n")
	for _, c := range []struct{ name, cc, opt, prefix string }{
		{"no Berkeley DB", noDb, "", "db: not found, off"},
		{"--without-db", shimCC(t), "--without-db", "db: off (--without-db)"},
	} {
		args := rest
		if c.opt != "" {
			args = append([]string{c.opt}, rest...)
		}
		out, ok := configureDry(t, c.cc, args...)
		l := configureLine(out, "db: ")
		if !ok || !strings.HasPrefix(l, c.prefix) || !strings.Contains(l, "the reject database is not checked") {
			t.Errorf("%s: exit status 0: %v, line %q, want %q and \"the reject database is not checked\"\n%s", c.name, ok, l, c.prefix, out)
		}
	}
	if out, ok := configureDry(t, noDb, append([]string{"--with-db"}, rest...)...); ok {
		t.Errorf("--with-db without Berkeley DB: exit status 0\n%s", out)
	}
	if out, _ := configureDry(t, shimCC(t), rest...); strings.HasPrefix(configureLine(out, "db: "), "db: on") && strings.Contains(out, "reject") {
		t.Errorf("with Berkeley DB, ./configure says something about the reject database:\n%s", out)
	}
}

// TestConfigureRadcliVersion (D-520): ./configure takes radcli 1.4.0 or later for RADIUS (INSTALL
// says why). An older one is named with its version: RADIUS stays off, and --with-radcli stops.
// It took any version. The radcli is a header and a function of the test, given by the compiler.
func TestConfigureRadcliVersion(t *testing.T) {
	rest := []string{"--without-canlock", "--without-db", "--without-cdb", "--without-pam", "--without-perl"}
	for _, c := range []struct {
		major, minor, patch string
		on, both            bool // both: also without --with-radcli
	}{{"1", "2", "11", false, true}, {"1", "3", "1", false, false}, {"1", "4", "0", true, true}, {"1", "10", "0", true, false}} {
		v := c.major + "." + c.minor + "." + c.patch
		t.Run(v, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range map[string]string{
				"radcli/radcli.h": "typedef struct rc_conf rc_handle;\nrc_handle *rc_new(void);\n",
				"radcli/version.h": "#define RADCLI_VERSION \"" + v + "\" \n#define RADCLI_VERSION_MAJOR " + c.major +
					"\n#define RADCLI_VERSION_MINOR " + c.minor + "\n#define RADCLI_VERSION_PATH " + c.patch + "\n",
				"lib.c": "#include <radcli/radcli.h>\nrc_handle *rc_new(void) { return 0; }\n",
			} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// -lradcli becomes the source file, and the headers come before the host's
			cc := ccWrapper(t, "n=$#\nwhile [ $n -gt 0 ]; do\n    a=$1; shift; n=$((n - 1))\n"+
				"    [ \"$a\" != -lradcli ] || a='"+dir+"/lib.c'\n    set -- \"$@\" \"$a\"\ndone\nset -- '-I"+dir+"' \"$@\"\n")
			why := "radcli " + v + " found, 1.4.0 or later is needed"
			out, ok := configureDry(t, cc, append([]string{"--with-radcli"}, rest...)...)
			if on := configureLine(out, "radius: on (radcli)") != ""; ok != c.on || on != c.on || !c.on && !strings.Contains(out, why) {
				t.Errorf("--with-radcli with radcli %s: exit status 0: %v, on: %v, want %v (%q when not)\n%s", v, ok, on, c.on, why, out)
			}
			if !c.both {
				return
			}
			out, ok = configureDry(t, cc, rest...)
			l := configureLine(out, "radius: ")
			if strings.Contains(l, "libradius") {
				return // it goes before radcli
			}
			if want := map[bool]string{true: "radius: on (radcli)", false: "radius: " + why + ", off"}[c.on]; !ok || l != want {
				t.Errorf("radcli %s: exit status 0: %v, %q, want %q\n%s", v, ok, l, want, out)
			}
		})
	}
}

// TestRejectDbNotBuilt (D-519): a dreaderd that is built without the reject database (./configure
// without db; skipped with it) refuses every login while there is a <path_home>/db/reject.db,
// and logs why, at the start and at the login. It let the users in who are listed there, without a
// word. Without the file, or once it is gone, the login works.
func TestRejectDbNotBuilt(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("found in reject db")) {
		t.Skip("dreaderd is built with the reject database (./configure option db)")
	}
	const unchecked = "built without the reject database"
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
		Files: map[string]string{"users": "pat:patspass\n"}})
	s.WriteFile(t, "dreader.access", "vserverdef DEFAULT\n    hostname "+PathHost+"\nend\n"+
		"authdef byfile\n    file "+filepath.Join(s.Dir, "users")+"\nend\n"+
		"readerdef userrp\n    read yes\n    auth byfile\nend\naccess 127.0.0.1 userrp\n")
	reject := filepath.Join(s.Dir, "db", "reject.db")
	if err := os.MkdirAll(filepath.Dir(reject), 0o755); err != nil {
		t.Fatal(err)
	}
	login := func(want int, when string) {
		t.Helper()
		r := s.Reader(t)
		defer r.Close()
		r.ExpectCmd(381, "AUTHINFO USER pat")
		if code, line := r.Cmd("AUTHINFO PASS patspass"); code != want {
			t.Errorf("login %s: %q, want %d", when, line, want)
		}
	}
	if err := os.WriteFile(reject, []byte("not read\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restartReader(t, s)
	atStart := logLines(s, reject, unchecked)
	if atStart == 0 {
		t.Errorf("nothing in the log about %s after the start", reject)
	}
	login(481, "with a reject database that cannot be checked")
	if n := logLines(s, reject, unchecked); n <= atStart {
		t.Errorf("%d log lines about %s after a login, want more than the %d before it", n, reject, atStart)
	}
	if err := os.Remove(reject); err != nil {
		t.Fatal(err)
	}
	login(281, "without a reject database")
}
