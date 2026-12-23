package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFilterWireDotAfterBareLF checks the article boundaries and verdicts seen
// by this site's external filter when a wire-format article has a dot line
// after a bare LF. The final dot line is still the article terminator.
func TestFilterWireDotAfterBareLF(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantBody string
	}{
		{
			name:     "dot line",
			body:     "first\n.\r\nafter\r\n",
			wantBody: "first\r\n..\r\nafter\r\n",
		},
		{
			name:     "many dot words",
			body:     strings.Repeat("a\n.x", 1024) + "\r\n",
			wantBody: strings.Repeat("a\r\n..x", 1024) + "\r\n",
		},
		{
			name:     "mixed dot lines",
			body:     "first\n.word\r\nsecond\n..word\r\nthird\r\n..valid\r\nlast\r\n",
			wantBody: "first\r\n..word\r\nsecond\r\n...word\r\nthird\r\n..valid\r\nlast\r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := filterSite(t, rawDotFilter, "", map[string]string{"wireformat": "on"})
			first, spam, last := msgID(t), msgID(t), msgID(t)

			// Send the fixture's line endings directly to this test's own site.
			head, _ := splitArticle(newArticle(first, "e2e.test", "ham first"))
			raw := strings.Join(head, "\r\n") + "\r\n\r\n" + tc.body + ".\r\n"
			p := s.Peer(t)
			p.ExpectCmd(335, "IHAVE %s", first)
			p.MustSend(raw)
			p.ExpectStatus(235, "IHAVE "+first)
			p.Close()

			injectLines(t, s, spam, newArticle(spam, "e2e.test", "spam", "body"))
			injectLines(t, s, last, newArticle(last, "e2e.test", "ham last", "body"))
			filterJudged(t, s, []string{first, spam, last},
				[]bool{true, false, true}, []bool{false, true, false}, 3)

			got, err := os.ReadFile(filepath.Join(s.Dir, "filter.raw"))
			if err != nil {
				t.Fatal(err)
			}
			want := []byte("\r\n" + tc.wantBody + ".\r\n")
			if n := bytes.Count(got, want); n != 1 {
				t.Errorf("filter received the expected body and one final dot line %d times, want 1; raw bytes: %q", n, got)
			}
		})
	}
}
