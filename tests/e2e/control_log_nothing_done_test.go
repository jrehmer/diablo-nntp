package e2e

import (
	"strings"
	"testing"
)

// TestControlLogEndNothingDone (D-766): for a newgroup or rmgroup with an illegal group name, and a
// newgroup of a name that is too long, the processing status line of the control log is
// ">>NAME>> processing failed", with the reason on a line before it. For one that made, changed or
// removed a group it is ">> processing completed ok" as before, also for a newgroup that says what
// the group has already, and for an rmgroup of a group that does not exist, which says so on a line.
// The line about the mail comes after the status line.
func TestControlLogEndNothingDone(t *testing.T) {
	long := longName(hierNameMax+1, 'a')
	const rules = cgLogLine + cgGroupLines
	for _, c := range []struct {
		name    string
		command string
		want    string // a line of the control log
		failed  bool
		made    []string
		gone    []string
	}{
		{"newgroup bad name", "newgroup e2e..bad", ">> Newgroup: Illegal newsgroup name\n", true, nil, []string{"e2e..bad"}},
		{"newgroup long name", "newgroup " + long, ">> Newgroup: group " + long + " not created: ", true, nil, []string{long}},
		{"rmgroup bad name", "rmgroup e2e..bad", ">> Rmgroup: Illegal newsgroup name\n", true, nil, nil},
		{"rmgroup no group", "rmgroup e2e.none", ">> Rmgroup: group e2e.none does not exist\n", false, nil, []string{"e2e.none"}},
		{"newgroup", "newgroup e2e.new", ">> Newgroup: Created new group e2e.new flags=y\n", false, []string{"e2e.new"}, nil},
		{"newgroup there", "newgroup e2e.old", ">> Newgroup: updated group e2e.old flags=y ", false, []string{"e2e.old"}, nil},
		{"rmgroup", "rmgroup e2e.old", ">> RmGroup: Deleted group e2e.old\n", false, nil, []string{"e2e.old"}},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.old"},
				Config: map[string]string{"readergrouphash": "hierarchy"},
				Files:  map[string]string{"dcontrol.ctl": rules}})
			feedReader(t, s, st, "e2e.test", controlArticle(t, c.command))
			log := cgDone(t, s)
			cgWant(t, s, log, append([]string{"e2e.test"}, c.made...), c.gone)
			ctlEndWant(t, log, c.failed, false)
			if !strings.Contains(log, c.want) {
				t.Errorf("no line %q in the control log:\n%s", c.want, log)
			}
		})
	}
}

// TestControlLogEndNothingDoneMail (D-766): the mail of a mail line has the line and the
// processing status line of the log, here for an rmgroup of a group that does not exist.
func TestControlLogEndNothingDoneMail(t *testing.T) {
	if !haveFakeSendmail() {
		t.Skip("needs ci/fake-sendmail as the system's sendmail")
	}
	s := cgSiteArt(t, []string{"e2e.test"}, map[string]string{"dcontrol.ctl": "rmgroup:*:*:doit,mail\n"},
		controlArticle(t, "rmgroup e2e.none"))
	mails := newMailbox(s).waitMails(t, 1)
	if len(mails) != 1 {
		t.Fatalf("%d mails, want 1", len(mails))
	}
	ctlEndWant(t, mails[0].Msg, false, false)
	if !strings.Contains(mails[0].Msg, ">> Rmgroup: group e2e.none does not exist") {
		t.Errorf("no line about the group in the mail:\n%s", mails[0].Msg)
	}
}
