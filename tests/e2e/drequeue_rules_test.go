package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// drequeueRule is a label of dnewsfeeds that takes every group, with further rules.
type drequeueRule struct {
	label string
	rules []string
}

// drequeueRuleFeeds returns the dnewsfeeds entries of the labels. GLOBAL has a spamalias, so
// that this rule is looked at too.
func drequeueRuleFeeds(rules []drequeueRule) string {
	var b strings.Builder
	b.WriteString("label GLOBAL\n    spamalias spam.example.com\nend\n")
	b.WriteString("label peer\n    inhost " + PeerIP + "\n    alias e2e.peer\nend\n")
	for _, r := range rules {
		b.WriteString("label " + r.label + "\n    hostname 127.0.0.1\n    addgroup *\n")
		for _, l := range r.rules {
			b.WriteString("    " + l + "\n")
		}
		b.WriteString("end\n")
	}
	return b.String()
}

// drequeueRuleQueued returns the labels, in their order, whose queue file has the article id.
func drequeueRuleQueued(t *testing.T, s *Site, rules []drequeueRule, id string) []string {
	t.Helper()
	var got []string
	for _, r := range rules {
		b, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", r.label))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if strings.Contains(string(b), id) {
			got = append(got, r.label)
		}
	}
	return got
}

// drequeueRuleRun empties the queue files, gives the lines to "drequeue -a", which has to exit
// 0, and returns the labels that got the article id.
func drequeueRuleRun(t *testing.T, s *Site, rules []drequeueRule, id, lines string) []string {
	t.Helper()
	for _, r := range rules {
		if err := os.Remove(filepath.Join(s.Dir, "dqueue", r.label)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "drequeue"), "-a")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(lines)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("drequeue -a: %v\n%.600s", err, out)
	}
	return drequeueRuleQueued(t, s, rules, id)
}

// TestDrequeueRulesNotInList (D-574): the list of "diloadfromspool -Q" has no distribution, no
// path and no type of an article, only blanks and a 0. drequeue took them for the values: an
// article without a distribution, with a path of one element and of no type. So a label with
// adddist, a positive arttypes, minpath 2 or onlyspam got nothing, without a message and with exit
// status 0, although drequeue(8) says that all restrictions but those by newsgroups and size are
// ignored.
//
// A running diablo takes a binary with "Distribution: world". Its list line, the same line cut
// off after the newsgroups, and one with a blank type and size, as diloadfromspool writes it for
// spool files of the old format, go to "drequeue -a". Every label whose rules need one of the
// missing values gets the article, also with a negative rule and with several together. A label
// whose arttypes take no article still gets nothing: "none", "!all", or "yenc,!binary", because an
// article of type yenc is always binary too. The rules by group, number of groups, size and
// Message-ID go on as they are.
//
// Fails on main: nothing for the labels above, and a segmentation fault for the line that is cut
// off, at the first label with adddist or deldist.
func TestDrequeueRulesNotInList(t *testing.T) {
	ignored := []drequeueRule{
		{"plain", nil},
		{"distyes", []string{"adddist world"}},
		{"distother", []string{"adddist local"}},
		{"distno", []string{"deldist world"}},
		{"distboth", []string{"adddist local", "deldist world"}},
		{"typeyes", []string{"arttypes binary"}},
		{"typeother", []string{"arttypes html"}},
		{"typeno", []string{"arttypes !binary"}},
		{"typeboth", []string{"arttypes all,!binary"}},
		{"typenotnone", []string{"arttypes !none"}},
		{"typenotdefault", []string{"arttypes all,!default"}},
		{"typeallbut", []string{"arttypes !all,html"}},
		{"typecancel", []string{"arttypes !control,cancel"}},
		{"typeyenc", []string{"arttypes !binary,yenc"}},
		{"typepartial", []string{"arttypes partial,!mime"}},
		{"pathmin", []string{"minpath 2"}},
		{"pathmore", []string{"minpath 9"}},
		{"pathmax", []string{"maxpath 1"}},
		{"pathalias", []string{"alias e2e.peer"}},
		{"spamonly", []string{"onlyspam"}},
		{"spamno", []string{"nospam"}},
		{"several", []string{"adddist local", "arttypes html", "minpath 9", "onlyspam", "minsize 1", "maxcross 1"}},
	}
	applied := []drequeueRule{
		{"typenone", []string{"arttypes none"}},
		{"typenotall", []string{"arttypes !all"}},
		{"typeallnotall", []string{"arttypes all,!all"}},
		{"typenonenot", []string{"arttypes none,!binary"}},
		{"typesame", []string{"arttypes html,!html"}},
		{"typenocancel", []string{"arttypes cancel,!control"}},
		{"typenoyenc", []string{"arttypes yenc,!binary"}},
		{"typenohtml", []string{"arttypes html,!mime"}},
		{"typenopartial", []string{"arttypes partial,!mime,!binary"}},
		{"group", []string{"delgroup e2e.*"}},
		{"groupany", []string{"delgroupany e2e.test"}},
		{"required", []string{"requiregroup control.*"}},
		{"crossmin", []string{"mincross 2"}},
		{"sizemax", []string{"maxsize 10"}},
		{"sizemin", []string{"minsize 1m"}},
		{"severalmax", []string{"adddist local", "arttypes html", "minpath 9", "onlyspam", "maxsize 10"}},
	}
	hash := []drequeueRule{
		{"hashone", []string{"hashfeed 1/2"}},
		{"hashtwo", []string{"hashfeed 2/2"}},
	}
	rules := slices.Concat(ignored, applied, hash)
	s := NewSite(t, SiteOptions{Newsfeeds: drequeueRuleFeeds(rules)})

	id := msgID(t)
	body := []string{"=ybegin line=128 size=1280 name=a.bin"}
	for range 10 {
		body = append(body, strings.Repeat("k", 128))
	}
	body = append(body, "=yend size=1280 crc32=00000000")
	art := append([]string{"Distribution: world"}, newArticle(id, "e2e.test", "a.bin", body...)...)
	p := s.Peer(t)
	ihave(t, p, art)
	p.ExpectCmd(205, "QUIT")

	// What diablo itself queues, with all values known.
	var byDiablo []string
	testkit.WaitFor(t, 10*time.Second, "the article in dqueue/plain", func() bool {
		s.Dicmd(t, "flush")
		byDiablo = drequeueRuleQueued(t, s, rules, id)
		return len(byDiablo) > 0
	})
	want := []string{"plain", "distyes", "typeyes", "typenotnone", "typenotdefault", "typecancel", "typeyenc", "pathmin", "spamno"}
	hashed := byDiablo[len(byDiablo)-1]
	if hashed != "hashone" && hashed != "hashtwo" || !slices.Equal(byDiablo, append(slices.Clone(want), hashed)) {
		t.Fatalf("setup: diablo queued the article for %q, want %q and one of hashone and hashtwo", byDiablo, want)
	}

	want = nil
	for _, r := range ignored {
		want = append(want, r.label)
	}
	want = append(want, hashed)

	list := s.Run(t, "diloadfromspool", "-Q", "-a")
	line, _, _ := strings.Cut(list, "\n")
	f := strings.Split(line, "\t")
	if len(f) != 10 || f[0] != "SOUT" || f[3] != id || f[4] != "e2e.test" || strings.Trim(f[5]+f[6], " ") != "" {
		t.Fatalf("setup: diloadfromspool -Q -a: %q, want a line with %s and without its distribution and path", list, id)
	}
	for _, c := range []struct{ name, line string }{
		{"line of diloadfromspool", line},
		{"line that ends after the newsgroups", strings.Join(f[:5], "\t")},
		{"line with a blank type and size", strings.Join(append(slices.Clone(f[:5]), " ", " ", "0", " ", " "), "\t")},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := drequeueRuleRun(t, s, rules, id, c.line+"\n")
			for _, l := range want {
				if !slices.Contains(got, l) {
					t.Errorf("not queued for label %s", l)
				}
			}
			for _, l := range got {
				if !slices.Contains(want, l) {
					t.Errorf("queued for label %s", l)
				}
			}
		})
	}
}

// TestDrequeueRulesKnownValues (D-574): a value that a SOUT line does have counts as before, for
// the labels that ask for it and for those that refuse it (the first three cases, which pass on
// main too), also when another value of the same line is missing (the last three, which fail there).
func TestDrequeueRulesKnownValues(t *testing.T) {
	rules := []drequeueRule{
		{"distyes", []string{"adddist world"}},
		{"distno", []string{"deldist world"}},
		{"typeyes", []string{"arttypes binary"}},
		{"typeno", []string{"arttypes !binary"}},
		{"pathmin", []string{"minpath 3"}},
		{"pathmax", []string{"maxpath 2"}},
		{"pathalias", []string{"alias b.example.com"}},
	}
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: drequeueRuleFeeds(rules)})
	const (
		long  = "a.example.com!b.example.com!not-for-mail"
		short = "a.example.com!not-for-mail"
		spam  = "a.example.com!spam.example.com!not-for-mail"
	)
	for _, c := range []struct {
		name             string
		dist, path, kind string
		want             []string
	}{
		{"binary, world, three in the path", "world", long, "040200", []string{"distyes", "typeyes", "pathmin"}},
		{"text, local, two in the path", "local", short, "000001", []string{"distno", "typeno", "pathmax", "pathalias"}},
		{"spamalias in the path", "world", spam, "040200", nil},
		{"no distribution", " ", long, "040200", []string{"distyes", "distno", "typeyes", "pathmin"}},
		{"no path", "local", " ", "000001", []string{"distno", "typeno", "pathmin", "pathmax", "pathalias"}},
		{"no type", "world", short, "0", []string{"distyes", "typeyes", "typeno", "pathmax", "pathalias"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := msgID(t)
			line := strings.Join([]string{"SOUT", "D.00000000/B.0000", "0,1000", id, "e2e.test",
				c.dist, c.path, "0", c.kind, "L5", ""}, "\t") + "\n"
			if got := drequeueRuleRun(t, s, rules, id, line); !slices.Equal(got, c.want) {
				t.Errorf("queued for %q, want %q", got, c.want)
			}
		})
	}
}

// TestDrequeueRulesCutLine (D-574): drequeue reads lines of up to 8190 bytes whole; a longer one
// loses its last groups and all fields after them. What is missing there does not count as not
// known, so a label with adddist, a positive arttypes, minpath 2 or onlyspam still gets nothing
// from it. Here the line has 65 groups with names of 130 octets, one more than "maxcross 64"
// allows, and drequeue sees fewer. The line after it, which ends with the file and not with a
// newline, is whole: its missing values are not known, and all labels get it.
//
// On main the first case fails only for the line after it; the second one ends in a segmentation
// fault there, because the cut line has no distribution.
func TestDrequeueRulesCutLine(t *testing.T) {
	groups := make([]string, 65)
	for i := range groups {
		g := fmt.Sprintf("e2e.group%02d.", i)
		groups[i] = g + strings.Repeat("x", 130-len(g))
	}
	for _, c := range []struct {
		name  string
		rules []drequeueRule
		cut   []string // the labels that get the cut line
	}{
		{"type, path and spam", []drequeueRule{
			{"plain", nil},
			{"typecross", []string{"arttypes binary", "maxcross 64"}},
			{"typeyes", []string{"arttypes binary"}},
			{"pathmin", []string{"minpath 2"}},
			{"spamonly", []string{"onlyspam"}},
		}, []string{"plain"}},
		{"distribution", []drequeueRule{
			{"plain", nil},
			{"distyes", []string{"adddist world"}},
			{"distno", []string{"deldist world"}},
		}, []string{"plain", "distno"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: drequeueRuleFeeds(c.rules)})
			long, short := msgID(t), msgID(t)
			line := func(id, groups string) string {
				return strings.Join([]string{"SOUT", "D.00000000/B.0000", "0,1000", id, groups, " ", " ", "0", "0", ""}, "\t")
			}
			in := line(long, strings.Join(groups, ",")) + "\n" + line(short, "e2e.test")
			if got := drequeueRuleRun(t, s, c.rules, long, in); !slices.Equal(got, c.cut) {
				t.Errorf("the cut line is queued for %q, want %q", got, c.cut)
			}
			var all []string
			for _, r := range c.rules {
				all = append(all, r.label)
			}
			if got := drequeueRuleQueued(t, s, c.rules, short); !slices.Equal(got, all) {
				t.Errorf("the line after it is queued for %q, want %q", got, all)
			}
		})
	}
}

// TestDrequeueRulesLineLength (D-574): a line of 8190 octets, the longest that drequeue reads whole,
// has values that are not known, and every label gets it. One of 8191 or 8192 octets counts as cut
// (TestDrequeueRulesCutLine), although of the first nothing is lost, and only the label without a
// rule for a missing value gets it. The same with a newline and at the end of the file without one.
// On main only the label without such a rule gets any of these lines.
func TestDrequeueRulesLineLength(t *testing.T) {
	rules := []drequeueRule{
		{"plain", nil},
		{"distyes", []string{"adddist world"}},
		{"typeyes", []string{"arttypes binary"}},
		{"pathmin", []string{"minpath 2"}},
		{"spamonly", []string{"onlyspam"}},
	}
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: drequeueRuleFeeds(rules)})
	for _, end := range []string{"", "\n"} {
		for _, n := range []int{8190, 8191, 8192} {
			t.Run(fmt.Sprintf("%d octets and %q", n, end), func(t *testing.T) {
				id := msgID(t)
				head := strings.Join([]string{"SOUT", "D.00000000/B.0000", "0,1000", id, "e2e.test"}, "\t")
				tail := "\t \t \t0\t0\t"
				const pad = ",e2e.pad"
				fill := n - len(head) - len(tail)
				line := head + strings.Repeat(pad, fill/len(pad)) + strings.Repeat("x", fill%len(pad)) + tail
				if len(line) != n {
					t.Fatalf("the line has %d octets, want %d", len(line), n)
				}
				want := []string{"plain"}
				if n <= 8190 {
					want = []string{"plain", "distyes", "typeyes", "pathmin", "spamonly"}
				}
				if got := drequeueRuleRun(t, s, rules, id, line+end); !slices.Equal(got, want) {
					t.Errorf("queued for %q, want %q", got, want)
				}
			})
		}
	}
}

// TestDrequeueHeaderOnly (D-657): the list of "diloadfromspool -Q" says which articles are header-only, and
// drequeue marks them in the queue files (" H"), so dnewslink does not send them to a normal feed. With a
// Newsgroups line that is folded with a tab, in front of a comma or in place of one, the tab stayed in the
// list: the group behind it and the mark got lost. With a blank in place of the comma the group got lost.
func TestDrequeueHeaderOnly(t *testing.T) {
	rules := []drequeueRule{{"plain", nil}, {"other", []string{"delgroup *", "addgroup e2e.other"}}}
	s := NewSite(t, SiteOptions{Newsfeeds: drequeueRuleFeeds(rules)})
	const groups = "e2e.test,e2e.other"
	lines := []string{groups, "e2e.test\r\n\t,e2e.other", "e2e.test\r\n\te2e.other", "e2e.test\r\n e2e.other"}
	ids := rebuildIDs(t, len(lines))
	p := s.Peer(t)
	p.ExpectCmd(250, "MODE HEADFEED")
	for i, line := range lines {
		head, _ := splitArticle(newArticle(ids[i], "e2e.test", "header-only"))
		head[slices.IndexFunc(head, func(h string) bool { return strings.HasPrefix(h, "Newsgroups:") })] = "Newsgroups: " + line
		p.ExpectCmd(335, "IHAVE %s", ids[i])
		p.MustSend(client.Stuff(append(head, "Bytes: 812", "")))
		p.ExpectStatus(235, "IHAVE "+ids[i])
	}
	p.ExpectCmd(205, "QUIT")
	s.shutdown(t)
	list, _, exit := rebuildRun(t, s, s.Dir, "-Q", "-a")
	if exit != 0 {
		t.Errorf("diloadfromspool -Q: exit status %d, want 0", exit)
	}
	drequeueRuleRun(t, s, rules, ids[0], list)
	for i, id := range ids {
		if !strings.Contains(list, "\t"+id+"\t"+groups+"\t") {
			t.Errorf("article %d: the list does not have the groups %q for it:\n%s", i+1, groups, list)
		}
		for _, r := range rules {
			b, _ := os.ReadFile(filepath.Join(s.Dir, "dqueue", r.label))
			_, l, _ := strings.Cut(string(b), id)
			if l, _, _ = strings.Cut(l, "\n"); !strings.HasSuffix(l, " H") {
				t.Errorf("article %d: the queue of %s has %q behind the Message-ID, want an H at the end", i+1, r.label, l)
			}
		}
	}
}
