package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// The pattern of XPAT (everything after the range or message-id) is matched against the header
// of every article of the range (dreaderd/xover.c). readerxpatmaxlen bounds its length (default
// 497 bytes, the longest argument of RFC 3977 3.1), as readerlistmaxlen does for LIST
// (list_wildmat_bound_test.go): a longer one gets "501 Argument too long" before any other work.

// xpatSubject is the Subject of the one article of xpatSite.
const xpatSubject = "xpat bound"

// xpatPattern returns a pattern of n bytes (n >= 6) that matches xpatSubject: "xpat ", then n-5
// '*'. Its space makes it two words, so a check of the first word alone would not refuse it.
func xpatPattern(n int) string { return "xpat " + strings.Repeat("*", n-5) }

// xpatSite starts a reader site with the diablo.config directives config (nil: none added) and
// one article, number 1, in e2e.test with the Subject xpatSubject. It returns the site, the
// article's message-id and a reader connection that has selected e2e.test.
func xpatSite(t *testing.T, config map[string]string) (*Site, string, *client.Conn) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", xpatSubject, "xpat bound body"))
	c := s.Reader(t)
	t.Cleanup(func() { c.Close() })
	testkit.WaitFor(t, 10*time.Second, "the article in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] != "0"
	})
	return s, id, c
}

// The replies checkXPat wants.
const (
	xpatRefused  = 501 // "501 Argument too long"
	xpatServed   = 221 // 221 and the article's line
	xpatNotInGrp = 412 // "412 Not in a newsgroup" (no group selected)
)

// checkXPat sends "XPAT Subject <target> <pat>". want xpatRefused: the reply must be "501
// Argument too long"; xpatServed: 221 with the one line "1 xpatSubject", by message-id "0
// xpatSubject" (the article number is 0 there, OutputListIndex() in dreaderd/xover.c);
// xpatNotInGrp: 412. A list that comes instead is read, so the connection stays in step. Then
// DATE must get 111: the connection goes on.
func checkXPat(t *testing.T, c *client.Conn, target, pat string, want int) {
	t.Helper()
	got, line, err := c.TryCmd("XPAT Subject %s %s", target, pat)
	if err != nil {
		t.Fatalf("XPAT Subject %s with a %d-byte pattern: %q %v", target, len(pat), line, err)
	}
	var lines []string
	if got/100 == 2 {
		lines = c.ReadDotLines()
	}
	wantLine := "1 " + xpatSubject
	if strings.HasPrefix(target, "<") {
		wantLine = "0 " + xpatSubject
	}
	switch want {
	case xpatRefused:
		if got != 501 || !strings.Contains(line, "Argument too long") {
			t.Errorf("XPAT Subject %s with a %d-byte pattern: %q (lines %q), want 501 Argument too long", target, len(pat), line, lines)
		}
	case xpatServed:
		if got != 221 || !slices.Equal(lines, []string{wantLine}) {
			t.Errorf("XPAT Subject %s with a %d-byte pattern: %q, lines %q, want 221 and %q", target, len(pat), line, lines, wantLine)
		}
	case xpatNotInGrp:
		if got != 412 {
			t.Errorf("XPAT Subject %s with a %d-byte pattern: %q (lines %q), want 412", target, len(pat), line, lines)
		}
	default:
		t.Fatalf("checkXPat: want %d", want)
	}
	c.ExpectCmd(111, "DATE")
}

// TestReaderXPatMaxLen: without readerxpatmaxlen in diablo.config (the default, 497), XPAT
// Subject 1-1 with a 498-byte pattern gets "501 Argument too long" and the connection goes on
// (DATE gets 111); a 497-byte one gets 221 and the article's line. By message-id, a 498-byte
// pattern gets 501 too and a 497-byte one 221 and "0 xpat bound". On a connection that has
// selected no group a 498-byte pattern gets 501 (before "412 Not in a newsgroup": refused
// before any other work) and a 497-byte one 412. "drcmd config readerxpatmaxlen" shows
// "readerxpatmaxlen: 497".
//
// On main, which has no limit (run on the Debian test VM), the 498-byte pattern gets 221 and
// the article's line, by message-id as well, the one without a group 412, and drcmd answers
// "Options with '*' cannot be changed while server is running" (it knows no such option). The
// 497-byte cases (by message-id and without a group) were added after that run; main answers
// them as the head does (it has no limit), worked out from the code, not run.
func TestReaderXPatMaxLen(t *testing.T) {
	s, id, c := xpatSite(t, nil)
	if out, err := s.TryRun("drcmd", "config", "readerxpatmaxlen"); !strings.Contains(out, "readerxpatmaxlen: 497\n") {
		t.Errorf("drcmd config readerxpatmaxlen: %q %v, want readerxpatmaxlen: 497", out, err)
	}
	checkXPat(t, c, "1-1", xpatPattern(498), xpatRefused)
	checkXPat(t, c, "1-1", xpatPattern(497), xpatServed)
	checkXPat(t, c, id, xpatPattern(498), xpatRefused)
	checkXPat(t, c, id, xpatPattern(497), xpatServed)

	n := s.Reader(t)
	defer n.Close()
	checkXPat(t, n, "1-1", xpatPattern(498), xpatRefused)
	checkXPat(t, n, "1-1", xpatPattern(497), xpatNotInGrp)
}

// TestReaderXPatMaxLenOption: with readerxpatmaxlen 100 XPAT refuses a 101-byte pattern with
// 501 and serves a 100-byte one; with readerxpatmaxlen 0 (no limit) it serves a 100,000-byte
// pattern (221 and the article's line).
//
// On main dreaderd does not start with readerxpatmaxlen, an option it does not know (as with
// readerlistmaxlen in TestReaderListWildmatMaxLenOption): the site does not come up (run on the
// Debian test VM).
func TestReaderXPatMaxLenOption(t *testing.T) {
	for _, tc := range []struct {
		limit string
		ok    int // longest pattern served
		long  int // a longer one: refused unless 0
	}{
		{"100", 100, 101},
		{"0", 100000, 0},
	} {
		t.Run(tc.limit, func(t *testing.T) {
			_, _, c := xpatSite(t, map[string]string{"readerxpatmaxlen": tc.limit})
			if tc.long > 0 {
				checkXPat(t, c, "1-1", xpatPattern(tc.long), xpatRefused)
			}
			checkXPat(t, c, "1-1", xpatPattern(tc.ok), xpatServed)
		})
	}
}
