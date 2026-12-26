package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// overviewList sends cmd, an overview command or one for the header Message-ID, and returns the
// reply code and "<number> <message-id>" of each line of its list, if it has one.
func overviewList(t *testing.T, c *client.Conn, cmd string) (int, []string) {
	t.Helper()
	code, _ := c.Cmd("%s", cmd)
	if code != 221 && code != 224 && code != 225 {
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
	for i, l := range lines {
		if f := strings.Split(l, "\t"); len(f) > 4 {
			lines[i] = f[0] + " " + f[4]
		}
	}
	return code, lines
}

// TestReaderOverviewRfc3977Range (D-610): with XNUMBERING rfc3977 the client's number 2147483647
// stands for one article: the low mark of a group that lies above it, else the article with that
// number.
// Setup: e2e.test with three articles from 2147483649 on, or four from 2147483646 on; then again
// the three, but GROUP is sent while the third is the low mark, and NB goes back to the first
// after it, as a late article in xref slave mode lowers it: the first two are below the client's
// group, but still in the index; then the other way round, as when the first two expire after GROUP;
// then a group whose three articles are all gone before it.
// Input: OVER, XOVER, XZVER, HDR, XHDR and XPAT with a range from below the group, on the limit
// and above it, and without a range; the same with XNUMBERING rfc977 and window.
// Expected: the numbers and articles in want; without one OVER and HDR answer 423, or 420 when there
// is no range, the others an empty list; 501 above the limit. With rfc3977 the two below the client's
// group are not listed.
// **Fails** without the fix: in the groups above the limit with rfc3977, each range that starts below
// 2147483647 and ends on it or is open lists nothing, and in the third group 2147483646 lists the
// second article as 2147483647. Without the fix of D-669, OVER and HDR answer an empty list, not 423 or
// 420: with rfc3977 in the third group to a range that ends below the low mark of GROUP and in the
// fourth to an open one, with the other two in the last to one that has the numbers of the three
// articles in it, and in the last two groups without a range.
func TestReaderOverviewRfc3977Range(t *testing.T) {
	const limit = 2147483647
	commands := []struct {
		format      string
		code, empty int
	}{
		{"OVER %s", 224, 423},
		{"XOVER %s", 224, 224},
		{"XZVER %s", 224, 224},
		{"HDR Message-ID %s", 225, 423},
		{"XHDR Message-ID %s", 221, 221},
		{"XPAT Message-ID %s *", 221, 221},
	}
	type listing struct {
		mode, ran string
		no        int64 // the number of the first article listed
		want      []int // the articles listed; nil: none, or 501 above the limit
	}
	for _, tc := range []struct {
		name  string
		first int64
		n     int
		low   int // the article on the low mark when GROUP is sent
		later int // and after that
		lists []listing
	}{
		{"above", limit + 2, 3, 0, 0, []listing{
			{"rfc3977", "1-", limit, []int{0}},
			{"rfc3977", "0-2147483647", limit, []int{0}},
			{"rfc3977", "2147483646-", limit, []int{0}},
			{"rfc3977", "2147483647-", limit, []int{0}},
			{"rfc3977", "2147483647", limit, []int{0}},
			{"rfc3977", "", limit, []int{0}},
			{"rfc3977", "1-2147483646", 0, nil},
			{"rfc3977", "2147483646", 0, nil},
			{"rfc3977", "2147483649-", limit + 2, nil},
			{"rfc977", "1-", limit + 2, []int{0, 1, 2}},
			{"rfc977", "1-2147483650", limit + 2, []int{0, 1}},
			{"window", "1-", limit + 2 - 1000000000, []int{0, 1, 2}},
			{"window", "1147483650-1147483651", limit + 3 - 1000000000, []int{1, 2}},
		}},
		{"across", limit - 1, 4, 0, 0, []listing{
			{"rfc3977", "1-", limit - 1, []int{0, 1}},
			{"rfc3977", "1-2147483647", limit - 1, []int{0, 1}},
			{"rfc3977", "1-2147483646", limit - 1, []int{0}},
			{"rfc3977", "2147483647-", limit, []int{1}},
			{"rfc3977", "1-2147483645", 0, nil},
			{"rfc977", "1-", limit - 1, []int{0, 1, 2, 3}},
			{"window", "1-", limit - 1 - 1000000000, []int{0, 1, 2, 3}},
		}},
		{"below the low mark", limit + 2, 3, 2, 0, []listing{
			{"rfc3977", "1-", limit, []int{2}},
			{"rfc3977", "1-2147483647", limit, []int{2}},
			{"rfc3977", "2147483647-", limit, []int{2}},
			{"rfc3977", "1-2147483646", 0, nil},
			{"rfc3977", "2147483646", 0, nil},
			{"rfc977", "1-", limit + 2, []int{0, 1, 2}},
			{"window", "1147483649-1147483650", 0, nil},
		}},
		{"expired after GROUP", limit + 2, 3, 0, 2, []listing{
			{"rfc3977", "1-", 0, nil},
			{"rfc3977", "2147483647-", 0, nil},
			{"rfc3977", "1-2147483647", 0, nil},
			{"rfc977", "1-", limit + 4, []int{2}},
			{"rfc3977", "", 0, nil},
			{"window", "1-", limit + 4 - 1000000000, []int{2}},
			{"window", "1147483649-1147483650", 0, nil},
		}},
		{"empty", limit + 2, 3, 3, 3, []listing{
			{"rfc3977", "1-", 0, nil},
			{"rfc3977", "", 0, nil},
			{"rfc977", "1-", 0, nil},
			{"rfc977", "1-2147483660", 0, nil},
			{"window", "1-1147483660", 0, nil},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ls := newLargeSite(t, tc.first, tc.n, "")
			setNB := func(i int) {
				ls.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", fmt.Sprintf("=%d", ls.no(i)))
			}
			setNB(tc.low)
			c := ls.conn(t)
			defer c.Close()
			setNB(tc.later)
			for _, l := range tc.lists {
				c.ExpectCmd(203, "XNUMBERING %s", l.mode)
				var want []string
				for i, a := range l.want {
					want = append(want, fmt.Sprintf("%d %s", l.no+int64(i), ls.ids[a]))
				}
				for _, cd := range commands {
					if l.ran == "" && strings.HasPrefix(cd.format, "XPAT") {
						continue // XPAT needs a range
					}
					code := cd.code
					if l.want == nil {
						code = cd.empty
						if l.no > limit {
							code = 501
						} else if l.ran == "" && code == 423 {
							code = 420
						}
					}
					cmd := fmt.Sprintf(cd.format, l.ran)
					if got, list := overviewList(t, c, cmd); got != code || !slices.Equal(list, want) {
						t.Errorf("%s: %q: %d with %q, want %d with %q", l.mode, cmd, got, list, code, want)
					}
				}
			}
			c.ExpectCmd(205, "QUIT")
		})
	}
}
