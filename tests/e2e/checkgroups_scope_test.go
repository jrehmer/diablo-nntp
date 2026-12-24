package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// The scope of a checkgroups, RFC 5537 section 5.2.3: "Control: checkgroups de !de.alt #7" is
// about de.* without de.alt.*. A name stands for the group of that name and all below it, one
// with "!" leaves out whatever its place, "#7" is the serial number of the list. Without a
// name the message covers every hierarchy its body has groups of. See CgInScope() in
// dreaderd/control.c.

// cgControlArticle is a checkgroups with control as the value of its Control: header ("\n"
// where the header is folded) and the lines as the body.
func cgControlArticle(t *testing.T, control string, lines ...string) []string {
	t.Helper()
	var art []string
	for _, l := range cgArticle(t, "", nil, lines...) {
		if l == "Control: checkgroups" {
			art = append(art, strings.Split("Control: "+control, "\n")...)
		} else {
			art = append(art, l)
		}
	}
	return art
}

// cgScopeNames is "checkgroups" and a scope of n names, e2e and n-1 that are left out, the
// last one !e2e.alt, folded into lines of 50 names.
func cgScopeNames(n int) string {
	var b strings.Builder
	b.WriteString("checkgroups e2e")
	for i := 1; i < n-1; i++ {
		sep := " "
		if i%50 == 0 {
			sep = "\n "
		}
		fmt.Fprintf(&b, "%s!e2e.n%05d", sep, i)
	}
	return b.String() + " !e2e.alt"
}

// cgControlSite starts a reader site with the dcontrol.ctl lines, runs setup on it (nil for
// none) and feeds it the checkgroups cgControlArticle(control, lines). It returns the control
// log too.
func cgControlSite(t *testing.T, dcontrol string, groups []string, setup func(*Site), control string, lines ...string) (*Site, string) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups, Files: map[string]string{"dcontrol.ctl": dcontrol}})
	if setup != nil {
		setup(s)
	}
	feedReader(t, s, st, "e2e.test", cgControlArticle(t, control, lines...))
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
		{"64 names", cgScopeNames(64), excluded,
			[]string{"e2e.test", "e2e.new", "e2e.alt.one"}, []string{"e2e.gone", "e2e.alternate.gone"}},
		{"part of a hierarchy", "checkgroups e2e.alt", []string{"e2e.alt.new\tNew.", "e2e.new\tNot in the scope."},
			[]string{"e2e.test", "e2e.gone", "e2e.alternate.gone", "e2e.alt.new"}, []string{"e2e.alt.one", "e2e.new"}},
		{"two parts, one without a listed group", "checkgroups e2e.alt e2e.comp", []string{"e2e.comp.one\tNew."},
			[]string{"e2e.test", "e2e.gone", "e2e.alternate.gone", "e2e.comp.one"}, []string{"e2e.alt.one"}},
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

	// an argument that is no name: what the sender means to leave out is not known; and more
	// names than dreaderd takes
	noName := "an argument is not the name of a hierarchy"
	for _, tc := range []struct{ name, control, why string }{
		{"wildcard", "checkgroups e2e !e2e.alt.*", noName},
		{"dot at the end", "checkgroups e2e !e2e.alt.", noName},
		{"exclamation mark alone", "checkgroups e2e ! e2e.alt", noName},
		{"comma", "checkgroups e2e,!e2e.alt", noName},
		{"65 names", cgScopeNames(65), "too many names of hierarchies"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, log := cgControlSite(t, doit, groups, setup, tc.control, excluded...)
			cgWant(t, s, log, append([]string{"e2e.alt.one"}, groups...), []string{"e2e.new"})
			if want := ">> Checkgroups: nothing done, unusable scope in the Control: header: " + tc.why + "\n"; !strings.Contains(log, want) {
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
		if want := ">> Checkgroups: not acted on (newsgroups e2e.*):\n>> e2e.test\tTest.\n>> e2e.new\tNew.\n>>"; !strings.Contains(log, want) {
			t.Errorf("control log lacks %q:\n%s", want, log)
		}
	})
}

// TestCheckgroupsScopeManyNames (D-472): the scope is read once and has at most 64 names. The
// feed process answers the article after it has acted on it, and takes nothing else meanwhile;
// with the scope read again for each line of the body, 20000 names and 20000 lines took it half
// a minute. The time allowed is measured against the same body without a scope, so that a slow
// machine passes too.
func TestCheckgroupsScopeManyNames(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.gone"},
		Config: map[string]string{"readermaxartsize": "2m"}, // the article has 600 KB
		Files:  map[string]string{"dcontrol.ctl": cgLogLine + "checkgroups:*:e2e.*:doit\n" + cgGroupLines}})
	body := []string{"e2e.test\tTest.", "e2e.new\tNew."}
	for i := 0; i < 20000; i++ {
		body = append(body, fmt.Sprintf("e2e.alt.g%05d\tx", i))
	}
	p := s.dialFrom(t, PeerIP)
	p.Deadline = 5 * time.Minute // for the reply, to report how long it took
	done := 0
	feed := func(control string) (time.Duration, string) {
		t.Helper()
		art := cgControlArticle(t, control, body...)
		p.ExpectCmd(335, "IHAVE %s", headerValue(art, "Message-ID"))
		start := time.Now()
		p.MustSend(client.Stuff(art))
		p.ExpectStatus(235, "IHAVE")
		took := time.Since(start)
		done++
		var log string
		testkit.WaitFor(t, testkit.Deadline(), "the checkgroups in the control log", func() bool {
			b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cg.log"))
			log = string(b)
			return strings.Count(log, "\n>> processing completed ok")+strings.Count(log, ">> processing failed") >= done
		})
		return took, log
	}

	many, log := feed(cgScopeNames(20000))
	act := cgActive(t, s)
	if act["e2e.gone"] != "y" || act["e2e.new"] != "" || len(act) != 2 {
		t.Errorf("a scope of 20000 names was acted on: %d groups, e2e.gone %q (want y), e2e.new %q (want none)", len(act), act["e2e.gone"], act["e2e.new"])
	}
	if want := ">> Checkgroups: nothing done, unusable scope in the Control: header: too many names of hierarchies\n"; !strings.Contains(log, want) {
		t.Errorf("control log lacks %q", want)
	}
	most, _ := feed(cgScopeNames(64))
	act = cgActive(t, s)
	if act["e2e.gone"] != "" || act["e2e.new"] != "y" || len(act) != 2 {
		t.Errorf("a scope of 64 names was not acted on: %d groups, e2e.gone %q (want none), e2e.new %q (want y)", len(act), act["e2e.gone"], act["e2e.new"])
	}
	none, _ := feed("checkgroups")
	p.ExpectCmd(205, "QUIT")

	t.Logf("reply to a checkgroups of 20002 lines: 20000 names %v, 64 names %v, no scope %v", many, most, none)
	allowed := 10*time.Second + 5*none
	if many > allowed || most > allowed {
		t.Errorf("the feed process was busy with one checkgroups of 20002 lines for %v with 20000 names in its scope, %v with 64, want at most %v (without a scope: %v)", many, most, allowed, none)
	}
}
