package e2e

import (
	"strings"
	"testing"
)

// TestCheckgroupsListedGroupsStay (D-474): a group is listed by its name; the description is
// optional (RFC 5537 section 4.2), and a line may be of any length. A line with the name alone
// or of 512 bytes or more was skipped, and its group removed as one that is not listed. So was
// the line of a group without a dot in its name.
func TestCheckgroupsListedGroupsStay(t *testing.T) {
	const ours = "Our description."
	d := func(n int) string { return strings.Repeat("d", n) }
	const boundary = "------=_NextPart_000_0001.0002"
	const boundary2 = "--nextPart1548293.LvFx2qVVIh" // only characters a group name may have
	const oursMod = "Our description. (Moderated)"
	groups := []struct {
		name, before string   // the group and its status, "" when it is not there
		lines        []string // its lines in the message
		after, desc  string   // its status and description after it
	}{
		{"e2e.gone", "y", nil, "", ""},
		{"e2e.described", "y", []string{"e2e.described\tTheirs."}, "y", "Theirs."},
		{"e2e.alone", "y", []string{"e2e.alone"}, "y", ours},
		{"e2e.alonemod", "m", []string{"e2e.alonemod"}, "m", oursMod}, // says nothing about moderation
		{"e2e.tab", "y", []string{"e2e.tab\t"}, "y", ours},
		{"e2e.blanks", "m", []string{"e2e.blanks\t \t"}, "m", oursMod},
		{"e2e.long", "y", []string{"e2e.long\t" + d(590)}, "y", d(255)},
		{"e2e.longmod", "m", []string{"e2e.longmod\t" + d(590) + " (Moderated)"}, "m", d(255)},
		{"e2e.midmod", "m", []string{"e2e.midmod\t" + d(300) + " (Moderated)"}, "m", d(255)},
		{"e2e.indented", "y", []string{strings.Repeat(" ", 505) + "e2e.indented\tTheirs."}, "y", "Theirs."},
		{"e2e.twice", "y", []string{"e2e.twice", "e2e.twice\tTheirs. (Moderated)", "e2e.twice"}, "m", "Theirs. (Moderated)"},
		{"e2e.odd&name", "y", []string{"e2e.odd&name"}, "y", ours},
		{"e2e", "y", []string{"e2e\tTheirs."}, "y", ours}, // its line is not used
		{"e2e.new", "", []string{"e2e.new"}, "y", "?"},
		{boundary, "", []string{boundary}, "", ""},
		{boundary2, "", []string{boundary2, boundary2 + "\t\t"}, "", ""}, // also with blanks after it
	}
	body := []string{"e2e.test\tTest."}
	for _, g := range groups {
		body = append(body, g.lines...)
	}
	s, log := cgControlSite(t, cgLogLine+"/maxdocheckgroups/:*:*:20\ncheckgroups:*:*:doit\n"+cgGroupLines, []string{"e2e.test"}, func(s *Site) {
		for _, g := range groups {
			if g.before != "" {
				d := ours
				if g.before == "m" {
					d = oursMod
				}
				s.Run(t, "dgrpctl", "newgroup", g.name, g.before, "", d)
			}
		}
	}, "checkgroups", body...)
	act, desc := cgActive(t, s), iscDescriptions(iscList(t, s, "NEWSGROUPS"))
	for _, g := range groups {
		if act[g.name] != g.after || desc[g.name] != g.desc {
			t.Errorf("%s: status %q, description %q, want %q and %q", g.name, act[g.name], desc[g.name], g.after, g.desc)
		}
	}
	if t.Failed() {
		t.Logf("control log:\n%s", log)
	}
}

// TestDgrpctlCheckgroupsNameAlone (D-474): the same for a name alone in the list of dgrpctl
// checkgroups: with exec the group was deleted, without it the output had the command to
// delete it. When the list has the group with a description too, that line counts.
func TestDgrpctlCheckgroupsNameAlone(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test", "e2e.gone"}, NoStart: true})
	s.Run(t, "dgrpctl", "newgroup", "e2e.alone", "y", "", "Our description.")
	s.Run(t, "dgrpctl", "newgroup", "e2e.alonemod", "m", "", "Our description. (Moderated)")
	s.Run(t, "dgrpctl", "newgroup", "e2e.twice", "y", "", "Our description.")
	s.WriteFile(t, "checkgroups", "--nextPart1548293.LvFx2qVVIh\t\t\n--nextPart1548293.LvFx2qVVIh\n------=_NextPart_000_0001.0002\ne2e.test\tTest.\ne2e.alone\ne2e.alonemod\ne2e.new\n"+
		"e2e.twice\tTheirs. (Moderated)\ne2e.twice\ne2e.newtwice\tNew. (Moderated)\ne2e.newtwice\n")
	cg := s.Dir + "/checkgroups"

	out := s.Run(t, "dgrpctl", "checkgroups", cg)
	if strings.Contains(out, "e2e.alone") || strings.Contains(out, "extPart") {
		t.Errorf("dgrpctl checkgroups wants to change a group that needs no change:\n%s", out)
	}
	for _, want := range []string{"dgrpctl newgroup 'e2e.new' y ", "dgrpctl rmgroup 'e2e.gone'", "dgrpctl modgroup 'e2e.twice' m ", "dgrpctl newgroup 'e2e.newtwice' m "} {
		if !strings.Contains(out, want) {
			t.Errorf("dgrpctl checkgroups: no %q in\n%s", want, out)
		}
	}
	for _, g := range []string{"modgroup 'e2e.twice'", "newgroup 'e2e.newtwice'"} {
		if n := strings.Count(out, "dgrpctl "+g+" "); n != 1 {
			t.Errorf("dgrpctl checkgroups: %d commands %q, want 1, for the line with a description:\n%s", n, g, out)
		}
	}

	out = s.Run(t, "dgrpctl", "checkgroups", "exec", cg)
	if f := kpFields(t, s, "e2e.alone"); f["S"] != "y" {
		t.Errorf("e2e.alone is in the list and was deleted or changed (%v):\n%s", f, out)
	}
	if gd := groupInfo(t, s, "e2e.alone")["GD"]; !strings.Contains(gd, "Our") {
		t.Errorf("e2e.alone: its description is gone, GD=%q", gd)
	}
	for _, g := range []string{"e2e.alonemod", "e2e.twice", "e2e.newtwice"} {
		if got := kpFields(t, s, g)["S"]; got != "m" {
			t.Errorf("%s: status %q, want m: a line with the name alone says nothing about it\n%s", g, got, out)
		}
	}
	if kpFields(t, s, "e2e.new")["S"] != "y" || kpFields(t, s, "e2e.gone") != nil || kpFields(t, s, "------=_NextPart_000_0001.0002") != nil ||
		kpFields(t, s, "--nextPart1548293.LvFx2qVVIh") != nil {
		t.Errorf("want e2e.new made, e2e.gone deleted and no group from the two boundary lines:\n%s", out)
	}
}

// TestDgrpctlCheckgroupsWildcardName (D-804): a list for dgrpctl checkgroups that begins with a line
// of text whose first word is "*.test". Only groups of the hierarchy of the first listed name can be
// deleted, here none, as no other name begins with "*.": with exec every group stays, without it no
// rmgroup command is printed. **Fails** without the fix: "*.*" matched each name with a dot.
func TestDgrpctlCheckgroupsWildcardName(t *testing.T) {
	groups := []string{"e2e.test", "e2e.more", "misc.test"}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: groups, NoStart: true})
	s.WriteFile(t, "checkgroups", "*.test groups, as of January\ne2e.test\tTest.\n")
	cg := s.Dir + "/checkgroups"
	if out := s.Run(t, "dgrpctl", "checkgroups", cg); strings.Contains(out, "rmgroup") {
		t.Errorf("dgrpctl checkgroups wants to remove groups:\n%s", out)
	}
	out := s.Run(t, "dgrpctl", "checkgroups", "exec", cg)
	for _, g := range groups {
		if kpFields(t, s, g) == nil {
			t.Errorf("%s was deleted:\n%s", g, out)
		}
	}
}
