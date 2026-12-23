package e2e

// The filters of the feeder and their limits: a groupref in the labels IFILTER, ISPAM and ESPAM
// (D-554).

import (
	"slices"
	"strings"
	"testing"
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
