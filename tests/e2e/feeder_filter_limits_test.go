package e2e

// The filters of the feeder and their limits: a groupref in the labels IFILTER, ISPAM and ESPAM
// (D-554), and the line count of the posting host filter (D-555).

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
// of one posting host that have the same number of body lines. 8 articles of 1 to 8 lines are
// all stored; of 5 more with 9 lines each the first 3 are. An article with an empty body after 3 of
// one line is stored, and so are 8 articles of a header-only feed, which have no body. The same with
// B4 alone, which counts copies of a body. Fails before the fix: with N4 the number of lines was
// always 0, which matched any number, so the filter refused a host's articles from the 4th on, and
// B4 took the header-only articles for copies, as they have the same Subject.
func TestSpamFilterPostingHostLines(t *testing.T) {
	for _, filter := range []string{"N4", "B4"} {
		s := spamSite(t, filter)
		p := s.Peer(t)
		offer := func(host string, lines int) int {
			id := msgID(t)
			art := newArticle(id, "e2e.test", host, slices.Repeat([]string{"a line"}, lines)...)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(slices.Insert(art, 1, "NNTP-Posting-Host: "+host, "Bytes: 1000")))
			code, _, err := p.ReadStatus()
			if err != nil {
				t.Fatal(err)
			}
			return code
		}
		var full, empty, head []int
		for i := range 13 {
			full = append(full, offer("gateway.example.com", min(i+1, 9)))
		}
		if want := append(slices.Repeat([]int{235}, 11), 437, 437); !slices.Equal(full, want) {
			t.Errorf("%s: replies to 8 articles of 1 to 8 lines and 5 of 9 lines: %v, want %v", filter, full, want)
		}
		for _, lines := range []int{1, 1, 1, 0} {
			empty = append(empty, offer("empty.example.com", lines))
		}
		if want := slices.Repeat([]int{235}, 4); !slices.Equal(empty, want) {
			t.Errorf("%s: replies to 3 articles of one line and one with an empty body: %v, want %v", filter, empty, want)
		}
		p.ExpectCmd(250, "MODE HEADFEED")
		for range 8 {
			head = append(head, offer("headers.example.com", 0))
		}
		if want := slices.Repeat([]int{235}, 8); !slices.Equal(head, want) {
			t.Errorf("%s: replies to 8 header-only articles: %v, want %v", filter, head, want)
		}
	}
}
