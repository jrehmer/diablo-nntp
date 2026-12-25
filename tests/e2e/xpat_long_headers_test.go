package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// xpatHeaderSite starts a reader site (one reader process) with one article in e2e.test for each of
// headers, a whole header field of any number of lines, numbered from 1.
func xpatHeaderSite(t *testing.T, config map[string]string, headers []string) *Site {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config})
	var arts [][]string
	for _, h := range headers {
		arts = append(arts, slices.Insert(newArticle(msgID(t), "e2e.test", "xpat header", "body"), 3, h))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	waitGroup(t, s, fmt.Sprintf("211 %d 1 %d", len(headers), len(headers)))
	return s
}

// TestReaderXPatLongHeadersYield (D-645): 60 articles, each with a header of 60,000 times "a" (below
// the 64 KB of feedermaxheadersize), but every 20th one with 600 times "a" and a "b". One client sends
// XPAT with a pattern of 497 bytes, the longest allowed by default, that is slow to match: "*", 495
// times "a", "b". While it runs, another client of the same reader process asks for the DATE again and
// again. The XPAT must list the articles 20, 40 and 60, and at least 10 DATEs must be answered before
// it ends: a pass of XPAT takes two of these articles, so there are about 30 passes. The number of
// answers does not depend on the speed of the host.
//
// Then an XPAT of three articles with a pattern of 1802 bytes (readerxpatmaxlen 2000), for which one
// article alone is more than a pass allows: it must end and list the article 20.
//
// Fails on 541bedbc: a pass took 50 articles whatever they cost, and two or three DATEs were answered.
func TestReaderXPatLongHeadersYield(t *testing.T) {
	const n, minDates = 60, 10
	short := strings.Repeat("a", 600) + "b"
	headers := make([]string, n)
	for i := range headers {
		headers[i] = "X-Long: " + strings.Repeat("a", 60000)
		if (i+1)%20 == 0 {
			headers[i] = "X-Long: " + short
		}
	}
	s := xpatHeaderSite(t, map[string]string{"readerxpatmaxlen": "2000"}, headers)

	c := client.DialWith(t, s.Addr, 2*time.Minute)
	defer c.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	other := client.DialWith(t, s.Addr, 2*time.Minute)
	defer other.Close()
	other.ExpectCmd(111, "DATE")

	type reply struct {
		code  int
		line  string
		lines []string
		err   error
	}
	done := make(chan reply, 1)
	start := time.Now()
	go func() {
		var r reply
		r.code, r.line, r.err = c.TryCmd("XPAT X-Long 1-%d *%sb", n, strings.Repeat("a", 495))
		if r.err == nil && r.code == 221 {
			r.lines, r.err = c.TryReadDotLines()
		}
		done <- r
	}()
	dates := 0
	var r reply
	for finished := false; !finished; {
		other.ExpectCmd(111, "DATE")
		dates++
		select {
		case r = <-done:
			finished = true
		case <-time.After(5 * time.Millisecond): // the end of the XPAT can be on its way
		}
	}
	t.Logf("%d DATEs answered during an XPAT of %v", dates, time.Since(start))
	if want := []string{"20 " + short, "40 " + short, "60 " + short}; r.err != nil || r.code != 221 || !slices.Equal(r.lines, want) {
		t.Errorf("XPAT: %q %v, %d lines %.200q, want 221 and the articles 20, 40 and 60", r.line, r.err, len(r.lines), r.lines)
	}
	if dates < minDates {
		t.Errorf("only %d DATEs of another client of the reader process were answered during the XPAT, want %d or more", dates, minDates)
	}

	c.ExpectCmd(221, "XPAT X-Long 18-20 *%sb", strings.Repeat("[a]", 600))
	if got := c.ReadDotLines(); !slices.Equal(got, []string{"20 " + short}) {
		t.Errorf("XPAT with a pattern of 1802 bytes: %d lines %.200q, want the article 20", len(got), got)
	}
	c.ExpectCmd(111, "DATE")
}
