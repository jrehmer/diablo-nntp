package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// rangeCommands are the commands of RFC 2980 that take a range: %s is its place, code the reply
// before the list.
var rangeCommands = []struct {
	format string
	code   int
}{
	{"XOVER %s", 224},
	{"XZVER %s", 224},
	{"XHDR Subject %s", 221},
	{"XPAT Subject %s *", 221},
}

// rangeNumbers sends cmd and returns the reply code and the article numbers of its list, if it
// has one (inflated for XZVER).
func rangeNumbers(t *testing.T, c *client.Conn, cmd string) (int, []string) {
	t.Helper()
	code, _ := c.Cmd("%s", cmd)
	if code != 221 && code != 224 {
		return code, nil
	}
	var lines []string
	if strings.HasPrefix(cmd, "XZVER") {
		b, err := inflate(t, c)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		lines = strings.Split(strings.TrimSuffix(string(b), ".\r\n"), "\r\n")
		lines = lines[:len(lines)-1]
	} else {
		lines = c.ReadDotLines()
	}
	numbers := []string{}
	for _, l := range lines {
		numbers = append(numbers, l[:strings.IndexAny(l, " \t")])
	}
	return code, numbers
}

// TestReaderXoverBadRange (D-381): a group with the articles 1 to 3; XOVER, XZVER, XHDR and XPAT
// with an argument that is no range, with a group selected and without one. Expected: 501, as for
// OVER, and no list. With XNUMBERING rfc3977 a number above 2147483647 is 501 too.
func TestReaderXoverBadRange(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	for i := range 3 {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", fmt.Sprintf("article %d", i+1), "body"))
	}
	bad := []string{"12x", "2x", "x", "-", "-1-5", "-2", "1-2-3", "1-2x", "1-x", "1--2", "1,3", "id@without.brackets",
		"-9223372036854775808-1"}

	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	check := func(when string, ranges []string) {
		t.Helper()
		for _, r := range ranges {
			for _, rc := range rangeCommands {
				cmd := fmt.Sprintf(rc.format, r)
				if code, got := rangeNumbers(t, c, cmd); code != 501 {
					t.Errorf("%s: %s: %d with the articles %q, want 501", when, cmd, code, got)
				}
			}
			if code, line := c.Cmd("OVER %s", r); code != 501 {
				t.Errorf("%s: OVER %s: %q, want 501", when, r, line)
			}
		}
	}
	check("no group", bad)
	waitGroupCount(t, c, "3")
	check("in a group", bad)
	c.ExpectCmd(203, "XNUMBERING rfc3977")
	check("rfc3977", []string{"4294967297-", "4294967297", "1-4294967297"})
}

// TestReaderXoverRanges (D-381): the same group and commands with the ranges newsreaders send:
// a number, n-, n-m, with a 0 or a high number as bound, leading zeroes, blanks around it, a
// range below its start or without articles, and no range (the current article). Expected: the
// list of the articles in it, or an empty list; 412 without a group. This is as before the fix.
func TestReaderXoverRanges(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	for i := range 3 {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", fmt.Sprintf("article %d", i+1), "body"))
	}
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	for _, rc := range rangeCommands {
		c.ExpectCmd(412, rc.format, "1-2")
	}
	waitGroupCount(t, c, "3")
	for _, tc := range []struct {
		ran  string
		want []string
	}{
		{"2", []string{"2"}},
		{"2-", []string{"2", "3"}},
		{"1-2", []string{"1", "2"}},
		{"0-", []string{"1", "2", "3"}},
		{"0-4294967295", []string{"1", "2", "3"}},
		{"1-9223372036854775807", []string{"1", "2", "3"}},
		{"0002-0003", []string{"2", "3"}},
		{"  1-2 \t", []string{"1", "2"}},
		{"3-1", nil},
		{"1-0", nil},
		{"0", nil},
		{"7", nil},
		{"7-", nil},
		{"7-9", nil},
		{"", []string{"1"}}, // the current article
	} {
		for _, rc := range rangeCommands {
			if tc.ran == "" && strings.HasPrefix(rc.format, "XPAT") {
				continue // XPAT needs a range
			}
			cmd := fmt.Sprintf(rc.format, tc.ran)
			if code, got := rangeNumbers(t, c, cmd); code != rc.code || !slices.Equal(got, tc.want) {
				t.Errorf("%q: %d with the articles %q, want %d with %q", cmd, code, got, rc.code, tc.want)
			}
		}
	}
}
