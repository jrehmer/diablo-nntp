package e2e

// pgpverify and dreaderd must split a signed control message into headers and body at the same
// place. pgpverify reads the article in pieces of at most 8191 bytes; it took the newline left
// over after a header line of 8191 bytes (or 16382, ...) for the empty line that ends the
// headers, while dreaderd ends them at the first empty line. So a copy of a signed message with
// an added unsigned 8191-byte header and without its empty line still verified, and dreaderd
// read the first body lines as headers and acted on the rest of the body only. pgpverify now
// ends the headers only at a newline that starts a line, and dreaderd refuses a signed control
// message whose headers have a line that is not a header field.
//
// testdata/pgplongline holds the public key of a throwaway ed25519 key "longline-test" (the
// secret key was not kept) and two control messages it signed the way signcontrol does: a
// checkgroups whose body lists long.a and long.b, an empty line, and long.c; and a newgroup
// long.new whose body has an empty line before its "For your newsgroups file:" block.
// trustedkeys.gpg also holds a second throwaway ed25519 key, "longline-indent" (its secret key
// was not kept either), which signed checkgroups-indent.art (long.a, long.b, long.c, the first
// line indented by a tab) and newgroup-indent.art (long.indent, the first body line indented by
// two spaces).

import (
	"bytes"
	"embed"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

//go:embed testdata/pgplongline
var lhFS embed.FS

// lhFile returns the bytes of testdata/pgplongline/<name>.
func lhFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := lhFS.ReadFile("testdata/pgplongline/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// lhPadded returns the article <name>.art with an unsigned header "X-Pad: aaa..." added after
// the others, padLen bytes long before its newline, and with the empty line after the headers
// kept or removed. padLen 0 returns the article as it is.
func lhPadded(t *testing.T, name string, padLen int, keepEmpty bool) []byte {
	t.Helper()
	art := lhFile(t, name+".art")
	if padLen == 0 {
		return art
	}
	head, body, ok := bytes.Cut(art, []byte("\n\n"))
	if !ok {
		t.Fatalf("%s.art has no empty line", name)
	}
	pad := "X-Pad: " + strings.Repeat("a", padLen-len("X-Pad: "))
	sep := "\n"
	if keepEmpty {
		sep = "\n\n"
	}
	return []byte(string(head) + "\n" + pad + sep + string(body))
}

// lhLines returns the lines of an article (without the final newline).
func lhLines(art []byte) []string {
	return strings.Split(strings.TrimSuffix(string(art), "\n"), "\n")
}

// lhKeyring writes the test keyring to a temporary file and returns its path.
func lhKeyring(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(p, lhFile(t, "trustedkeys.gpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// lhPgpverify runs pgpverify -k keyring on art and returns stdout, stderr and the exit status.
func lhPgpverify(t *testing.T, keyring string, art []byte) (string, string, int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), "-k", keyring)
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

// lhVerifyAction returns the verify- action that names the test key the way this pgpverify
// reports it for the unchanged checkgroups: by the signer's fingerprint when pgpverify gives one
// on the second line of its output, else by the user ID word on the first line. So the tests
// check where the article is split, whatever a verify- line has to name and whatever the host
// has beside gpgv. (Where pgpverify reports the fingerprint, dreaderd accepts a verify-<word>
// line only when pgpverify could list the keyring, which needs gpg beside gpgv; these tests need
// gpgv only.)
func lhVerifyAction(t *testing.T, keyring string) string {
	t.Helper()
	return lhVerifyActionFor(t, keyring, "checkgroups", "longline-test")
}

// lhVerifyActionFor is lhVerifyAction for the key that signed testdata/pgplongline/<name>.art,
// whose user ID starts with the word signer.
func lhVerifyActionFor(t *testing.T, keyring, name, signer string) string {
	t.Helper()
	out, errOut, code := lhPgpverify(t, keyring, lhFile(t, name+".art"))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code == 0 && lhIsFingerprint(lines[0]) {
		return "verify-" + lines[0] // a pgpverify that gives the fingerprint first
	}
	if code != 0 || lines[0] != signer {
		t.Fatalf("pgpverify on the unchanged %s: exit status %d, stdout %q (stderr %q)", name, code, out, errOut)
	}
	if len(lines) > 1 && lhIsFingerprint(lines[1]) {
		return "verify-" + lines[1]
	}
	return "verify-" + lines[0]
}

// lhIsFingerprint reports whether s is a key fingerprint as pgpverify prints it: 32, 40 or 64
// hex digits.
func lhIsFingerprint(s string) bool {
	if len(s) != 32 && len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// lhCases are the changed copies of a signed message: an added header of padLen bytes, the
// empty line after the headers kept or not, and the exit status pgpverify must give.
var lhCases = []struct {
	name      string
	padLen    int
	keepEmpty bool
	code      int
}{
	{"unchanged", 0, true, 0},
	{"8191-byte header, empty line removed", 8191, false, 3},
	{"16382-byte header, empty line removed", 16382, false, 3},
	{"8190-byte header, empty line removed", 8190, false, 3},
	{"8191-byte header, empty line kept", 8191, true, 0},
	{"16382-byte header, empty line kept", 16382, true, 0},
}

// TestPgpverifyLongHeaderLine: pgpverify verifies a signed checkgroups and newgroup with an added
// unsigned header line only when the empty line after the headers is still there, whatever the
// length of the line. Fails before the fix: with a header of 8191 or 16382 bytes and the empty
// line removed it verified (exit 0), and with the empty line kept it did not (exit 3).
func TestPgpverifyLongHeaderLine(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := lhKeyring(t)
	for _, art := range []string{"checkgroups", "newgroup"} {
		for _, c := range lhCases {
			t.Run(art+", "+c.name, func(t *testing.T) {
				out, errOut, code := lhPgpverify(t, keyring, lhPadded(t, art, c.padLen, c.keepEmpty))
				if code != c.code {
					t.Errorf("exit status %d, want %d (stdout %q, stderr %q)", code, c.code, out, errOut)
				}
				if c.code == 0 && !strings.HasPrefix(out, "longline-test\n") &&
					!strings.HasPrefix(out, "E388D3B8880CC089B5E7210C9AB7231C963A6F7A\n") {
					t.Errorf("stdout %q, want the signer longline-test", out)
				}
				if c.code != 0 && out != "" {
					t.Errorf("stdout %q, want nothing", out)
				}
			})
		}
	}
}

// lhRefused is what dreaderd logs (general log) when it refuses a signed control message whose
// headers have a line that is not a header field.
const lhRefused = "refused: signed, and a line in its headers is not a header field"

// lhDone waits until dreaderd has processed the control message (the control log cg.log says
// so) or refused it before it looked at dcontrol.ctl (lhRefused in the general log), and returns
// both logs.
func lhDone(t *testing.T, s *Site) string {
	t.Helper()
	var cg, gen []byte
	testkit.WaitFor(t, 30*time.Second, "the control message processed or refused", func() bool {
		cg, _ = os.ReadFile(filepath.Join(s.Dir, "log", "cg.log"))
		gen, _ = os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
		return strings.Contains(string(cg), ">> processing completed ok") ||
			strings.Contains(string(cg), ">> processing failed") || strings.Contains(string(gen), lhRefused)
	})
	return string(cg) + "\n--- general log:\n" + string(gen)
}

// lhSite starts a reader site with the groups (and e2e.test) and dcontrol.ctl cgLogLine + rules;
// pgpverify (the real one, with gpgv) uses keyring.
func lhSite(t *testing.T, keyring string, groups []string, rules string) (*Site, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{"e2e.test"}, groups...),
		Files:  map[string]string{"dcontrol.ctl": cgLogLine + rules},
		Config: map[string]string{"pgpverifyargs": "-k " + keyring, "path_generallog": "%s/general.log"}, NoStart: true})
	linkBin(t, s) // dreaderd runs path_home/dbin/pgpverify
	_, port, err := net.SplitHostPort(s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	startReader(t, s, "[127.0.0.1]:"+port)
	return s, st
}

// TestControlLongHeaderLine: dreaderd with the real pgpverify acts on a signed checkgroups or
// newgroup with an added unsigned header only when the empty line after the headers is kept, and
// then on its whole body. Fails before the fix: with an 8191-byte header and the empty line
// removed, the checkgroups removed long.a and long.b, which it lists (only long.c, after the
// body's own empty line, was taken as the list), and the newgroup created long.new; with the empty
// line kept, neither was acted on. The 8190-byte cases pass there: pgpverify already refused
// them. (Without the empty line dreaderd's own header check now refuses the message before
// pgpverify runs; TestPgpverifyLongHeaderLine checks pgpverify alone.)
func TestControlLongHeaderLine(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := lhKeyring(t)
	verify := lhVerifyAction(t, keyring)
	have := []string{"long.a", "long.b", "long.old"}
	for _, c := range []struct {
		name      string
		padLen    int
		keepEmpty bool
		present   []string
		absent    []string
	}{
		{"8191-byte header, empty line removed", 8191, false, have, []string{"long.c"}},
		{"8190-byte header, empty line removed", 8190, false, have, []string{"long.c"}},
		{"8191-byte header, empty line kept", 8191, true, []string{"long.a", "long.b", "long.c"}, []string{"long.old"}},
	} {
		t.Run("checkgroups, "+c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, have, "checkgroups:*:long.*:"+verify+"\n"+cgGroupLines)
			feedReader(t, s, st, "e2e.test", lhLines(lhPadded(t, "checkgroups", c.padLen, c.keepEmpty)))
			log := lhDone(t, s)
			cgWant(t, s, log, c.present, c.absent)
		})
	}
	for _, c := range []struct {
		name      string
		padLen    int
		keepEmpty bool
		made      bool
	}{
		{"8191-byte header, empty line removed", 8191, false, false},
		{"8190-byte header, empty line removed", 8190, false, false},
		{"8191-byte header, empty line kept", 8191, true, true},
	} {
		t.Run("newgroup, "+c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, nil, "newgroup:*:long.*:"+verify+"\n")
			feedReader(t, s, st, "e2e.test", lhLines(lhPadded(t, "newgroup", c.padLen, c.keepEmpty)))
			log := lhDone(t, s)
			if !c.made {
				cgWant(t, s, log, nil, []string{"long.new"})
				return
			}
			cgWant(t, s, log, []string{"long.new"}, nil)
			if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"), "long.new")["long.new"]; d != "A new group." {
				t.Errorf("long.new: description %q, want %q\n%s", d, "A new group.", log)
			}
		})
	}
}

// TestControlSignedNotHeaderLine: dreaderd itself refuses a signed control message whose headers,
// up to the first empty line, have a line that is not a header field, whatever the dcontrol.ctl
// line (here doit, which does not run pgpverify). An unsigned message of that shape, and the
// signed message as it was signed, are acted on as before. Fails before the fix: the signed copy
// with the empty line removed was acted on and removed long.a and long.b.
func TestControlSignedNotHeaderLine(t *testing.T) {
	have := []string{"long.a", "long.b", "long.old"}
	unsigned := func(art []byte) []byte {
		var out []string
		skip := false
		for _, l := range lhLines(art) {
			if strings.HasPrefix(l, "X-PGP-Sig:") {
				skip = true
				continue
			}
			if skip && (strings.HasPrefix(l, "\t") || strings.HasPrefix(l, " ")) {
				continue
			}
			skip = false
			out = append(out, l)
		}
		return []byte(strings.Join(out, "\n") + "\n")
	}
	for _, c := range []struct {
		name            string
		art             []byte
		present, absent []string
		inLog           string
	}{
		{"signed, empty line removed", lhPadded(t, "checkgroups", 8191, false), have, []string{"long.c"},
			lhRefused},
		{"signed, unchanged", lhPadded(t, "checkgroups", 0, true), []string{"long.a", "long.b", "long.c"}, []string{"long.old"}, ""},
		{"unsigned, empty line removed", unsigned(lhPadded(t, "checkgroups", 8191, false)), []string{"long.c"},
			[]string{"long.a", "long.b", "long.old"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append([]string{"e2e.test"}, have...),
				Config: map[string]string{"path_generallog": "%s/general.log"},
				Files:  map[string]string{"dcontrol.ctl": cgLogLine + "checkgroups:*:long.*:doit\n" + cgGroupLines}})
			feedReader(t, s, st, "e2e.test", lhLines(c.art))
			log := lhDone(t, s)
			cgWant(t, s, log, c.present, c.absent)
			if c.inLog != "" && !strings.Contains(log, c.inLog) {
				t.Errorf("control log without %q:\n%s", c.inLog, log)
			}
		})
	}
}

// TestControlSignedIndentedBody: dreaderd with the real pgpverify acts on a signed newgroup and a
// signed checkgroups whose first body line starts with white space, and on their whole body.
// Fed over NNTP, the article is stored with CR LF line ends: dreaderd must end the headers at the
// empty line "\r\n" also when the line after it starts with a space or tab, as pgpverify does.
// Before, the empty line and the indented body line were taken for a continuation of the last
// header. Fails on 0f4a0fc1 for the checkgroups: dreaderd read on into the body, took all of it
// for headers and acted on an empty list. Fails on the first version of the header check for
// both: the joined line is not a header field, and the signed message was refused.
func TestControlSignedIndentedBody(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := lhKeyring(t)
	t.Run("newgroup", func(t *testing.T) {
		verify := lhVerifyActionFor(t, keyring, "newgroup-indent", "longline-indent")
		s, st := lhSite(t, keyring, nil, "newgroup:*:long.*:"+verify+"\n")
		feedReader(t, s, st, "e2e.test", lhLines(lhFile(t, "newgroup-indent.art")))
		log := lhDone(t, s)
		if strings.Contains(log, lhRefused) {
			t.Errorf("refused as a header line that is not a header field:\n%s", log)
		}
		cgWant(t, s, log, []string{"long.indent"}, nil)
		if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"), "long.indent")["long.indent"]; d != "An indented group." {
			t.Errorf("long.indent: description %q, want %q\n%s", d, "An indented group.", log)
		}
	})
	t.Run("checkgroups", func(t *testing.T) {
		verify := lhVerifyActionFor(t, keyring, "checkgroups-indent", "longline-indent")
		have := []string{"long.a", "long.b", "long.old"}
		s, st := lhSite(t, keyring, have, "checkgroups:*:long.*:"+verify+"\n"+cgGroupLines)
		feedReader(t, s, st, "e2e.test", lhLines(lhFile(t, "checkgroups-indent.art")))
		log := lhDone(t, s)
		if strings.Contains(log, lhRefused) {
			t.Errorf("refused as a header line that is not a header field:\n%s", log)
		}
		cgWant(t, s, log, []string{"long.a", "long.b", "long.c"}, []string{"long.old"})
	})
}
