package e2e

// dreaderd: a large article of short lines is fetched about as fast as one of long lines
// (dreaderd/mbuf.c MBWrite), and its octets arrive as the spool server sent them.

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// fetchRaw asks dreaderd for the body of id on a new connection, checks that it is body octet
// for octet, and returns the time from the command to the end of the reply.
func fetchRaw(t *testing.T, s *Site, id, body string) time.Duration {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(111, "DATE") // the session is set up before the clock starts
	start := time.Now()
	c.ExpectCmd(222, "BODY %s", id)
	var got bytes.Buffer
	got.Grow(len(body) + 3)
	_ = c.Conn.SetReadDeadline(time.Now().Add(4 * testkit.Deadline()))
	// what ExpectCmd read beyond the status line is in c's buffer: go on reading there
	if _, err := io.CopyN(&got, c.R, int64(len(body)+3)); err != nil {
		t.Fatalf("BODY %s: %v after %d of %d octets", id, err, got.Len(), len(body)+3)
	}
	took := time.Since(start)
	if got.String() != body+".\r\n" {
		t.Fatalf("BODY %s: %d octets, but not those of the article", id, got.Len())
	}
	return took
}

// TestReaderLargeArticleTime fetches two articles of 16 MiB from a spool server on the same
// host, one in lines of 16 octets and one in lines of 4096, and compares the times: the many
// short lines may take a few times as long. When dreaderd looks for the end of the client's
// buffers from their start for each line, they take about 100 times as long. The ratio
// depends little on the speed of the machine; the shortest of three fetches counts.
func TestReaderLargeArticleTime(t *testing.T) {
	const (
		size  = 16 << 20
		limit = 12.0
	)
	body := func(lineLen int) string {
		var b strings.Builder
		b.Grow(size)
		fill := strings.Repeat("x", lineLen-16)
		for i := 0; b.Len() < size; i++ {
			fmt.Fprintf(&b, "%s line %08d\r\n", fill, i) // numbered: a lost or doubled line shows
		}
		return b.String()
	}
	const short, long = "<short@large.invalid>", "<long@large.invalid>"
	bodies := map[string]string{short: body(16), long: body(4096)}
	replies := map[string]string{}
	for id, b := range bodies {
		replies[id] = spoolReply(id, "large article", b)
	}
	s := NewReaderSite(t, ReaderOptions{Spool: rawSpool(t, replies, nil)})
	best := map[string]time.Duration{}
	for range 3 {
		for id, b := range bodies {
			d := fetchRaw(t, s, id, b)
			if best[id] == 0 || d < best[id] {
				best[id] = d
			}
		}
	}
	ratio := float64(best[short]) / float64(best[long])
	t.Logf("%d MiB in lines of 16 octets in %v, in lines of 4096 octets in %v: %.1f times as long",
		size>>20, best[short], best[long], ratio)
	if ratio > limit {
		t.Errorf("an article in short lines took %.1f times as long as one of the same size in long lines, want at most %.0f", ratio, limit)
	}
}
