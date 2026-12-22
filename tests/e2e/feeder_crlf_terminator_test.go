package e2e

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestFeederBareLFDotIsData: only CRLF "." CRLF ends an article (RFC 3977 3.1.1). A body
// line that is just "." and ends with a bare LF is data, as is a "." after a bare LF. On
// main the feeder read ".\n" as the end of the article, kept only the part before it, and
// took the rest of the body for commands: one 500 per line, and a peer such as innxmit
// closes on the first 500.
//
// The article mixes CRLF and bare-LF lines the way a Spotnet post did on an archive feed.
// The article must be accepted whole (recbytes in the session line is every byte sent,
// the terminator included) and the next command must be answered normally.
//
// The last mode has the settings with which the feeder reads a wire format body directly into
// the article buffer. 200 KiB of CRLF lines go first and the mixed lines after a pause, so that
// they come with such a read.
func TestFeederBareLFDotIsData(t *testing.T) {
	for _, m := range []struct{ name, wire, artTypes, bufSize, filler string }{
		{"wireformat off", "off", "on", "1", ""},
		{"wireformat on", "on", "on", "1", ""},
		{"direct read", "on", "off", "1m", strings.Repeat(strings.Repeat("x", 126)+"\r\n", 1600)},
	} {
		t.Run(m.name, func(t *testing.T) {
			id := msgID(t)
			art := newArticle(id, "e2e.test", "bare LF dot", "x")
			head, _ := splitArticle(art)
			first := strings.Join(head, "\r\n") + "\r\n\r\n" + m.filler
			mixed := "quote.\r\n" +
				"text ended by a bare LF.\n" +
				".\n" + // data, not the end of the article
				".dotted after a bare LF\n" + // no unstuffing after a bare LF
				"still the body\r\n" +
				"bare again\n" +
				".\r\n" + // CRLF after a bare LF: a "." that starts after a bare LF is data
				"..stuffed after CRLF\r\n" + // unstuffed: one dot is cut
				".\r\n" // the end

			s := NewSite(t, SiteOptions{Config: map[string]string{
				"wireformat": m.wire, "feederarttypes": m.artTypes, "feederbuffersize": m.bufSize,
			}})
			p := s.Peer(t)
			p.ExpectCmd(203, "MODE STREAM")

			if m.filler == "" {
				p.MustSend("TAKETHIS " + id + "\r\n" + first + mixed)
			} else {
				p.MustSend("TAKETHIS " + id + "\r\n" + first)
				time.Sleep(200 * time.Millisecond)
				p.MustSend(mixed)
			}
			p.ExpectStatus(239, "TAKETHIS with a bare-LF . line")

			// The next command is answered as a command, not read as the rest of the article.
			id2 := msgID(t)
			p.ExpectCmd(238, "CHECK %s", id2)

			// With wireformat off the stored body is the article's whole body, unstuffed
			// by one dot only after CRLF. With it on the spool file holds the bytes as they came.
			if m.wire == "on" {
				b, err := os.ReadFile(spoolFileOf(t, s, id))
				if err != nil || !bytes.Contains(b, []byte("\r\n\r\n"+m.filler+mixed)) {
					t.Errorf("the spool file (%d bytes, %v) does not hold the body as sent", len(b), err)
				}
			} else {
				p.Strict = false
				p.ExpectCmd(220, "ARTICLE %s", id)
				lines := p.ReadDotLines()
				i := slices.Index(lines, "")
				want := []string{"quote.", "text ended by a bare LF.", ".", ".dotted after a bare LF",
					"still the body", "bare again", ".", ".stuffed after CRLF"}
				if i < 0 || !slices.Equal(lines[i+1:], want) {
					t.Errorf("stored body %q, want %q", lines, want)
				}
			}

			p.ExpectCmd(205, "QUIT")

			// Every byte of the article was taken (the session line counts the bytes received,
			// the terminator included): no part of it was left for the command loop.
			want := fmt.Sprintf("recbytes=%d ", len(first+mixed))
			testkit.WaitFor(t, 10*time.Second, "session line "+want, func() bool {
				return strings.Contains(feederLogs(s), want)
			})
		})
	}
}
