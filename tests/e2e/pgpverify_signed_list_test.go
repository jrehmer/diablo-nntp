package e2e

// The list of signed headers in X-PGP-Sig (its second word) is the article's own, and the
// verifiers write a header once for each time the list names it. pgpverify refuses a list that
// names a header twice (compared without case), has a name with a ':' (no header name has one,
// and "X-A:" finds the header line "X-A::..." as "X-A" does) or has more than 64 names (exit 3,
// as a signature that cannot be verified), before it writes anything: a list that repeated the
// name of a long header made a temporary file many times the size of the article. Its check for
// duplicate headers counts the headers of the article, not the names of the list.

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// pgpvListSubjectLen is the length of the Subject of the articles: a few KB, written once per
// name in the list before the fix.
const pgpvListSubjectLen = 4000

// pgpvListArticle is the newgroup of pgpvNewgroup with the list names in its X-PGP-Sig (and a
// signature no key made), a long Subject and, when it is not "", the header line header after
// the Subject.
func pgpvListArticle(t *testing.T, names, header string) []string {
	t.Helper()
	var out []string
	for _, l := range pgpvNewgroup(t) {
		switch {
		case strings.HasPrefix(l, "X-PGP-Sig:"):
			l = "X-PGP-Sig: 1.0 " + names + " e2e"
		case strings.HasPrefix(l, "Subject:"):
			l = "Subject: " + strings.Repeat("s", pgpvListSubjectLen)
			if header != "" {
				out = append(out, l)
				l = header
			}
		}
		out = append(out, l)
	}
	return out
}

// pgpvColonNames is X-A with 0 to n-1 colons after it: n names for the one header line of
// pgpvColonHeader, which has more colons, as pgpverify finds a header by its name and the ':'.
func pgpvColonNames(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = "X-A" + strings.Repeat(":", i)
	}
	return strings.Join(names, ",")
}

// pgpvColonHeader is a header line of X-A, eleven colons and a value of a few KB.
var pgpvColonHeader = "X-A" + strings.Repeat(":", 11) + " " + strings.Repeat("a", pgpvListSubjectLen)

// pgpvRepeatNames is name n times, comma-separated.
func pgpvRepeatNames(name string, n int) string {
	return strings.TrimSuffix(strings.Repeat(name+",", n), ",")
}

// pgpvDistinctNames is Subject and n-1 other header names, all different.
func pgpvDistinctNames(n int) string {
	names := []string{"Subject"}
	for i := 2; i <= n; i++ {
		names = append(names, fmt.Sprintf("X-E2e-%d", i))
	}
	return strings.Join(names, ",")
}

// pgpvListCases: the lists, and for a refused one what pgpverify says on standard error. The two
// that TestPgpverifySignedHeaderListReader feeds name Control and From: dreaderd refuses a list
// without them before it runs pgpverify.
var pgpvListCases = []struct {
	name    string
	names   string
	header  string // a header line added to the article, or ""
	refused string // "" for a list pgpverify takes (the signature is still bad)
}{
	{"Subject 1000 times", "Control,From," + pgpvRepeatNames("Subject", 1000), "", "signed header Subject listed twice"},
	{"Message-ID 300 times", pgpvRepeatNames("Message-ID", 300), "", "signed header Message-ID listed twice"},
	{"Subject and subject", "Subject,Control,subject", "", "signed header subject listed twice"},
	{"X-A with colons", pgpvColonNames(11), pgpvColonHeader, "signed header name X-A: has a colon"},
	{"65 names", pgpvDistinctNames(65), "", "more than 64 signed headers"},
	{"64 names", pgpvDistinctNames(64), "", ""},
	{"3 names", "Subject,Control,From", "", ""},
}

// TestPgpverifySignedHeaderList: pgpverify with -d2 (it keeps its temporary files) and TMPDIR
// an empty directory. A refused list: exit 3, the reason on standard error, and no
// pgpverify.msg.* or pgpverify.sig.* file. A list it takes (64 names, 3 names): gpgv refuses the
// signature (exit 3) and the kept message file is at most twice the article (the signed text is a
// part of it). The signed testdata/pgp/good.art still verifies. Before the fix the refused lists
// were taken: a message file (4 MB for Subject 1000 times) and no reason. Skipped without gpgv.
func TestPgpverifySignedHeaderList(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(keyring, pgpKeyring, 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, art []byte, tmp string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), "-d2", "-k", keyring)
		cmd.Env = append(os.Environ(), pgpverifyConfig(t), "TMPDIR="+tmp)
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
	for _, tc := range pgpvListCases {
		t.Run(tc.name, func(t *testing.T) {
			art := []byte(strings.Join(pgpvListArticle(t, tc.names, tc.header), "\n") + "\n")
			tmp := t.TempDir()
			out, errOut, code := run(t, art, tmp)
			msg, _ := filepath.Glob(filepath.Join(tmp, "pgpverify.msg.*"))
			sig, _ := filepath.Glob(filepath.Join(tmp, "pgpverify.sig.*"))
			size := int64(0)
			for _, f := range msg {
				if st, err := os.Stat(f); err == nil {
					size += st.Size()
				}
			}
			t.Logf("article %d bytes; %d message file(s) of %d bytes, %d signature file(s); exit %d", len(art), len(msg), size, len(sig), code)
			if code != 3 {
				t.Errorf("exit %d, want 3", code)
			}
			if out != "" {
				t.Errorf("stdout %q, want nothing", out)
			}
			if tc.refused != "" {
				if !strings.Contains(errOut, tc.refused) {
					t.Errorf("stderr without %q:\n%s", tc.refused, errOut)
				}
				if len(msg)+len(sig) != 0 {
					t.Errorf("the list was refused, but the files %v %v were written (%d bytes of signed text)", msg, sig, size)
				}
			} else {
				if len(msg) != 1 {
					t.Errorf("%d message files, want the one -d2 keeps", len(msg))
				}
				if size > int64(2*len(art)) {
					t.Errorf("the message file has %d bytes for an article of %d bytes", size, len(art))
				}
			}
		})
	}
	t.Run("signed good.art", func(t *testing.T) {
		out, errOut, code := run(t, pgpGoodArt, t.TempDir())
		if code != 0 || !containsLine(strings.Split(out, "\n"), "news.announce.newgroups") {
			t.Errorf("exit %d, stdout %q (want 0 and the signer news.announce.newgroups); stderr:\n%s", code, out, errOut)
		}
	})
}

// TestPgpverifySignedHeaderListReader: the same through dreaderd. A newgroup whose From: a
// verify-e2e-key line matches, unsigned, reaches pgpverify; the verifier (pgpverifyargs) is a
// stand-in gpgv that notes the size of the message file and refuses. A refused list never gets
// to the verifier; with 3 names it runs, on a file at most twice the article. The group is made
// in neither case. Before the fix the stand-in ran for the repeated list too, on a file of about
// 1000 times the Subject.
func TestPgpverifySignedHeaderListReader(t *testing.T) {
	for _, tc := range pgpvListCases {
		if tc.name != "Subject 1000 times" && tc.name != "3 names" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			dir := t.TempDir()
			sizes := filepath.Join(dir, "sizes")
			gpgv := pgpvScript(t, dir, "gpgv-size", "for f; do :; done", `wc -c < "$f" >> `+sizes, "exit 1")
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, NoStart: true,
				Config: map[string]string{"pgpverifyargs": gpgv},
				Files:  map[string]string{"dcontrol.ctl": pgpvNewgroupCtl}})
			linkBin(t, s) // dreaderd runs path_home/dbin/pgpverify
			_, port, err := net.SplitHostPort(s.Addr)
			if err != nil {
				t.Fatal(err)
			}
			startReader(t, s, "[127.0.0.1]:"+port)
			art := pgpvListArticle(t, tc.names, tc.header)
			n := len(strings.Join(art, "\n")) + 1
			log := pgpvFeed(t, s, st, art)
			pgpvWant(t, s, log, false, "pgp signature bad")
			b, err := os.ReadFile(sizes)
			if tc.refused != "" {
				if err == nil {
					t.Errorf("the verifier ran on a message file of %s bytes (article %d bytes); the list must be refused before", strings.TrimSpace(string(b)), n)
				}
				return
			}
			if err != nil {
				t.Fatalf("the verifier did not run: %v\n%s", err, log)
			}
			size, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatalf("sizes %q: %v", b, err)
			}
			t.Logf("article %d bytes, message file %d bytes", n, size)
			if size > 2*n {
				t.Errorf("the message file has %d bytes for an article of %d bytes", size, n)
			}
		})
	}
}
