package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// pgpHome writes a path_home that is not /news: a temporary directory with a diablo.config
// that sets path_home to it and logs into its log/general.log (then the lines of extra), and
// the test keyring (testdata/pgp) as path_home/pgp/trustedkeys.gpg. It returns the directory
// and the diablo.config path.
func pgpHome(t *testing.T, extra string) (string, string) {
	t.Helper()
	home := t.TempDir()
	for _, d := range []string{"pgp", "log"} {
		if err := os.Mkdir(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "pgp", "trustedkeys.gpg"), pgpKeyring, 0o644); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(home, "diablo.config")
	if err := os.WriteFile(conf, []byte("version 2.0\npath_home "+home+"\npath_generallog %s/general.log\n"+extra), 0o644); err != nil {
		t.Fatal(err)
	}
	return home, conf
}

// pgpHomeEnv is the test's environment without DIABLO_CONFIG_PATH, then add.
func pgpHomeEnv(add ...string) []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "DIABLO_CONFIG_PATH=") {
			env = append(env, e)
		}
	}
	return append(env, add...)
}

// pgpHomeRun runs the real pgpverify with args (no -k) and env on testdata/pgp/good.art, in an
// empty directory, and returns stdout, stderr and the exit status.
func pgpHomeRun(t *testing.T, env []string, args ...string) (string, string, int) {
	t.Helper()
	return pgpHomeRunIn(t, t.TempDir(), env, args...)
}

// pgpHomeRunIn is pgpHomeRun in the directory dir.
func pgpHomeRunIn(t *testing.T, dir string, env []string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(pgpGoodArt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out.String(), errb.String(), 0
	case errors.As(err, &ee):
		return out.String(), errb.String(), ee.ExitCode()
	}
	t.Fatal(err)
	return "", "", -1
}

// TestPgpverifyPathHome: pgpverify takes path_home from diablo.config. path_home is a
// temporary directory, not /news, and holds the test keyring as pgp/trustedkeys.gpg; nothing
// names the keyring (no -k, no pgpverifyargs).
//   - pgpverify run on testdata/pgp/good.art with DIABLO_CONFIG_PATH naming that
//     diablo.config, with -C naming it, and with -C<file> attached: it prints the key's
//     fingerprint and news.announce.newgroups and exits 0.
//   - -C and then -k: -k names the keyring, as before (a good one elsewhere: exit 0; an
//     empty one: exit 3, the keyring of path_home is not used).
//   - -C, --, then a stand-in verifier with a -C of its own: the verifier's -C is not taken
//     for pgpverify's (it names a file that does not exist); the stand-in's key fingerprint
//     and signer are printed.
//   - DIABLO_CONFIG_PATH, then -k -Cring.gpg (a relative keyring whose name starts with -C,
//     the only keyring there is): it is the keyring, not a -C for the reading of diablo.config
//     (there is no file ring.gpg); exit 0.
//   - path_generallog "|prog" with a program that copies its input to its standard output
//     (as tee does) and a line that makes the reading of diablo.config log a warning (a
//     leftover path_dnntpspool): pgpverify logs to syslog only, so the program is not started,
//     nothing but the fingerprint and the signer are on standard output (dreaderd's answer
//     pipe), and exit 0.
//   - DIABLO_CONFIG_PATH naming a diablo.config that does not exist, or one with an unknown
//     line: pgpverify exits 2 (cannot verify) and prints nothing.
//   - Linux only: DIABLO_CONFIG_PATH naming a directory, which opens there, and reading it
//     fails (EISDIR): the read error is fatal, exit 2 and nothing printed. Other systems may
//     refuse to open a directory or read its entries as bytes.
//   - dreaderd with dcontrol.ctl "newgroup:*:*:verify-news.announce.newgroups=cg.log",
//     started with DIABLO_CONFIG_PATH, and started with -C diablo.config (a relative name, and
//     no DIABLO_CONFIG_PATH, as dstart starts it): the newgroup in good.art is verified ("pgp
//     verification required, validated ok") and e2e.test.group is made.
//
// Every subtest but -k -Cring.gpg fails on dd7a3d2e, where pgpverify did not read
// diablo.config and looked under /news: exit 3 (the key is not found), the newgroup refused
// ("pgp signature bad, or signer key not in keyring"); with "-C file" it ignored -C and ran
// the diablo.config as the verifier (exit 2). The path_generallog subtest also fails on
// f9980c00, where the reading of diablo.config logged into path_generallog: the program was
// started and the warning was on pgpverify's standard output. The -k -Cring.gpg and
// directory subtests also fail on f13eb3f4: the reading of diablo.config took -Cring.gpg for
// -C (exit 2, "Unable to open"), and a read error ended the file as its end does (path_home
// stayed /news: exit 3). Those results are from before pgpverify printed the key's
// fingerprint first; with the fingerprint now expected, the -k -Cring.gpg subtest also
// fails on dd7a3d2e, on its output (exit 0, the signer alone). Skipped without gpgv.
func TestPgpverifyPathHome(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	const signer = "news.announce.newgroups"
	// pgpverify's answer for good.art: the fingerprint of the key in testdata/pgp/trustedkeys.gpg,
	// then its whole user ID as a name
	const answer = "5796CC52EA2C06C8DD524466655E2D42909E98BC\n" + signer + "\n"

	t.Run("pgpverify, DIABLO_CONFIG_PATH", func(t *testing.T) {
		_, conf := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv("DIABLO_CONFIG_PATH="+conf))
		if rc != 0 || out != answer {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, answer, errb)
		}
	})
	t.Run("pgpverify -C", func(t *testing.T) {
		_, conf := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv(), "-C", conf)
		if rc != 0 || out != answer {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, answer, errb)
		}
	})
	t.Run("pgpverify -Cfile", func(t *testing.T) {
		_, conf := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv(), "-C"+conf)
		if rc != 0 || out != answer {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, answer, errb)
		}
	})
	for _, tc := range []struct {
		name  string
		empty bool // -k names an empty keyring (else the test keyring, and path_home has none)
		code  int
		out   string
	}{
		{"pgpverify -C, -k good keyring", false, 0, answer},
		{"pgpverify -C, -k empty keyring", true, 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, conf := pgpHome(t, "")
			ring := filepath.Join(t.TempDir(), "ring.gpg")
			content := pgpKeyring
			if tc.empty {
				content = nil
			} else if err := os.Remove(filepath.Join(home, "pgp", "trustedkeys.gpg")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ring, content, 0o644); err != nil {
				t.Fatal(err)
			}
			out, errb, rc := pgpHomeRun(t, pgpHomeEnv(), "-C", conf, "-k", ring)
			if rc != tc.code || out != tc.out {
				t.Errorf("exit status %d, stdout %q, want %d and %q (stderr %q)", rc, out, tc.code, tc.out, errb)
			}
		})
	}
	t.Run("pgpverify -C, --, verifier with its own -C", func(t *testing.T) {
		home, conf := pgpHome(t, "")
		gpgv := pgpvGoodsigGpgv(t, t.TempDir(), 0)
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv(), "-C", conf, "--", gpgv, "-C", filepath.Join(home, "missing.config"))
		if want := pgpvKeyFpr + "\ne2e-key\n"; rc != 0 || out != want {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, want, errb)
		}
	})
	t.Run("pgpverify, -k -Cring.gpg", func(t *testing.T) {
		home, conf := pgpHome(t, "")
		if err := os.Remove(filepath.Join(home, "pgp", "trustedkeys.gpg")); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "-Cring.gpg"), pgpKeyring, 0o644); err != nil {
			t.Fatal(err)
		}
		out, errb, rc := pgpHomeRunIn(t, dir, pgpHomeEnv("DIABLO_CONFIG_PATH="+conf), "-k", "-Cring.gpg")
		if rc != 0 || out != answer {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, answer, errb)
		}
	})
	t.Run("pgpverify, path_generallog |prog", func(t *testing.T) {
		dir := t.TempDir()
		prog := pgpvScript(t, dir, "logprog", "echo started >> "+filepath.Join(dir, "started"),
			"exec tee -a "+filepath.Join(dir, "log"))
		_, conf := pgpHome(t, "path_generallog |"+prog+"\npath_dnntpspool %s/dnntpspool.ctl\n")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv("DIABLO_CONFIG_PATH="+conf))
		if rc != 0 || out != answer {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, answer, errb)
		}
		if !strings.Contains(errb, "path_dnntpspool is no longer used") {
			t.Errorf("stderr %q, want the path_dnntpspool warning (the line has no effect otherwise)", errb)
		}
		if fileExists(filepath.Join(dir, "started")) {
			t.Errorf("pgpverify started the path_generallog program %s", prog)
		}
	})
	for _, tc := range []struct {
		name, extra, stderr string
		missing             bool
	}{
		{"pgpverify, no diablo.config", "", "Unable to open diablo.config", true},
		{"pgpverify, diablo.config with an error", "nosuchdirective on\n", "Unknown diablo.config command: nosuchdirective", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, conf := pgpHome(t, tc.extra)
			if tc.missing {
				conf = filepath.Join(home, "missing.config")
			}
			out, errb, rc := pgpHomeRun(t, pgpHomeEnv("DIABLO_CONFIG_PATH="+conf))
			if rc != 2 || out != "" {
				t.Errorf("exit status %d, stdout %q, want 2 and nothing (stderr %q)", rc, out, errb)
			}
			if !strings.Contains(errb, tc.stderr) {
				t.Errorf("stderr %q, want %q", errb, tc.stderr)
			}
		})
	}
	t.Run("pgpverify, diablo.config is a directory", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("reading a directory fails with EISDIR on Linux; other systems differ")
		}
		home, _ := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv("DIABLO_CONFIG_PATH="+home))
		if rc != 2 || out != "" {
			t.Errorf("exit status %d, stdout %q, want 2 and nothing (stderr %q)", rc, out, errb)
		}
		if want := "Unable to read diablo.config " + home; !strings.Contains(errb, want) {
			t.Errorf("stderr %q, want %q", errb, want)
		}
	})

	for _, withC := range []bool{false, true} {
		name := "dreaderd, DIABLO_CONFIG_PATH"
		if withC {
			name = "dreaderd -C"
		}
		t.Run(name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, NoStart: true,
				Files: map[string]string{"dcontrol.ctl": "newgroup:*:*:verify-" + signer + "=cg.log\n"}})
			if err := os.Mkdir(filepath.Join(s.Dir, "pgp"), 0o755); err != nil {
				t.Fatal(err)
			}
			s.WriteFile(t, "pgp/trustedkeys.gpg", string(pgpKeyring))
			linkBin(t, s) // dreaderd runs path_home/dbin/pgpverify
			_, port, _ := strings.Cut(s.Addr, ":")
			if withC {
				o := readerProc(s, "[127.0.0.1]:"+port)
				o.Env = nil // proc adds Env to the test's environment: no DIABLO_CONFIG_PATH
				o.Args = append(o.Args, "-C", "diablo.config", "-b", listenFDArg)
				s.Proc = startOnListener(t, listenOn(t, s), o, s)
			} else {
				startReader(t, s, "[127.0.0.1]:"+port)
			}
			art := strings.Split(strings.TrimSuffix(string(pgpGoodArt), "\n"), "\n")
			feedReader(t, s, st, "e2e.test", art)
			log := cgDone(t, s)
			cgWant(t, s, log, []string{"e2e.test.group"}, nil)
			if !strings.Contains(log, ">> pgp verification required, validated ok") {
				t.Errorf("control log without \"pgp verification required, validated ok\":\n%s", log)
			}
		})
	}
}
