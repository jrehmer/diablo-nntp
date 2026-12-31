package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// windowList is a range in the client's numbers and the articles it holds (nil: none).
type windowList struct {
	ran  string
	no   int64 // the number of the first article listed
	want []int
}

// checkWindowLists sends each range of lists with all the overview commands on c: the articles
// want of ids, numbered from no on; without one OVER and HDR answer 423, the others an empty list.
// tooBig is a number that all six refuse with 501.
func checkWindowLists(t *testing.T, c *client.Conn, ids []string, lists []windowList, tooBig string) {
	t.Helper()
	for _, cd := range []struct {
		format      string
		code, empty int
	}{
		{"OVER %s", 224, 423},
		{"XOVER %s", 224, 224},
		{"XZVER %s", 224, 224},
		{"HDR Message-ID %s", 225, 423},
		{"XHDR Message-ID %s", 221, 221},
		{"XPAT Message-ID %s *", 221, 221},
	} {
		for _, l := range lists {
			code := cd.code
			var want []string
			for i, a := range l.want {
				want = append(want, fmt.Sprintf("%d %s", l.no+int64(i), ids[a]))
			}
			if want == nil {
				code = cd.empty
			}
			cmd := fmt.Sprintf(cd.format, l.ran)
			if got, list := overviewList(t, c, cmd); got != code || !slices.Equal(list, want) {
				t.Errorf("%q: %d with %q, want %d with %q", cmd, got, list, code, want)
			}
		}
		for _, ran := range []string{tooBig, tooBig + "-", "1-" + tooBig} {
			if tooBig == "" {
				break
			}
			cmd := fmt.Sprintf(cd.format, ran)
			if got, list := overviewList(t, c, cmd); got != 501 {
				t.Errorf("%q: %d with %q, want 501", cmd, got, list)
			}
		}
	}
}

// TestReaderWindowRange (D-615): a range under XNUMBERING window that starts below the low mark.
// Setup: e2e.test with eleven articles from 100 on, or from 1500000100 on, which GROUP shows as
// 500000100 to 500000110 in this mode.
// Input: OVER, XOVER, XZVER, HDR, XHDR and XPAT with ranges that start below the group, in it and
// above it; in the second group 9223372036854775807, which is too large to be moved by the shift of
// the group; LISTGROUP and STAT of the low mark and of the number below it.
// Expected: every article of the range, no other; 501 for the large number.
// **Fails** without the fix: a range that starts n numbers below the low mark loses its last n
// articles, and 9223372036854775807- lists the whole second group with the commands other than OVER
// and HDR.
func TestReaderWindowRange(t *testing.T) {
	const n = 11
	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	for _, tc := range []struct {
		first, low int64 // the number of the first article, and what the client sees for it
		tooBig     string
	}{
		{100, 100, ""},
		{1500000100, 500000100, "9223372036854775807"},
	} {
		t.Run(strconv.FormatInt(tc.first, 10), func(t *testing.T) {
			ls := newLargeSite(t, tc.first, n, "")
			c := ls.conn(t)
			defer c.Close()
			c.ExpectCmd(203, "XNUMBERING window")
			group := fmt.Sprintf("211 %d %d %d e2e.test", n, tc.low, tc.low+n-1)
			if _, line := c.Cmd("GROUP e2e.test"); line != group {
				t.Fatalf("GROUP e2e.test: %q, want %q", line, group)
			}
			ran := func(from, to int64) string { return fmt.Sprintf("%d-%d", from, to) }
			checkWindowLists(t, c, ls.ids, []windowList{
				{ran(tc.low-1, tc.low+n-1), tc.low, all},
				{ran(tc.low-10, tc.low+5), tc.low, all[:6]},
				{ran(1, tc.low+5), tc.low, all[:6]},
				{ran(1, 2147483647), tc.low, all},
				{"1-", tc.low, all},
				{ran(tc.low+5, tc.low+7), tc.low + 5, all[5:8]},
				{strconv.FormatInt(tc.low, 10), tc.low, all[:1]},
				{strconv.FormatInt(tc.low-1, 10), 0, nil},
				{ran(1, tc.low-1), 0, nil},
				{ran(tc.low+n, tc.low+n+5), 0, nil},
			}, tc.tooBig)
			c.ExpectCmd(211, "LISTGROUP e2e.test %d-%d", tc.low-1, tc.low+1)
			if got, want := c.ReadDotLines(), []string{strconv.FormatInt(tc.low, 10), strconv.FormatInt(tc.low+1, 10)}; !slices.Equal(got, want) {
				t.Errorf("LISTGROUP from below the low mark: %q, want %q", got, want)
			}
			c.ExpectCmd(223, "STAT %d", tc.low)
			c.ExpectCmd(423, "STAT %d", tc.low-1)
			c.ExpectCmd(205, "QUIT")
		})
	}
}

// TestReaderWindowWideGroup (D-615): XNUMBERING window in a group whose index holds more numbers
// than the window, 500000001.
// Setup: an empty index of 2^29 slots for e2e.test (a sparse file of 17 GB, of which a few blocks
// are written) and the articles 4499999999, 4500000000 and 5000000000. GROUP shows the last
// 500000001 numbers as 500000000 to 1000000000, so the first article is below the window.
// Input: GROUP, STAT without a number, STAT of the low and the high mark and of numbers below the
// window, LAST, LISTGROUP and the overview commands with ranges around both marks.
// Expected: the numbers that GROUP shows stand for the articles 4500000000 and 5000000000 in every
// command; the first article cannot be reached.
// **Fails** without the fix: each number of the client stands for the article below: the high mark
// is a 423 and the low mark gives the first article.
func TestReaderWindowWideGroup(t *testing.T) {
	if strconv.IntSize == 32 {
		t.Skip("the index does not fit into the address space")
	}
	const low, high int64 = 500000000, 1000000000 // of GROUP
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.test"))
	if len(f) != 2 {
		t.Fatalf("dgrpctl listgrouphashfile e2e.test: %q", f)
	}
	index := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), f[0])
	if err := os.MkdirAll(filepath.Dir(index), 0o755); err != nil {
		t.Fatal(err)
	}
	head := overHeadMax("e2e.test", 1<<29)
	writeOver(t, index, head)
	if err := os.Truncate(index, int64(len(head))+32<<29); err != nil {
		t.Skipf("no sparse file of 17 GB here: %v", err)
	}
	restartReader(t, s)
	var ids []string
	for _, no := range []int64{4499999999, 4500000000, 5000000000} {
		s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(no-1, 10))
		if ids == nil {
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(no, 10))
		}
		ids = append(ids, msgID(t))
		feedReader(t, s, st, "e2e.test", newArticle(ids[len(ids)-1], "e2e.test", "wide", "body"))
		largeGroupHigh(t, s, no)
	}

	c := client.DialWith(t, s.Addr, largeWait)
	c.BlockTime = largeWait
	defer c.Close()
	c.ExpectCmd(203, "XNUMBERING window")
	if _, line := c.Cmd("GROUP e2e.test"); line != "211 500000001 500000000 1000000000 e2e.test" {
		t.Fatalf("GROUP e2e.test: %q", line)
	}
	stat := func(cmd string, no int64, id string) {
		t.Helper()
		if _, line := c.Cmd("%s", cmd); !strings.HasPrefix(line, fmt.Sprintf("223 %d %s ", no, id)) {
			t.Errorf("%s: %q, want 223 %d %s", cmd, line, no, id)
		}
	}
	stat("STAT", low, ids[1])
	if code, line := c.Cmd("LAST"); code != 422 {
		t.Errorf("LAST on the low mark: %q, want 422", line)
	}
	stat("STAT 500000000", low, ids[1])
	stat("STAT 1000000000", high, ids[2])
	for _, no := range []int64{1, low - 1} {
		if code, line := c.Cmd("STAT %d", no); code != 423 {
			t.Errorf("STAT %d: %q, want 423", no, line)
		}
	}
	checkWindowLists(t, c, ids, []windowList{
		{"1-500000000", low, []int{1}},
		{"499999999-500000001", low, []int{1}},
		{"999999999-1000000000", high, []int{2}},
		{"1000000000-", high, []int{2}},
		{"499999999", 0, nil},
	}, "")
	for ran, want := range map[string]string{"499999999-500000001": "500000000", "999999999-": "1000000000"} {
		c.ExpectCmd(211, "LISTGROUP e2e.test %s", ran)
		if got := c.ReadDotLines(); len(got) != 1 || got[0] != want {
			t.Errorf("LISTGROUP e2e.test %s: %q, want %s", ran, got, want)
		}
	}
	c.ExpectCmd(203, "XNUMBERING rfc977")
	c.ExpectCmd(211, "GROUP e2e.test")
	stat("STAT", 4499999999, ids[0])
	c.ExpectCmd(203, "XNUMBERING window")
	for _, cmd := range []string{"STAT", "NEXT", "LAST", "OVER"} {
		if code, line := c.Cmd("%s", cmd); code != 420 {
			t.Errorf("%s after the switch from the first article: %q, want 420", cmd, line)
		}
	}
	stat("STAT 500000000", low, ids[1])
	c.ExpectCmd(205, "QUIT")
}

// TestReaderNumberingSwitch (D-615): XNUMBERING with a current article that has no number of its
// own in the new mode.
// Setup: three articles from 2147483649 on. With rfc3977 the client sees each as 2147483647, and
// that number is the first one.
// Input: STAT of an article with rfc977, XNUMBERING with each mode, STAT without a number and
// STAT of the number in its answer.
// Expected: both answers name that article; with rfc3977 the second and the third are not the
// current article any more (420).
// **Fails** without the fix: with rfc3977 the first answer names the second or third article, and
// the second answer the first one.
func TestReaderNumberingSwitch(t *testing.T) {
	const first = 2147483649
	ls := newLargeSite(t, first, 3, "")
	c := ls.conn(t)
	defer c.Close()
	for _, m := range []struct {
		mode  string
		shift int64
	}{{"rfc977", 0}, {"window", 1000000000}, {"rfc3977", 2}} {
		for i, id := range ls.ids {
			c.ExpectCmd(203, "XNUMBERING rfc977")
			c.ExpectCmd(223, "STAT %d", ls.no(i))
			c.ExpectCmd(203, "XNUMBERING %s", m.mode)
			want := fmt.Sprintf("223 %d %s ", ls.no(i)-m.shift, id)
			cmds := []string{"STAT", fmt.Sprintf("STAT %d", ls.no(i)-m.shift)}
			if m.mode == "rfc3977" && i > 0 {
				want, cmds = "420 ", cmds[:1]
			}
			for _, cmd := range cmds {
				if _, line := c.Cmd("%s", cmd); !strings.HasPrefix(line, want) {
					t.Errorf("%s with XNUMBERING %s on article %d: %q, want %q", cmd, m.mode, ls.no(i), line, want)
				}
			}
		}
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderListHeadersForms (D-616): LIST HEADERS without an argument, with MSGID and with RANGE.
// Expected (RFC 3977 8.6.2): ":" for any header in all three; :bytes and :lines after it for RANGE
// only, as HDR answers them by Message-ID for an article of the selected group alone. HDR takes
// each of the listed names in that form.
// **Fails** without the fix: RANGE does not list the two, MSGID lists nothing.
func TestReaderListHeadersForms(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "list headers", "body"))
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"LIST HEADERS", []string{":"}},
		{"LIST HEADERS MSGID", []string{":"}},
		{"LIST HEADERS RANGE", []string{":", ":bytes", ":lines"}},
	} {
		c.ExpectCmd(215, "%s", tc.cmd)
		if got := c.ReadDotLines(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.cmd, got, tc.want)
		}
	}
	// no group is selected: the forms that LIST HEADERS MSGID names, and one that it does not
	c.ExpectCmd(225, "HDR Subject %s", id)
	if got := c.ReadDotLines(); len(got) != 1 || got[0] != "0 list headers" {
		t.Errorf("HDR Subject %s: %q", id, got)
	}
	c.ExpectCmd(503, "HDR :bytes %s", id)
	waitGroupCount(t, c, "1")
	for _, name := range []string{":bytes", ":lines"} {
		c.ExpectCmd(225, "HDR %s 1", name)
		if got := c.ReadDotLines(); len(got) != 1 || !strings.HasPrefix(got[0], "1 ") || !IsDigits(got[0][2:]) {
			t.Errorf("HDR %s 1: %q, want a number", name, got)
		}
	}
}

// TestReaderHdrTab (D-626): an article whose Subject has a TAB between two words and one at a fold.
// Input: HDR and XHDR by number and by Message-ID, with the group selected (the header comes from
// the overview) and without a group (from the spool server); OVER and XOVER by number.
// Expected: HDR gives a space for the TAB (RFC 3977 8.5.2) as OVER does, XHDR the TAB as before.
// **Fails** without the fix: HDR gives the TAB, in all three.
func TestReaderHdrTab(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "one\ttwo\r\n\tthree", "body"))
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	check := func(code int, cmd, want string) {
		t.Helper()
		c.ExpectCmd(code, "%s", cmd)
		if got := c.ReadDotLines(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q, want %q", cmd, got, want)
		}
	}
	check(225, "HDR Subject "+id, "0 one two three")
	check(221, "XHDR Subject "+id, id+" one\ttwo three")
	waitGroupCount(t, c, "1")
	check(225, "HDR Subject "+id, "0 one two three")
	check(225, "HDR Subject 1", "1 one two three")
	check(221, "XHDR Subject 1", "1 one\ttwo three")
	for _, cmd := range []string{"OVER 1", "XOVER 1"} {
		c.ExpectCmd(224, "%s", cmd)
		if got := c.ReadDotLines(); len(got) != 1 || !strings.HasPrefix(got[0], "1\tone two three\t") {
			t.Errorf("%s: %q, want the Subject \"one two three\"", cmd, got)
		}
	}
}

// TestReaderFullGroupLowMark (D-635): a group with two articles more than its index has slots (8):
// the last two have overwritten the first two.
// Setup: the articles from 1 on, and from 2147483649 on; the same again with NE advanced by one
// to leave a number without a record, so the third article stays in that slot; and once more
// with the third article cancelled before the gap.
// Input: GROUP, LISTGROUP, OVER 1- and STAT without a number, of the low mark and of the number
// below it; STAT of the low mark with XNUMBERING window; in the groups above 2147483647 OVER 1- with
// XNUMBERING rfc3977 too, where the low mark is the only article that the client can read. Then
// OVER, HDR and XOVER below the low mark, and up to it and without a range once one more article
// has come, which takes the slot of the current one, or with only the gap that of the one after it.
// Expected: the articles that are there, and the low mark is the first of them. doverstore-export
// writes the same one (wantExportedLow). OVER and HDR answer 423, or 420 without a range, where no
// article is left, XOVER an empty list (D-669). An article that is still in its slot is listed.
// **Fails** without the fix: without the gap GROUP counts from the second article on,
// and STAT and OVER of that number find nothing. Without the one of D-669 OVER and HDR give an empty
// list too.
func TestReaderFullGroupLowMark(t *testing.T) {
	const slots, n = 8, 10
	for _, tc := range []struct {
		first     int64
		gap       int
		cancelled int
	}{{1, 0, 0}, {1, 1, 0}, {1, 1, 1}, {2147483649, 0, 0}, {2147483649, 1, 0}, {2147483649, 1, 1}} {
		first, gap, low := tc.first, tc.gap, n-slots+tc.cancelled
		t.Run(fmt.Sprintf("%d_gap_%d_cancelled_%d", first, gap, tc.cancelled), func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": fmt.Sprintf("*:x30:a%d\n", slots)}})
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(first-1, 10))
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(first, 10))
			ls := &largeSite{s: s, first: first}
			var arts [][]string
			var numbers []string
			for i := range n {
				ls.ids = append(ls.ids, msgID(t))
				arts = append(arts, newArticle(ls.ids[i], "e2e.test", subjectOf(i), "body"))
				if i >= low {
					numbers = append(numbers, strconv.FormatInt(ls.no(i), 10))
				}
			}
			feedReader(t, s, st, "e2e.test", arts...)
			if tc.cancelled > 0 {
				if out, err := runWith(t, s, ls.ids[n-slots]+"\n", nil, "dgrpctl", "masscancel", "e2e.test"); err != nil || !strings.Contains(out, ">> cancelled e2e.test:") {
					t.Fatalf("cancel of the third article: %v\n%s", err, out)
				}
			}
			if gap > 0 {
				s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "+1")
			}
			largeGroupHigh(t, s, ls.no(n-1+gap))

			c := ls.conn(t)
			defer c.Close()
			group := fmt.Sprintf("211 %d %d %d e2e.test", n+gap-low, ls.no(low), ls.no(n-1+gap))
			if _, line := c.Cmd("GROUP e2e.test"); line != group {
				t.Errorf("GROUP e2e.test: %q, want %q", line, group)
			}
			if code, line := c.Cmd("STAT"); code != 223 {
				t.Errorf("STAT after GROUP: %q, want 223", line)
			}
			ls.wantStat(t, c, fmt.Sprintf("STAT %s", numbers[0]), low)
			c.ExpectCmd(423, "STAT %d", ls.no(low-1))
			if _, line := c.Cmd("LISTGROUP e2e.test"); line != group+" list follows" {
				t.Errorf("LISTGROUP e2e.test: %q, want %q", line, group+" list follows")
			}
			if got := c.ReadDotLines(); !slices.Equal(got, numbers) {
				t.Errorf("LISTGROUP e2e.test: %q, want %q", got, numbers)
			}
			c.ExpectCmd(224, "OVER 1-")
			ls.wantOver(t, "OVER 1-", c.ReadDotLines(), []int{2, 3, 4, 5, 6, 7, 8, 9}[tc.cancelled:]...)
			c.ExpectCmd(203, "XNUMBERING window")
			no := ls.no(low)
			if first > 1 {
				no -= 1000000000 // the shift of the window
			}
			for _, cmd := range []string{fmt.Sprintf("STAT %d", no), "STAT"} {
				if _, line := c.Cmd("%s", cmd); !strings.HasPrefix(line, fmt.Sprintf("223 %d %s ", no, ls.ids[low])) {
					t.Errorf("%s with XNUMBERING window: %q, want 223 %d %s", cmd, line, no, ls.ids[low])
				}
			}
			if first > 1 {
				c.ExpectCmd(203, "XNUMBERING rfc3977")
				want := []string{"2147483647 " + ls.ids[low]}
				if code, got := overviewList(t, c, "OVER 1-"); code != 224 || !slices.Equal(got, want) {
					t.Errorf("OVER 1- with XNUMBERING rfc3977: %d with %q, want %q", code, got, want)
				}
			}
			wantExportedLow(t, s, ls.no(low))
			none := func(strict int, ran string) {
				t.Helper()
				for cmd, want := range map[string]int{"OVER": strict, "HDR Message-ID": strict, "XOVER": 224} {
					if code, got := overviewList(t, c, strings.TrimSpace(cmd+" "+ran)); code != want || len(got) != 0 {
						t.Errorf("%s %s: %d with %q, want %d and no article", cmd, ran, code, got, want)
					}
				}
			}
			c.ExpectCmd(203, "XNUMBERING rfc977")
			none(423, fmt.Sprintf("1-%d", ls.no(low-1)))
			c.ExpectCmd(211, "GROUP e2e.test")
			feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", subjectOf(n), "body"))
			largeGroupHigh(t, s, ls.no(n+gap))
			upto := fmt.Sprintf("1-%d", ls.no(low))
			if tc.cancelled == gap {
				none(423, upto)
				none(420, "")
			} else {
				for _, cmd := range []string{"OVER " + upto, "OVER"} {
					c.ExpectCmd(224, "%s", cmd)
					ls.wantOver(t, cmd, c.ReadDotLines(), low)
				}
			}
			c.ExpectCmd(205, "QUIT")
			sameFromSnapshot(t, s)
		})
	}
}

// wantExportedLow checks the low mark of e2e.test in the output of doverstore-export. An ordinary
// build does not have that program, so this is for the opt-in run with DIABLO_OVERVIEW_TOOL only.
func wantExportedLow(t *testing.T, s *Site, want int64) {
	t.Helper()
	if os.Getenv("DIABLO_OVERVIEW_TOOL") == "" {
		return
	}
	out := s.Run(t, "doverstore-export", filepath.Join(s.Dir, "dactive.kp"), filepath.Join(s.Dir, "spool", "group"),
		filepath.Join(s.Dir, "dexpire.ctl"), "crc", "crc", strconv.FormatInt(time.Now().Unix(), 10))
	for line := range strings.Lines(out) { // G, group, NB, NE, low mark, iteration
		if f := strings.Split(line, "\t"); len(f) == 6 && f[0] == "G" && f[1] == "e2e.test" {
			if f[4] != strconv.FormatInt(want, 10) {
				t.Errorf("the low mark of doverstore-export: %s, want %d as in GROUP", f[4], want)
			}
			return
		}
	}
	t.Errorf("no e2e.test in the output of doverstore-export: %.200q", out)
}

// TestReaderFullGroupLongRange asks a full group for 10000 numbers and for 10001 below its low mark,
// none of which has an article: dreaderd looks for one before the reply only up to 10000 numbers, in
// every build (D-684). The SQLite reader answers the same, except for a list that ends at the low mark of
// GROUP and has no article: it cannot tell why, and answers 423 or 420 each time, as the native reader does
// when that number shares its slot with the newest one. So it does in a group that is not full, too.
func TestReaderFullGroupLongRange(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "*:x30:a512\n"}})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=10999")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "the only one", "body"))
	largeGroupHigh(t, s, 11000)
	wantEmptyReplies(t, s, []emptyReply{
		{"OVER 1-10000", 423, 423}, {"HDR Message-ID 1-10000", 423, 423}, {"XOVER 1-10000", 224, 224},
		{"OVER 1-10001", 224, 224}, {"HDR Message-ID 1-10001", 225, 225}, {"XOVER 1-10001", 224, 224},
		{"OVER 2-10001", 423, 423}, {"HDR Message-ID 2-10001", 423, 423}, {"OVER 10488", 423, 423},
		{"OVER 10489", 224, 423}, {"HDR Message-ID 10489", 225, 423}, {"OVER", 224, 420}, {"OVER 10489-10490", 224, 224},
		{"OVER 10488-10489", 224, 423}, {"HDR Message-ID 10488-10489", 225, 423},
	})

	st, spool = spoolStore(t)
	s = NewReaderSite(t, ReaderOptions{Spool: spool})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=4")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "not full", "body"))
	largeGroupHigh(t, s, 5)
	wantEmptyReplies(t, s, []emptyReply{
		{"OVER 1", 224, 423}, {"HDR Message-ID 1", 225, 423}, {"OVER", 224, 420}, {"OVER 1-4", 224, 224}, {"OVER 2", 224, 224},
	})
}

type emptyReply struct {
	cmd            string
	native, sqlite int
}

// wantEmptyReplies wants these codes and no article after GROUP, from the native reader and, in the
// opt-in run, from the SQLite reader.
func wantEmptyReplies(t *testing.T, s *Site, replies []emptyReply) {
	t.Helper()
	check := func(sqlite bool) {
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(211, "GROUP e2e.test")
		for _, r := range replies {
			want := r.native
			if sqlite {
				want = r.sqlite
			}
			if code, got := overviewList(t, c, r.cmd); code != want || len(got) != 0 {
				t.Errorf("%s: %d with %q, want %d and no article (SQLite: %v)", r.cmd, code, got, want, sqlite)
			}
		}
	}
	check(false)
	if os.Getenv("E2E_SQLITE_READER") == "1" {
		s.Proc.Stop()
		useSnapshot(t, s)
		startReader(t, s, s.Addr)
		check(true)
	}
}

// TestReaderFullGroupLowMarkRecord (D-635, D-669): the newest number of a full group has no article,
// and the record in its slot, which carries the number of the low mark, is no article to list: one
// without a header (readerxover trackonly), with the low mark 1 and 2147483649; that of the article 1
// where the low mark is 2147483649, a number never given (newStaleSite); or that of an article older
// than the group shows (l1 in dexpire.ctl).
// Input: GROUP, and doverstore-export on the same files (wantExportedLow); then XOVER, OVER and HDR of
// the low mark and without a number.
// Expected: GROUP and the export keep that number as the low mark: both look at the number in the
// record alone. XOVER lists nothing, and OVER and HDR answer 423, or 420 without a number. A build
// with USE_OVER_MADVISE lists the old article, then all three have it.
// GROUP passes on da8a12b2 too; OVER and HDR **fail** without the fix of D-669: an empty list.
func TestReaderFullGroupLowMarkRecord(t *testing.T) {
	one := func(t *testing.T, no int64, o ReaderOptions) *Site {
		st, spool := spoolStore(t)
		o.Spool = spool
		s := NewReaderSite(t, o)
		s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", fmt.Sprintf("=%d", no-1))
		s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", fmt.Sprintf("=%d", no))
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "one article", "body"))
		largeGroupHigh(t, s, no)
		return s
	}
	trackonly := func(t *testing.T, low int64) *Site {
		return one(t, low, ReaderOptions{Config: trackonlyConfig(t)})
	}
	for _, tc := range []struct {
		name string
		low  int64
		site func(t *testing.T, low int64) *Site
	}{
		{"trackonly", 1, trackonly},
		{"trackonly above 2147483647", staleS, trackonly},
		{"trackonly above NB", 2, trackonly},
		{"stale", staleS, func(t *testing.T, _ int64) *Site {
			s, _, _, _ := newStaleSite(t, staleOpts{})
			return s
		}},
		{"old", 1, func(t *testing.T, low int64) *Site {
			s := one(t, low, ReaderOptions{Files: map[string]string{"dexpire.ctl": "*:x30:l1\n"}})
			s.Proc.Stop()
			hfxAge(t, overIndexPath(t, s, "e2e.test"), []int{1}, time.Now().Add(-48*time.Hour))
			restartReader(t, s)
			return s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.site(t, tc.low)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", fmt.Sprintf("=%d", tc.low+512)) // 512 slots
			nb := tc.low
			if tc.name == "trackonly above NB" {
				nb = 1
			}
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", fmt.Sprintf("=%d", nb))
			if got, want := groupLine(t, s), fmt.Sprintf("211 513 %d %d e2e.test", tc.low, tc.low+512); got != want {
				t.Errorf("GROUP e2e.test: %q, want %q", got, want)
			}
			wantExportedLow(t, s, tc.low)

			c := s.Reader(t)
			defer c.Close()
			c.ExpectCmd(203, "XNUMBERING rfc977")
			c.ExpectCmd(211, "GROUP e2e.test")
			for _, q := range []struct {
				ran  string
				none int
			}{{fmt.Sprintf(" %d", tc.low), 423}, {"", 420}} {
				code, want := overviewList(t, c, "XOVER"+q.ran)
				if code != 224 || len(want) != 0 && tc.name != "old" {
					t.Errorf("XOVER%s: %d with %q, want 224 and no article", q.ran, code, want)
				}
				for _, cmd := range []string{"OVER", "HDR Message-ID"} {
					code, got := overviewList(t, c, cmd+q.ran)
					if !slices.Equal(got, want) || (code == q.none) != (len(want) == 0) {
						t.Errorf("%s%s: %d with %q, want %q as XOVER, %d when that is nothing", cmd, q.ran, code, got, want, q.none)
					}
				}
			}
			c.ExpectCmd(205, "QUIT")
			sameFromSnapshot(t, s, fmt.Sprintf("OVER %d", tc.low), fmt.Sprintf("HDR Message-ID %d", tc.low), "OVER", "HDR Message-ID")
		})
	}
}
