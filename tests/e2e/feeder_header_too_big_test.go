package e2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestFeederHeaderTooBigReason (D-624): the default feedermaxheadersize (64 KB), wireformat off
// and on. A peer sends articles with IHAVE and TAKETHIS. Expected:
//   - whole articles with a header over the limit are refused (437, 439) with the reason
//     HeaderTooBig, in the reply and in the incoming log: 70 lines of 1000 octets, 62 and a last
//     one that passes the limit, and (MODE HEADFEED) 70 lines and then Bytes:, as dnewslink
//     sends it.
//   - a damaged copy of 100 KB (24 NUL octets, then CR CR LF for each end of line, so no empty
//     line) is refused with NoHdrEnd; with an empty line near its end the reason is HeaderTooBig.
//   - none of them is kept in the history: a second peer that offers the good article gets 238 to
//     CHECK and 335 to IHAVE, and it is taken (235).
//   - a whole article with a header over the limit that is over feedermaxartsize (120000) too is
//     refused with TooBig, and it is in the history: a second peer gets 438 and 435.
//   - a header about 1 KB below the limit is taken (235, 239).
//
// **Fails** on main 444ea729 for the first group (NoHdrEnd, HdrOnlyNoBytes with MODE HEADFEED)
// and for the damaged copy with an empty line (NoHdrEnd).
func TestFeederHeaderTooBigReason(t *testing.T) {
	fill := func(n int, last ...string) []string {
		return append(slices.Repeat([]string{"X-Fill: " + strings.Repeat("f", 990)}, n), last...)
	}
	big := func(add []string) func([]string) string {
		return func(head []string) string { return client.Stuff(slices.Concat(head, add)) }
	}
	damaged := func(last string) func([]string) string {
		return func(head []string) string {
			lines := append(slices.Concat(head, []string{""}), slices.Repeat([]string{strings.Repeat("QUJD", 19)}, 1300)...)
			return strings.Repeat("\x00", 24) + strings.Join(lines, "\r\r\n") + "\r\r\n" + last + ".\r\n"
		}
	}
	for _, wire := range []string{"off", "on"} {
		s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": wire, "feedermaxartsize": "120000"}})
		for _, tc := range []struct {
			name, mode string
			art        func(head []string) string // what is sent, from the usual header lines
			why        string                     // "": taken
		}{
			{"70 lines", "STREAM", big(fill(70, "", "body")), "HeaderTooBig"},
			{"last line", "STREAM", big(fill(62, "X-Last: "+strings.Repeat("l", 3500), "", "body")), "HeaderTooBig"},
			{"header feed", "HEADFEED", big(fill(70, "Bytes: 100000", "")), "HeaderTooBig"},
			{"damaged", "STREAM", damaged(""), "NoHdrEnd"},
			{"damaged, empty line", "STREAM", damaged("\r\nbody\r\n"), "HeaderTooBig"},
			{"article too", "STREAM", big(append(fill(70, ""), fill(60)...)), "TooBig"},
			{"64 lines", "STREAM", big(fill(64, "", "body")), ""},
		} {
			for _, cmd := range []string{"IHAVE", "TAKETHIS"} {
				t.Run("wireformat "+wire+"/"+tc.name+"/"+cmd, func(t *testing.T) {
					p, q := s.Peer(t), s.Peer(t)
					if code, line := p.Cmd("MODE %s", tc.mode); code != 203 && code != 250 {
						t.Fatalf("MODE %s: %q", tc.mode, line)
					}
					id := msgID(t)
					good := newArticle(id, "e2e.test", "header size", "body")
					head, _ := splitArticle(good)
					taken, refused := 239, 439
					if cmd == "IHAVE" {
						taken, refused = 235, 437
						p.ExpectCmd(335, "IHAVE %s", id)
						p.MustSend(tc.art(head))
					} else {
						p.MustSend("TAKETHIS " + id + "\r\n" + tc.art(head))
					}
					if tc.why == "" {
						p.ExpectStatus(taken, cmd)
						return
					}
					if line := p.ExpectStatus(refused, cmd); !strings.HasSuffix(line, " "+tc.why) {
						t.Errorf("%s: %q, want the reason %s", cmd, line, tc.why)
					}
					logged := false
					for l := range strings.Lines(feederLogs(s)) {
						logged = logged || strings.Contains(l, " - "+id+" ") && strings.HasSuffix(strings.TrimSpace(l), " "+tc.why)
					}
					if !logged {
						t.Errorf("no line with %s and %s in the incoming log:\n%s", id, tc.why, feederLogs(s))
					}
					if tc.why == "TooBig" {
						q.ExpectCmd(438, "CHECK %s", id)
						q.ExpectCmd(435, "IHAVE %s", id)
						return
					}
					q.ExpectCmd(238, "CHECK %s", id)
					q.ExpectCmd(335, "IHAVE %s", id)
					q.MustSend(client.Stuff(good))
					q.ExpectStatus(235, "the good article from the second peer")
				})
			}
		}
	}
}
