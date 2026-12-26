package e2e

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNewsgroupsTab (D-676): a TAB in the Newsgroups: list counts as a space does. RFC 5536 3.1.4
// allows both around the commas, and between two names without a comma both separate them. The
// feeder ("active on", wireformat off and on) takes the article, its text keeps the header as it
// came, Xref: names both groups, a feed that wants only the second group gets the article, the line
// of diloadfromspool -Q has the plain list, and the reader behind the feeder lists the article in
// both groups. Controls: a TAB at the start of a continuation line, at the end of the first line and
// at the end of the list.
//
// **Fails** on main 2d462d72 (439 NewsgroupsTab) for the lists with a TAB inside the first line.
func TestNewsgroupsTab(t *testing.T) {
	feeds := hdotFeeds("") + "label other\n    hostname 127.0.0.2\n    alias dummy2\n    addgroup e2e.other\nend\n"
	for _, wf := range []string{"off", "on"} {
		t.Run("wireformat-"+wf, func(t *testing.T) {
			r, feeder := hdotChain(t, feeds, map[string]string{"wireformat": wf, "active": "on", "xrefhost": PathHost}, "", nil)
			taken := 0
			for _, tc := range []struct{ name, value string }{
				{"after-the-comma", " e2e.test,\te2e.other"},
				{"before-the-comma", " e2e.test\t,e2e.other"},
				{"with-spaces", " e2e.test, \t e2e.other"},
				{"before-the-list", "\te2e.test,e2e.other"},
				{"no-comma", " e2e.test\te2e.other"},
				{"control-comma-and-fold", " e2e.test,\t\r\n\t\te2e.other"},
				{"twice-on-the-first-line", " e2e.test,\te2e.test,\r\n e2e.test,\te2e.other"},
				{"control-fold", " e2e.test,\r\n\te2e.other"},
				{"control-at-the-end", " e2e.test,e2e.other\t"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					id := msgID(t)
					head := strings.Replace(crlfHead(id, "TAB in the list"), "Newsgroups: e2e.test\r\n", "Newsgroups:"+tc.value+"\r\n", 1)
					if code, line := feedTakethis(t, feeder, id, head+"\r\nbody\r\n.\r\n"); code != 239 {
						t.Fatalf("Newsgroups:%q: TAKETHIS: %q, want 239", tc.value, line)
					}
					taken++
					raw := hdotAsk(t, feeder, "ARTICLE", id)
					if !strings.Contains(raw, "\r\nNewsgroups:"+tc.value+"\r\n") {
						t.Errorf("the stored article does not have Newsgroups:%q:\n%q", tc.value, raw)
					}
					stored, _ := splitArticle(blockLines([]byte(raw)))
					if xref := headerValue(stored, "Xref"); !strings.Contains(xref, " e2e.test:") || !strings.Contains(xref, " e2e.other:") {
						t.Errorf("Xref at the feeder: %q, want e2e.test and e2e.other", xref)
					}
					if q := feeder.waitQueue(t, "other", taken); !strings.Contains(q[taken-1], id) {
						t.Errorf("dqueue/other: %q, want %s", q[taken-1], id)
					}
					list := feeder.Run(t, "diloadfromspool", "-Q", "-a")
					line := ""
					for l := range strings.Lines(list) {
						if strings.Contains(l, "\t"+id+"\t") {
							line = l
						}
					}
					f := strings.Split(line, "\t")
					if len(f) != 10 {
						t.Errorf("diloadfromspool -Q -a: %q, want ten fields", line)
					} else if g := slices.Compact(strings.Split(f[4], ",")); !slices.Equal(g, []string{"e2e.test", "e2e.other"}) {
						t.Errorf("diloadfromspool -Q -a: the groups are %q", f[4])
					}
					hdotToReader(t, r, feeder)
					c := r.Reader(t)
					defer c.Close()
					for _, g := range []string{"e2e.test", "e2e.other"} {
						if !hdotEventually(10, func() bool { return hdotListed(t, c, g, id) }) {
							t.Errorf("the reader does not list the article in %s", g)
						}
					}
				})
			}
		})
	}
}

// TestNewsgroupsTabChecks (D-676): the checks of the feeder see the groups after a TAB. With
// "activedrop yes" an article is taken when its only group in the active file comes after a TAB, it
// is refused as NotInActive when none is there, and as Unapproved/<group> when a moderated group
// comes after the TAB. With a space in place of each TAB the answers are the same.
//
// **Fails** on main 2d462d72: all lists with a TAB get NewsgroupsTab, also those that are refused
// for another reason when they have a space.
func TestNewsgroupsTabChecks(t *testing.T) {
	s := NewSite(t, refusedSite(nil))
	for i, c := range []struct{ groups, code, reason string }{
		{"e2e.nogroup,\t" + OpenGroup, "235", ""},
		{"e2e.nogroup\t" + OpenGroup, "235", ""},
		{"e2e.nogroup,\te2e.nogroup2", "437", " NotInActive"},
		{OpenGroup + ",\t" + ModGroup, "437", " Unapproved/" + ModGroup},
		{OpenGroup + "\t" + ModGroup, "437", " Unapproved/" + ModGroup},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			for _, g := range []string{c.groups, strings.ReplaceAll(c.groups, "\t", " ")} {
				if line := strings.TrimSpace(offerGroups(t, s, g)); !strings.HasPrefix(line, c.code) || !strings.HasSuffix(line, c.reason) {
					t.Errorf("IHAVE with Newsgroups: %q: %q, want %s ...%s", g, line, c.code, c.reason)
				}
			}
		})
	}
}

// refusedSite is a feeder with "activedrop yes" that has a moderated group and an open one.
func refusedSite(conf map[string]string) SiteOptions {
	c := map[string]string{"active": "on", "activedrop": "yes", "xrefhost": PathHost}
	for k, v := range conf {
		c[k] = v
	}
	return SiteOptions{Config: c, Setup: func(tb testing.TB, s *Site) {
		s.WriteFile(tb, "dactive.kp", "")
		s.Run(tb, "dgrpctl", "-s", "newgroup", ModGroup, "m")
		s.Run(tb, "dgrpctl", "-s", "newgroup", OpenGroup, "y")
	}}
}
