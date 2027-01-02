package e2e

// pgpverify and dreaderd and the exit statuses of their child processes. pgpverify uses
// gpgv's exit status as part of its result, and dreaderd (lib/pgp.c) uses pgpverify's: a
// signer printed with a non-zero exit status, a verifier killed by a signal, or an exit status
// that cannot be read means the control message is not verified. pgpverify and dreaderd get
// their children's exit statuses whatever SIGCHLD handling they were started with.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// pgpvIgnoreChldSource is a wrapper that runs its arguments with SIGCHLD ignored, which exec
// keeps. A shell cannot do it: dash and bash leave SIGCHLD at its default across exec even after
// a trap with an empty action for CHLD.
const pgpvIgnoreChldSource = `#include <signal.h>
#include <unistd.h>

int
main(int ac, char **av)
{
    (void)ac;
    signal(SIGCHLD, SIG_IGN);
    execv(av[1], av + 1);
    return 127;
}
`

// pgpvIgnoreChldWrapper compiles pgpvIgnoreChldSource and returns the program's path (needs cc;
// skipped with E2E_NO_CC=1, see shimCC).
func pgpvIgnoreChldWrapper(t *testing.T) string {
	t.Helper()
	cc := shimCC(t)
	wrapper := filepath.Join(t.TempDir(), "ignorechld")
	if err := os.WriteFile(wrapper+".c", []byte(pgpvIgnoreChldSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-o", wrapper, wrapper+".c").CombinedOutput(); err != nil {
		t.Fatalf("compiling the SIGCHLD wrapper: %v\n%s", err, out)
	}
	return wrapper
}

// pgpvScript writes an executable shell script with the given lines to dir/name and returns
// its path.
func pgpvScript(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+strings.Join(lines, "\n")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// pgpvKeyFpr is the fingerprint of the stand-in key e2e-key: the stand-in verifiers report it,
// and pgpvNewgroupCtl names it (a verify- line names the key by its fingerprint).
const pgpvKeyFpr = "E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2E2"

// pgpvEchoSigner is the line of a stand-in pgpverify that answers as pgpverify does for a good
// signature by e2e-key: its fingerprint, then its user ID as a name.
const pgpvEchoSigner = "echo " + pgpvKeyFpr + "; echo e2e-key"

// pgpvGoodsigGpgv writes a stand-in gpgv into dir that prints a GOODSIG and a VALIDSIG status
// line for the signer e2e-key, then exits with code, and returns its path.
func pgpvGoodsigGpgv(t *testing.T, dir string, code int) string {
	t.Helper()
	return pgpvScript(t, dir, fmt.Sprintf("gpgv-goodsig-exit%d", code),
		"echo '[GNUPG:] GOODSIG 0123456789ABCDEF e2e-key'",
		"echo '[GNUPG:] VALIDSIG "+pgpvKeyFpr+" 2026-12-08 1796731200 0 4 0 22 10 01 "+pgpvKeyFpr+"'",
		fmt.Sprintf("exit %d", code))
}

// pgpvNewgroupCtl is the dcontrol.ctl of these tests: a newgroup is acted on when pgpverify
// names the key e2e-key (pgpvKeyFpr), and logged to log/cg.log (cgDone).
const pgpvNewgroupCtl = "newgroup:*:*:verify-" + pgpvKeyFpr + "=cg.log\n"

// pgpvSite writes a reader site whose dbin/pgpverify is a shell script with the given lines
// (dreaderd runs path_home/dbin/pgpverify), with config added to diablo.config, and does not
// start dreaderd.
func pgpvSite(t *testing.T, dcontrol string, config map[string]string, pgpverify ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, NoStart: true,
		Config: config, Files: map[string]string{"dcontrol.ctl": dcontrol}})
	dbin := filepath.Join(s.Dir, "dbin")
	if err := os.MkdirAll(dbin, 0o755); err != nil {
		t.Fatal(err)
	}
	pgpvScript(t, dbin, "pgpverify", pgpverify...)
	return s, st
}

// pgpvNewgroup is a newgroup control message for e2e.new with an X-PGP-Sig header (the
// verifiers of these tests do not check the signature itself). Its list of signed headers is
// signcontrol's: dreaderd runs pgpverify only when the list names Control and From.
func pgpvNewgroup(t *testing.T) []string {
	t.Helper()
	a := controlArticle(t, "newgroup e2e.new", "For your newsgroups file:", "e2e.new\tNew.")
	return append(a[:4:4], append([]string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"}, a[4:]...)...)
}

// pgpvFeed feeds art to dreaderd of s and returns the control log once the message is
// processed.
func pgpvFeed(t *testing.T, s *Site, st *fakeserver.Store, art []string) string {
	t.Helper()
	feedReader(t, s, st, "e2e.test", art)
	return cgDone(t, s)
}

// pgpvStartReader starts dreaderd of s on its address.
func pgpvStartReader(t *testing.T, s *Site) {
	t.Helper()
	_, port, _ := strings.Cut(s.Addr, ":")
	startReader(t, s, "[127.0.0.1]:"+port)
}

// pgpvStartReaderSigchldIgnored starts dreaderd of s through wrapper, so that it runs with
// SIGCHLD ignored (and so do the programs it starts, unless they set it themselves).
func pgpvStartReaderSigchldIgnored(t *testing.T, s *Site, wrapper string) {
	t.Helper()
	_, port, _ := strings.Cut(s.Addr, ":")
	o := readerProc(s, "[127.0.0.1]:"+port)
	o.Args = append(append([]string{o.Path}, o.Args...), "-b", listenFDArg)
	o.Path = wrapper
	s.Proc = startOnListener(t, listenOn(t, s), o, s)
}

// pgpvWant checks the result of the newgroup: e2e.new made or not, and that the control log
// has want.
func pgpvWant(t *testing.T, s *Site, log string, made bool, want string) {
	t.Helper()
	if made {
		cgWant(t, s, log, []string{"e2e.new"}, nil)
	} else {
		cgWant(t, s, log, nil, []string{"e2e.new"})
	}
	if want != "" && !strings.Contains(log, want) {
		t.Errorf("control log without %q:\n%s", want, log)
	}
}

// TestPgpverifyExitStatusDecides: dreaderd acts on a newgroup with a verify- line for e2e-key only
// when the verifier names e2e-key and exits 0.
//   - path_home/dbin/pgpverify is a stand-in that prints e2e-key and exits 0: e2e.new is made;
//     exits 3: not made ("pgp signature bad"); is killed (SIGKILL) after printing e2e-key: not
//     made ("Unable to exec pgp verification program").
//   - dbin/pgpverify runs the real pgpverify with a stand-in gpgv (pgpverifyargs) that prints
//     a GOODSIG line for e2e-key and exits 1: pgpverify exits 3 and prints nothing, e2e.new is
//     not made.
//
// All pass on 9d6959ef too (controls).
func TestPgpverifyExitStatusDecides(t *testing.T) {
	for _, tc := range []struct {
		name string
		last string // the stand-in pgpverify's last line
		made bool
		log  string
	}{
		{"pgpverify exit 0", "exit 0", true, ">> pgp verification required, validated ok"},
		{"pgpverify exit 3", "exit 3", false, "pgp signature bad, or signer key not in keyring"},
		{"pgpverify killed", "kill -KILL $$", false, "Unable to exec pgp verification program"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st := pgpvSite(t, pgpvNewgroupCtl, nil, "cat > /dev/null", pgpvEchoSigner, tc.last)
			pgpvStartReader(t, s)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), tc.made, tc.log)
		})
	}

	t.Run("gpgv GOODSIG and exit 1", func(t *testing.T) {
		gpgv := pgpvGoodsigGpgv(t, t.TempDir(), 1)
		s, st := pgpvSite(t, pgpvNewgroupCtl, map[string]string{"pgpverifyargs": gpgv},
			fmt.Sprintf("exec %s \"$@\"", filepath.Join(bin(t), "pgpverify")))
		pgpvStartReader(t, s)
		pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, "pgp signature bad, or signer key not in keyring")
	})
}

// TestPgpverifyTempWriteFails (D-780): the temporary files of pgpverify cannot be written, here for
// a file-size limit, as on a full disk: exit status 2 and the reason, not "bad signature".
func TestPgpverifyTempWriteFails(t *testing.T) {
	gpgv := pgpvGoodsigGpgv(t, t.TempDir(), 1) // as gpgv answers to an empty file
	cmd := exec.Command("/bin/sh", "-c", `trap '' XFSZ; ulimit -f 0 || exit 99; exec "$0" "$1"`, filepath.Join(bin(t), "pgpverify"), gpgv)
	// and a directory where they cannot even be made
	none := exec.Command(filepath.Join(bin(t), "pgpverify"), gpgv)
	none.Env = append(os.Environ(), pgpverifyConfig(t), "TMPDIR="+filepath.Join(t.TempDir(), "none"))
	none.Stdin = bytes.NewReader(pgpGoodArt)
	if out, err := none.CombinedOutput(); none.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "cannot write") {
		t.Errorf("no directory: %v, want exit status 2 and the reason\n%s", err, out)
	}

	tmp := t.TempDir()
	cmd.Env = append(os.Environ(), pgpverifyConfig(t), "TMPDIR="+tmp)
	cmd.Stdin = bytes.NewReader(pgpGoodArt)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "cannot write") {
		t.Errorf("%v, want exit status 2 and the reason\n%s", err, out)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
}

// TestPgpverifySigchldIgnored: pgpverify started with SIGCHLD ignored (through a C wrapper the
// test compiles, which sets SIG_IGN and execs it) gets gpgv's exit status, as when it is started
// with the default handling. A stand-in gpgv prints a GOODSIG line for e2e-key and exits 0 or 1.
//   - pgpverify run on testdata/pgp/good.art: with exit 0 it prints e2e-key's fingerprint and
//     user ID and exits 0; with exit 1 it prints nothing and exits 3.
//   - dreaderd runs dbin/pgpverify, which execs the wrapper and pgpverify: with exit 0 the
//     newgroup is verified and e2e.new made; with exit 1 it is not ("pgp signature bad").
//
// The exit 1 subtests fail on 9d6959ef (pgpverify prints e2e-key and exits 0, e2e.new is made);
// the exit 0 subtests pass there too.
func TestPgpverifySigchldIgnored(t *testing.T) {
	wrapper := pgpvIgnoreChldWrapper(t)
	pgpverify := filepath.Join(bin(t), "pgpverify")

	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("pgpverify, gpgv exit %d", code), func(t *testing.T) {
			cmd := exec.Command(wrapper, pgpverify, pgpvGoodsigGpgv(t, t.TempDir(), code))
			cmd.Env = append(os.Environ(), pgpverifyConfig(t))
			cmd.Stdin = bytes.NewReader(pgpGoodArt)
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			got := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				got = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			// the fingerprint, then the name
			wantCode, wantOut := 0, pgpvKeyFpr+"\ne2e-key\n"
			if code != 0 {
				wantCode, wantOut = 3, ""
			}
			if got != wantCode || out.String() != wantOut {
				t.Errorf("exit status %d, stdout %q, want %d and %q (stderr %q)", got, out.String(), wantCode, wantOut, errb.String())
			}
		})
	}

	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("dreaderd, gpgv exit %d", code), func(t *testing.T) {
			gpgv := pgpvGoodsigGpgv(t, t.TempDir(), code)
			s, st := pgpvSite(t, pgpvNewgroupCtl, map[string]string{"pgpverifyargs": gpgv},
				fmt.Sprintf("exec %s %s \"$@\"", wrapper, pgpverify))
			pgpvStartReader(t, s)
			log := pgpvFeed(t, s, st, pgpvNewgroup(t))
			if code == 0 {
				pgpvWant(t, s, log, true, ">> pgp verification required, validated ok")
			} else {
				pgpvWant(t, s, log, false, "pgp signature bad, or signer key not in keyring")
			}
		})
	}
}

// pgpvPgp2 writes a stand-in PGP 2.x into dir/name that answers as PGP 2.x does: asked for a key
// ("pgp -kvc ...") it lists e2e-key with the fingerprint pgpvPgp2Fpr; else it reads the message
// and says on standard error that it has a good signature from e2e-key, then exits 0. Returns its
// path.
func pgpvPgp2(t *testing.T, dir, name string) string {
	t.Helper()
	return pgpvScript(t, dir, name,
		`if [ "$1" = "-kvc" ]; then`,
		`  echo 'Type bits/keyID    Date       User ID'`,
		`  echo 'pub  1024/0AFC7476 1999/02/10 e2e-key <e2e@example.invalid>'`,
		`  echo '          Key fingerprint =  5E 5E 5E 5E 5E 5E 5E 5E  5E 5E 5E 5E 5E 5E 5E 5E '`,
		`  echo '1 matching key found.'`,
		`  exit 0`,
		`fi`,
		"cat > /dev/null",
		`echo 'Good signature from user "e2e-key <e2e@example.invalid>".' >&2`,
		`echo 'Signature made 2026/12/08 12:00 GMT using 1024-bit key, key ID 0AFC7476' >&2`,
		"exit 0")
}

// pgpvPgp2Fpr is the fingerprint the stand-in PGP 2.x (pgpvPgp2) lists for e2e-key.
const pgpvPgp2Fpr = "5E5E5E5E5E5E5E5E5E5E5E5E5E5E5E5E"

// TestPgpverifyPgp2Refused: PGP 2.x is not supported (MD5, short RSA keys): pgpverify refuses a
// verifier named pgp, and any other whose name does not start with "gpg", with exit 2 and the
// reason on standard error, and prints nothing. The stand-in (pgpvPgp2) says it has a good
// signature from e2e-key and lists that key's fingerprint.
//   - pgpverify run on testdata/pgp/good.art with the stand-in named pgp: exit 2, "PGP 2.x is not
//     supported: insecure (MD5, short RSA keys); use gpgv"; named verify-wrapper (run as before
//     like gpgv, it says nothing on its status fd): exit 2, "is not GnuPG's gpgv or gpg".
//   - dreaderd runs the real pgpverify with the stand-in named pgp (pgpverifyargs): a newgroup
//     whose verify- line names the stand-in key's fingerprint is not acted on ("pgp header parsing
//     failed, or verifier not runnable"), and a checkgroups line leaves its groups alone, so an
//     earlier doit line does not act on them.
//
// On 6dbb63ff the pgp subtests fail: pgpverify ran PGP 2.x (exit 0, the word "e2e-key", the
// fingerprint and the address), and the newgroup was acted on and the checkgroups verified; the
// verify-wrapper subtest fails there too (exit 3: no GOODSIG).
func TestPgpverifyPgp2Refused(t *testing.T) {
	pgpverify := filepath.Join(bin(t), "pgpverify")

	for _, tc := range []struct{ name, stderr string }{
		{"pgp", "pgpverify: PGP 2.x is not supported: insecure (MD5, short RSA keys); use gpgv"},
		{"verify-wrapper", "is not GnuPG's gpgv or gpg: not supported"},
	} {
		t.Run("pgpverify, verifier "+tc.name, func(t *testing.T) {
			cmd := exec.Command(pgpverify, pgpvPgp2(t, t.TempDir(), tc.name))
			cmd.Env = append(os.Environ(), pgpverifyConfig(t))
			cmd.Stdin = bytes.NewReader(pgpGoodArt)
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			got := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				got = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if got != 2 || out.Len() != 0 || !strings.Contains(errb.String(), tc.stderr) {
				t.Errorf("exit status %d, stdout %q, stderr %q; want 2, nothing and %q", got, out.String(), errb.String(), tc.stderr)
			}
		})
	}

	t.Run("dreaderd newgroup", func(t *testing.T) {
		pgp := pgpvPgp2(t, t.TempDir(), "pgp")
		s, st := pgpvSite(t, "newgroup:*:*:verify-"+pgpvPgp2Fpr+"=cg.log\n", map[string]string{"pgpverifyargs": pgp},
			fmt.Sprintf("exec %s \"$@\"", pgpverify))
		pgpvStartReader(t, s)
		pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, "pgp header parsing failed, or verifier not runnable")
	})

	t.Run("dreaderd checkgroups", func(t *testing.T) {
		pgp := pgpvPgp2(t, t.TempDir(), "pgp")
		s, st := pgpvSite(t, cgLogLine+"checkgroups:*:*:doit\ncheckgroups:*:e2e.*:verify-"+pgpvPgp2Fpr+"\n"+cgGroupLines,
			map[string]string{"pgpverifyargs": pgp}, fmt.Sprintf("exec %s \"$@\"", pgpverify))
		pgpvStartReader(t, s)
		log := pgpvFeed(t, s, st, cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"},
			"e2e.test\tThe test group.", "e2e.new\tNew."))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		if !strings.Contains(log, "cannot verify, groups left alone (newsgroups e2e.*)") {
			t.Errorf("control log:\n%s", log)
		}
	})
}

// pgpvGpgv1 writes a stand-in gpgv 1.4 into a new directory, named gpgv1,
// that reports a good signature by e2e-key with a VALIDSIG status line of the given fields and
// exits 0, and returns its path. The fields are those of GnuPG's doc/DETAILS, the same in GnuPG
// 1.4 and 2.x: signing key fingerprint, date, timestamp, expiry, signature version, reserved,
// public key algorithm, hash algorithm, signature class, primary key fingerprint.
func pgpvGpgv1(t *testing.T, fields string) string {
	t.Helper()
	return pgpvScript(t, t.TempDir(), "gpgv1",
		"echo '[GNUPG:] GOODSIG 0123456789ABCDEF e2e-key'",
		"echo '[GNUPG:] VALIDSIG "+fields+"'",
		"exit 0")
}

const (
	// pgpvV3Valid: a PGP 2.x signature by a version 3 RSA key (32-digit fingerprint): signature
	// version 3, RSA (1), MD5 (1), class 00.
	pgpvV3Valid = pgpvPgp2Fpr + " 2026-12-08 1796731200 0 3 0 1 1 00 " + pgpvPgp2Fpr
	// pgpvV3SHA1Valid: a version 3 key, the signature made with SHA-1 (2).
	pgpvV3SHA1Valid = pgpvPgp2Fpr + " 2026-12-08 1796731200 0 3 0 1 2 00 " + pgpvPgp2Fpr
	// pgpvMD5Valid: an MD5 signature (hash algorithm 1) by e2e-key, a version 4 RSA key.
	pgpvMD5Valid = pgpvKeyFpr + " 2026-12-08 1796731200 0 4 0 1 1 00 " + pgpvKeyFpr
	// pgpvSHA256Valid: a SHA-256 (8) signature by e2e-key, a version 4 RSA key.
	pgpvSHA256Valid = pgpvKeyFpr + " 2026-12-08 1796731200 0 4 0 1 8 00 " + pgpvKeyFpr
)

// TestPgpverifyV3KeyMD5Refused: signatures by version 3 (PGP 2.x) keys and signatures made with
// MD5 are insecure. gpgv 2.1 and later check neither. gpgv 1.4 reads version 3 keys, and before
// 1.4.20 it accepts MD5 too, so pgpverify refuses them whatever the verifier: exit 2, nothing
// printed, the reason on standard error.
// The test host has no gpgv1, so a stand-in gpgv1 (pgpvGpgv1) prints the status lines GnuPG 1.4
// writes (its VALIDSIG line has the fields of 2.x's: doc/DETAILS and g10/mainproc.c of 1.4).
//   - pgpverify: a version 3 key (32-digit fingerprint) with MD5 or with SHA-1: "v3 key not
//     supported"; MD5 by a version 4 key: "MD5 signature not supported"; a VALIDSIG line with the
//     fingerprint only: "gave no hash algorithm"; SHA-256 by a version 4 key: exit 0 and the
//     fingerprint (a control).
//   - dreaderd with the real pgpverify and the stand-in (pgpverifyargs): a newgroup by the v3
//     key, whose verify- line names its 32 digits, and an MD5 newgroup, named by its 40 digits,
//     are not acted on ("pgp header parsing failed, or verifier not runnable"); a checkgroups
//     line for the v3 key leaves its groups alone.
//   - dreaderd with a stand-in pgpverify that answers with the v3 key's fingerprint (as the
//     pgpverify before this change did with gpgv1): a verify-<32 digits> line is refused ("names
//     a version 3 (PGP 2.x) key fingerprint"), the group is not made, and a checkgroups line
//     leaves its groups alone; with an answer by a version 4 key the line is refused the same way.
//
// On c15f143e every refused case was acted on (exit 0 and the fingerprint; the group made, the
// checkgroups verified), but the 32-digit line with a version 4 answer, which was refused there
// with another text ("key fingerprint did not match"); the control passes there too.
func TestPgpverifyV3KeyMD5Refused(t *testing.T) {
	pgpverify := filepath.Join(bin(t), "pgpverify")

	for _, tc := range []struct{ name, fields, stderr string }{
		{"v3 key, MD5", pgpvV3Valid, "pgpverify: v3 key not supported: insecure"},
		{"v3 key, SHA-1", pgpvV3SHA1Valid, "pgpverify: v3 key not supported: insecure"},
		{"v4 key, MD5", pgpvMD5Valid, "pgpverify: MD5 signature not supported: insecure"},
		{"VALIDSIG without the hash algorithm", pgpvKeyFpr, "gave no hash algorithm"},
		{"v4 key, SHA-256", pgpvSHA256Valid, ""},
	} {
		t.Run("pgpverify, "+tc.name, func(t *testing.T) {
			cmd := exec.Command(pgpverify, pgpvGpgv1(t, tc.fields))
			cmd.Env = append(os.Environ(), pgpverifyConfig(t))
			cmd.Stdin = bytes.NewReader(pgpGoodArt)
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			got := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				got = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.stderr == "" {
				// the fingerprint, then the name
				if want := pgpvKeyFpr + "\ne2e-key\n"; got != 0 || out.String() != want {
					t.Errorf("exit status %d, stdout %q, stderr %q; want 0 and %q", got, out.String(), errb.String(), want)
				}
				return
			}
			if got != 2 || out.Len() != 0 || !strings.Contains(errb.String(), tc.stderr) {
				t.Errorf("exit status %d, stdout %q, stderr %q; want 2, nothing and %q", got, out.String(), errb.String(), tc.stderr)
			}
		})
	}

	for _, tc := range []struct{ name, fields, key string }{
		{"v3 key", pgpvV3Valid, pgpvPgp2Fpr},
		{"v4 key, MD5", pgpvMD5Valid, pgpvKeyFpr},
	} {
		t.Run("dreaderd newgroup, "+tc.name, func(t *testing.T) {
			s, st := pgpvSite(t, "newgroup:*:*:verify-"+tc.key+"=cg.log\n", map[string]string{"pgpverifyargs": pgpvGpgv1(t, tc.fields)},
				fmt.Sprintf("exec %s \"$@\"", pgpverify))
			pgpvStartReader(t, s)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, "pgp header parsing failed, or verifier not runnable")
		})
	}

	v3Checkgroups := cgLogLine + "checkgroups:*:*:doit\ncheckgroups:*:e2e.*:verify-" + pgpvPgp2Fpr + "\n" + cgGroupLines
	cgArt := func(t *testing.T) []string {
		return cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"}, "e2e.test\tThe test group.", "e2e.new\tNew.")
	}
	t.Run("dreaderd checkgroups, v3 key", func(t *testing.T) {
		s, st := pgpvSite(t, v3Checkgroups, map[string]string{"pgpverifyargs": pgpvGpgv1(t, pgpvV3Valid)},
			fmt.Sprintf("exec %s \"$@\"", pgpverify))
		pgpvStartReader(t, s)
		log := pgpvFeed(t, s, st, cgArt(t))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		if !strings.Contains(log, "cannot verify, groups left alone (newsgroups e2e.*)") {
			t.Errorf("control log:\n%s", log)
		}
	})

	v3Line := ">> verify-" + pgpvPgp2Fpr + " names a version 3 (PGP 2.x) key fingerprint (32 hex digits): not supported"
	for _, tc := range []struct{ name, fpr string }{
		{"answer by the v3 key", pgpvPgp2Fpr},
		{"answer by a v4 key", pgpvKeyFpr},
	} {
		t.Run("dreaderd newgroup, verify-<32 digits>, "+tc.name, func(t *testing.T) {
			s, st := pgpvSite(t, "newgroup:*:*:verify-"+pgpvPgp2Fpr+"=cg.log\n", nil,
				"cat > /dev/null", "echo "+tc.fpr, "echo e2e-key", "exit 0")
			pgpvStartReader(t, s)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, v3Line)
		})
	}
	t.Run("dreaderd checkgroups, verify-<32 digits>, answer by the v3 key", func(t *testing.T) {
		s, st := pgpvSite(t, v3Checkgroups, nil, "cat > /dev/null", "echo "+pgpvPgp2Fpr, "echo e2e-key", "exit 0")
		pgpvStartReader(t, s)
		log := pgpvFeed(t, s, st, cgArt(t))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		for _, w := range []string{v3Line, "cannot verify, groups left alone (newsgroups e2e.*)"} {
			if !strings.Contains(log, w) {
				t.Errorf("control log without %q:\n%s", w, log)
			}
		}
	})
}

// TestPgpverifyReaderSigchldIgnored: dreaderd started with SIGCHLD ignored (through the C
// wrapper) uses the default SIGCHLD handling, so it reads the exit status of the pgpverify it
// runs, as when it is started with the default handling. The stand-in dbin/pgpverify prints
// e2e-key and exits 0 (the newgroup is verified, e2e.new made) or 3 (not verified: "pgp
// signature bad", e2e.new not made).
//
// The exit 3 subtest fails on 9d6959ef (e2e.new is made); the exit 0 subtest passes there too.
func TestPgpverifyReaderSigchldIgnored(t *testing.T) {
	wrapper := pgpvIgnoreChldWrapper(t)
	for _, tc := range []struct {
		code int
		made bool
		log  string
	}{
		{0, true, ">> pgp verification required, validated ok"},
		{3, false, "pgp signature bad, or signer key not in keyring"},
	} {
		t.Run(fmt.Sprintf("pgpverify exit %d", tc.code), func(t *testing.T) {
			s, st := pgpvSite(t, pgpvNewgroupCtl, nil, "cat > /dev/null", pgpvEchoSigner, fmt.Sprintf("exit %d", tc.code))
			pgpvStartReaderSigchldIgnored(t, s, wrapper)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), tc.made, tc.log)
		})
	}
}

// pgpvWaitFaultSource is an LD_PRELOAD library whose waitpid(), while the file named by
// WAITFAULT_FLAG exists, reaps the child as usual but then fails with ECHILD and leaves *status
// as it was, as a waitpid() that gives no status does. Each such result is marked (shim_mark).
// Calls with options other than 0 or WNOHANG, or for any child (pid -1 or less), go through.
const pgpvWaitFaultSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>
/*MARK*/
pid_t
waitpid(pid_t pid, int *status, int options)
{
    static pid_t (*real)(pid_t, int *, int);
    const char *flag = getenv("WAITFAULT_FLAG");
    int saved = 0;
    pid_t r;

    if (real == NULL)
	real = (pid_t (*)(pid_t, int *, int))dlsym(RTLD_NEXT, "waitpid");
    if (status != NULL)
	saved = *status;
    r = real(pid, status, options);
    if (r > 0 && pid > 0 && (options == 0 || options == WNOHANG) && flag != NULL && access(flag, F_OK) == 0) {
	if (status != NULL)
	    *status = saved;
	shim_mark("waitpid of %ld: no status (ECHILD)", (long)r);
	errno = ECHILD;
	return -1;
    }
    return r;
}
`

// pgpvWaitFault builds pgpvWaitFaultSource and returns the environment that loads it armed,
// and the mark file.
func pgpvWaitFault(t *testing.T) ([]string, string) {
	t.Helper()
	so := preloadShim(t, "waitfault", withMark(pgpvWaitFaultSource))
	dir := t.TempDir()
	flag := filepath.Join(dir, "armed")
	mark := filepath.Join(dir, "mark")
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{lockFaultEnv(so), "WAITFAULT_FLAG=" + flag, "SHIM_MARK=" + mark}, mark
}

// pgpvBuiltinsOnly are the lines of a stand-in pgpverify that reads the article and prints
// e2e-key with shell builtins only, so the shell itself never waits for a child (the preloaded
// waitpid() acts in every process that loads it).
var pgpvBuiltinsOnly = []string{"while IFS= read -r l; do :; done", pgpvEchoSigner, "exit 0"}

// TestPgpverifyWaitStatusUnreadable: a verifier run whose exit status cannot be read is not
// verified. A preloaded waitpid() (pgpvWaitFaultSource) reaps the child and then reports ECHILD
// with no status.
//   - pgpverify, with a stand-in gpgv that prints a GOODSIG line for e2e-key and exits 0 (shell
//     builtins only), run on testdata/pgp/good.art: it prints nothing, says "cannot get the exit
//     status of" on standard error and exits 2.
//   - dreaderd, with a stand-in dbin/pgpverify that prints e2e-key and exits 0 (builtins
//     only): a newgroup is not acted on (control log "cannot get the exit status of the pgp
//     verification program", general log "cannot get the exit status of .../dbin/pgpverify:
//     <reason>"), and
//     a checkgroups verify-e2e-key line leaves its groups alone ("cannot verify, groups left
//     alone").
//
// Skipped where LD_PRELOAD shims do not run. All three fail on 9d6959ef (pgpverify prints
// e2e-key and exits 0; e2e.new is made).
func TestPgpverifyWaitStatusUnreadable(t *testing.T) {
	const why = "cannot get the exit status of the pgp verification program"

	t.Run("pgpverify", func(t *testing.T) {
		env, mark := pgpvWaitFault(t)
		gpgv := pgpvScript(t, t.TempDir(), "gpgv-goodsig", "echo '[GNUPG:] GOODSIG 0123456789ABCDEF e2e-key'",
			"echo '[GNUPG:] VALIDSIG "+pgpvKeyFpr+" 2026-12-08 1796731200 0 4 0 22 10 01 "+pgpvKeyFpr+"'", "exit 0")
		cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), gpgv)
		cmd.Env = append(append(os.Environ(), env...), pgpverifyConfig(t))
		cmd.Stdin = bytes.NewReader(pgpGoodArt)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		got := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != 2 || out.Len() != 0 || !strings.Contains(errb.String(), "pgpverify: cannot get the exit status of "+gpgv) {
			t.Errorf("exit status %d, stdout %q, stderr %q, want 2, nothing and %q", got, out.String(), errb.String(),
				"pgpverify: cannot get the exit status of "+gpgv)
		}
		if len(shimMarked(mark, "no status")) == 0 {
			t.Errorf("the preloaded waitpid() did not act")
		}
	})

	t.Run("dreaderd newgroup", func(t *testing.T) {
		env, mark := pgpvWaitFault(t)
		s, st := pgpvSite(t, pgpvNewgroupCtl, map[string]string{"path_generallog": "%s/general.log"}, pgpvBuiltinsOnly...)
		s.Env = append(s.Env, env...)
		pgpvStartReader(t, s)
		pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, ">> unable to execute control ("+why)
		if countLogLines(generalLog(s), "cannot get the exit status of ", "/dbin/pgpverify: ") != 1 {
			t.Errorf("general log without one \"cannot get the exit status of .../dbin/pgpverify: <reason>\":\n%s", generalLog(s))
		}
		if len(shimMarked(mark, "no status")) == 0 {
			t.Errorf("the preloaded waitpid() did not act")
		}
	})

	t.Run("dreaderd checkgroups", func(t *testing.T) {
		env, _ := pgpvWaitFault(t)
		s, st := pgpvSite(t, cgLogLine+"checkgroups:*:*:verify-e2e-key\n"+cgGroupLines, nil, pgpvBuiltinsOnly...)
		s.Env = append(s.Env, env...)
		pgpvStartReader(t, s)
		log := pgpvFeed(t, s, st, cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"},
			"e2e.test\tThe test group.", "e2e.new\tNew."))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		if !strings.Contains(log, "cannot verify, groups left alone (newsgroups *): "+why) {
			t.Errorf("control log:\n%s", log)
		}
	})
}

// TestReaderSigchldIgnoredWorkerReplaced: dreaderd started with SIGCHLD ignored (through the C
// wrapper) reaps its forks: a reader killed with SIGKILL is logged as "Lost reader process <pid>"
// and replaced by a new fork, as when dreaderd is started with the default handling.
//
// Fails on 9d6959ef (no "Lost reader process" line, no new fork).
func TestReaderSigchldIgnoredWorkerReplaced(t *testing.T) {
	wrapper := pgpvIgnoreChldWrapper(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
		Config: map[string]string{"readerforks": "1", "path_generallog": "%s/general.log"}})
	pgpvStartReaderSigchldIgnored(t, s, wrapper)
	main := s.Proc.Pid()
	reader := readerPids(t, s, 1)[0]
	initial := map[int]bool{}
	for _, p := range procChildren(t, main) {
		initial[p] = true
	}
	signalReader(t, s, reader, syscall.SIGKILL)
	lost := fmt.Sprintf("Lost reader process %d", reader)
	respawned := 0
	// An idle master sleeps up to 10s in select(): it may reap the reader only at the end of
	// one such sleep and fork the new one at the end of the next (20.25s on a loaded host).
	for deadline := time.Now().Add(35 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		for _, p := range procChildren(t, main) {
			if !initial[p] {
				respawned = p
			}
		}
		if respawned != 0 && strings.Contains(generalLog(s), lost) {
			break
		}
	}
	if respawned == 0 {
		t.Errorf("no new reader was forked after reader %d was killed", reader)
	}
	if !strings.Contains(generalLog(s), lost) {
		t.Errorf("general log without %q:\n%s", lost, generalLog(s))
	}
	c := s.Reader(t)
	c.ExpectCmd(205, "QUIT")
}
