package e2e

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures are embedded, so a test binary built with go test -c works from any directory.
var (
	//go:embed testdata/pgp/good.art
	pgpGoodArt []byte
	//go:embed testdata/pgp/trustedkeys.gpg
	pgpKeyring []byte
)

// haveGpgv reports whether pgpverify will find gpgv (it looks in these directories only).
func haveGpgv() bool {
	for _, d := range []string{"/usr/bin", "/usr/local/bin", "/opt/local/bin", "/usr/pkg/bin", "/opt/ooce/bin"} {
		for _, n := range []string{"gpgv2", "gpgv", "gpgv1"} {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				return true
			}
		}
	}
	return false
}

// pgpverifyConfig writes a diablo.config whose path_home is a new temporary directory and
// returns "DIABLO_CONFIG_PATH=" with its path, for the environment of a pgpverify that a test
// runs itself: pgpverify reads diablo.config for path_home, and exits 2 when it cannot.
func pgpverifyConfig(tb testing.TB) string {
	tb.Helper()
	home := tb.TempDir()
	conf := filepath.Join(home, "diablo.config")
	if err := os.WriteFile(conf, []byte("version 2.0\npath_home "+home+"\n"), 0o644); err != nil {
		tb.Fatal(err)
	}
	return "DIABLO_CONFIG_PATH=" + conf
}

// runPgpverify runs pgpverify with the test keyring on art and returns stdout, stderr and the
// exit status.
func runPgpverify(t *testing.T, art []byte) (string, string, int) {
	t.Helper()
	keyring := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(keyring, pgpKeyring, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), "-k", keyring)
	cmd.Env = append(os.Environ(), pgpverifyConfig(t))
	cmd.Stdin = bytes.NewReader(art)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// TestPgpverify: pgpverify (GnuPG gpgv) accepts a correctly signed control message and names
// its signer, and refuses everything where the text it verifies could differ from what
// dreaderd acts on: a changed signed header, a signed header (or X-PGP-Sig) that occurs
// twice in any letter case, a NUL byte, a bare CR. Without the fixes for GHSA-3g54-68r8-rx6c
// the duplicate-header and NUL cases verified as good. Skipped without gpgv, and without one that
// can check the ed25519 key of testdata/pgp (GnuPG 2.1 or later, sigNeedEd25519).
func TestPgpverify(t *testing.T) {
	sigNeedEd25519(t)
	good := pgpGoodArt
	head, body, ok := bytes.Cut(good, []byte("\n\n"))
	if !ok {
		t.Fatal("good.art has no blank line")
	}
	withHeader := func(h string) []byte { // an extra header after the others
		return []byte(string(head) + "\n" + h + "\n\n" + string(body))
	}
	const signer = "news.announce.newgroups"
	const fpr = "5796CC52EA2C06C8DD524466655E2D42909E98BC" // of the key in testdata/pgp/trustedkeys.gpg
	cases := []struct {
		name     string
		art      []byte
		code     int
		stderr   string // must contain, if set
		accepted bool
	}{
		{"good", good, 0, "", true},
		{"changed signed header", bytes.Replace(good, []byte("Control: newgroup e2e.test.group"), []byte("Control: newgroup e2e.test.evil"), 1), 3, "", false},
		{"duplicate Control", withHeader("Control: rmgroup comp.lang.c"), 3, "duplicate signed header Control", false},
		{"duplicate control, lower case", withHeader("control: rmgroup comp.lang.c"), 3, "duplicate signed header Control", false},
		{"duplicate From", withHeader("From: someone@example.invalid"), 3, "duplicate signed header From", false},
		{"duplicate X-PGP-Sig", withHeader("X-PGP-Sig: GnuPG2 Subject AAAA"), 3, "duplicate X-PGP-Sig", false},
		{"NUL in the body", append(append([]byte{}, good...), []byte("\x00\nalt.evil\tInjected group.\n")...), 3, "NUL byte", false},
		{"bare CR in the body", bytes.Replace(good, []byte("unmoderated group"), []byte("unmoderated\rgroup"), 1), 3, "bare CR", false},
		{"no signature", bytes.Replace(good, []byte("X-PGP-Sig:"), []byte("X-Not-Sig:"), 1), 1, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, errOut, code := runPgpverify(t, c.art)
			if code != c.code {
				t.Errorf("exit status %d, want %d (stdout %q, stderr %q)", code, c.code, out, errOut)
			}
			// the fingerprint, then the whole user ID as a name
			want := fpr + "\n" + signer + "\n"
			if c.accepted && out != want {
				t.Errorf("stdout %q, want %q", out, want)
			}
			if !c.accepted && out != "" {
				t.Errorf("stdout %q, want nothing (lib/pgp.c takes any output as a good signature)", out)
			}
			if c.stderr != "" && !strings.Contains(errOut, c.stderr) {
				t.Errorf("stderr %q, want %q", errOut, c.stderr)
			}
		})
	}
}

// TestPgpverifyStatusLineBoundaries checks that a verifier's long GOODSIG
// status line is treated as one line. A local verifier stub isolates the
// status parser from key generation and gpgv version differences; this does
// not establish whether a real gpgv can emit a UID this long.
// The stub is named gpgv-status (pgpverify runs GnuPG only) and reports the
// fingerprint too (VALIDSIG); the user ID ends with an address, which
// pgpverify prints only when it read the line whole (the user ID itself is
// too long to be a name).
func TestPgpverifyStatusLineBoundaries(t *testing.T) {
	const keyID = "0123456789ABCDEF"
	for _, tc := range []struct {
		uidLen int
		code   int
	}{
		{989, 0}, {990, 0}, {991, 0},
		{4061, 0}, // 4095 status bytes, the last line the parser accepts
		{4062, 3}, // over the bounded line limit: fail closed
	} {
		n := tc.uidLen
		t.Run(fmt.Sprintf("uid-%d", n), func(t *testing.T) {
			uid := strings.Repeat("a", n-16) + " <a@example.org>"
			verifier := filepath.Join(t.TempDir(), "gpgv-status")
			script := "#!/bin/sh\nprintf '%s\\n' '[GNUPG:] GOODSIG " + keyID + " " + uid + "'\n" +
				"echo '[GNUPG:] VALIDSIG " + pgpvKeyFpr + " 2026-12-08 1796731200 0 4 0 22 10 01 " + pgpvKeyFpr + "'\n"
			if err := os.WriteFile(verifier, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), verifier)
			cmd.Env = append(os.Environ(), pgpverifyConfig(t))
			cmd.Stdin = bytes.NewReader(pgpGoodArt)
			out, err := cmd.CombinedOutput()
			if tc.code == 0 {
				if err != nil {
					t.Fatalf("pgpverify: %v, output %q", err, out)
				}
				if want := pgpvKeyFpr + "\na@example.org\n"; string(out) != want {
					t.Errorf("user ID length %d: output %q, want %q", n, out, want)
				}
			} else {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != tc.code {
					t.Fatalf("pgpverify error %v, want exit status %d (output %q)", err, tc.code, out)
				}
				if len(out) != 0 {
					t.Errorf("pgpverify output %q, want none", out)
				}
			}
		})
	}

	t.Run("bad-signature", func(t *testing.T) {
		verifier := filepath.Join(t.TempDir(), "gpgv-status")
		script := "#!/bin/sh\nprintf '%s\\n' '[GNUPG:] BADSIG " + keyID + " signer'\nexit 1\n"
		if err := os.WriteFile(verifier, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), verifier)
		cmd.Env = append(os.Environ(), pgpverifyConfig(t))
		cmd.Stdin = bytes.NewReader(pgpGoodArt)
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
			t.Fatalf("pgpverify error %v, want exit status 3 (output %q)", err, out)
		}
		if len(out) != 0 {
			t.Errorf("pgpverify output %q, want none", out)
		}
	})
}
