package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// A newgroup and a checkgroups change the status of a group that exists only from y to m and
// back. n, x, j and "=group" (copied from another server by dsyncgroups, or set here) stay. "ym"
// counts as m (diablo-files(5)); a group without a status, which LIST ACTIVE shows as n, gets
// one. See CtlStatusChange() in dreaderd/control.c.

// localStatusGroups are the groups of these tests: the status, the flag the message gives and
// the status after it.
var localStatusGroups = []struct{ name, before, flag, after string }{
	{"e2e.closed", "x", "y", "x"},
	{"e2e.nopost", "n", "m", "n"},
	{"e2e.junked", "j", "y", "j"},
	{"e2e.alias", "=e2e.test", "y", "=e2e.test"},
	{"e2e.tomod", "y", "m", "m"},
	{"e2e.unmod", "m", "y", "y"},
	{"e2e.same", "y", "y", "y"},
}

// setLocalStatus makes a group with the status ("" for a record without one).
func setLocalStatus(t *testing.T, s *Site, group, status string) {
	t.Helper()
	fields := []string{"NB=0000000001", "NE=0000000000"}
	if status != "" {
		fields = append(fields, "S="+status)
	}
	for _, f := range fields {
		s.Run(t, "dkp", "-w", filepath.Join(s.Dir, "dactive.kp"), group, f)
	}
	if got := kpFields(t, s, group)["S"]; got != status {
		t.Fatalf("setup: %s has status %q, want %q", group, got, status)
	}
}

// TestCheckgroupsLocalStatus (D-473): a checkgroups that lists a group wrote y or m over its
// status; the changes it does not make are not in the control log as commands either.
func TestCheckgroupsLocalStatus(t *testing.T) {
	const kept = "e2e.closed e2e.nopost e2e.junked e2e.alias e2e.same e2e.ym e2e.nostatusalone"
	setup := func(s *Site) {
		for _, g := range localStatusGroups {
			setLocalStatus(t, s, g.name, g.before)
		}
		setLocalStatus(t, s, "e2e.ym", "ym")
		setLocalStatus(t, s, "e2e.nostatus", "")
		setLocalStatus(t, s, "e2e.nostatusalone", "")
	}
	body := []string{"e2e.test\tTest.", "e2e.ym\tDescribed. (Moderated)", "e2e.nostatus\tDescribed.", "e2e.nostatusalone"}
	for _, g := range localStatusGroups {
		line := g.name + "\tDescribed."
		if g.flag == "m" {
			line += " (Moderated)"
		}
		body = append(body, line)
	}
	for _, tc := range []struct {
		name, dcontrol string
		made           bool
		log            string
	}{
		{"made", "checkgroups:*:e2e.*:doit\n" + cgGroupLines, true,
			">> Checkgroups: 0 to add, 3 to change, 0 to remove (limit 10): made"},
		{"over the limit", "/maxdocheckgroups/:*:*:1\ncheckgroups:*:e2e.*:doit\n" + cgGroupLines, false,
			">> Checkgroups: 0 to add, 3 to change, 0 to remove (limit 1 for *): NOT made"},
		{"no newgroup line", "checkgroups:*:e2e.*:doit\n", false,
			">> Checkgroups: 0 to add, 3 to change, 0 to remove: not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, log := cgControlSite(t, cgLogLine+tc.dcontrol, []string{"e2e.test"}, setup, "checkgroups", body...)
			for _, g := range localStatusGroups {
				want := g.before
				if tc.made {
					want = g.after
				}
				if got := kpFields(t, s, g.name)["S"]; got != want {
					t.Errorf("%s: status %q before, %q after the checkgroups, want %q", g.name, g.before, got, want)
				}
			}
			if ym := kpFields(t, s, "e2e.ym")["S"]; ym != "ym" {
				t.Errorf("e2e.ym: status %q, want ym", ym)
			}
			for g, want := range map[string]bool{"e2e.nostatus": tc.made, "e2e.nostatusalone": false} {
				if got := kpFields(t, s, g)["S"]; got != "" && !want || got != "y" && want {
					t.Errorf("%s: status %q after the checkgroups, want one (y): %v", g, got, want)
				}
			}
			if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"))["e2e.closed"]; d != "Described." {
				t.Errorf("e2e.closed: description %q, want the one of the message", d)
			}
			for _, want := range []string{tc.log,
				">> Checkgroups: Group e2e.closed keeps its status x, not changed to y\n",
				">> Checkgroups: Group e2e.nopost keeps its status n, not changed to m\n",
				">> Checkgroups: Group e2e.alias keeps its status =e2e.test, not changed to y\n"} {
				if !strings.Contains(log, want) {
					t.Errorf("control log lacks %q", want)
				}
			}
			for _, g := range []string{"'e2e.tomod' m", "'e2e.unmod' y", "'e2e.nostatus' y"} {
				if strings.Contains(log, "dgrpctl modgroup "+g+" ") == tc.made {
					t.Errorf("control log: the command for %s must be there only when the change is not made (made: %v)", g, tc.made)
				}
			}
			for _, g := range strings.Fields(kept) {
				if strings.Contains(log, "dgrpctl modgroup '"+g+"' ") {
					t.Errorf("control log: a command to change %s, whose status stays", g)
				}
			}
			if t.Failed() {
				t.Logf("control log:\n%s", log)
			}
		})
	}
}

// TestNewgroupLocalStatus (D-479): a newgroup for a group that exists wrote y or m over its
// status; it still sets the description.
func TestNewgroupLocalStatus(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Files: map[string]string{"dcontrol.ctl": cgLogLine + "newgroup:*:e2e.*:doit\n"}})
	var arts [][]string
	newgroup := func(group, flag string) {
		control := "Control: newgroup " + group
		if flag == "m" {
			control += " moderated"
		}
		a := newArticle(msgID(t), "e2e.test", "cmsg newgroup "+group, "For your newsgroups file:", group+"\tDescribed.")
		arts = append(arts, append([]string{control}, a...))
	}
	for _, g := range localStatusGroups {
		setLocalStatus(t, s, g.name, g.before)
		newgroup(g.name, g.flag)
	}
	newgroup("e2e.new", "y")
	newgroup("e2e.newmod", "m")
	feedReader(t, s, st, "e2e.test", arts...)
	var log string
	testkit.WaitFor(t, testkit.Deadline(), "the newgroups in the control log", func() bool {
		b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cg.log"))
		log = string(b)
		return strings.Count(log, ">> processing completed ok") == len(arts)
	})
	desc := iscDescriptions(iscList(t, s, "NEWSGROUPS"))
	for _, g := range localStatusGroups {
		if got := kpFields(t, s, g.name)["S"]; got != g.after {
			t.Errorf("%s: status %q before, %q after the newgroup, want %q", g.name, g.before, got, g.after)
		}
		if desc[g.name] != "Described." {
			t.Errorf("%s: description %q, want the one of the message", g.name, desc[g.name])
		}
		if keeps := ">> Newgroup: Group " + g.name + " keeps its status " + g.before + ", not changed to " + g.flag + "\n"; strings.Contains(log, keeps) != (g.after != g.flag) {
			t.Errorf("control log: %q must be there only for a status that stays", keeps)
		}
	}
	for g, want := range map[string]string{"e2e.new": "y", "e2e.newmod": "m"} {
		if got := kpFields(t, s, g)["S"]; got != want {
			t.Errorf("%s: a new group with status %q, want %q", g, got, want)
		}
	}
	if t.Failed() {
		t.Logf("control log:\n%s", log)
	}
}
