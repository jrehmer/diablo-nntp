package e2e

// The filters of the feeder and their limits: a groupref in the labels IFILTER, ISPAM and ESPAM
// (D-554), the line count of the posting host filter (D-555), and addspam and delspam (D-561).

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestFilterLabelsGrouprefLimits (D-554): a groupref in IFILTER, ISPAM and ESPAM brings the
// limits of its groupdef too, here arttypes and maxsize, but not those of GLOBAL (mincross 2,
// which no article below meets). IFILTER refuses a small uuencoded file and takes a text and a
// large file. dfeedtest -F shows the same limits in all three labels. Fails before the fix:
// only the groups of the groupdef were taken, so IFILTER refused the text too.
func TestFilterLabelsGrouprefLimits(t *testing.T) {
	feeds := strings.Replace(DefaultNewsfeeds, GlobalLabel, "label GLOBAL\n    mincross 2\nend\n", 1) +
		"groupdef smallbin\n    addgroup *\n    arttypes binary\n    maxsize 4k\nend\n"
	labels := []string{"IFILTER", "ISPAM", "ESPAM"}
	for _, l := range labels {
		feeds += "label " + l + "\n    groupref smallbin\nend\n"
	}
	s := NewSite(t, SiteOptions{Newsfeeds: feeds})
	file := func(lines int) []string {
		return append([]string{"begin 644 file.bin"}, atLines(lines, 60, uuAlphabet, "M")...)
	}
	for _, c := range []struct {
		name, want string
		body       []string
	}{
		{"text", "235", []string{"plain text"}},
		{"small file", "437", file(12)},
		{"large file", "235", file(100)},
	} {
		if line := offerGroupsBody(t, s, "e2e.test", c.body); !strings.HasPrefix(line, c.want) {
			t.Errorf("%s: %q, want %s", c.name, line, c.want)
		}
	}

	dump := s.Run(t, "dfeedtest", "-F")
	limits := func(label string) (l []string) {
		_, block, _ := strings.Cut(dump, "label "+label+"\n")
		block, _, _ = strings.Cut(block, "\nend\n")
		for _, line := range strings.Split(block, "\n") {
			if k, _, _ := strings.Cut(strings.TrimSpace(line), " "); k == "MaxArtSize" || k == "MinCrossPost" || k == "ArtTypes" {
				l = append(l, line)
			}
		}
		return l
	}
	for _, label := range labels {
		if got, want := limits(label), limits("smallbin"); len(want) != 3 || !slices.Equal(got, want) {
			t.Errorf("dfeedtest -F, label %s: %q, want the limits of its groupdef %q", label, got, want)
		}
	}
}

// TestSpamFilterPostingHostLines (D-555): internalfilter N4 without a B part counts the articles
// of one posting host that have the same number of body lines, and refuses them from the 4th on.
// Articles of different lengths are all stored, also one with an empty body after 3 of one line;
// 0 lines count like any other number. The articles of a header-only feed, which have no body, are
// not counted. The same with B4 alone, which counts copies of a body. Fails before the fix: with N4
// the number of lines was always 0, which matched any number, so the filter refused a host's
// articles from the 4th on, and B4 took the header-only articles for copies, as they have the same
// Subject.
func TestSpamFilterPostingHostLines(t *testing.T) {
	for _, filter := range []string{"N4", "B4"} {
		s := spamSite(t, filter)
		p := s.Peer(t)
		for _, c := range []struct {
			host    string // also the Subject
			lines   []int  // of the body, for each article
			refused int    // the last ones
		}{
			{"lengths.example.com", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 9, 9, 9, 9}, 2},
			{"one-empty.example.com", []int{1, 1, 1, 0}, 0},
			{"all-empty.example.com", []int{0, 0, 0, 0, 0}, 2},
			{"header-only.example.com", make([]int, 8), 0},
		} {
			if c.host == "header-only.example.com" {
				p.ExpectCmd(250, "MODE HEADFEED")
			}
			expectLastRefused(t, p, filter, c.host, c.lines, c.refused)
		}
	}
}

// expectLastRefused offers one article for each number of body lines, all with this
// NNTP-Posting-Host and Subject, and wants the last ones to be refused and the others stored.
func expectLastRefused(t *testing.T, p *client.Conn, filter, host string, lines []int, refused int) {
	t.Helper()
	var got []int
	for _, n := range lines {
		id := msgID(t)
		art := newArticle(id, "e2e.test", host, slices.Repeat([]string{"a line"}, n)...)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(slices.Insert(art, 1, "NNTP-Posting-Host: "+host, "Bytes: 1000")))
		code, _, err := p.ReadStatus()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, code)
	}
	want := append(slices.Repeat([]int{235}, len(lines)-refused), slices.Repeat([]int{437}, refused)...)
	if !slices.Equal(got, want) {
		t.Errorf("%s, %s, articles of %v lines: %v, want %v", filter, host, lines, got, want)
	}
}

// TestSpamFilterAddspamDelspam (D-561): the label of the peer has addspam for one posting host and
// delspam for another. With internalfilter B4 alone, as with N4 alone, every article of the first
// is refused, also of a header-only feed, and 5 copies of an article of the second are all stored;
// of 5 copies from any other host the last 2 are refused. Fails before the fix with B4: the posting
// host was read only with an N part, so both lines did nothing.
func TestSpamFilterAddspamDelspam(t *testing.T) {
	for _, filter := range []string{"B4", "N4"} {
		s := NewSite(t, SiteOptions{
			Config: map[string]string{"internalfilter": filter},
			Newsfeeds: GlobalLabel + "label peer\n    inhost " + PeerIP + "\n    addgroup *\n" +
				"    addspam *.bad.example.com*\n    delspam *.good.example.com*\nend\n" +
				"label ISPAM\n    addgroup *\nend\n",
		})
		p := s.Peer(t)
		copies := slices.Repeat([]int{1}, 5)
		expectLastRefused(t, p, filter, "pc.bad.example.com", copies, 5)
		expectLastRefused(t, p, filter, "pc.good.example.com", copies, 0)
		expectLastRefused(t, p, filter, "pc.other.example.com", copies, 2)
		p.ExpectCmd(250, "MODE HEADFEED")
		expectLastRefused(t, p, filter, "head.bad.example.com", []int{0}, 1)
	}
}
