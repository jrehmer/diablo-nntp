package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// D-368: the feeder keeps the Newsgroups: list of an article in a buffer of ngMaxValue bytes.
// What did not fit was left out and the article was taken, so the label's group filter, the
// active file checks and feed matching saw only a part of its groups. Such an article is now
// refused with the reason NoNewsgroups, as one whose list is a single name over the limit.
//
// White space counts while the line it is in is read: the longest list on one line, after
// "Newsgroups: ", and the longest list folded after its commas, with one blank at the start of
// each continuation line, are both ngLimitMax bytes long.
const ngLimitMax = ngMaxValue - 1

// ngLimitList returns a list of exactly n bytes: the names in head, then filler names, then the
// names in tail. With dup set the filler is one name over and over, except for the last filler
// name, which has the length that is left.
func ngLimitList(t *testing.T, n int, head, tail string, dup bool) string {
	t.Helper()
	const step = len("e2e.fill.00000,")
	n -= len(head) + 1 + 1 + len(tail) // the filler, without the commas around it
	names := (n + 1) / step
	if names < 2 {
		t.Fatalf("test layout: no room for filler names in %d bytes", n)
	}
	fill := make([]string, names)
	for i := range fill {
		fill[i] = fmt.Sprintf("e2e.fill.%05d", i)
		if dup {
			fill[i] = "e2e.fill.00000"
		}
	}
	fill[names-1] += strings.Repeat("x", n+1-names*step)
	f := strings.Join(fill, ",")
	if len(f) != n {
		t.Fatalf("test layout: filler of %d bytes, want %d", len(f), n)
	}
	return head + "," + f + "," + tail
}

// ngLimitFold folds a list after its commas, for foldedArticle: no line is longer than the 998
// octets of RFC 5536 2.2, and each continuation line begins with one blank.
func ngLimitFold(list string) []string {
	const max = 998 - len("Newsgroups: ")
	var lines []string
	line := ""
	for _, name := range strings.SplitAfter(list, ",") {
		if len(line)+len(name) > max {
			lines = append(lines, line)
			line = " "
		}
		line += name
	}
	return append(lines, line)
}

// ngLimitReply checks a reply line: its code, and for a refusal the reason at its end.
func ngLimitReply(t *testing.T, what, line, code, reason string) {
	t.Helper()
	if !strings.HasPrefix(line, code) || !strings.HasSuffix(strings.TrimRight(line, "\r\n"), reason) {
		t.Errorf("%s: %q, want %s ... %s", what, line, code, reason)
	}
}

// TestNewsgroupsListLimitFilter: with "filter e2e.internal.*" on the peer's label, an article
// with e2e.internal.x in its Newsgroups: list is refused wherever the name is: in a short list
// (GroupFilter), and after more than ngMaxValue bytes of other names (NoNewsgroups; before, 235
// and 239), on one line and folded at the commas into lines of at most 998 octets, by IHAVE,
// TAKETHIS and on a header-only feed, and for a control message. The refusal is not put into the
// history, so the same article offered again is asked for (335) and refused again. An article
// with a list that long but only allowed groups is refused as well, and one with a list just
// under the limit is taken.
func TestNewsgroupsListLimitFilter(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + `label peer
    inhost ` + PeerIP + `
    filter e2e.internal.*
    addgroup *
end
`})
	const internal = "e2e.internal.x"
	over := ngLimitList(t, ngMaxValue+len(internal)+1, OpenGroup, internal, false)
	allowed := ngLimitList(t, ngMaxValue+len(internal)+1, OpenGroup, "e2e.other", false)
	under := ngLimitList(t, ngLimitMax, OpenGroup, "e2e.other", false)
	control := []string{"Control: cancel <none@example.com>"}

	cases := []struct {
		name   string
		ng     []string
		extra  []string
		reason string // "": the article is taken
	}{
		{"short list", []string{OpenGroup + "," + internal}, nil, "GroupFilter"},
		{"one line", []string{over}, nil, "NoNewsgroups"},
		{"folded", ngLimitFold(over), nil, "NoNewsgroups"},
		{"control message", ngLimitFold(over), control, "NoNewsgroups"},
		{"allowed groups, over the limit", ngLimitFold(allowed), nil, "NoNewsgroups"},
		{"allowed groups, one line at the limit", []string{under}, nil, ""},
		{"allowed groups, folded, at the limit", ngLimitFold(under), nil, ""},
	}

	p := s.Peer(t)
	for _, c := range cases {
		id := msgID(t)
		art := foldedArticle(id, c.ng, c.extra...)
		if c.reason == "" {
			ngLimitReply(t, "IHAVE, "+c.name, ngOffer(t, p, id, art), "235", "")
			continue
		}
		line := ngOffer(t, p, id, art)
		ngLimitReply(t, "IHAVE, "+c.name, line, "437", c.reason)
		if c.reason == "NoNewsgroups" && strings.HasPrefix(line, "437") {
			ngLimitReply(t, "IHAVE again, "+c.name, ngOffer(t, p, id, art), "437", c.reason)
		}
	}

	p.ExpectCmd(203, "MODE STREAM")
	for _, c := range cases {
		id := msgID(t)
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(foldedArticle(id, c.ng, c.extra...)))
		line, err := p.ReadLine()
		if err != nil {
			t.Fatalf("TAKETHIS, %s: %v", c.name, err)
		}
		if c.reason == "" {
			ngLimitReply(t, "TAKETHIS, "+c.name, line, "239 "+id, "")
		} else {
			ngLimitReply(t, "TAKETHIS, "+c.name, line, "439 "+id, c.reason)
		}
	}
	p.ExpectCmd(205, "QUIT")

	// a header-only feed: the article is its header, with a Bytes: line
	p = s.Peer(t)
	p.ExpectCmd(250, "MODE HEADFEED")
	for _, c := range cases {
		id := msgID(t)
		head, _ := splitArticle(foldedArticle(id, c.ng, append([]string{"Bytes: 20000"}, c.extra...)...))
		line := ngOffer(t, p, id, append(head, ""))
		if c.reason == "" {
			ngLimitReply(t, "header-only, "+c.name, line, "235", "")
		} else {
			ngLimitReply(t, "header-only, "+c.name, line, "437", c.reason)
		}
	}
	p.ExpectCmd(205, "QUIT")
}

// TestNewsgroupsListLimitBoundary: the longest Newsgroups: list the feeder takes, and one byte
// more. e2e.ngx.first is at the start of the list and e2e.ngx.last at its end, with other names
// between them. A list of ngLimitMax bytes is taken, on one line and folded, also when commas
// and white space follow it (no name is lost with them), and the whole list counts: both groups
// get their Xref: entry, the feed that takes e2e.ngx.last only gets the article, and the
// Newsgroups: lines are stored as they came. With one more byte, or another name after the
// longest list, the article is refused: it is not stored, not queued and takes no article number
// (the numbers of the articles taken have no gap). A name that is listed again counts each time.
// A single name over the limit has the same reason, also with "activedrop yes".
func TestNewsgroupsListLimitBoundary(t *testing.T) {
	const first, last = "e2e.ngx.first", "e2e.ngx.last"
	s := NewSite(t, SiteOptions{
		Config: map[string]string{
			"active":     "on",
			"activedrop": "yes",
			"xrefhost":   PathHost,
		},
		Newsfeeds: DefaultNewsfeeds + `label ngxlast
    hostname 127.0.0.1
    alias e2e.fake
    addgroup ` + last + `
end
`,
		Setup: func(tb testing.TB, s *Site) {
			s.WriteFile(tb, "dactive.kp", "")
			for _, g := range []string{first, last} {
				s.Run(tb, "dgrpctl", "-s", "newgroup", g, "y")
			}
		},
	})
	longest := ngLimitList(t, ngLimitMax, first, last, false)
	longer := ngLimitList(t, ngLimitMax+1, first, last, false)
	blanks := strings.Repeat(" ", 20000) // more than one piece of a line with pages up to 16 KiB

	p := s.Peer(t)
	var taken []string
	for _, c := range []struct {
		name string
		ng   []string
		ok   bool
	}{
		{"longest list, one line", []string{longest}, true},
		{"one byte more, one line", []string{longer}, false},
		{"longest list, folded", ngLimitFold(longest), true},
		{"one byte more, folded", ngLimitFold(longer), false},
		{"longest list and a comma", []string{longest + ","}, true},
		{"longest list and blanks", []string{longest + "  "}, true},
		{"longest list, comma and many blanks", []string{longest + "," + blanks}, true},
		{"longest list, comma on a continuation line", []string{longest, " ,"}, true},
		{"longest list and a name", []string{longest + ",e"}, false},
		{"longest list, many blanks and a name", []string{longest + "," + blanks + "e2e.ngx.past"}, false},
		{"longest list, name on a continuation line", []string{longest + ",", " e2e.ngx.past"}, false},
		{"repeated name, longest list", ngLimitFold(ngLimitList(t, ngLimitMax, first, last, true)), true},
		{"repeated name, one byte more", ngLimitFold(ngLimitList(t, ngLimitMax+1, first, last, true)), false},
		{"one name over the limit", []string{strings.Repeat("e", ngMaxValue+1)}, false},
	} {
		id := msgID(t)
		line := ngOffer(t, p, id, foldedArticle(id, c.ng))
		if !c.ok {
			ngLimitReply(t, c.name, line, "437", "NoNewsgroups")
			if strings.HasPrefix(line, "437") {
				p.ExpectCmd(430, "STAT %s", id)
			}
			continue
		}
		ngLimitReply(t, c.name, line, "235", "")
		if !strings.HasPrefix(line, "235") {
			continue
		}
		taken = append(taken, id)
		p.ExpectCmd(221, "HEAD %s", id)
		head := p.ReadDotLines()
		if x, want := headerValue(head, "Xref"), fmt.Sprintf("%s %s:%d %s:%d", PathHost, first, len(taken), last, len(taken)); x != want {
			t.Errorf("%s: Xref: %q, want %q", c.name, x, want)
		}
		if want := "Newsgroups: " + strings.Join(c.ng, "\n") + "\n"; !strings.Contains(strings.Join(head, "\n")+"\n", want) {
			t.Errorf("%s: the stored head does not hold the Newsgroups: lines as they came", c.name)
		}
	}
	p.ExpectCmd(205, "QUIT")

	q := s.waitQueue(t, "ngxlast", len(taken))
	for _, id := range taken {
		if queueHas(q, id) == "" {
			t.Errorf("article %s is not queued for the feed that takes %s", id, last)
		}
	}
}

// TestNewsgroupsListLimitControl: a control message belongs to the group control.<name> too,
// which the feeder adds to the Newsgroups: list, also after a list that fills the limit. Before,
// the group was left out when the list nearly filled it (from 16367 bytes on for a cancel), and
// the message was matched without it. A cancel with a list on both sides of that length and with
// the longest list, a checkgroups, and a control message with a name longer than the 63 letters
// the feeder keeps of it: with "filter control.*" on the peer's label each is refused
// (GroupFilter); without it, the feed with "delgroupany control.*" gets none of them, the feed
// that takes the group of the longest name gets that message only, and a cancel gets the Xref:
// entry of control.cancel. An article that is no control message, with the longest list, is taken
// and goes to the feed with "delgroupany control.*".
func TestNewsgroupsListLimitControl(t *testing.T) {
	const cancel = "cancel <none@example.com>"
	longName := strings.Repeat("abcdefg", 10) // 70 letters
	longGroup := "control." + longName[:63]
	list := func(n int) string { return ngLimitList(t, n, OpenGroup, "e2e.other", false) }
	cases := []struct {
		name    string
		ng      []string
		control string // "": no control message
	}{
		{"cancel, 16366 bytes", ngLimitFold(list(16366)), cancel},
		{"cancel, 16367 bytes", ngLimitFold(list(16367)), cancel},
		{"cancel, longest list, folded", ngLimitFold(list(ngLimitMax)), cancel},
		{"cancel, longest list, one line", []string{list(ngLimitMax)}, cancel},
		{"checkgroups, longest list", ngLimitFold(list(ngLimitMax)), "checkgroups"},
		{"longest name, longest list", ngLimitFold(list(ngLimitMax)), longName},
		{"no control message, longest list", ngLimitFold(list(ngLimitMax)), ""},
	}
	offer := func(t *testing.T, p *client.Conn, i int) (id, line string) {
		t.Helper()
		var extra []string
		if cases[i].control != "" {
			extra = []string{"Control: " + cases[i].control}
		}
		id = msgID(t)
		return id, ngOffer(t, p, id, foldedArticle(id, cases[i].ng, extra...))
	}

	t.Run("filter", func(t *testing.T) {
		s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + `label peer
    inhost ` + PeerIP + `
    filter control.*
    addgroup *
end
`})
		p := s.Peer(t)
		for i, c := range cases {
			_, line := offer(t, p, i)
			if c.control == "" {
				ngLimitReply(t, c.name, line, "235", "")
			} else {
				ngLimitReply(t, c.name, line, "437", "GroupFilter")
			}
		}
		p.ExpectCmd(205, "QUIT")
	})

	t.Run("feeds", func(t *testing.T) {
		out := func(label, groups string) string {
			return "label " + label + "\n    hostname 127.0.0.1\n    alias e2e.fake\n" + groups + "end\n"
		}
		s := NewSite(t, SiteOptions{
			Config: map[string]string{"active": "on", "xrefhost": PathHost},
			Newsfeeds: DefaultNewsfeeds +
				out("ngxall", "    addgroup *\n") +
				out("ngxnoctl", "    addgroup *\n    delgroupany control.*\n") +
				out("ngxlong", "    addgroup "+longGroup+"\n"),
			Setup: func(tb testing.TB, s *Site) {
				s.WriteFile(tb, "dactive.kp", "")
				s.Run(tb, "dgrpctl", "-s", "newgroup", "control.cancel", "y")
			},
		})
		p := s.Peer(t)
		ids := make([]string, len(cases))
		cancels := 0
		for i, c := range cases {
			id, line := offer(t, p, i)
			ids[i] = id
			ngLimitReply(t, c.name, line, "235", "")
			if c.control != cancel {
				continue
			}
			cancels++
			p.ExpectCmd(221, "HEAD %s", id)
			x := headerValue(p.ReadDotLines(), "Xref")
			if want := fmt.Sprintf("%s control.cancel:%d", PathHost, cancels); x != want {
				t.Errorf("%s: Xref: %q, want %q", c.name, x, want)
			}
		}
		p.ExpectCmd(205, "QUIT")

		s.waitQueue(t, "ngxall", len(cases)) // the master has matched every article
		noctl, long := s.queue(t, "ngxnoctl"), s.queue(t, "ngxlong")
		for i, c := range cases {
			if got, want := queueHas(noctl, ids[i]) != "", c.control == ""; got != want {
				t.Errorf("%s: queued for the feed with delgroupany control.*: %v, want %v", c.name, got, want)
			}
			if got, want := queueHas(long, ids[i]) != "", c.control == longName; got != want {
				t.Errorf("%s: queued for the feed that takes %s: %v, want %v", c.name, longGroup, got, want)
			}
		}
	})
}
