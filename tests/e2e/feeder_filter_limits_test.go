package e2e

// The filters of the feeder and their limits: a groupref in the labels IFILTER, ISPAM and ESPAM
// (D-554), and the line count of the posting host filter (D-555).

import (
	"slices"
	"strconv"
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
// all stored; of 5 more with 9 lines each the first 3 are. Fails before the fix: the number of
// lines was always 0, so the filter refused the host's articles from the 4th on.
func TestSpamFilterPostingHostLines(t *testing.T) {
	s := spamSite(t, "N4")
	p := s.Peer(t)
	var got []int
	for i := range 13 {
		id := msgID(t)
		art := newArticle(id, "e2e.test", "posting host", slices.Repeat([]string{"article " + strconv.Itoa(i)}, min(i+1, 9))...)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(slices.Insert(art, 1, "NNTP-Posting-Host: gateway.example.com")))
		code, _, err := p.ReadStatus()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, code)
	}
	want := append(slices.Repeat([]int{235}, 11), 437, 437)
	if !slices.Equal(got, want) {
		t.Errorf("replies to 8 articles of 1 to 8 lines and 5 of 9 lines: %v, want %v", got, want)
	}
}
