package e2e

import (
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// needGroup are the reader commands that need a selected group, in each form that has a reply of
// its own, with their replies in an empty group.
var needGroup = []struct {
	cmd   string
	empty int
}{
	{"LISTGROUP", 211}, {"NEXT", 420}, {"LAST", 420},
	{"STAT", 420}, {"HEAD", 420}, {"BODY", 420}, {"ARTICLE", 420},
	{"STAT 1", 423}, {"HEAD 1", 423}, {"BODY 1", 423}, {"ARTICLE 1", 423},
	{"OVER", 420}, {"OVER 1", 423}, {"OVER 1-", 423}, {"OVER 9", 423},
	{"HDR Message-ID", 420}, {"HDR Message-ID 1", 423}, {"HDR Message-ID 1-", 423},
	{"XOVER", 224}, {"XOVER 1-", 224}, {"XZVER 1-", 224},
	{"XHDR Message-ID", 221}, {"XHDR Message-ID 1-", 221}, {"XPAT Message-ID 1- *", 221},
}

// replyCode sends cmd and returns the code of its reply; a list that follows is read.
func replyCode(t *testing.T, c *client.Conn, cmd string) (int, string) {
	t.Helper()
	code, line := c.Cmd("%s", cmd)
	switch code {
	case 211, 220, 221, 222, 224, 225:
		if strings.HasPrefix(cmd, "XZVER") {
			if _, err := inflate(t, c); err != nil {
				t.Fatalf("%s: %v", cmd, err)
			}
		} else if !strings.HasPrefix(cmd, "GROUP") {
			c.ReadDotLines()
		}
	}
	return code, line
}

// TestReaderRemovedGroup (D-683): a group is removed while clients have it selected.
// Setup: e2e.gone with three articles and e2e.void without any. For each command of needGroup one
// client selects each group; then dgrpctl rmgroup removes both.
// Expected: the command answers 412, and so does a STAT 1 after it. A bad range is still 501, and
// STAT, OVER and HDR of a message-id, which need no group, answer as without the fix (OVER looks only
// in the selected group: 430). GROUP answers 411. When e2e.gone is made again and has a new article,
// a client that got the 412 gets it again until it sends GROUP, and then reads the new article.
// **Fails** without the fix: an empty list, 411, 420, 421, 422 or 423, as the command may be.
func TestReaderRemovedGroup(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.gone", "e2e.void"},
		// all clients at the same time
		Access: accessWith("maxconnperhost 0"), Config: map[string]string{"readerthreads": "64"}})
	ids := []string{msgID(t), msgID(t), msgID(t)}
	for _, id := range ids {
		feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.gone", "subject", "body"))
	}
	selected := func(group, count string) *client.Conn {
		c := s.Reader(t)
		testkit.WaitFor(t, testkit.Deadline(), "GROUP "+group+" with "+count+" articles", func() bool {
			_, line := c.Cmd("GROUP %s", group)
			return strings.HasPrefix(line, "211 "+count+" ")
		})
		return c
	}
	groups := []struct{ name, count string }{{"e2e.gone", "3"}, {"e2e.void", "0"}}
	conns := map[string][]*client.Conn{}
	for _, g := range groups {
		for range needGroup {
			conns[g.name] = append(conns[g.name], selected(g.name, g.count))
		}
	}
	other := selected("e2e.gone", "3")
	for _, g := range groups {
		s.Run(t, "dgrpctl", "rmgroup", g.name)
	}

	for _, g := range groups {
		for i, n := range needGroup {
			c := conns[g.name][i]
			for _, cmd := range []string{n.cmd, "STAT 1"} {
				if code, line := replyCode(t, c, cmd); code != 412 {
					t.Errorf("%s (%s after %s was removed): %q, want 412", cmd, n.cmd, g.name, line)
				}
			}
		}
	}
	for _, r := range []struct {
		code int
		cmd  string
	}{
		{501, "OVER x"}, {501, "STAT x"},
		{430, "OVER " + ids[0]}, {225, "HDR Message-ID " + ids[0]}, {223, "STAT " + ids[0]},
		{411, "GROUP e2e.gone"}, {411, "LISTGROUP e2e.gone"}, {412, "NEXT"},
	} {
		if code, line := replyCode(t, other, r.cmd); code != r.code {
			t.Errorf("%s after e2e.gone was removed: %q, want %d", r.cmd, line, r.code)
		}
	}

	s.Run(t, "dgrpctl", "newgroup", "e2e.gone", "y", "e2e@example.invalid", "made again")
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.gone", "new", "body"))
	selected("e2e.gone", "1")
	if code, line := replyCode(t, other, "STAT"); code != 412 {
		t.Errorf("STAT after e2e.gone was made again: %q, want 412 until GROUP", line)
	}
	other.ExpectCmd(211, "GROUP e2e.gone")
	if line := other.ExpectCmd(223, "STAT"); !strings.Contains(line, id) {
		t.Errorf("STAT after GROUP of the group made again: %q, want %s", line, id)
	}
}

// TestReaderEmptyGroupReplies (D-683): in a group that is there and has no article the commands of
// needGroup keep their own replies, not 412.
func TestReaderEmptyGroupReplies(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	for _, n := range needGroup {
		if code, line := replyCode(t, c, n.cmd); code != n.empty {
			t.Errorf("%s in an empty group: %q, want %d", n.cmd, line, n.empty)
		}
	}
}

// TestReaderRemovedGroupRequireGroup (D-683): with requiregroupcmd a message-id needs a selected
// group too, so it gets 412 after the group was removed. So does a bad argument, but a number above
// 9223372036854775807 still gets 501, as with no group selected.
// **Fails** without the fix: 223, and 501 for the bad argument.
func TestReaderRemovedGroupRequireGroup(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.gone"},
		Access: accessWith("requiregroupcmd yes")})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "subject", "body"))
	c, bad, big := s.Reader(t), s.Reader(t), s.Reader(t)
	for _, r := range []*client.Conn{c, bad, big} {
		r.ExpectCmd(211, "GROUP e2e.gone")
	}
	c.ExpectCmd(223, "STAT %s", id)
	s.Run(t, "dgrpctl", "rmgroup", "e2e.gone")
	bad.ExpectCmd(412, "STAT x")
	big.ExpectCmd(501, "STAT 9223372036854775808")
	c.ExpectCmd(412, "STAT %s", id)
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(223, "STAT %s", id)
}

// TestReaderRemovedGroupWindow (D-683): with XNUMBERING window the largest number that a range may
// have depends on the high mark of the selected group. After the 412 for a removed group with the high
// mark 1500000000 the largest number of all gets 412, as in a session that never selected a group.
// **Fails** without the fix, and when only the name of the group is dropped: 501.
func TestReaderRemovedGroupWindow(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.gone"}})
	s.Run(t, "dgrpctl", "adjust", "e2e.gone", "NE", "=1500000000")
	c, fresh := s.Reader(t), s.Reader(t)
	c.ExpectCmd(203, "XNUMBERING window")
	fresh.ExpectCmd(203, "XNUMBERING window")
	c.ExpectCmd(211, "GROUP e2e.gone")
	c.ExpectCmd(501, "OVER 9223372036854775807")
	s.Run(t, "dgrpctl", "rmgroup", "e2e.gone")
	if code, line := c.Cmd("LAST"); code != 412 {
		t.Errorf("LAST after e2e.gone was removed: %q, want 412", line)
	}
	fresh.ExpectCmd(412, "OVER 9223372036854775807")
	c.ExpectCmd(412, "OVER 9223372036854775807")
}
