package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestNewgroupDescriptionWholeName (D-395): newgroup messages with a list of several groups in
// the body, fed by IHAVE. The description comes from the line that has the whole name of the
// group and a space or tab after it, not from one that only starts with the name.
//
//	desc.a      "desc.abc text", then its own line: gets the text of its own line
//	desc.b      only "desc.bcd text": no description ("?")
//	desc.c      its own line with spaces after the name
//	desc.d      described; a second newgroup with the name alone leaves the description
//	desc.e      the same with the name and a TAB, and nothing after it
//	desc.f      the name and a TAB, then its own line: gets the text of that line
//	desc.g      the same, with its own line only as the fifth of the list: no description,
//	            as only four lines are looked at
//	desc.h      the name alone, an empty line, then a text that begins with the name: no
//	            description, as the empty line ends the list
//	desc.i      an empty line before its own line: gets the text of that line
//	desc.j      the name alone, an empty line, then a second list like that of desc.i: the same
//
// Fails on 7.0-REL: desc.a gets "bc Another group.", desc.b "cd Another group.", and
// desc.d to desc.h and desc.j an empty description.
func TestNewgroupDescriptionWholeName(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Files: map[string]string{"dcontrol.ctl": "newgroup:*:*:doit\n"}})
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	newgroup := func(name string, list ...string) []string {
		return controlArticle(t, "newgroup "+name, append([]string{"For your newsgroups file:"}, list...)...)
	}
	feedAndSettle(t, s, st, c,
		newgroup("desc.a", "desc.abc\tAnother group.", "desc.a\tThe real group."),
		newgroup("desc.b", "desc.bcd Another group."),
		newgroup("desc.c", "desc.c  With spaces."),
		newgroup("desc.d", "desc.d\tThe first text."),
		newgroup("desc.d", "desc.d"),
		newgroup("desc.e", "desc.e\tThe first text."),
		newgroup("desc.e", "desc.e\t"),
		newgroup("desc.f", "desc.f\t", "desc.f\tBehind the name alone."),
		newgroup("desc.g", "desc.g\t", "x\tx", "x\tx", "x\tx", "desc.g\tToo late."),
		newgroup("desc.h", "desc.h", "", "desc.h is a group about tests."),
		newgroup("desc.i", "", "desc.i\tBehind an empty line."),
		newgroup("desc.j", "desc.j", "", "For your newsgroups file:", "", "desc.j\tIn the second list."),
	)
	got := iscDescriptions(iscList(t, s, "NEWSGROUPS"))
	for group, want := range map[string]string{
		"desc.a": "The real group.",
		"desc.b": "?",
		"desc.c": "With spaces.",
		"desc.d": "The first text.",
		"desc.e": "The first text.",
		"desc.f": "Behind the name alone.",
		"desc.g": "?",
		"desc.h": "?",
		"desc.i": "Behind an empty line.",
		"desc.j": "In the second list.",
	} {
		if got[group] != want {
			t.Errorf("%s: description %q, want %q", group, got[group], want)
		}
	}
}

// TestNewgroupUpdateLogged (D-717): the control log line of a newgroup for a group that exists
// said moderator=no chg description=no chg whatever the message changed: both strings were
// released before the line was written. It must name what was changed, and say "no chg" for
// what was not.
func TestNewgroupUpdateLogged(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.both", "e2e.none"},
		Files: map[string]string{"dcontrol.ctl": cgLogLine + "newgroup:*:*:doit\n"}})
	c := s.Reader(t)
	feedAndSettle(t, s, st, c,
		controlArticle(t, "newgroup e2e.both moderated", "For your newsgroups file:", "e2e.both\tBoth changed.",
			"", "Group submission address: mods@example.com"),
		controlArticle(t, "newgroup e2e.none", "Nothing to change."),
	)
	var log []byte
	testkit.WaitFor(t, 30*time.Second, "both newgroup messages in the control log", func() bool {
		log, _ = os.ReadFile(filepath.Join(s.Dir, "log", "cg.log"))
		return strings.Count(string(log), ">> Newgroup: updated group ") == 2
	})
	for _, want := range []string{
		">> Newgroup: updated group e2e.both flags=m moderator=mods@example.com description=Both changed.\n",
		">> Newgroup: updated group e2e.none flags=y moderator=no chg description=no chg\n",
	} {
		if !strings.Contains(string(log), want) {
			t.Errorf("the control log lacks %q:\n%s", want, log)
		}
	}
	c.ExpectCmd(205, "QUIT")
}
