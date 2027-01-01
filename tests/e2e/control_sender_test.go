package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// D-398: the <from> pattern of a newgroup, rmgroup or cancel line of dcontrol.ctl is compared
// with the sender's address, as that of a checkgroups line was already: the address of Sender:,
// else of From:, in lower case. Before, it was compared with the From: header as it is, and
// Sender: was not looked at.

// senderArticle is a control message with this From: header and, when sender is not "-", this
// Sender: header.
func senderArticle(t *testing.T, command, from, sender string, body ...string) []string {
	t.Helper()
	a := controlArticle(t, command, body...)
	for i, l := range a {
		if strings.HasPrefix(l, "From: ") {
			a[i] = "From: " + from
			break
		}
	}
	if sender != "-" {
		a = withHeaders(a, "Sender: "+sender)
	}
	return a
}

// TestControlSenderPattern (D-398): one newgroup for each case, for a group of its own, with the
// dcontrol.ctl lines of the case for that group; the group exists afterwards only when the last
// line that matches the sender is a doit line. The rows with was != made fail before the fix.
func TestControlSenderPattern(t *testing.T) {
	const (
		good  = "allowed@example.org"
		other = "other@example.net"
		named = "Group Admin <" + good + ">"
	)
	cases := []struct {
		from, sender string // sender "-": no Sender: header
		pat          string // %s in rules is the group
		rules        string // "" for newgroup:<pat>:<group>:doit
		was, made    bool
	}{
		// the address of From:
		{good, "-", good, "", true, true},
		{named, "-", good, "", true, true},
		{good + " (Group Admin)", "-", good, "", true, true},
		{"Group Admin\r\n <" + good + ">", "-", good, "", true, true},
		{good + "\r\n (Group Admin)", "-", good, "", true, true},
		{"ALLOWED@Example.ORG", "-", good, "", false, true},
		{named, "-", "Allowed@EXAMPLE.org", "", false, true},
		// the name is not the address
		{`"` + good + `" <` + other + ">", "-", good, "", false, false},
		{good + " <" + other + ">", "-", good, "", true, false},
		{other + " (" + good + ")", "-", good, "", false, false},
		// Sender: first, an empty one does not count
		{other, good, good, "", false, true},
		{other, named, good, "", false, true},
		{good, other, good, "", true, false},
		{good, "", good, "", true, true},
		{good, "(no address)", good, "", true, false},
		// more than one address, a group of addresses, no address
		{other + ", " + good, "-", good, "", true, false},
		{good + ", " + other, "-", good, "", false, false},
		{named + ", Other <" + other + ">", "-", good, "", true, false},
		{"Other <" + other + ">, " + named, "-", good, "", true, true},
		{other + ", " + good, good, good, "", true, true},
		{"Admins: " + good + ";", "-", good, "", false, false},
		{"Group Admin", "-", good, "", false, false},
		{"Group Admin", "-", "*", "", true, true},
		{"<>", "-", "*", "", true, true},
		// wildcards and lists
		{named, "-", "*", "", true, true},
		{named, "-", "*@example.org", "", true, true},
		{named, "-", "allowed@*", "", true, true},
		{named, "-", "*example.org*", "", true, true},
		{named, "-", other + "|" + good, "", false, true},
		// a pattern with a character that no address has: also the From: header as it is
		{named, "-", "Group Admin *", "", true, true},
		{named, other, "Group Admin *", "", true, true},
		{named, "-", "*<" + good + ">*", "", true, true},
		{named, "-", "*<ALLOWED@example.org>*", "", false, false},
		{"o'brien@example.org", "-", "o'brien@example.org", "", true, true},
		// a name without such a character is no longer found in From:
		{"Admin <" + good + ">", "-", "Admin*", "", true, false},
		// drop and log lines after a doit line for everyone
		{good, "-", good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{other, good, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", true, false},
		// a drop line also matches From: as before the fix, whatever Sender: says
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{good, "(no address)", good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{good + " <" + other + ">", "-", good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{other + ", " + good, "-", good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{"Admin <" + good + ">", "-", "Admin*", "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		{"ALLOWED@Example.ORG", "-", good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", true, false},
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop,log=drop.log\n", false, false},
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:log=drop.log,drop\n", false, false},
		{good, other, good, "newgroup:*:%[1]s:doit\nall:%[2]s:%[1]s:drop=drop.log\n", false, false},
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:verify-e2e-key,drop\n", false, false},
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop,break\nnewgroup:*:%[1]s:doit\n", false, false},
		{other, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", true, true},
		// the last line that matches decides, also after a drop line
		{good, other, good, "newgroup:%[2]s:%[1]s:drop\nnewgroup:*:%[1]s:doit\n", true, true},
		{good, other, good, "newgroup:%[2]s:%[1]s:drop\nnewgroup:other@example.net:%[1]s:doit\n", false, true},
		// a doit after drop in one line carries out: no drop line
		{good, other, good, "newgroup:%[2]s:%[1]s:drop,doit\n", true, false},
		{other, good, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:log=sender.log\n", true, false},
		{named, "-", "Group Admin *", "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:drop\n", false, false},
		// a log or verify- line does not match From: as a drop line does
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:log=sender.log\n", false, true},
		{good, other, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:verify-e2e-key\n", false, true},
		// a verify- line that matches now is the last one: no signature, not made
		{other, good, good, "newgroup:*:%[1]s:doit\nnewgroup:%[2]s:%[1]s:verify-e2e-key\n", true, false},
	}
	rules := cgLogLine
	group := func(i int) string { return fmt.Sprintf("e2e.s%d", i) }
	for i, c := range cases {
		r := c.rules
		if r == "" {
			r = "newgroup:%[2]s:%[1]s:doit\n"
		}
		rules += fmt.Sprintf(r, group(i), c.pat)
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Files: map[string]string{"dcontrol.ctl": rules}})
	for i, c := range cases {
		// the 235 comes after the message has been carried out
		feedReader(t, s, st, "e2e.test", senderArticle(t, "newgroup "+group(i), c.from, c.sender))
	}
	active := cgActive(t, s)
	for i, c := range cases {
		_, made := active[group(i)]
		row := fmt.Sprintf("From: %q Sender: %q pattern %q", c.from, c.sender, c.pat)
		if c.rules != "" {
			row += fmt.Sprintf(" rules %q", fmt.Sprintf(c.rules, group(i), c.pat))
		}
		t.Logf("%s: made %v (before D-398 %v)", row, made, c.was)
		if made != c.made {
			t.Errorf("%s: made %v, want %v", row, made, c.made)
		}
	}
	for name, want := range map[string]int{"sender.log": 1, "drop.log": 3} {
		b, _ := os.ReadFile(filepath.Join(s.Dir, "log", name))
		if n := strings.Count(string(b), "\n<< Control: newgroup "); n != want {
			t.Errorf("%d messages in %s, want %d:\n%s", n, name, want, b)
		}
	}
}

// TestControlSenderOtherTypes (D-398): an rmgroup line and a cancel line match the address of
// Sender:, and no longer that of From: beside a Sender:. One with drop still matches From: too.
func TestControlSenderOtherTypes(t *testing.T) {
	const good, other, dropped = "allowed@example.org", "other@example.net", "dropped@example.com"
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.bysender", "e2e.byfrom", "e2e.dropped"},
		Config: map[string]string{"readercanlock": "all"},
		Files: map[string]string{"dcontrol.ctl": "rmgroup:" + good + ":*:doit\ncancel:" + good + ":*:doit\n" +
			"rmgroup:*:e2e.dropped:doit\nrmgroup:" + good + ":e2e.dropped:drop\ncancel:" + dropped + ":*:drop\n"}})
	feedReader(t, s, st, "e2e.test", senderArticle(t, "rmgroup e2e.byfrom", good, other))
	feedReader(t, s, st, "e2e.test", senderArticle(t, "rmgroup e2e.bysender", other, "Admin <"+good+">"))
	feedReader(t, s, st, "e2e.test", senderArticle(t, "rmgroup e2e.dropped", good, other))
	cgWant(t, s, "", []string{"e2e.byfrom", "e2e.dropped"}, []string{"e2e.bysender"})

	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	// the last article of the group is the target, with number n
	target := func() (string, string) {
		id := msgID(t)
		feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "target", "body"))
		f := strings.Fields(c.ExpectCmd(211, "GROUP e2e.test"))
		return id, f[len(f)-2]
	}
	for _, k := range []struct {
		from, sender string
		code         int // of STAT of the target afterwards
	}{
		{other, good, 423},
		{good, other, 223},
		{good, dropped, 223},
		{dropped, good, 223},
	} {
		id, n := target()
		c.ExpectCmd(223, "STAT %s", n)
		feedReader(t, s, st, "e2e.test", senderArticle(t, "cancel "+id, k.from, k.sender, "cancel"))
		c.ExpectCmd(211, "GROUP e2e.test")
		if code, _ := c.Cmd("STAT %s", n); code != k.code {
			t.Errorf("cancel with From: %s, Sender: %s: STAT of the target %d, want %d", k.from, k.sender, code, k.code)
		}
	}
}

// TestControlSenderSigned (D-398): the verify- line of a signed newgroup matches its address in any
// letter case. A Sender: that is not in the list of signed headers picks no line, as for a
// checkgroups: that newgroup is refused, although its signature is good. Without a Sender: the
// list needs none.
func TestControlSenderSigned(t *testing.T) {
	sigNeedEd25519(t)
	k := sigGpgKeys(t)
	fpr := sigGenKey(t, k, "Control <control@gen.example>")
	pub, err := k.run("", "--export", fpr)
	if err != nil || len(pub) == 0 {
		t.Fatalf("gpg --export: %v\n%s", err, pub)
	}
	keyring := filepath.Join(t.TempDir(), "trustedkeys.gpg")
	if err := os.WriteFile(keyring, pub, 0o644); err != nil {
		t.Fatal(err)
	}
	unlisted := sigGenNewgroup(t, k, fpr, "unlisted", "Sender")
	coverStillVerifies(t, keyring, unlisted)
	noSender := slices.DeleteFunc(sigGenNewgroup(t, k, fpr, "none", "Sender"), func(l string) bool {
		return strings.HasPrefix(l, "Sender: ")
	})
	for _, c := range []struct {
		name string
		art  []string
		made bool
	}{
		{"Sender signed", sigGenNewgroup(t, k, fpr, "listed"), true},
		{"Sender not signed", unlisted, false},
		{"no Sender", noSender, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, st := lhSite(t, keyring, nil, "newgroup:CONTROL@Gen.Example:sig.*:verify-"+fpr+"\n")
			feedReader(t, s, st, "e2e.test", c.art)
			log := lhDone(t, s)
			if c.made {
				cgWant(t, s, log, []string{"sig.new"}, nil)
				return
			}
			cgWant(t, s, log, nil, []string{"sig.new"})
			if why := "pgp signature does not cover the Sender: header"; !strings.Contains(log, why) {
				t.Errorf("control log without %q:\n%s", why, log)
			}
		})
	}
}

// TestControlSenderMail (D-398): a mail line that matches the address of Sender: sends the mail.
func TestControlSenderMail(t *testing.T) {
	if !haveFakeSendmail() {
		t.Skip("needs ci/fake-sendmail as the system's sendmail")
	}
	s := cgSiteArt(t, []string{"e2e.test"}, map[string]string{"dcontrol.ctl": "newgroup:*:*:log=cg.log\nnewgroup:allowed@example.org:*:mail\n"},
		senderArticle(t, "newgroup e2e.mailed", "other@example.net", "Admin <allowed@example.org>"))
	mails := newMailbox(s).waitMails(t, 1)
	if len(mails) != 1 {
		t.Fatalf("%d mails, want 1", len(mails))
	}
	if !strings.Contains(mails[0].Msg, "Control: newgroup e2e.mailed") {
		t.Errorf("the mail is not about the newgroup:\n%s", mails[0].Msg)
	}
}
