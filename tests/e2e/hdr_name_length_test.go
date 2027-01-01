package e2e

import (
	"strings"
	"testing"
)

// TestReaderHeaderNameTooLong (D-768): HDR, XHDR and XPAT with a header name of 498 octets, the same
// with 100,000, by range, and HDR and XHDR for the current article, XHDR by Message-ID: 501. A name of 497 octets, the
// longest argument of RFC 3977 section 3.1, is taken and no article has it. The connection stays in
// step, and a usual name still gives its header.
//
// Fails on b9288962d: a name of any length was taken and read again for each article.
func TestReaderHeaderNameTooLong(t *testing.T) {
	s := xpatHeaderSite(t, nil, []string{"Keywords: one", "Keywords: two"})
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	for _, n := range []int{498, 100000} {
		name := strings.Repeat("x", n)
		for _, cmd := range []string{
			"HDR " + name + " 1-2", "XHDR " + name + " 1-2", "XPAT " + name + " 1-2 *",
			"HDR " + name, "XHDR " + name, "XHDR " + name + " <none@e2e.test>",
		} {
			if code, line, err := c.TryCmd("%s", cmd); err != nil || code != 501 {
				t.Fatalf("%.9s with a name of %d octets: %q %v, want 501", cmd, n, line, err)
			}
		}
	}
	name := strings.Repeat("x", 497)
	for _, tc := range []struct {
		code int
		cmd  string
	}{{225, "HDR " + name + " 1-2"}, {221, "XHDR " + name + " 1-2"}, {221, "XPAT " + name + " 1-2 *"}} {
		c.ExpectCmd(tc.code, "%s", tc.cmd)
		for _, l := range c.ReadDotLines() {
			if strings.Contains(l, "one") && !strings.Contains(l, "(none)") || strings.Contains(l, "two") {
				t.Errorf("%.9s with a name of 497 octets lists %q", tc.cmd, l)
			}
		}
	}
	c.ExpectCmd(221, "XHDR Keywords 1-2")
	if got := strings.Join(c.ReadDotLines(), "|"); got != "1 one|2 two" {
		t.Errorf("XHDR Keywords: %q", got)
	}
}
