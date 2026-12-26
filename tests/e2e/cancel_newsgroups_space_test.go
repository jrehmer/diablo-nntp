package e2e

import (
	"fmt"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// TestCancelNewsgroupsSpace: a cancel and an article with Supersedes: take their target out of
// every group of their Newsgroups: list, also with white space around the comma (RFC 5536 3.1.4
// allows it, folded too) or with only a space between the names: dreaderd files an article with
// such a list in all of its groups (D-206), so a cancel must find it there.
// Setup: one reader site with e2e.test and e2e.other, readercanlock all and a dcontrol.ctl that
// executes cancels. Input, for each separator and for both kinds: a target in both groups, then the
// cancel or the superseding article, all with the same Newsgroups: value. Expected: the target has
// a number in both groups, and STAT of it is 423 in both afterwards; the superseding article is
// there. Fails before the fix: with white space before the comma the target stays in e2e.test, with
// only a space or a fold between the names in both groups (D-621).
func TestCancelNewsgroupsSpace(t *testing.T) {
	s, st := canLockSiteAny(t, "all")
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	groups := []string{"e2e.test", "e2e.other"}
	last := 0 // the highest article number, the same in both groups
	for _, sep := range []struct{ name, text string }{
		{"comma", ","}, // control: worked before
		{"space after", ", "},
		{"space before", " ,"},
		{"space on both sides", " , "},
		{"TAB on both sides", "\t,\t"},
		{"fold before", "\r\n ,"},
		{"space alone", " "},
		{"fold alone", "\r\n\t"},
	} {
		for _, kind := range []string{"Control: cancel ", "Supersedes: "} {
			t.Run(sep.name+"/"+strings.TrimSuffix(strings.Fields(kind)[0], ":"), func(t *testing.T) {
				list := strings.Join(groups, sep.text)
				stat := func(g string, n int) int {
					c.ExpectCmd(211, "GROUP %s", g)
					code, _ := c.Cmd("STAT %d", n)
					return code
				}
				stored := func(n int) {
					t.Helper()
					testkit.WaitFor(t, testkit.Deadline(), "the article in both groups", func() bool {
						return stat(groups[0], n) == 223 && stat(groups[1], n) == 223
					})
				}
				target := msgID(t)
				feedReader(t, s, st, groups[0], newArticle(target, list, "target", "body"))
				last++
				n := last
				stored(n)
				// the 235 comes after the cancel has been carried out
				feedReader(t, s, st, groups[0], withHeaders(newArticle(msgID(t), list, "by", "body"), kind+target))
				for _, g := range groups {
					if code := stat(g, n); code != 423 {
						t.Errorf("Newsgroups: %q: STAT of the target in %s: %d, want 423", list, g, code)
					}
				}
				if kind == "Supersedes: " {
					last++
					stored(last)
				}
			})
		}
	}
}

// TestEarlyCancelNewsgroupsSpace: a cancel, or an article with Supersedes:, that comes before its
// target, with white space in Newsgroups: that hid each known group of the list.
// With the mode all it is remembered, as one with a comma is, and the target is refused with 437;
// with require-auth it is dropped and the target is taken. The mode of a supersede is
// readersupersedelock, or readercanlock when that is not set. Fails before the fix of D-621: with
// the mode all the target is taken (235), as no known group was seen in the list.
func TestEarlyCancelNewsgroupsSpace(t *testing.T) {
	for _, m := range []struct {
		name              string
		config            map[string]string
		cancel, supersede int
	}{
		{"all", map[string]string{"readercanlock": "all"}, 437, 437},
		{"require-auth", map[string]string{"readercanlock": "require-auth"}, 235, 235},
		{"supersede all", map[string]string{"readercanlock": "require-auth", "readersupersedelock": "all"}, 235, 437},
		{"supersede require-auth", map[string]string{"readercanlock": "all", "readersupersedelock": "require-auth"}, 437, 235},
	} {
		t.Run(m.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: m.config,
				Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"}})
			c := s.Reader(t)
			defer c.ExpectCmd(205, "QUIT")
			for _, list := range []string{
				"e2e.test,e2e.other", // control
				"e2e.test e2e.other",
				"e2e.test\r\n\te2e.other",
				"e2e.test ,e2e.unknown",
				"e2e.unknown e2e.test",
				"e2e.test ,",
			} {
				for kind, want := range map[string]int{"Control: cancel ": m.cancel, "Supersedes: ": m.supersede} {
					target := msgID(t)
					feedAndSettle(t, s, st, c, withHeaders(newArticle(msgID(t), list, "by", "body"), kind+target))
					p := s.dialFrom(t, PeerIP)
					p.ExpectCmd(335, "IHAVE %s", target)
					p.MustSend(client.Stuff(newArticle(target, list, "late", "body")))
					p.ExpectStatus(want, fmt.Sprintf("IHAVE of the target after an early %swith %q", kind, list))
					p.ExpectCmd(205, "QUIT")
				}
			}
		})
	}
}
