package e2e

import (
	"fmt"
	"strings"
	"testing"
)

// The scope of a checkgroups, RFC 5537 section 5.2.3: "Control: checkgroups de !de.alt #7" is
// about de.* without de.alt.*. A name stands for the group of that name and all below it, one
// with "!" leaves out whatever its place, "#7" is the serial number of the list. Without a
// name the message covers every hierarchy its body has groups of. See CgInScope() in
// dreaderd/control.c.

// cgControlSite starts a reader site with the dcontrol.ctl lines, runs setup on it (nil for
// none) and feeds it a checkgroups with control as the value of its Control: header ("\n"
// where the header is folded) and the lines as the body. It returns the control log too.
func cgControlSite(t *testing.T, dcontrol string, groups []string, setup func(*Site), control string, lines ...string) (*Site, string) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups, Files: map[string]string{"dcontrol.ctl": dcontrol}})
	if setup != nil {
		setup(s)
	}
	var art []string
	for _, l := range cgArticle(t, "", nil, lines...) {
		if l == "Control: checkgroups" {
			art = append(art, strings.Split("Control: "+control, "\n")...)
		} else {
			art = append(art, l)
		}
	}
	feedReader(t, s, st, "e2e.test", art)
	return s, cgDone(t, s)
}

// TestCheckgroupsScope (D-472): a checkgroups creates, changes and removes only groups of its
// scope; the arguments were not read, and the groups they leave out were removed.
func TestCheckgroupsScope(t *testing.T) {
	const doit = cgLogLine + "checkgroups:*:e2e.*:doit\n" + cgGroupLines
	groups := []string{"e2e.test", "e2e.gone", "e2e.alternate.gone"}
	const ours = "Our description."
	setup := func(s *Site) { s.Run(t, "dgrpctl", "newgroup", "e2e.alt.one", "y", "", ours) }

	excluded := []string{"e2e.test\tTest.", "e2e.new\tNew."}
	excludedListed := append([]string{"e2e.alt.one\tTheir description. (Moderated)", "e2e.alt.new\tNew."}, excluded...)
	for _, tc := range []struct {
		name, control   string
		body            []string
		present, absent []string
	}{
		{"excluded groups not listed", "checkgroups e2e !e2e.alt", excluded,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone"}},
		{"excluded groups listed", "checkgroups e2e !e2e.alt", excludedListed,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone", "e2e.alt.new"}},
		{"exclusion first", "checkgroups !e2e.alt e2e", excluded,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone"}},
		{"folded, with a serial number", "checkgroups e2e\n\t!e2e.alt  #2009021301", excluded,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone"}},
		{"many names", "checkgroups e2e !e2e.a !e2e.b !e2e.c !e2e.d !e2e.e !e2e.f !e2e.g !e2e.h !e2e.alt", excluded,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone"}},
		{"part of a hierarchy", "checkgroups e2e.alt", []string{"e2e.alt.new\tNew.", "e2e.new\tNot in the scope."},
			[]string{"e2e.test", "e2e.gone", "e2e.alternate.gone", "e2e.alt.new"}, []string{"e2e.alt.one", "e2e.new"}},
		{"exclusion only", "checkgroups !e2e.alt", excluded,
			[]string{"e2e.test", "e2e.gone", "e2e.alternate.gone", "e2e.alt.one"}, []string{"e2e.new"}},
		{"serial number only", "checkgroups #2009021301", excluded,
			[]string{"e2e.test", "e2e.new"}, []string{"e2e.gone", "e2e.alternate.gone", "e2e.alt.one"}},
		{"no scope", "checkgroups", excluded,
			[]string{"e2e.test", "e2e.new"}, []string{"e2e.gone", "e2e.alternate.gone", "e2e.alt.one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, log := cgControlSite(t, doit, groups, setup, tc.control, tc.body...)
			cgWant(t, s, log, tc.present, tc.absent)
			for _, g := range tc.present {
				if g != "e2e.alt.one" {
					continue
				}
				if d := iscDescriptions(iscList(t, s, "NEWSGROUPS"))[g]; d != ours || cgActive(t, s)[g] != "y" {
					t.Errorf("%s: status %q, description %q, want y and %q: it is not in the scope", g, cgActive(t, s)[g], d, ours)
				}
			}
		})
	}

	// an argument that is no name: what the sender means to leave out is not known
	for _, scope := range []string{"e2e !e2e.alt.*", "e2e !e2e.alt.", "e2e ! e2e.alt", "e2e,!e2e.alt"} {
		t.Run("not a name: "+scope, func(t *testing.T) {
			s, log := cgControlSite(t, doit, groups, setup, "checkgroups "+scope, excluded...)
			cgWant(t, s, log, append([]string{"e2e.alt.one"}, groups...), []string{"e2e.new"})
			if want := ">> Checkgroups: nothing done, an argument is not the name of a hierarchy: " + scope + "\n"; !strings.Contains(log, want) {
				t.Errorf("control log lacks %q:\n%s", want, log)
			}
		})
	}

	// groups left out do not count for the limit of changes (10)
	t.Run("limit", func(t *testing.T) {
		groups := []string{"e2e.test"}
		for i := 0; i < 11; i++ {
			groups = append(groups, fmt.Sprintf("e2e.alt.n%d", i))
		}
		s, log := cgControlSite(t, doit, groups, nil, "checkgroups e2e !e2e.alt", excluded...)
		cgWant(t, s, log, append([]string{"e2e.new"}, groups...), nil)
	})

	// a log line reports the groups of the scope
	t.Run("log line", func(t *testing.T) {
		s, log := cgControlSite(t, cgLogLine+"checkgroups:*:e2e.*:log\n"+cgGroupLines, groups, setup, "checkgroups e2e !e2e.alt", excludedListed...)
		cgWant(t, s, log, append([]string{"e2e.alt.one"}, groups...), []string{"e2e.new"})
		if want := ">> Checkgroups: not acted on (newsgroups e2e.*):\ne2e.test\tTest.\ne2e.new\tNew.\n>>"; !strings.Contains(log, want) {
			t.Errorf("control log lacks %q:\n%s", want, log)
		}
	})
}
