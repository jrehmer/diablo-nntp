package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The end of the control log of a control message (D-760): ">> processing completed ok" or
// ">>...>> processing failed". A checkgroups whose verify- line did not verify it, and of which
// no doit or verify- line checked a group, ends with "failed" also when a log or mail line of
// dcontrol.ctl reported its groups.

// ctlNothingDone is the line before the last one for such a checkgroups.
const ctlNothingDone = ">> Checkgroups: nothing done, the signature was not verified\n"

// ctlEndVerify is a verify- action that the unsigned messages of these tests do not pass.
const ctlEndVerify = "verify-nobody@example.invalid"

// ctlEndSite starts a reader site with the groups and dcontrol.ctl, feeds it art, and returns
// the site and the control log cg.log once the message is done.
func ctlEndSite(t *testing.T, groups []string, dcontrol string, art []string) (*Site, string) {
	t.Helper()
	s := cgSiteArt(t, groups, map[string]string{"dcontrol.ctl": dcontrol}, art)
	return s, cgDone(t, s)
}

// ctlEndWant checks the end of the control log: failed or ok, and whether the line
// ctlNothingDone is there.
func ctlEndWant(t *testing.T, log string, failed, nothing bool) {
	t.Helper()
	end := ""
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, ">>") && strings.Contains(l, ">> processing ") {
			end = l
		}
	}
	t.Logf("end of the control log: %s", end)
	want := ">> processing completed ok"
	if failed {
		want = ">> processing failed"
	}
	if !strings.HasSuffix(end, want) {
		t.Errorf("the control log ends with %q, want %q:\n%s", end, want, log)
	}
	if got := strings.Contains(log, ctlNothingDone); got != nothing {
		t.Errorf("%q in the control log: %v, want %v:\n%s", ctlNothingDone, got, nothing, log)
	}
}

// TestControlLogEndCheckgroups: an unsigned checkgroups for e2e.test and e2e.new (and
// other.new) with the lines of each case after "all:*:*:log=cg.log", which reports the groups
// that no later line took.
// (The names of the cases are short: they are in the path of the reader's socket.)
func TestControlLogEndCheckgroups(t *testing.T) {
	const verify = "checkgroups:*:e2e.*:" + ctlEndVerify + "\n"
	e2e := []string{"e2e.test\tThe test group.", "e2e.new\tNew."}
	both := append([]string{"other.new\tNew."}, e2e...)
	for _, c := range []struct {
		name    string
		rules   string
		body    []string
		made    []string
		notMade []string
		failed  bool
		nothing bool
	}{
		// nothing done: these ended with ok before
		{"verify and log", verify, e2e, nil, []string{"e2e.new"}, true, true},
		{"cannot verify", "checkgroups:*:e2e.*:dgpverify\n", e2e, nil, []string{"e2e.new"}, true, true},
		{"verify, idle doit", "checkgroups:*:other.*:doit\n" + verify, e2e, nil, []string{"e2e.new"}, true, true},
		{"drop, verify", "checkgroups:*:other.*:drop\n" + verify, both, nil, []string{"e2e.new", "other.new"}, true, true},
		{"verify, more groups", verify, both, nil, []string{"e2e.new", "other.new"}, true, true},
		// the last =log is the log of the message, the verify line has its own
		{"verify, own log", "checkgroups:*:e2e.*:" + ctlEndVerify + "=own.log\ncheckgroups:*:zzz.*:log=cg.log\n", e2e, nil, []string{"e2e.new"}, true, true},
		{"verify, break", verify[:len(verify)-1] + ",break\n", e2e, nil, []string{"e2e.new"}, true, true},
		// as before
		{"log only", "", e2e, nil, []string{"e2e.new"}, false, false},
		{"verify, no group", "checkgroups:*:zzz.*:" + ctlEndVerify + "\n", e2e, nil, []string{"e2e.new"}, false, false},
		{"verify, drop", verify + "checkgroups:*:e2e.*:drop\n", e2e, nil, []string{"e2e.new"}, false, false},
		{"doit, verify", "checkgroups:*:*:doit\n" + verify, e2e, []string{"e2e.new"}, nil, false, false},
		{"other doit, verify", "checkgroups:*:other.*:doit\n" + verify, both, []string{"other.new"}, []string{"e2e.new"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, log := ctlEndSite(t, []string{"e2e.test"}, cgLogLine+c.rules+cgGroupLines, controlArticle(t, "checkgroups", c.body...))
			cgWant(t, s, log, append([]string{"e2e.test"}, c.made...), c.notMade)
			ctlEndWant(t, log, c.failed, c.nothing)
		})
	}
	// no line but the verify line: "no line of dcontrol.ctl acted on it", failed as before
	t.Run("verify alone", func(t *testing.T) {
		s, log := ctlEndSite(t, []string{"e2e.test"}, "checkgroups:*:e2e.*:"+ctlEndVerify+"=cg.log\n"+cgGroupLines, controlArticle(t, "checkgroups", e2e...))
		cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.new"})
		ctlEndWant(t, log, true, false)
	})
	// A group of the file localgroups is left alone with a good signature too, so a verify line
	// refuses nothing when it has only such groups of the message. A stand-in pgpverify takes
	// the signature of a signed message for that of the key e2e-key.
	sig := []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"}
	for _, c := range []struct {
		name   string
		rules  string
		extra  []string
		body   []string
		want   []string // in the control log
		failed bool
	}{
		{"local", verify, nil, []string{"e2e.local.a\tLocal."},
			[]string{">> Checkgroups: skipped (newsgroups e2e.*)"}, false},
		{"local, two verify", "checkgroups:*:e2e.local.a:verify-e2e-key\ncheckgroups:*:e2e.local.b:" + ctlEndVerify + "\n", sig,
			[]string{"e2e.local.a\tLocal.", "e2e.local.b\tLocal."},
			[]string{">> Checkgroups: verified (newsgroups e2e.local.a)", ">> Checkgroups: skipped (newsgroups e2e.local.b)"}, false},
		{"local and other", verify, nil, []string{"e2e.local.a\tLocal.", "e2e.new\tNew."},
			[]string{">> Checkgroups: skipped (newsgroups e2e.*)"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"}, NoStart: true,
				Files: map[string]string{"dcontrol.ctl": cgLogLine + "checkgroups:*:*:log\n" + c.rules + cgGroupLines,
					"localgroups": "e2e.local.*\n"}})
			if err := os.MkdirAll(filepath.Join(s.Dir, "dbin"), 0o755); err != nil {
				t.Fatal(err)
			}
			s.WriteFile(t, "dbin/pgpverify", "#!/bin/sh\ncat > /dev/null\n"+pgpvEchoSigner+"\nexit 0\n")
			if err := os.Chmod(filepath.Join(s.Dir, "dbin", "pgpverify"), 0o755); err != nil {
				t.Fatal(err)
			}
			_, port, _ := strings.Cut(s.Addr, ":")
			startReader(t, s, "[127.0.0.1]:"+port)
			feedReader(t, s, st, "e2e.test", cgArticle(t, "", c.extra, c.body...))
			log := cgDone(t, s)
			cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.local.a", "e2e.local.b", "e2e.new"})
			for _, w := range c.want {
				if !strings.Contains(log, w) {
					t.Errorf("control log without %q:\n%s", w, log)
				}
			}
			ctlEndWant(t, log, c.failed, c.failed)
		})
	}
}

// TestControlLogEndOthers: for a newgroup, rmgroup or cancel only the last matching line counts:
// a verify- line that is not passed ends the log with failed, and a later log line with ok (the
// message is dropped, no signature is asked for).
func TestControlLogEndOthers(t *testing.T) {
	for _, c := range []struct {
		name    string
		command string
		rules   string
		failed  bool
	}{
		{"newgroup verify", "newgroup e2e.new", "newgroup:*:e2e.*:" + ctlEndVerify + "\n", true},
		{"newgroup log, verify", "newgroup e2e.new", "newgroup:*:*:log\nnewgroup:*:e2e.*:" + ctlEndVerify + "\n", true},
		{"newgroup drop+verify", "newgroup e2e.new", "newgroup:*:e2e.*:drop," + ctlEndVerify + "\n", true},
		{"newgroup verify, log", "newgroup e2e.new", "newgroup:*:e2e.*:" + ctlEndVerify + "\nnewgroup:*:*:log\n", false},
		{"rmgroup verify", "rmgroup e2e.old", "rmgroup:*:e2e.*:" + ctlEndVerify + "\n", true},
		{"rmgroup verify, log", "rmgroup e2e.old", "rmgroup:*:e2e.*:" + ctlEndVerify + "\nrmgroup:*:*:log\n", false},
		{"cancel verify", "cancel <none@e2e.invalid>", "cancel:*:*:" + ctlEndVerify + "\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, log := ctlEndSite(t, []string{"e2e.test", "e2e.old"}, cgLogLine+c.rules, controlArticle(t, c.command))
			cgWant(t, s, log, []string{"e2e.test", "e2e.old"}, []string{"e2e.new"})
			ctlEndWant(t, log, c.failed, false)
		})
	}
}

// TestControlLogEndSigned: a checkgroups with a real signature (testdata/pgpcover) and the lines
// log and verify-: with a good signature it is acted on and the log ends with ok; with its body
// changed after signing, nothing is done and the log ends with failed.
func TestControlLogEndSigned(t *testing.T) {
	if !haveGpgv() {
		t.Skip("no gpgv")
	}
	keyring := coverKeyring(t)
	rules := "checkgroups:*:*:log\ncheckgroups:*:cover.*:" + coverVerifyAction(t, keyring) + "\n" + cgGroupLines
	good := coverLines(t, "checkgroups")
	bad := append(append([]string{}, good...), "cover.c\tAdded after signing.")
	for _, c := range []struct {
		name            string
		art             []string
		present, absent []string
		failed          bool
	}{
		{"good signature", good, []string{"cover.a", "cover.b"}, []string{"cover.old"}, false},
		{"bad signature", bad, []string{"cover.a", "cover.old"}, []string{"cover.b", "cover.c"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, []string{"cover.a", "cover.old"}, rules)
			feedReader(t, s, st, "e2e.test", c.art)
			log := lhDone(t, s)
			cgWant(t, s, log, c.present, c.absent)
			ctlEndWant(t, log, c.failed, c.failed)
			if c.failed && !strings.Contains(log, ">> Checkgroups: skipped (newsgroups cover.*): pgp signature bad") {
				t.Errorf("no line about the bad signature:\n%s", log)
			}
		})
	}
}

// TestControlLogEndMail: the mail of a mail line has the same end as the control log.
func TestControlLogEndMail(t *testing.T) {
	if !haveFakeSendmail() {
		t.Skip("needs ci/fake-sendmail as the system's sendmail")
	}
	for _, c := range []struct {
		name   string
		rules  string
		failed bool
	}{
		{"verify and mail", "checkgroups:*:*:mail\ncheckgroups:*:e2e.*:" + ctlEndVerify + "\n", true},
		{"mail only", "checkgroups:*:*:mail\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// no =log: the log is a temporary file, only for the mail
			s := cgSiteArt(t, []string{"e2e.test"}, map[string]string{"dcontrol.ctl": c.rules + cgGroupLines},
				controlArticle(t, "checkgroups", "e2e.test\tThe test group.", "e2e.new\tNew."))
			mails := newMailbox(s).waitMails(t, 1)
			if len(mails) != 1 {
				t.Fatalf("%d mails, want 1", len(mails))
			}
			ctlEndWant(t, mails[0].Msg, c.failed, c.failed)
			if _, err := os.Stat(filepath.Join(s.Dir, "log", "cg.log")); err == nil {
				t.Error("there is a cg.log")
			}
		})
	}
}
