package e2e

// pgpverify and dreaderd and the exit statuses of their verifier processes. pgpverify uses
// gpgv's exit status as part of its result, and dreaderd (lib/pgp.c) uses pgpverify's: a
// signer printed with a non-zero exit status, a verifier killed by a signal, or an exit status
// that cannot be read means the control message is not verified. pgpverify gets gpgv's exit
// status whatever SIGCHLD handling it was started with.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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

// pgpvGoodsigGpgv writes a stand-in gpgv into dir that prints a GOODSIG status line for the
// signer e2e-key, then exits with code, and returns its path.
func pgpvGoodsigGpgv(t *testing.T, dir string, code int) string {
	t.Helper()
	return pgpvScript(t, dir, fmt.Sprintf("gpgv-goodsig-exit%d", code),
		"echo '[GNUPG:] GOODSIG 0123456789ABCDEF e2e-key'", fmt.Sprintf("exit %d", code))
}

// pgpvNewgroupCtl is the dcontrol.ctl of these tests: a newgroup is acted on when pgpverify
// names the signer e2e-key, and logged to log/cg.log (cgDone).
const pgpvNewgroupCtl = "newgroup:*:*:verify-e2e-key=cg.log\n"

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
// verifiers of these tests do not check the signature itself).
func pgpvNewgroup(t *testing.T) []string {
	t.Helper()
	a := controlArticle(t, "newgroup e2e.new", "For your newsgroups file:", "e2e.new\tNew.")
	return append(a[:4:4], append([]string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID e2e"}, a[4:]...)...)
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
	s.Proc = startOnListener(t, listenOn(t, s.Addr), o, s.Addr)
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

// TestPgpverifyExitStatusDecides: dreaderd acts on a newgroup with a verify-e2e-key line only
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
			s, st := pgpvSite(t, pgpvNewgroupCtl, nil, "cat > /dev/null", "echo e2e-key", tc.last)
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

// TestPgpverifySigchldIgnored: pgpverify started with SIGCHLD ignored (through a C wrapper the
// test compiles, which sets SIG_IGN and execs it) gets gpgv's exit status, as when it is started
// with the default handling. A stand-in gpgv prints a GOODSIG line for e2e-key and exits 0 or 1.
//   - pgpverify run on testdata/pgp/good.art: with exit 0 it prints e2e-key and exits 0; with
//     exit 1 it prints nothing and exits 3.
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
			wantCode, wantOut := 0, "e2e-key\n"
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

// TestPgpverifyStatusUnreadable: dreaderd started with SIGCHLD ignored (through the C wrapper)
// cannot read the exit status of the pgpverify it runs, and a run whose exit status cannot be
// read is not verified, whatever pgpverify printed. The stand-in dbin/pgpverify prints e2e-key
// and exits 0 or 3.
//   - newgroup: e2e.new is not made, the control log says "cannot get the exit status of the
//     pgp verification program".
//   - checkgroups with a verify-e2e-key line that lists e2e.new: the line cannot verify and
//     leaves its groups alone ("cannot verify, groups left alone"), e2e.new is not made.
//
// All fail on 9d6959ef (e2e.new is made).
func TestPgpverifyStatusUnreadable(t *testing.T) {
	wrapper := pgpvIgnoreChldWrapper(t)
	const why = "cannot get the exit status of the pgp verification program"

	for _, code := range []int{0, 3} {
		t.Run(fmt.Sprintf("newgroup, pgpverify exit %d", code), func(t *testing.T) {
			s, st := pgpvSite(t, pgpvNewgroupCtl, nil, "cat > /dev/null", "echo e2e-key", fmt.Sprintf("exit %d", code))
			pgpvStartReaderSigchldIgnored(t, s, wrapper)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), false, ">> unable to execute control ("+why)
		})
	}

	t.Run("checkgroups, pgpverify exit 0", func(t *testing.T) {
		s, st := pgpvSite(t, cgLogLine+"checkgroups:*:*:verify-e2e-key\n"+cgGroupLines, nil,
			"cat > /dev/null", "echo e2e-key", "exit 0")
		pgpvStartReaderSigchldIgnored(t, s, wrapper)
		log := pgpvFeed(t, s, st, cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID e2e"},
			"e2e.test\tThe test group.", "e2e.new\tNew."))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		if !strings.Contains(log, "cannot verify, groups left alone (newsgroups *): "+why) {
			t.Errorf("control log:\n%s", log)
		}
	})
}
