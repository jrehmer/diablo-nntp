package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
	cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), args...)
	cmd.Dir = t.TempDir()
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
//     diablo.config, and with -C naming it: it prints news.announce.newgroups and exits 0.
//   - DIABLO_CONFIG_PATH naming a diablo.config that does not exist, or one with an unknown
//     line: pgpverify exits 2 (cannot verify) and prints nothing.
//   - dreaderd with dcontrol.ctl "newgroup:*:*:verify-news.announce.newgroups=cg.log",
//     started with DIABLO_CONFIG_PATH, and started with -C diablo.config (a relative name, and
//     no DIABLO_CONFIG_PATH, as dstart starts it): the newgroup in good.art is verified ("pgp
//     verification required, validated ok") and e2e.test.group is made.
//
// All but the -C run of pgpverify fail on dd7a3d2e, where pgpverify did not read diablo.config
// and looked under /news: exit 3 (the key is not found), the newgroup refused ("pgp signature
// bad, or signer key not in keyring"); there pgpverify -C exits 2, as it ran the diablo.config
// as the verifier. Skipped without gpgv.
func TestPgpverifyPathHome(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	const signer = "news.announce.newgroups"

	t.Run("pgpverify, DIABLO_CONFIG_PATH", func(t *testing.T) {
		_, conf := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv("DIABLO_CONFIG_PATH="+conf))
		if rc != 0 || out != signer+"\n" {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, signer+"\n", errb)
		}
	})
	t.Run("pgpverify -C", func(t *testing.T) {
		_, conf := pgpHome(t, "")
		out, errb, rc := pgpHomeRun(t, pgpHomeEnv(), "-C", conf)
		if rc != 0 || out != signer+"\n" {
			t.Errorf("exit status %d, stdout %q, want 0 and %q (stderr %q)", rc, out, signer+"\n", errb)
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
				s.Proc = startOnListener(t, listenOn(t, s.Addr), o, s.Addr)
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
