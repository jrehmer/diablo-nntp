package e2e

// A good signature covers the body and only the headers that the list in its X-PGP-Sig header
// (the second word) names: any other header may have been added or changed after signing.
// dreaderd takes the signature for a verify- line of dcontrol.ctl only when the list names each
// header it acts on: Control: (for the cancel of a superseded article, Supersedes:), From:,
// which picks the dcontrol.ctl line, and for a checkgroups a Sender: that is used in place of
// From:. Before, pgpverify verified whatever the list named, and dreaderd acted on these headers
// whether they were signed or not.
//
// And the header scan of a fed article (NNFeedOverview()) ends the headers at the empty line
// "\r\n" also when the first body line starts with a space or tab, as the control code and
// pgpverify do. Before, it took that body line for a continuation of the last header and read
// the body lines after it as headers, so a "Control:" line there was the one executed.
//
// testdata/pgpcover holds the public key of a throwaway ed25519 key "sigcover-test" (the secret
// key was not kept) and articles it signed the way signcontrol does (gpg --textmode
// --detach-sign --armor over the text pgpverify rebuilds):
//
//	newgroup.art          newgroup cover.listed, signed Subject,Control,Message-ID,Date,From,Sender
//	nocontrol.art         no Control: header, signed Subject,Message-ID,Date,From,Sender; its body
//	                      has a "For your newsgroups file:" block for cover.added
//	nofrom.art            newgroup cover.nofrom, signed Subject,Control,Message-ID,Date,Sender
//	checkgroups.art       checkgroups of cover.a and cover.b without a Sender: header, signed
//	                      Subject,Control,Message-ID,Date,From
//	crlf.art              newgroup cover.crlfreal, all six signed, whose body starts with an
//	                      empty line and then the line "Control: newgroup cover.crlfbody"
//	supersede.art         no Supersedes: header, signed Subject,Message-ID,Date,From,Sender; empty body
//	supersede-listed.art  Supersedes: <old@cover.example>, signed
//	                      Subject,Supersedes,Message-ID,Date,From,Sender; empty body

import (
	"embed"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

//go:embed testdata/pgpcover
var coverFS embed.FS

// coverFile returns the bytes of testdata/pgpcover/<name>.
func coverFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := coverFS.ReadFile("testdata/pgpcover/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// coverLines returns the lines of testdata/pgpcover/<name>.art.
func coverLines(t *testing.T, name string) []string {
	t.Helper()
	return lhLines(coverFile(t, name+".art"))
}

// coverKeyring writes the keyring of the test key to a temporary file and returns its path.
func coverKeyring(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(p, coverFile(t, "trustedkeys.gpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// coverVerifyAction returns the verify- action for the test key, as lhVerifyActionFor does: by
// the fingerprint when pgpverify prints one on its first line, else by the user ID word.
func coverVerifyAction(t *testing.T, keyring string) string {
	t.Helper()
	out, errOut, code := lhPgpverify(t, keyring, coverFile(t, "newgroup.art"))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || lines[0] != "sigcover-test" && !lhIsFingerprint(lines[0]) {
		t.Fatalf("pgpverify on newgroup.art: exit status %d, stdout %q (stderr %q)", code, out, errOut)
	}
	return "verify-" + lines[0]
}

// coverWithHeader returns art (lines) with the header line hdr added after the first header
// that starts with after.
func coverWithHeader(t *testing.T, art []string, after, hdr string) []string {
	t.Helper()
	i := slices.IndexFunc(art, func(l string) bool { return strings.HasPrefix(l, after) })
	if i < 0 || i >= slices.Index(art, "") {
		t.Fatalf("no header %q", after)
	}
	return slices.Insert(slices.Clone(art), i+1, hdr)
}

// coverStillVerifies fails the test unless pgpverify still verifies the changed copy art: the
// headers added are not signed, so the signature stays good.
func coverStillVerifies(t *testing.T, keyring string, art []string) {
	t.Helper()
	out, errOut, code := lhPgpverify(t, keyring, []byte(strings.Join(art, "\n")+"\n"))
	if first, _, _ := strings.Cut(out, "\n"); code != 0 || first != "sigcover-test" && !lhIsFingerprint(first) {
		t.Fatalf("pgpverify on the changed copy: exit status %d, stdout %q (stderr %q)", code, out, errOut)
	}
}

// TestControlSignedHeadersActedOn: with a verify- line for the test key, dreaderd acts on a
// signed newgroup or checkgroups only when the list of signed headers names the headers it acts
// on. A newgroup signed with all six is acted on; a Control: newgroup header added to an article
// whose list has no Control (the signature is still good) is not acted on, and neither is a
// newgroup whose list has no From. A checkgroups without Sender: whose list has no Sender is
// acted on; with a Sender: added (used in place of From:) it is not. Fails on 62b0e8a1: the
// added Control:, the unsigned From: and the added Sender: were acted on (cover.added and
// cover.nofrom made, cover.b made and cover.old removed).
func TestControlSignedHeadersActedOn(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := coverKeyring(t)
	verify := coverVerifyAction(t, keyring)
	addedControl := coverWithHeader(t, coverLines(t, "nocontrol"), "Subject:", "Control: newgroup cover.added")
	coverStillVerifies(t, keyring, addedControl)
	for _, c := range []struct {
		name  string
		art   []string
		group string
		made  bool
		why   string // in the control log when not made
	}{
		{"every header signed", coverLines(t, "newgroup"), "cover.listed", true, ""},
		{"Control: not signed", addedControl, "cover.added", false, "pgp signature does not cover the Control: header"},
		{"From: not signed", coverLines(t, "nofrom"), "cover.nofrom", false, "pgp signature does not cover the From: header"},
	} {
		t.Run("newgroup, "+c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, nil, "newgroup:*:cover.*:"+verify+"\n")
			feedReader(t, s, st, "e2e.test", c.art)
			log := lhDone(t, s)
			if !c.made {
				cgWant(t, s, log, nil, []string{c.group})
				if !strings.Contains(log, c.why) {
					t.Errorf("control log without %q:\n%s", c.why, log)
				}
				return
			}
			cgWant(t, s, log, []string{c.group}, nil)
			if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"), c.group)[c.group]; d != "A listed group." {
				t.Errorf("%s: description %q, want %q\n%s", c.group, d, "A listed group.", log)
			}
		})
	}
	addedSender := coverWithHeader(t, coverLines(t, "checkgroups"), "From:", "Sender: someone <someone@other.example>")
	coverStillVerifies(t, keyring, addedSender)
	have := []string{"cover.a", "cover.old"}
	for _, c := range []struct {
		name            string
		art             []string
		present, absent []string
		why             string
	}{
		{"no Sender:, not signed", coverLines(t, "checkgroups"), []string{"cover.a", "cover.b"}, []string{"cover.old"}, ""},
		{"Sender: added, not signed", addedSender, have, []string{"cover.b"}, "pgp signature does not cover the Sender: header"},
	} {
		t.Run("checkgroups, "+c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, have, "checkgroups:*:cover.*:"+verify+"\n"+cgGroupLines)
			feedReader(t, s, st, "e2e.test", c.art)
			log := lhDone(t, s)
			cgWant(t, s, log, c.present, c.absent)
			if c.why != "" && !strings.Contains(log, c.why) {
				t.Errorf("control log without %q:\n%s", c.why, log)
			}
		})
	}
}

// TestControlSignedSupersedes: with a verify- cancel line for the test key (readersupersedelock
// all), an article whose list of signed headers names Supersedes cancels the article it
// supersedes; a Supersedes: header added to an article whose list does not name it (the
// signature is still good) cancels nothing. Fails on 62b0e8a1: the added Supersedes: cancelled
// the article it names.
func TestControlSignedSupersedes(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	skipWithoutCanLockMode(t)
	keyring := coverKeyring(t)
	verify := coverVerifyAction(t, keyring)
	site := func(t *testing.T) (*Site, *fakeserver.Store) {
		st, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, NoStart: true,
			Files: map[string]string{"dcontrol.ctl": cgLogLine + "cancel:*:*:" + verify + "\n"},
			Config: map[string]string{"pgpverifyargs": "-k " + keyring, "path_generallog": "%s/general.log",
				"readersupersedelock": "all"}})
		linkBin(t, s) // dreaderd runs path_home/dbin/pgpverify
		_, port, err := net.SplitHostPort(s.Addr)
		if err != nil {
			t.Fatal(err)
		}
		startReader(t, s, "[127.0.0.1]:"+port)
		return s, st
	}
	t.Run("Supersedes: signed", func(t *testing.T) {
		s, st := site(t)
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		// article numbers in e2e.test: the old version 1, the new one 2
		feedAndSettle(t, s, st, c, newArticle("<old@cover.example>", "e2e.test", "old version", "the old version"),
			coverLines(t, "supersede-listed"))
		log := lhDone(t, s)
		if present(t, c, 1) {
			t.Errorf("the superseded article is still there\n%s", log)
		}
		if !present(t, c, 2) {
			t.Errorf("the superseding article was not stored\n%s", log)
		}
	})
	t.Run("Supersedes: added, not signed", func(t *testing.T) {
		s, st := site(t)
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		old := msgID(t)
		art := coverWithHeader(t, coverLines(t, "supersede"), "Subject:", "Supersedes: "+old)
		coverStillVerifies(t, keyring, art)
		feedAndSettle(t, s, st, c, newArticle(old, "e2e.test", "old version", "the old version"), art)
		log := lhDone(t, s)
		if !present(t, c, 1) {
			t.Errorf("the article named by the unsigned Supersedes: was cancelled\n%s", log)
		}
		if !present(t, c, 2) {
			t.Errorf("the superseding article was not stored\n%s", log)
		}
		if why := "pgp signature does not cover the Supersedes: header"; !strings.Contains(log, why) {
			t.Errorf("control log without %q:\n%s", why, log)
		}
	})
}

// TestControlCRLFBlankLineIndentedBody: a fed control message (stored with CR LF line ends) whose
// first body line starts with a space and whose next body line is "Control: newgroup ..." for
// another group is acted on as its Control: header says. Unsigned (a doit line): crlf.real is
// made with its description, crlf.body is not. Signed (crlf.art, a verify- line): unchanged, and
// with its empty first body line made one space (pgpverify drops trailing blanks, so the signature
// is still good), cover.crlfreal is made, cover.crlfbody is not. Fails on 62b0e8a1: crlf.body and
// cover.crlfbody were made from the body line, and the groups of the Control: headers were not.
func TestControlCRLFBlankLineIndentedBody(t *testing.T) {
	t.Run("unsigned", func(t *testing.T) {
		st, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
			Config: map[string]string{"path_generallog": "%s/general.log"},
			Files:  map[string]string{"dcontrol.ctl": cgLogLine + "newgroup:*:*:doit\n"}})
		feedReader(t, s, st, "e2e.test", controlArticle(t, "newgroup crlf.real",
			" this first body line starts with a space", "Control: newgroup crlf.body", "",
			"For your newsgroups file:", "crlf.real\tThe real group."))
		log := lhDone(t, s)
		cgWant(t, s, log, []string{"crlf.real"}, []string{"crlf.body"})
		if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"), "crlf.real")["crlf.real"]; d != "The real group." {
			t.Errorf("crlf.real: description %q, want %q\n%s", d, "The real group.", log)
		}
	})
	if !haveGpgv() {
		t.Skip("no gpgv for the signed cases")
	}
	keyring := coverKeyring(t)
	verify := coverVerifyAction(t, keyring)
	spaced := coverLines(t, "crlf")
	i := slices.Index(spaced, "")
	if i < 0 || spaced[i+1] != "" {
		t.Fatalf("crlf.art: the first body line is not empty: %q", spaced)
	}
	spaced[i+1] = " "
	coverStillVerifies(t, keyring, spaced)
	for _, c := range []struct {
		name string
		art  []string
	}{
		{"signed, unchanged", coverLines(t, "crlf")},
		{"signed, first body line one space", spaced},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, nil, "newgroup:*:cover.*:"+verify+"\n")
			feedReader(t, s, st, "e2e.test", c.art)
			log := lhDone(t, s)
			cgWant(t, s, log, []string{"cover.crlfreal"}, []string{"cover.crlfbody"})
			if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"), "cover.crlfreal")["cover.crlfreal"]; d != "The real group." {
				t.Errorf("cover.crlfreal: description %q, want %q\n%s", d, "The real group.", log)
			}
		})
	}
}
