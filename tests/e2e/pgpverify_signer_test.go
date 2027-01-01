package e2e

// A verify-<name> line of dcontrol.ctl names the signing key by its whole user ID (one without
// spaces) or by the e-mail address between "<" and ">" at the end of it, as gpgv reports it (the
// key's primary user ID), and accepts any key in the keyring with that name: while a hierarchy
// changes keys, its old and new key both work. Before (6dbb63ff), the word after "verify-" was
// compared with the first word of the signer's user ID only, so any key in the keyring whose user
// ID starts with that word passed, also the key of another hierarchy; on d0b72220 a name passed
// only when the signer was the only key in the keyring with it, which pgpverify found by listing
// the keyring with the gpg beside gpgv. pgpverify prints the fingerprint of the signing key's
// primary key, then a line for each of the key's names (its whole user ID when that has no space,
// then the address), the name alone; it does not list the keyring. dreaderd compares, for
// newgroup, rmgroup and checkgroups (also where a checkgroups decides whether a newgroup or
// rmgroup would be allowed): a verify-<fingerprint> line with the fingerprint, one key; a
// verify-<name> line with the names, byte for byte. The first word of a longer user ID is no name.
//
// testdata/pgpsigner holds throwaway ed25519 keys (the secret keys were not kept) and control
// messages they signed the way signcontrol does:
//   - key A, user ID "Control <control@sig.example>": the hierarchy's key (sigFprA);
//   - key B, user ID "Control Evil <control@evil.example>": another key whose user ID starts with
//     the same word (sigFprB);
//   - key S, user ID "subkey-signer <sub@sig.example>": a certify-only primary key (sigFprS) whose
//     signing subkey (sigFprSSub) signed newgroup-subkey.art.
//   - key M, user IDs "Other Hierarchy <other@multi.example>" and "Control Alias
//     <control@multi.example>": a key whose second user ID starts with the word (sigFprM).
//   - key C, user ID "Control Something <foo-control@example.org>": a key named by its address
//     (sigFprC, sigAddrC);
//   - key D, user ID "Control Other <bar@example.org>": another key with an address (sigFprD);
//   - key E, user ID "baz@example.org": a user ID that is only an address (sigFprE).
//   - key F, user ID "Control Again <foo-control@example.org>": a second key with C's address
//     (sigFprF);
//   - key G, user IDs "Other Key <other-key@example.org>" (primary) and "Control Something
//     <foo-control@example.org>": C's address in a second user ID (sigFprG).
//   - key H, user ID "Baz Twin <baz@example.org>": E's address between "<" and ">" (sigFprH).
// trustedkeys.gpg has A, B and S; only-control.gpg only A; only-evil.gpg only B; only-subkey.gpg
// only S; multi-uid.gpg only M; addr-something.gpg only C; addr-other.gpg only D; addr-bare.gpg
// only E; addr-again.gpg only F; addr-second.gpg only G; addr-twin.gpg only H (sigKeyring joins
// them with "+"). The messages: newgroup sig.new, rmgroup sig.old and a checkgroups listing
// sig.test and sig.new, each signed by A and by B, all with From: Control <control@sig.example>;
// the same three signed by C, a newgroup signed by each of D, E, F, G and H, and a checkgroups
// signed by H, with From: the signer's (primary) user ID. TestControlVerifyRollover makes its
// keys and messages at run time.
//
// On 6dbb63ff, before this change, pgpverify printed the user ID word first, so every test of its
// answer fails there; the notes at each test say where dreaderd's decisions differ, on 6dbb63ff
// and on d0b72220.

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

//go:embed testdata/pgpsigner
var sigFS embed.FS

const (
	sigFprA    = "D938168997000C535622797494EF7A2CE79019CC"
	sigFprB    = "A3D75F4581048E776953924CE4BE24596D3F8CE3"
	sigFprS    = "3D37FEC863ED4680EDD6E16429891A6C42AE8DA7"
	sigFprSSub = "B5577BFFB2FB8D3E7040A07D0DFE8A2A9A5D838E"
	sigFprM    = "AB8FAB801FDEA8D6C2A9EF2D45A2DE1A98A886DC"
	sigFprC    = "CE99E2542D7AA08CF7B556CF0D4033898FF83343"
	sigFprD    = "33622BF86B641EADA30BC45EA68DCC6A8D6ABE1B"
	sigFprE    = "2687FEA9AFCEEFCA53DCBB411D070CEA59356B51"
	sigFprF    = "B59C80D62F7350B2FDA8A67DE3658F4FEA8D963A"
	sigFprG    = "DC675786F18BE71A7445D87BA8CA0BD441B6D476"
	sigFprH    = "6F5442F7E41AE78EC418490B752BB869667344AA"
	sigAddrA   = "control@sig.example"
	sigAddrC   = "foo-control@example.org"
	sigAddrE   = "baz@example.org"
)

// sigOut is pgpverify's answer for a good signature by the key fpr: the fingerprint, then the
// lines of its names, each the name alone.
func sigOut(fpr string, names ...string) string {
	return fpr + "\n" + strings.Join(append(names, ""), "\n")
}

// sigGpgvPath returns the gpgv pgpverify runs when pgpverifyargs names none: the first of gpgv2,
// gpgv and gpgv1 in its directories (FindGpgv() in util/pgpverify.c), or "".
func sigGpgvPath() string {
	for _, n := range []string{"gpgv2", "gpgv", "gpgv1"} {
		for _, d := range []string{"/usr/bin", "/usr/local/bin", "/opt/local/bin", "/usr/pkg/bin", "/opt/ooce/bin"} {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				return filepath.Join(d, n)
			}
		}
	}
	return ""
}

// sigNeedEd25519 skips the test unless that gpgv can check the signatures of the ed25519 keys of
// testdata/pgpsigner and testdata/pgp, and of the keys gpg makes at run time (ed25519 with GnuPG
// 2.3 and later): GnuPG 2.1 or later, by the first line of its --version output. gpgv 1.4 reads no
// ed25519 key, so there these cases would fail for the verifier, not for pgpverify or dreaderd.
// Cases with a stand-in verifier need no such gpgv and are not skipped.
func sigNeedEd25519(t *testing.T) {
	t.Helper()
	gpgv := sigGpgvPath()
	if gpgv == "" {
		t.Skip("no gpgv")
	}
	out, err := exec.Command(gpgv, "--version").Output()
	first, _, _ := strings.Cut(string(out), "\n") // "gpgv (GnuPG) 2.4.7"
	var major, minor int
	f := strings.Fields(first)
	if err != nil || len(f) == 0 || !strings.Contains(first, "GnuPG") {
		t.Skipf("%s --version gives no GnuPG version (%q, %v): the ed25519 test keys need gpgv 2.1 or later", gpgv, first, err)
	}
	if n, _ := fmt.Sscanf(f[len(f)-1], "%d.%d", &major, &minor); n != 2 || major < 2 || major == 2 && minor < 1 {
		t.Skipf("%s is %q: the ed25519 test keys need gpgv 2.1 or later (GnuPG 1.4 cannot check them)", gpgv, first)
	}
}

// sigGpgvMarkGpg returns a gpgv for pgpverify (a link to the gpgv it would find, gpgv2, gpgv or
// gpgv1 in its directories) with a stand-in gpg beside it that writes its arguments to the file
// mark (returned too) and fails: pgpverify does not run gpg, so mark is never made. The test is
// skipped unless that gpgv can check the ed25519 test keys (sigNeedEd25519).
func sigGpgvMarkGpg(t *testing.T) (gpgv, mark string) {
	t.Helper()
	sigNeedEd25519(t)
	found := sigGpgvPath()
	dir := t.TempDir()
	gpgv, mark = filepath.Join(dir, "gpgv"), filepath.Join(t.TempDir(), "gpg-ran")
	if err := os.Symlink(found, gpgv); err != nil {
		t.Fatal(err)
	}
	pgpvScript(t, dir, "gpg", "echo \"$*\" >> "+mark, "exit 2")
	return gpgv, mark
}

// sigNoGpgRun fails the test when the stand-in gpg of sigGpgvMarkGpg ran.
func sigNoGpgRun(t *testing.T, mark string) {
	t.Helper()
	if b, err := os.ReadFile(mark); err == nil {
		t.Errorf("pgpverify ran the gpg beside gpgv: %q", b)
	}
}

// sigFile returns the bytes of testdata/pgpsigner/<name>.
func sigFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := sigFS.ReadFile("testdata/pgpsigner/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sigArticle returns the lines of testdata/pgpsigner/<name>.art.
func sigArticle(t *testing.T, name string) []string {
	t.Helper()
	return strings.Split(strings.TrimSuffix(string(sigFile(t, name+".art")), "\n"), "\n")
}

// sigKeyring writes testdata/pgpsigner/<name> to a temporary file and returns its path. A name
// "a.gpg+b.gpg" joins the keyrings (a classic keyring is a sequence of keys).
func sigKeyring(t *testing.T, name string) string {
	t.Helper()
	var ring []byte
	for _, n := range strings.Split(name, "+") {
		ring = append(ring, sigFile(t, n)...)
	}
	p := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(p, ring, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// sigSite starts a reader site with the groups (and e2e.test), dcontrol.ctl cgLogLine + rules,
// and pgpverify (the real one, with gpgv) using the keyring <keyring> of testdata/pgpsigner.
// config is added to diablo.config. Without a pgpverifyargs in config, pgpverify runs the gpgv it
// finds on the ed25519 test keys, so the test is skipped unless that gpgv can check them
// (sigNeedEd25519); a caller that names a verifier in pgpverifyargs decides for itself.
func sigSite(t *testing.T, keyring string, groups []string, rules string, config map[string]string) (*Site, *fakeserver.Store) {
	t.Helper()
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	if _, ok := config["pgpverifyargs"]; !ok {
		sigNeedEd25519(t)
	}
	cfg := map[string]string{"pgpverifyargs": "-k " + sigKeyring(t, keyring)}
	for k, v := range config {
		cfg[k] = v
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{"e2e.test"}, groups...),
		Files: map[string]string{"dcontrol.ctl": cgLogLine + rules}, Config: cfg, NoStart: true})
	linkBin(t, s) // dreaderd runs path_home/dbin/pgpverify
	_, port, err := net.SplitHostPort(s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	startReader(t, s, "[127.0.0.1]:"+port)
	return s, st
}

// sigRun feeds the article <art> of testdata/pgpsigner to a new sigSite and checks which groups
// exist afterwards, and that the control log has each of inLog.
func sigRun(t *testing.T, keyring, art string, groups []string, rules string, config map[string]string,
	present, absent []string, inLog ...string) string {
	t.Helper()
	return sigRunArticle(t, keyring, sigArticle(t, art), groups, rules, config, present, absent, inLog...)
}

// sigRunArticle is sigRun for the article art.
func sigRunArticle(t *testing.T, keyring string, art, groups []string, rules string, config map[string]string,
	present, absent []string, inLog ...string) string {
	t.Helper()
	s, st := sigSite(t, keyring, groups, rules, config)
	feedReader(t, s, st, "e2e.test", art)
	log := cgDone(t, s)
	cgWant(t, s, log, present, absent)
	for _, w := range inLog {
		if !strings.Contains(log, w) {
			t.Errorf("control log without %q:\n%s", w, log)
		}
	}
	return log
}

// runPgpverifyKeyring runs pgpverify -k keyring [args] on art and returns stdout, stderr and the
// exit status.
func runPgpverifyKeyring(t *testing.T, art []byte, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), args...)
	cmd.Env = append(os.Environ(), pgpverifyConfig(t))
	cmd.Stdin = bytes.NewReader(art)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errb.String(), ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), 0
}

// sigValidA is the VALIDSIG status line a stand-in gpgv prints for a signature by key A.
const sigValidA = "[GNUPG:] VALIDSIG " + sigFprA + " 2026-12-08 1796731200 0 4 0 22 10 01 " + sigFprA

// sigStandinGoodsig writes a stand-in gpgv into a new directory that reports a good signature by
// key A whose user ID is uid, and returns its path. uid must not hold a single quote.
func sigStandinGoodsig(t *testing.T, uid string) string {
	t.Helper()
	return pgpvScript(t, t.TempDir(), "gpgv",
		"printf '%s\\n' '[GNUPG:] GOODSIG 94EF7A2CE79019CC "+uid+"'",
		"echo '"+sigValidA+"'",
		"exit 0")
}

// TestPgpverifySignerFingerprint: pgpverify (gpgv) prints the fingerprint of the signer's primary
// key first, also when a signing subkey made the signature (its names follow: TestPgpverifyNames).
// Fails on 6dbb63ff: the user ID word came first.
func TestPgpverifySignerFingerprint(t *testing.T) {
	sigNeedEd25519(t)
	keyring := sigKeyring(t, "trustedkeys.gpg")
	for _, c := range []struct{ art, fpr string }{
		{"newgroup-A", sigFprA},
		{"newgroup-B", sigFprB},
		{"newgroup-subkey", sigFprS},
	} {
		t.Run(c.art, func(t *testing.T) {
			out, errOut, code := runPgpverifyKeyring(t, sigFile(t, c.art+".art"), "-k", keyring)
			if code != 0 || !strings.HasPrefix(out, c.fpr+"\n") {
				t.Errorf("exit status %d, stdout %q; want 0 and %q first (stderr %q)", code, out, c.fpr, errOut)
			}
		})
	}
}

// TestPgpverifyNames: after the fingerprint pgpverify prints the signer's names, each alone on its
// line. A, B and S have user IDs with spaces, so their only name is the address; a key whose user
// ID only starts with the same first word (B for A, M's second user ID) changes nothing.
// pgpverify does not run gpg: the gpgv it runs has a stand-in gpg beside it that would leave a
// mark, and nothing goes to standard error. Fails on d0b72220: there pgpverify listed the keyring
// with that gpg, which failed, so it said so on standard error (and on 6dbb63ff the answer was the
// word "Control").
func TestPgpverifyNames(t *testing.T) {
	gpgv, mark := sigGpgvMarkGpg(t)
	for _, c := range []struct{ name, keyring, art, want string }{
		{"the only key with the address", "trustedkeys.gpg", "newgroup-A", sigOut(sigFprA, sigAddrA)},
		{"another key with the same first word signed", "trustedkeys.gpg", "newgroup-B", sigOut(sigFprB, "control@evil.example")},
		{"the first word in another key's second user ID", "only-control.gpg+multi-uid.gpg", "newgroup-A", sigOut(sigFprA, sigAddrA)},
		{"subkey signature", "trustedkeys.gpg", "newgroup-subkey", sigOut(sigFprS, "sub@sig.example")},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, errOut, code := runPgpverifyKeyring(t, sigFile(t, c.art+".art"), "-k", sigKeyring(t, c.keyring), gpgv)
			if code != 0 || out != c.want || errOut != "" {
				t.Errorf("exit status %d, stdout %q, stderr %q; want 0, %q and nothing", code, out, errOut, c.want)
			}
		})
	}
	sigNoGpgRun(t, mark)
}

// TestPgpverifyOneSignature: an X-PGP-Sig carries one signature. When the verifier reports two
// good signatures, the user ID and the fingerprint could be of different keys: pgpverify exits 3
// and prints nothing. A good signature without a fingerprint (no VALIDSIG line) cannot be checked
// against any verify- line: exit 2, nothing printed. "one" and "no VALIDSIG" fail on 6dbb63ff
// (the old answer; exit 0 with the word and the address).
func TestPgpverifyOneSignature(t *testing.T) {
	good := "echo '[GNUPG:] GOODSIG 94EF7A2CE79019CC Control <control@sig.example>'"
	valid := "echo '" + sigValidA + "'"
	goodB := "echo '[GNUPG:] GOODSIG E4BE24596D3F8CE3 Control Evil <control@evil.example>'"
	validB := "echo '[GNUPG:] VALIDSIG " + sigFprB + " 2026-12-08 1796731200 0 4 0 22 10 01 " + sigFprB + "'"
	for _, c := range []struct {
		name  string
		lines []string
		code  int
		out   string
	}{
		{"one", []string{good, valid}, 0, sigOut(sigFprA, sigAddrA)},
		{"two keys", []string{good, valid, goodB, validB}, 3, ""},
		{"two GOODSIG", []string{good, goodB, valid}, 3, ""},
		{"two VALIDSIG", []string{good, valid, validB}, 3, ""},
		{"VALIDSIG without a fingerprint", []string{good, "echo '[GNUPG:] VALIDSIG nothex'"}, 3, ""},
		{"no VALIDSIG", []string{good}, 2, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			gpgv := pgpvScript(t, t.TempDir(), "gpgv", append(c.lines, "exit 0")...)
			out, errOut, code := runPgpverifyKeyring(t, pgpGoodArt, gpgv)
			if code != c.code || out != c.out {
				t.Errorf("exit status %d, stdout %q; want %d and %q (stderr %q)", code, out, c.code, c.out, errOut)
			}
			if c.name == "no VALIDSIG" && !strings.Contains(errOut, "no key fingerprint") {
				t.Errorf("stderr %q, want \"no key fingerprint\"", errOut)
			}
		})
	}
}

// TestControlVerifyFingerprint: a verify-<fingerprint> line acts on a newgroup, rmgroup or
// checkgroups signed by that key only, not on one signed by another key in the keyring whose user
// ID starts with the same word. A checkgroups creates and removes groups only where the newgroup
// and rmgroup lines name the key that signed it. A signing subkey counts for its primary key.
// Fails before the fix: every verify-<fingerprint> line was compared with the word "Control" and
// nothing was acted on.
func TestControlVerifyFingerprint(t *testing.T) {
	cgRules := func(cg, grp string) string {
		return "checkgroups:*:sig.*:verify-" + cg + "\nnewgroup:*:sig.*:verify-" + grp + "\nrmgroup:*:sig.*:verify-" + grp + "\n"
	}
	for _, c := range []struct {
		name, art, rules string
		groups           []string
		present, absent  []string
		inLog            string
	}{
		{"newgroup by the key named", "newgroup-A", "newgroup:*:sig.*:verify-" + sigFprA + "\n", nil,
			[]string{"sig.new"}, nil, ""},
		{"newgroup by another key with the same word", "newgroup-B", "newgroup:*:sig.*:verify-" + sigFprA + "\n", nil,
			nil, []string{"sig.new"}, "key fingerprint did not match"},
		{"newgroup, fingerprint in lower case", "newgroup-A", "newgroup:*:sig.*:verify-" + strings.ToLower(sigFprA) + "\n", nil,
			[]string{"sig.new"}, nil, ""},
		{"rmgroup by the key named", "rmgroup-A", "rmgroup:*:sig.*:verify-" + sigFprA + "\n", []string{"sig.old"},
			nil, []string{"sig.old"}, ""},
		{"rmgroup by another key with the same word", "rmgroup-B", "rmgroup:*:sig.*:verify-" + sigFprA + "\n", []string{"sig.old"},
			[]string{"sig.old"}, nil, "key fingerprint did not match"},
		{"checkgroups by the key named", "checkgroups-A", cgRules(sigFprA, sigFprA), []string{"sig.test", "sig.old"},
			[]string{"sig.test", "sig.new"}, []string{"sig.old"}, ">> Checkgroups: verified (newsgroups sig.*)"},
		{"checkgroups by another key with the same word", "checkgroups-B", cgRules(sigFprA, sigFprA), []string{"sig.test", "sig.old"},
			[]string{"sig.test", "sig.old"}, []string{"sig.new"}, "key fingerprint did not match"},
		{"checkgroups, newgroup and rmgroup lines name another key", "checkgroups-A", cgRules(sigFprA, sigFprB), []string{"sig.test", "sig.old"},
			[]string{"sig.test", "sig.old"}, []string{"sig.new"}, "not allowed by the newgroup/rmgroup lines"},
		{"checkgroups, the same key in lower case on the newgroup lines", "checkgroups-A", cgRules(sigFprA, strings.ToLower(sigFprA)), []string{"sig.test", "sig.old"},
			[]string{"sig.test", "sig.new"}, []string{"sig.old"}, ""},
		{"subkey signature, primary key named", "newgroup-subkey", "newgroup:*:sig.*:verify-" + sigFprS + "\n", nil,
			[]string{"sig.new"}, nil, ""},
		{"subkey signature, subkey named", "newgroup-subkey", "newgroup:*:sig.*:verify-" + sigFprSSub + "\n", nil,
			nil, []string{"sig.new"}, "key fingerprint did not match"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var in []string
			if c.inLog != "" {
				in = []string{c.inLog}
			}
			sigRun(t, "trustedkeys.gpg", c.art, c.groups, c.rules, nil, c.present, c.absent, in...)
		})
	}
}

// TestControlVerifyName: a verify-<name> line acts when the name is the signer's whole user ID or
// the address in it; the first word of a longer user ID is no name. A's user ID is "Control <control@sig.example>": with only A (and
// S) in the keyring, verify-control@sig.example acts on A's newgroup, rmgroup and checkgroups, and
// verify-Control does not ("label did not match"; a checkgroups line is skipped); neither does it
// for B ("Control Evil <control@evil.example>") when B is the only key in the keyring. E's user ID
// is "baz@example.org", a name as a whole. A checkgroups acts on a group only when its newgroup or
// rmgroup line accepts the key that signed the checkgroups: the address and the fingerprint of A
// name the same key, in either order; the first word, or another key's fingerprint, does not.
// pgpverify needs no gpg: with a gpgv whose gpg beside it fails (sigGpgvMarkGpg) the address line
// acts. A stand-in gpgv that reports A's signature with the user ID "Control" makes verify-Control
// act; with "Control <control@sig.example>" it does not. On 6dbb63ff the verify-Control cases were
// acted on (A or B the only key with the word), and so were the checkgroups changes allowed by
// verify-Control lines. On d0b72220 the line was refused with the failing gpg ("could not be
// listed"), and so was verify-Control for the stand-in gpgv (no gpg beside it).
func TestControlVerifyName(t *testing.T) {
	unique := "only-control.gpg+only-subkey.gpg"
	cg := func(cgKey, grpKey string) string {
		return "checkgroups:*:sig.*:verify-" + cgKey + "\nnewgroup:*:sig.*:verify-" + grpKey + "\nrmgroup:*:sig.*:verify-" + grpKey + "\n"
	}
	verified := ">> Checkgroups: verified (newsgroups sig.*)"
	notAllowed := "1 to add, 0 to change, 1 to remove: not allowed by the newgroup/rmgroup lines"
	t.Run("newgroup by the address", func(t *testing.T) {
		sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-"+sigAddrA+"\n", nil, []string{"sig.new"}, nil)
	})
	t.Run("rmgroup by the address", func(t *testing.T) {
		sigRun(t, unique, "rmgroup-A", []string{"sig.old"}, "rmgroup:*:sig.*:verify-"+sigAddrA+"\n", nil, nil, []string{"sig.old"})
	})
	t.Run("checkgroups by the address", func(t *testing.T) {
		sigRun(t, unique, "checkgroups-A", []string{"sig.test", "sig.old"}, cg(sigAddrA, sigAddrA), nil,
			[]string{"sig.test", "sig.new"}, []string{"sig.old"}, verified)
	})
	t.Run("newgroup by the whole user ID", func(t *testing.T) {
		sigRun(t, "addr-bare.gpg+trustedkeys.gpg", "newgroup-E", nil, "newgroup:*:sig.*:verify-"+sigAddrE+"\n", nil, []string{"sig.new"}, nil)
	})
	t.Run("newgroup by the first word", func(t *testing.T) {
		sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-Control\n", nil, nil, []string{"sig.new"},
			"pgp parsed ok, but label did not match")
	})
	t.Run("rmgroup by the first word", func(t *testing.T) {
		sigRun(t, unique, "rmgroup-A", []string{"sig.old"}, "rmgroup:*:sig.*:verify-Control\n", nil, []string{"sig.old"}, nil,
			"label did not match")
	})
	t.Run("checkgroups by the first word", func(t *testing.T) {
		sigRun(t, unique, "checkgroups-A", []string{"sig.test", "sig.old"}, cg("Control", "Control"), nil,
			[]string{"sig.test", "sig.old"}, []string{"sig.new"},
			">> Checkgroups: skipped (newsgroups sig.*): pgp parsed ok, but label did not match")
	})
	t.Run("newgroup by the first word, another hierarchy's key the only key with it", func(t *testing.T) {
		sigRun(t, "only-evil.gpg", "newgroup-B", nil, "newgroup:*:sig.*:verify-Control\n", nil, nil, []string{"sig.new"},
			"label did not match")
	})
	t.Run("newgroup by the address in other letter case", func(t *testing.T) {
		sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-Control@sig.example\n", nil, nil, []string{"sig.new"},
			"label did not match")
	})
	for _, c := range []struct {
		name, cgKey, grpKey string
		allowed             bool
	}{
		{"checkgroups by the address, newgroup and rmgroup lines by fingerprint", sigAddrA, sigFprA, true},
		{"checkgroups by fingerprint, newgroup and rmgroup lines by the address", sigFprA, sigAddrA, true},
		{"checkgroups by the address, newgroup and rmgroup lines by the first word", sigAddrA, "Control", false},
		{"checkgroups by fingerprint, newgroup and rmgroup lines by the first word", sigFprA, "Control", false},
		{"checkgroups by the address, newgroup and rmgroup lines name another key", sigAddrA, sigFprB, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.allowed {
				log := sigRun(t, unique, "checkgroups-A", []string{"sig.test", "sig.old"}, cg(c.cgKey, c.grpKey), nil,
					[]string{"sig.test", "sig.new"}, []string{"sig.old"}, verified)
				if strings.Contains(log, "not allowed by the newgroup/rmgroup lines") {
					t.Errorf("changes refused by the newgroup/rmgroup lines:\n%s", log)
				}
				return
			}
			sigRun(t, unique, "checkgroups-A", []string{"sig.test", "sig.old"}, cg(c.cgKey, c.grpKey), nil,
				[]string{"sig.test", "sig.old"}, []string{"sig.new"}, verified, notAllowed)
		})
	}
	t.Run("newgroup, the gpg beside gpgv fails", func(t *testing.T) {
		gpgv, mark := sigGpgvMarkGpg(t)
		args := map[string]string{"pgpverifyargs": "-k " + sigKeyring(t, unique) + " " + gpgv}
		sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-"+sigAddrA+"\n", args, []string{"sig.new"}, nil)
		sigNoGpgRun(t, mark)
	})
	for _, c := range []struct {
		name, uid string
		made      bool
	}{
		{"newgroup by the user ID Control, verify-Control", "Control", true},
		{"newgroup by the user ID Control <control@sig.example>, verify-Control", "Control <control@sig.example>", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := map[string]string{"pgpverifyargs": "-k " + sigKeyring(t, unique) + " " + sigStandinGoodsig(t, c.uid)}
			if c.made {
				sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-Control\n", args, []string{"sig.new"}, nil)
				return
			}
			sigRun(t, unique, "newgroup-A", nil, "newgroup:*:sig.*:verify-Control\n", args, nil, []string{"sig.new"},
				"pgp parsed ok, but label did not match")
		})
	}
}

// TestControlVerifyAddress: a verify-<address> line names the keys whose user ID ends with that
// e-mail address between "<" and ">" (as many lines of the hierarchies' published control.ctl do),
// compared whole and byte for byte, whichever key in the keyring it is. Key C ("Control Something
// <foo-control@example.org>") in a keyring where four keys have the first word Control (C, D, A,
// B): verify-foo-control@example.org acts on C's newgroup, rmgroup and checkgroups; not on D's
// newgroup ("Control Other <bar@example.org>"), and not for a part of the address, the address in
// other letter case, with its brackets, or the first word. When another key has the address too
// (F, "Control Again <foo-control@example.org>": a hierarchy's old and new key), the line acts on
// the newgroup of either and on C's checkgroups; so it does for C's newgroup when G has C's address
// in a second user ID, but not for G's own newgroup, as gpgv reports only G's primary user ID
// ("Other Key <other-key@example.org>"). The same across the two forms of an address: with E
// ("baz@example.org") and H ("Baz Twin <baz@example.org>"), verify-baz@example.org acts on the
// newgroup of E (by its whole user ID) and of H (by its address), and on H's checkgroups. A
// checkgroups by C acts on a group where the newgroup or rmgroup line names C by address or
// fingerprint, in either order, also an address F has too; not where it names D or the first
// word. Fails on d0b72220, where the line was refused as ambiguous whenever two keys had the
// address (F with C, G with C, E with H): the newgroups by C, F, E and H with two keys, and the
// checkgroups by C and by H. On 6dbb63ff the first word acted when C was the only key with it.
func TestControlVerifyAddress(t *testing.T) {
	all := "addr-something.gpg+addr-other.gpg+trustedkeys.gpg"
	onlyC := "addr-something.gpg+only-subkey.gpg"
	twoF := "addr-something.gpg+addr-again.gpg"
	twoG := "addr-something.gpg+addr-second.gpg"
	twoE := "addr-bare.gpg+addr-twin.gpg"
	newgroup := func(key string) string { return "newgroup:*:sig.*:verify-" + key + "\n" }
	cg := func(cgKey, grpKey string) string {
		return "checkgroups:*:sig.*:verify-" + cgKey + "\nnewgroup:*:sig.*:verify-" + grpKey + "\nrmgroup:*:sig.*:verify-" + grpKey + "\n"
	}
	verified := ">> Checkgroups: verified (newsgroups sig.*)"
	notAllowed := "1 to add, 0 to change, 1 to remove: not allowed by the newgroup/rmgroup lines"
	t.Run("rmgroup", func(t *testing.T) {
		sigRun(t, all, "rmgroup-C", []string{"sig.old"}, "rmgroup:*:sig.*:verify-"+sigAddrC+"\n", nil, nil, []string{"sig.old"})
	})
	for _, c := range []struct{ name, keyring, art, key string }{
		{"newgroup", all, "newgroup-C", sigAddrC},
		{"newgroup, two keys with the address, signed by C", twoF, "newgroup-C", sigAddrC},
		{"newgroup, two keys with the address, signed by the other", twoF, "newgroup-F", sigAddrC},
		{"newgroup, the address in a second user ID of another key", twoG, "newgroup-C", sigAddrC},
		{"newgroup by the key whose user ID is the address, another key with it between < and >", twoE, "newgroup-E", sigAddrE},
		{"newgroup by the key with the address, another key whose user ID is that address", twoE, "newgroup-H", sigAddrE},
		{"newgroup by the key with the address, the only key with it", "addr-twin.gpg+trustedkeys.gpg", "newgroup-H", sigAddrE},
	} {
		t.Run(c.name, func(t *testing.T) {
			sigRun(t, c.keyring, c.art, nil, newgroup(c.key), nil, []string{"sig.new"}, nil)
		})
	}
	for _, c := range []struct{ name, keyring, art, key string }{
		{"newgroup by another key with an address", all, "newgroup-D", sigAddrC},
		{"newgroup, a part of the address", all, "newgroup-C", "control@example.org"},
		{"newgroup, the address in other letter case", all, "newgroup-C", "Foo-Control@example.org"},
		{"newgroup, the address with its brackets", all, "newgroup-C", "<" + sigAddrC + ">"},
		{"newgroup, the first word, four keys have it", all, "newgroup-C", "Control"},
		{"newgroup, the first word, the only key with it", onlyC, "newgroup-C", "Control"},
		{"newgroup by the key whose second user ID has the address", twoG, "newgroup-G", sigAddrC},
	} {
		t.Run(c.name, func(t *testing.T) {
			sigRun(t, c.keyring, c.art, nil, newgroup(c.key), nil, nil, []string{"sig.new"}, "label did not match")
		})
	}
	for _, c := range []struct{ name, keyring, art, key string }{
		{"checkgroups", all, "checkgroups-C", sigAddrC},
		{"checkgroups, two keys with the address", twoF, "checkgroups-C", sigAddrC},
		{"checkgroups by the key with the address, another key whose user ID is that address", twoE, "checkgroups-H", sigAddrE},
	} {
		t.Run(c.name, func(t *testing.T) {
			sigRun(t, c.keyring, c.art, []string{"sig.test", "sig.old"}, cg(c.key, c.key), nil,
				[]string{"sig.test", "sig.new"}, []string{"sig.old"}, verified)
		})
	}
	for _, c := range []struct {
		name, keyring, cgKey, grpKey string
		allowed                      bool
	}{
		{"checkgroups by address, newgroup and rmgroup lines by fingerprint", all, sigAddrC, sigFprC, true},
		{"checkgroups by fingerprint, newgroup and rmgroup lines by address", all, sigFprC, sigAddrC, true},
		{"checkgroups by address, newgroup and rmgroup lines name another key by address", all, sigAddrC, "bar@example.org", false},
		{"checkgroups by address, newgroup and rmgroup lines name another key by fingerprint", all, sigAddrC, sigFprD, false},
		{"checkgroups by address, newgroup and rmgroup lines by the first word", onlyC, sigAddrC, "Control", false},
		{"checkgroups by fingerprint, newgroup and rmgroup lines by an address two keys have", twoF, sigFprC, sigAddrC, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.allowed {
				log := sigRun(t, c.keyring, "checkgroups-C", []string{"sig.test", "sig.old"}, cg(c.cgKey, c.grpKey), nil,
					[]string{"sig.test", "sig.new"}, []string{"sig.old"}, verified)
				if strings.Contains(log, "not allowed by the newgroup/rmgroup lines") {
					t.Errorf("changes refused by the newgroup/rmgroup lines:\n%s", log)
				}
				return
			}
			sigRun(t, c.keyring, "checkgroups-C", []string{"sig.test", "sig.old"}, cg(c.cgKey, c.grpKey), nil,
				[]string{"sig.test", "sig.old"}, []string{"sig.new"}, verified, notAllowed)
		})
	}
}

// TestPgpverifyAddress: the names pgpverify takes from the user ID gpgv reports: the whole user ID
// when it has no space and only bytes a verify- line can carry, then the address between "<" and
// ">" at its end. With the real gpgv: key C ("Control Something <foo-control@example.org>") in a
// keyring with D, A, B and S (four keys with the first word Control, C the only one with its
// address); C with F ("Control Again <foo-control@example.org>"), and C with G, whose second user
// ID has C's address; G, whose primary user ID ("Other Key <other-key@example.org>") gives the
// address (the second user ID does not); key E, whose user ID is only an address
// ("baz@example.org"), a name as a whole, with H ("Baz Twin <baz@example.org>"). Other keys with
// the name change nothing (on d0b72220 each name was followed by the number of keys with it and
// their fingerprints). With a stand-in gpgv, the
// user ID of its GOODSIG line gives a whole name only without a space, control character, 8-bit
// byte, '"', "%", ",", ":" and "=", and at most 255 bytes; an address only when the user ID ends
// with "<address>" and the address has exactly one "@" with text on both sides, the same bytes,
// and at most 255 bytes. Fails on 6dbb63ff: there the first word came first and the address in
// "<" and ">" last, with the keys with the word and with the address in either form; the real
// gpgv cases fail on d0b72220 too.
func TestPgpverifyAddress(t *testing.T) {
	for _, c := range []struct{ name, keyring, art, want string }{
		{"the only key with the address", "addr-something.gpg+addr-other.gpg+trustedkeys.gpg", "newgroup-C",
			sigOut(sigFprC, sigAddrC)},
		{"two keys with the address", "addr-something.gpg+addr-again.gpg", "newgroup-C", sigOut(sigFprC, sigAddrC)},
		{"two keys with the address, signed by the other", "addr-something.gpg+addr-again.gpg", "newgroup-F", sigOut(sigFprF, sigAddrC)},
		{"the address in a second user ID of another key", "addr-something.gpg+addr-second.gpg", "newgroup-C",
			sigOut(sigFprC, sigAddrC)},
		{"the primary user ID gives the address", "addr-something.gpg+addr-second.gpg", "newgroup-G",
			sigOut(sigFprG, "other-key@example.org")},
		{"user ID that is only an address", "addr-bare.gpg+trustedkeys.gpg", "newgroup-E", sigOut(sigFprE, sigAddrE)},
		{"user ID that is only an address, another key with it between < and >", "addr-bare.gpg+addr-twin.gpg", "newgroup-E",
			sigOut(sigFprE, sigAddrE)},
		{"address, another key whose user ID is only that address", "addr-bare.gpg+addr-twin.gpg", "newgroup-H",
			sigOut(sigFprH, sigAddrE)},
	} {
		t.Run(c.name, func(t *testing.T) {
			sigNeedEd25519(t)
			out, errOut, code := runPgpverifyKeyring(t, sigFile(t, c.art+".art"), "-k", sigKeyring(t, c.keyring))
			if code != 0 || out != c.want {
				t.Errorf("exit status %d, stdout %q; want 0 and %q (stderr %q)", code, out, c.want, errOut)
			}
		})
	}
	long := strings.Repeat("a", 243) + "@example.org" // 255 bytes
	for _, c := range []struct {
		name, uid string
		names     []string
	}{
		{"name and address", "Control Something <" + sigAddrC + ">", []string{sigAddrC}},
		{"comment before the address", "Control (Usenet) <usenet@example.org>", []string{"usenet@example.org"}},
		{"one word", "news.announce.newgroups", []string{"news.announce.newgroups"}},
		{"only an address", sigAddrC, []string{sigAddrC}},
		{"the address alone in brackets", "<" + sigAddrC + ">", []string{"<" + sigAddrC + ">", sigAddrC}},
		{"user ID of 255 bytes", long, []string{long}},
		{"user ID of 256 bytes", "a" + long, nil},
		{"address of 255 bytes", "Long <" + long + ">", []string{long}},
		{"address of 256 bytes", "Long <a" + long + ">", nil},
		{"tab in the user ID", "a\tb@example.org", nil},
		{"control character in the user ID", "a\x01b@example.org", nil},
		{"8-bit byte in the user ID", "\xc3\xa4@example.org", nil},
		{"quote in the user ID", `a"b@example.org`, nil},
		{"percent escape in the user ID", "a%25b@example.org", nil},
		{"comma in the user ID", "a,b@example.org", nil},
		{"colon in the user ID", "a:b@example.org", nil},
		{"equals sign in the user ID", "a=b@example.org", nil},
		{"space in the address", "Odd <a b@example.org>", nil},
		{"tab in the address", "Odd <a\tb@example.org>", nil},
		{"control character in the address", "Odd <a\x01b@example.org>", nil},
		{"8-bit byte in the address", "Odd <\xc3\xa4@example.org>", nil},
		{"quote in the address", `Odd <a"b@example.org>`, nil},
		{"percent escape in the address", "Odd <a%25b@example.org>", nil},
		{"comma in the address", "Odd <a,b@example.org>", nil},
		{"colon in the address", "Odd <a:b@example.org>", nil},
		{"equals sign in the address", "Odd <a=b@example.org>", nil},
		{"empty address", "Odd <>", nil},
		{"no closing bracket", "Odd <a@example.org", nil},
		{"text after the address", "Odd <a@example.org> x", nil},
		{"two addresses", "Odd <a@example.org> <b@example.org>", nil},
		{"closing bracket first", "Odd > <a@example.org>", nil},
		{"no @", "Odd <a.example.org>", nil},
		{"two @", "Odd <a@b@example.org>", nil},
		{"@ first", "Odd <@example.org>", nil},
		{"@ last", "Odd <a@>", nil},
		{"two @ without a space: the whole user ID only", "<a@b@example.org>", []string{"<a@b@example.org>"}},
	} {
		t.Run("gpgv, "+c.name, func(t *testing.T) {
			out, errOut, code := runPgpverifyKeyring(t, pgpGoodArt, sigStandinGoodsig(t, c.uid))
			if want := sigOut(sigFprA, c.names...); code != 0 || out != want {
				t.Errorf("user ID %q: exit status %d, stdout %q; want 0 and %q (stderr %q)", c.uid, code, out, want, errOut)
			}
		})
	}
}

// sigGpgKeys returns a scratch GnuPG home whose gpg (k.run) is the first of gpg2 and gpg on PATH
// that is GnuPG 2.1 or later by the first line of its --version output, as --quick-gen-key and
// --pinentry-mode need: where gpg is GnuPG 1.4 (illumos /usr/bin/gpg), gpg2 is the one. Making
// keys, signing and exporting all use that gpg. The test is skipped, with the versions found,
// when there is none.
func sigGpgKeys(t *testing.T) *nocemKeys {
	t.Helper()
	gpg := ""
	var found []string
	for _, name := range []string{"gpg2", "gpg"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		out, err := exec.Command(p, "--version").Output()
		first, _, _ := strings.Cut(string(out), "\n") // "gpg (GnuPG) 2.4.7"
		found = append(found, fmt.Sprintf("%s: %q", p, first))
		var major, minor int
		f := strings.Fields(first)
		if err != nil || len(f) == 0 || !strings.Contains(first, "GnuPG") {
			continue
		}
		if n, _ := fmt.Sscanf(f[len(f)-1], "%d.%d", &major, &minor); n == 2 && (major > 2 || major == 2 && minor >= 1) {
			gpg = p
			break
		}
	}
	if gpg == "" {
		t.Skipf("no gpg2 or gpg of GnuPG 2.1 or later to make keys with (found %s)", strings.Join(found, ", "))
	}
	// a short path: gpg-agent's socket goes in it
	home, err := os.MkdirTemp("", "sig")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	gpgconf := filepath.Join(filepath.Dir(gpg), "gpgconf")
	if _, err := os.Stat(gpgconf); err != nil {
		gpgconf = "gpgconf"
	}
	t.Cleanup(func() {
		// stop the gpg-agent this test started
		cmd := exec.Command(gpgconf, "--kill", "all")
		cmd.Env = append(os.Environ(), "GNUPGHOME="+home)
		_ = cmd.Run()
		os.RemoveAll(home)
	})
	return &nocemKeys{home: home, gpg: gpg, gpgv: sigGpgvPath()}
}

// sigGenKey makes a key with user ID uid in k's GnuPG home, also when a key with that user ID is
// there already (--yes), and returns its fingerprint.
func sigGenKey(t *testing.T, k *nocemKeys, uid string) string {
	t.Helper()
	out, err := k.run("", "--yes", "--status-fd", "1", "--quick-gen-key", uid, "default", "default", "never")
	if err != nil {
		t.Fatalf("gpg --quick-gen-key %q: %v\n%s", uid, err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) >= 4 && f[0] == "[GNUPG:]" && f[1] == "KEY_CREATED" {
			return f[3]
		}
	}
	t.Fatalf("gpg --quick-gen-key %q: no KEY_CREATED status line\n%s", uid, out)
	return ""
}

// sigGenNewgroup returns a newgroup for sig.new signed with the key fpr of k's GnuPG home the
// way signcontrol does: a detached signature of the X-Signed-Headers line, the signed headers and
// the body, in an X-PGP-Sig header. tag makes the Message-ID unique.
func sigGenNewgroup(t *testing.T, k *nocemKeys, fpr, tag string) []string {
	t.Helper()
	const from = "Generated Key <control@gen.example>"
	return sigGenNewgroupFrom(t, k, fpr, tag, from, from, true)
}

// sigGenNewgroupFrom is sigGenNewgroup with these From: and Sender: headers, without a Sender:
// when sender is empty. With signSender false the signature does not cover the Sender:.
func sigGenNewgroupFrom(t *testing.T, k *nocemKeys, fpr, tag, from, sender string, signSender bool) []string {
	t.Helper()
	signed := [][2]string{
		{"Subject", "cmsg newgroup sig.new"},
		{"Control", "newgroup sig.new"},
		{"Message-ID", "<newgroup-sig.new-" + tag + "@gen.example>"},
		{"Date", "Tue, 08 Dec 2026 12:00:00 +0000"},
		{"From", from},
	}
	var unsigned []string
	if sender != "" && signSender {
		signed = append(signed, [2]string{"Sender", sender})
	} else if sender != "" {
		unsigned = []string{"Sender: " + sender}
	}
	body := []string{"For your newsgroups file:", "sig.new\tA new group."}
	var names, headers []string
	for _, h := range signed {
		names = append(names, h[0])
		headers = append(headers, h[0]+": "+h[1])
	}
	list := strings.Join(names, ",")
	text := "X-Signed-Headers: " + list + "\n" + strings.Join(headers, "\n") + "\n\n" + strings.Join(body, "\n") + "\n"
	out, err := k.run(text, "--local-user", fpr+"!", "--armor", "--detach-sign")
	if err != nil {
		t.Fatalf("gpg --detach-sign: %v\n%s", err, out)
	}
	// the armored signature: the lines after the blank line that ends the armor headers
	var sig []string
	state := 0
	for _, l := range strings.Split(string(out), "\n") {
		switch {
		case state == 0 && l == "-----BEGIN PGP SIGNATURE-----":
			state = 1
		case state == 1 && l == "":
			state = 2
		case state == 2 && strings.HasPrefix(l, "-----END"):
			state = 3
		case state == 2:
			sig = append(sig, "\t"+l)
		}
	}
	if state != 3 || len(sig) == 0 {
		t.Fatalf("gpg --detach-sign --armor: no signature in\n%s", out)
	}
	art := append([]string{"Path: example.invalid!not-for-mail", "Newsgroups: e2e.test"}, headers...)
	art = append(art, unsigned...)
	art = append(append(append(art, "X-PGP-Sig: GnuPG2 "+list), sig...), "")
	return append(art, body...)
}

// TestControlVerifyRollover: a verify-<name> line accepts every key in the keyring with that
// name, so a hierarchy's old and new key both work while it changes keys. The keys are made at run
// time in a scratch GnuPG home (gpg --quick-gen-key with gpg2 or gpg, GnuPG 2.1 or later:
// sigGpgKeys; skipped without one), and
// each signs a newgroup for sig.new the way signcontrol does; the keyring has all four:
//   - two keys with the same whole user ID, "sig-rollover.example": verify-sig-rollover.example
//     acts on the newgroup of either; a part of it (verify-sig-rollover) and the user ID in other
//     letter case (verify-Sig-Rollover.example) do not;
//   - a key "Control" and a key "Control <control@gen.example>": verify-Control acts on the
//     newgroup of the first, whose whole user ID it is, not on that of the second, whose first
//     word it is; verify-control@gen.example acts on the second.
//
// The two rollover cases fail on d0b72220, where pgpverify listed the keyring with the gpg beside
// gpgv and dreaderd refused the line as ambiguous (two keys have the name).
func TestControlVerifyRollover(t *testing.T) {
	sigNeedEd25519(t)
	k := sigGpgKeys(t)
	oldKey := sigGenKey(t, k, "sig-rollover.example")
	newKey := sigGenKey(t, k, "sig-rollover.example")
	word := sigGenKey(t, k, "Control")
	addr := sigGenKey(t, k, "Control <control@gen.example>")
	if oldKey == newKey {
		t.Fatalf("gpg made one key for two: %s", oldKey)
	}
	pub, err := k.run("", "--export", oldKey, newKey, word, addr)
	if err != nil || len(pub) == 0 {
		t.Fatalf("gpg --export: %v\n%s", err, pub)
	}
	ring := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(ring, pub, 0o644); err != nil {
		t.Fatal(err)
	}
	args := map[string]string{"pgpverifyargs": "-k " + ring}
	for _, c := range []struct {
		name, key, signer string
		made              bool
	}{
		{"old key, verify-<whole user ID>", "sig-rollover.example", oldKey, true},
		{"new key, verify-<whole user ID>", "sig-rollover.example", newKey, true},
		{"old key, a part of the user ID", "sig-rollover", oldKey, false},
		{"old key, the user ID in other letter case", "Sig-Rollover.example", oldKey, false},
		{"user ID Control, verify-Control", "Control", word, true},
		{"user ID Control <control@gen.example>, verify-Control", "Control", addr, false},
		{"user ID Control <control@gen.example>, verify-<address>", "control@gen.example", addr, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			art := sigGenNewgroup(t, k, c.signer, strings.NewReplacer(" ", "-", ",", "", "<", "", ">", "", "@", "-at-").Replace(c.name))
			rules := "newgroup:*:sig.*:verify-" + c.key + "\n"
			if c.made {
				sigRunArticle(t, "only-control.gpg", art, nil, rules, args, []string{"sig.new"}, nil)
				return
			}
			sigRunArticle(t, "only-control.gpg", art, nil, rules, args, nil, []string{"sig.new"}, "pgp parsed ok, but label did not match")
		})
	}
}

// TestControlVerifyAnswer: how dreaderd reads pgpverify's answer: the fingerprint on the first
// line, then at most two lines, each a name alone. A stand-in path_home/dbin/pgpverify prints an
// answer and exits 0; the newgroup line is verify-<key>. Acted on: a name the answer gives (on
// either name line), and the fingerprint, also without names. Refused: another name, the first
// word, a part or another letter case of a name ("label did not match"); an answer without a
// fingerprint line, or with a 32-digit one first ("gave no key fingerprint"); an answer with a
// line that is not a name (with a space, a byte a verify- line cannot name a key by, an empty
// line, the number of keys and their fingerprints after the name as on d0b72220) or with a third
// name ("lines that are no names"); a checkgroups line then leaves its groups alone. On d0b72220
// a name without the number of keys after it was refused ("could not be listed") and one with
// "1 <signer's fingerprint>" after it acted, so the cases with names fail there.
func TestControlVerifyAnswer(t *testing.T) {
	const fpr = pgpvKeyFpr
	noNames := "pgp verification gave lines that are no names"
	for _, c := range []struct {
		name   string
		answer []string
		key    string
		made   bool
		inLog  string
	}{
		{"a name", []string{fpr, "foo@example.org"}, "foo@example.org", true, ""},
		{"the second name", []string{fpr, "whole.example", "foo@example.org"}, "foo@example.org", true, ""},
		{"the first of two names", []string{fpr, "whole.example", "foo@example.org"}, "whole.example", true, ""},
		{"the fingerprint, whatever the names", []string{fpr, "foo@example.org"}, strings.ToLower(fpr), true, ""},
		{"the fingerprint, no names", []string{fpr}, fpr, true, ""},
		{"another name", []string{fpr, "foo@example.org"}, "bar@example.org", false, "pgp parsed ok, but label did not match"},
		{"no names", []string{fpr}, "foo@example.org", false, "label did not match"},
		{"the first word of a name", []string{fpr, "foo@example.org"}, "foo", false, "label did not match"},
		{"a part of a name", []string{fpr, "foo@example.org"}, "foo@example.or", false, "label did not match"},
		{"a name in other letter case", []string{fpr, "foo@example.org"}, "Foo@example.org", false, "label did not match"},
		{"no fingerprint line", []string{"foo@example.org"}, "foo@example.org", false, "pgp verification gave no key fingerprint"},
		{"a 32-digit fingerprint line", []string{pgpvPgp2Fpr, "foo@example.org"}, "foo@example.org", false, "gave no key fingerprint"},
		{"the number of keys after the name", []string{fpr, "foo@example.org 1 " + fpr}, "foo@example.org", false, noNames},
		{"a name with a space", []string{fpr, "Control <foo@example.org>"}, "foo@example.org", false, noNames},
		{"a name a verify- line cannot carry", []string{fpr, "a%25b@example.org"}, "a%25b@example.org", false, noNames},
		{"an empty line", []string{fpr, "", "foo@example.org"}, "foo@example.org", false, noNames},
		{"a third name", []string{fpr, "a@example.org", "b@example.org", "foo@example.org"}, "a@example.org", false, noNames},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, st := pgpvSite(t, "newgroup:*:*:verify-"+c.key+"=cg.log\n", nil,
				"cat > /dev/null", "printf '%s\\n' '"+strings.Join(c.answer, "' '")+"'", "exit 0")
			pgpvStartReader(t, s)
			pgpvWant(t, s, pgpvFeed(t, s, st, pgpvNewgroup(t)), c.made, c.inLog)
		})
	}
	t.Run("checkgroups, the number of keys after the name", func(t *testing.T) {
		s, st := pgpvSite(t, cgLogLine+"checkgroups:*:*:doit\ncheckgroups:*:e2e.*:verify-foo@example.org\n"+cgGroupLines, nil,
			"cat > /dev/null", "printf '%s\\n' '"+fpr+"' 'foo@example.org 1 "+fpr+"'", "exit 0")
		pgpvStartReader(t, s)
		log := pgpvFeed(t, s, st, cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"},
			"e2e.test\tThe test group.", "e2e.new\tNew."))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		for _, w := range []string{noNames, "cannot verify, groups left alone (newsgroups e2e.*)"} {
			if !strings.Contains(log, w) {
				t.Errorf("control log without %q:\n%s", w, log)
			}
		}
	})
}
