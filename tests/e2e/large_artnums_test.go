package e2e

// D-344: article numbers above RFC 3977 section 6's 2,147,483,647, up to 2^63-1 (artno_t is
// long long). The overview record keeps 31 bits of the number by design; the reader keeps the
// whole number in the active file (NB, NE) and in its ranges.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// largeWait bounds each list of the large-number tests: a range that never ends (the base
// revision at 2^63-1) fails the command after this instead of after the suite's hang guard.
const largeWait = 10 * time.Second

// largeSite is a reader site whose group e2e.test starts at first: NE is set to first-1 and NB
// to first with dgrpctl adjust, then the articles ids[i] are fed and get the numbers first+i.
type largeSite struct {
	s     *Site
	first int64
	ids   []string
	group string // "" = e2e.test
}

// grp is the site's group.
func (ls *largeSite) grp() string {
	if ls.group == "" {
		return "e2e.test"
	}
	return ls.group
}

// newLargeSite makes the site with n articles numbered from first ("subject <i>" and
// "body <i>"); access is the dreader.access ("" = the default).
func newLargeSite(t *testing.T, first int64, n int, access string) *largeSite {
	t.Helper()
	return newLargeSiteNB(t, first, first, n, access)
}

// newLargeSiteNB is newLargeSite with NB set to nb (at most first): the numbers nb..first-1
// are holes.
func newLargeSiteNB(t *testing.T, nb, first int64, n int, access string) *largeSite {
	t.Helper()
	st, spool := spoolStore(t)
	ls := &largeSite{first: first, s: NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})}
	ls.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(first-1, 10))
	ls.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(nb, 10))
	var arts [][]string
	for i := 0; i < n; i++ {
		id := msgID(t)
		ls.ids = append(ls.ids, id)
		arts = append(arts, newArticle(id, "e2e.test", fmt.Sprintf("subject %d", i), fmt.Sprintf("body %d", i)))
	}
	feedReader(t, ls.s, st, "e2e.test", arts...)
	want := fmt.Sprintf("211 %d %d %d e2e.test", ls.no(n-1)-nb+1, nb, ls.no(n-1))
	c := ls.s.Reader(t)
	testkit.WaitFor(t, 10*time.Second, want, func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		return line == want
	})
	c.ExpectCmd(205, "QUIT")
	return ls
}

// no is the number of article i.
func (ls *largeSite) no(i int) int64 { return ls.first + int64(i) }

// conn opens a reader connection with e2e.test selected, whose blocking steps and dot blocks
// end after largeWait.
func (ls *largeSite) conn(t *testing.T) *client.Conn {
	t.Helper()
	c := client.DialWith(t, ls.s.Addr, largeWait)
	c.BlockTime = largeWait
	c.ExpectCmd(211, "GROUP %s", ls.grp())
	return c
}

// list sends cmd on a new connection and returns its dot block, or fails the test (Errorf)
// when the status is not code or the block does not end within largeWait.
func (ls *largeSite) list(t *testing.T, code int, cmd string) []string {
	t.Helper()
	c := ls.conn(t)
	defer c.Close()
	got, line, err := c.TryCmd("%s", cmd)
	if err != nil || got != code {
		t.Errorf("%s: %q (%v), want %d", cmd, line, err, code)
		return nil
	}
	lines, err := c.TryReadDotLines()
	if err != nil {
		t.Errorf("%s: no final \".\" within %v: %v (lines so far: %q)", cmd, largeWait, err, lines)
		return nil
	}
	c.ExpectCmd(205, "QUIT")
	return lines
}

// wantOver checks OVER or XOVER lines: one per article index in want, in order, with the
// article's number as first field and its Message-ID.
func (ls *largeSite) wantOver(t *testing.T, cmd string, got []string, want ...int) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d lines %q, want %d", cmd, len(got), got, len(want))
		return
	}
	for k, i := range want {
		f := strings.Split(got[k], "\t")
		if len(f) < 5 || f[0] != strconv.FormatInt(ls.no(i), 10) || f[4] != ls.ids[i] {
			t.Errorf("%s: line %d %q, want article %d with %s", cmd, k, got[k], ls.no(i), ls.ids[i])
		}
	}
}

// wantHdr checks HDR, XHDR or XPAT lines "<number> <value>" for the article indexes in want;
// value gives the expected value of article i.
func (ls *largeSite) wantHdr(t *testing.T, cmd string, got []string, value func(i int) string, want ...int) {
	t.Helper()
	var w []string
	for _, i := range want {
		w = append(w, fmt.Sprintf("%d %s", ls.no(i), value(i)))
	}
	if strings.Join(got, "\n") != strings.Join(w, "\n") {
		t.Errorf("%s: %q, want %q", cmd, got, w)
	}
}

// wantNumbers checks LISTGROUP lines: the numbers of the article indexes in want.
func (ls *largeSite) wantNumbers(t *testing.T, cmd string, got []string, want ...int) {
	t.Helper()
	var w []string
	for _, i := range want {
		w = append(w, strconv.FormatInt(ls.no(i), 10))
	}
	if strings.Join(got, " ") != strings.Join(w, " ") {
		t.Errorf("%s: %q, want %q", cmd, got, w)
	}
}

func subjectOf(i int) string { return fmt.Sprintf("subject %d", i) }

// wantStat sends cmd (STAT, NEXT or LAST) and checks "223 <number of article i> <id>".
func (ls *largeSite) wantStat(t *testing.T, c *client.Conn, cmd string, i int) {
	t.Helper()
	line := c.ExpectCmd(223, "%s", cmd)
	if f := strings.Fields(line); len(f) < 3 || f[1] != strconv.FormatInt(ls.no(i), 10) || f[2] != ls.ids[i] {
		t.Errorf("%s: %q, want 223 %d %s", cmd, line, ls.no(i), ls.ids[i])
	}
}

// TestReaderLargeArtnums: a group whose four articles are numbered across 2^31 (the RFC 3977
// limit + 1, also a data file boundary), across 2^32 and across 2^53: GROUP, LISTGROUP of the
// group and of a range, OVER and XOVER of ranges inside one data file and across the
// boundary, HDR, XHDR, XPAT, STAT, HEAD, BODY and ARTICLE by number, NEXT and LAST, and
// NEWNEWS give every article under its own number.
func TestReaderLargeArtnums(t *testing.T) {
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	for _, top := range []int64{1 << 31, 1 << 32, 1 << 53} {
		t.Run(strconv.FormatInt(top, 10), func(t *testing.T) {
			ls := newLargeSite(t, top-2, 4, access)
			a, d := ls.no(0), ls.no(3)

			ls.wantNumbers(t, "LISTGROUP", ls.list(t, 211, "LISTGROUP e2e.test"), 0, 1, 2, 3)
			ls.wantNumbers(t, "LISTGROUP 2-3", ls.list(t, 211, fmt.Sprintf("LISTGROUP e2e.test %d-%d", ls.no(1), ls.no(2))), 1, 2)
			ls.wantNumbers(t, "LISTGROUP 3-", ls.list(t, 211, fmt.Sprintf("LISTGROUP e2e.test %d-", ls.no(2))), 2, 3)

			cmd := fmt.Sprintf("OVER %d-%d", a, d)
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0, 1, 2, 3)
			cmd = fmt.Sprintf("OVER %d-%d", a, ls.no(1)) // below the boundary only
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0, 1)
			cmd = fmt.Sprintf("XOVER %d-", ls.no(2)) // above it only, open end
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 2, 3)
			cmd = fmt.Sprintf("OVER %d", ls.no(1))
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 1)

			cmd = fmt.Sprintf("HDR Subject %d-%d", a, d)
			ls.wantHdr(t, cmd, ls.list(t, 225, cmd), subjectOf, 0, 1, 2, 3)
			cmd = fmt.Sprintf("XHDR Message-ID %d-%d", ls.no(1), ls.no(2))
			ls.wantHdr(t, cmd, ls.list(t, 221, cmd), func(i int) string { return ls.ids[i] }, 1, 2)
			cmd = fmt.Sprintf("XPAT Subject %d- *ject?2", a)
			ls.wantHdr(t, cmd, ls.list(t, 221, cmd), subjectOf, 2)

			c := ls.conn(t)
			ls.wantStat(t, c, fmt.Sprintf("STAT %d", ls.no(2)), 2)
			ls.wantStat(t, c, "LAST", 1)
			ls.wantStat(t, c, "NEXT", 2)
			ls.wantStat(t, c, "NEXT", 3)
			c.ExpectCmd(421, "NEXT")
			c.ExpectCmd(221, "HEAD %d", ls.no(1))
			if h := c.ReadDotLines(); headerValue(h, "Message-ID") != ls.ids[1] {
				t.Errorf("HEAD %d: %q, want %s", ls.no(1), h, ls.ids[1])
			}
			c.ExpectCmd(222, "BODY %d", ls.no(3))
			if b := c.ReadDotLines(); len(b) != 1 || b[0] != "body 3" {
				t.Errorf("BODY %d: %q, want [body 3]", ls.no(3), b)
			}
			c.ExpectCmd(220, "ARTICLE %d", ls.no(2))
			if art := c.ReadDotLines(); !containsLine(art, "Message-ID: "+ls.ids[2]) || !containsLine(art, "body 2") {
				t.Errorf("ARTICLE %d: %q, want %s", ls.no(2), art, ls.ids[2])
			}
			c.ExpectCmd(423, "STAT %d", d+1)
			c.ExpectCmd(205, "QUIT")

			got := ls.list(t, 230, "NEWNEWS e2e.test 000101 000000 GMT")
			if strings.Join(got, " ") != strings.Join(ls.ids, " ") {
				t.Errorf("NEWNEWS: %q, want %q", got, ls.ids)
			}
		})
	}
}

// D-444: in rfc3977 mode the last number stands for at most one article.
// Even when that slot is empty, no higher article can take its place.
func TestReaderListgroupLimit(t *testing.T) {
	const limit = 2147483647
	for _, tc := range []struct {
		name      string
		nb, first int64
		low       int64 // first number in the client's view
		want      []int // article indexes visible in that view
	}{
		{"across", limit - 1, limit - 1, limit - 1, []int{0, 1}},
		{"at", limit, limit, limit, []int{0}},
		{"above", limit + 2, limit + 2, limit, []int{0}},
		{"hole", limit, limit + 1, limit, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ls := newLargeSiteNB(t, tc.nb, tc.first, 3, "")
			check := func(t *testing.T) {
				c := ls.conn(t)
				defer c.Close()
				c.ExpectCmd(203, "XNUMBERING rfc3977")
				view := &largeSite{first: tc.low, ids: ls.ids}
				list := func(cmd string, want ...int) {
					t.Helper()
					line := c.ExpectCmd(211, "%s", cmd)
					wantLine := fmt.Sprintf("211 %d %d %d e2e.test list follows", limit-tc.low+1, tc.low, limit)
					if line != wantLine {
						t.Errorf("%s: %q, want %q", cmd, line, wantLine)
					}
					view.wantNumbers(t, cmd, c.ReadDotLines(), want...)
				}
				list("LISTGROUP", tc.want...)
				list("LISTGROUP e2e.test", tc.want...)
				list("LISTGROUP e2e.test 1-", tc.want...)
				list("LISTGROUP e2e.test 1-2147483647", tc.want...)
				if tc.low < limit {
					list("LISTGROUP e2e.test 1-2147483646", 0)
				} else {
					list("LISTGROUP e2e.test 1-2147483646")
				}
				if len(tc.want) == 0 {
					list("LISTGROUP e2e.test 2147483647-")
					c.ExpectCmd(423, "STAT 2147483647")
				} else {
					last := tc.want[len(tc.want)-1]
					list("LISTGROUP e2e.test 2147483647-", last)
					list("LISTGROUP e2e.test 2147483647", last)
					view.wantStat(t, c, "STAT 2147483647", last)
					c.ExpectCmd(224, "OVER 1-")
					view.wantOver(t, "OVER 1-", c.ReadDotLines(), tc.want...)
				}
				c.ExpectCmd(203, "XNUMBERING rfc977")
				c.ExpectCmd(211, "LISTGROUP")
				ls.wantNumbers(t, "LISTGROUP rfc977", c.ReadDotLines(), 0, 1, 2)
				c.ExpectCmd(205, "QUIT")
			}
			t.Run("native", check)
			if os.Getenv("E2E_SQLITE_READER") == "1" {
				ls.s.Proc.Stop()
				useSnapshot(t, ls.s)
				startReader(t, ls.s, ls.s.Addr)
				t.Run("sqlite", check)
			}
		})
	}
}

// TestReaderLargeArtnumsTop: the articles 2^63-2 and 2^63-1, the last numbers of artno_t. Every
// list ends with its "." within largeWait. **Fails** on ad439cb5: OVER, XOVER, HDR, XHDR, XPAT
// and NEWNEWS sent their lines and no "." (the next number after 2^63-1 wrapped negative and the
// range went on), and LISTGROUP listed no number ("end + 1" wrapped).
func TestReaderLargeArtnumsTop(t *testing.T) {
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	ls := newLargeSite(t, math.MaxInt64-1, 2, access)
	a, b := ls.no(0), ls.no(1)

	// the commands that answer without a range loop first: each OVER that does not end
	// keeps a reader slot of the base revision busy
	c := ls.conn(t)
	ls.wantStat(t, c, fmt.Sprintf("STAT %d", a), 0)
	ls.wantStat(t, c, "NEXT", 1)
	c.ExpectCmd(421, "NEXT")
	ls.wantStat(t, c, "LAST", 0)
	c.ExpectCmd(422, "LAST")
	c.ExpectCmd(220, "ARTICLE %d", b)
	if art := c.ReadDotLines(); !containsLine(art, "Message-ID: "+ls.ids[1]) {
		t.Errorf("ARTICLE %d: %q, want %s", b, art, ls.ids[1])
	}
	c.ExpectCmd(205, "QUIT")

	ls.wantNumbers(t, "LISTGROUP", ls.list(t, 211, "LISTGROUP e2e.test"), 0, 1)
	ls.wantNumbers(t, "LISTGROUP n-", ls.list(t, 211, fmt.Sprintf("LISTGROUP e2e.test %d-", b)), 1)

	for _, r := range []struct {
		cmd  string
		want []int
	}{
		{fmt.Sprintf("OVER %d-%d", a, b), []int{0, 1}},
		{fmt.Sprintf("OVER %d", b), []int{1}},
		{fmt.Sprintf("XOVER %d-", a), []int{0, 1}},
	} {
		ls.wantOver(t, r.cmd, ls.list(t, 224, r.cmd), r.want...)
	}
	cmd := fmt.Sprintf("HDR Subject %d-", a)
	ls.wantHdr(t, cmd, ls.list(t, 225, cmd), subjectOf, 0, 1)
	cmd = fmt.Sprintf("XHDR Message-ID %d", b)
	ls.wantHdr(t, cmd, ls.list(t, 221, cmd), func(i int) string { return ls.ids[i] }, 1)
	cmd = fmt.Sprintf("XPAT Subject %d-%d *ject?0", a, b)
	ls.wantHdr(t, cmd, ls.list(t, 221, cmd), subjectOf, 0)
	if got := ls.list(t, 230, "NEWNEWS e2e.test 000101 000000 GMT"); strings.Join(got, " ") != strings.Join(ls.ids, " ") {
		t.Errorf("NEWNEWS: %q, want %q", got, ls.ids)
	}
}

// largeDataFds returns, per process, how many of its descriptors are open on path (read from
// /proc/<pid>/fd; processes of other users are skipped).
func largeDataFds(t *testing.T, path string) map[int]int {
	t.Helper()
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	n := map[int]int{}
	for _, fd := range fds {
		if l, err := os.Readlink(fd); err == nil && l == path {
			pid, _ := strconv.Atoi(strings.Split(fd, "/")[2])
			n[pid]++
		}
	}
	return n
}

// largeDataFile is the overview data file of the block of article number no in e2e.test (it
// lies next to the over file, whatever the readergrouphash layout).
func largeDataFile(t *testing.T, s *Site, no int64) string {
	t.Helper()
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.test"))
	if len(f) != 2 {
		t.Fatalf("dgrpctl listgrouphashfile e2e.test: %q", f)
	}
	over := filepath.Join(home, f[0])
	base := "." + strconv.FormatInt(no&^255, 10) + "." // OD_HARTS: 256 articles per data file
	ents, err := os.ReadDir(filepath.Dir(over))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if p := filepath.Join(filepath.Dir(over), e.Name()); p != over && strings.Contains(e.Name(), base) &&
			!strings.HasSuffix(e.Name(), ".gz") {
			return p
		}
	}
	t.Fatalf("no data file of block %d next to %s", no&^255, over)
	return ""
}

// TestReaderLargeArtnumsDataFileOnce (Linux, /proc): a reader process keeps one descriptor
// open on the overview data file of a block it reads again and again, also for a block above
// 2^31-1 (the RFC 3977 limit); the feed process, which wrote three articles there, too. For
// each control and large case six reads of single articles and ranges go through
// MakeOverHFile(). **Fails** on ad439cb5 for the blocks above 2^31-1: OverData.od_ArtBase was an
// int, the cached data file never matched its block, so every read opened the file again
// (and a .gz one was inflated again) and a process held up to readerthreads + 1 descriptors on
// it.
func TestReaderLargeArtnumsDataFileOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts descriptors in /proc/<pid>/fd (Linux)")
	}
	for _, first := range []int64{1000, 1 << 31, 1<<32 + 256, math.MaxInt64 - 255} {
		t.Run(strconv.FormatInt(first, 10), func(t *testing.T) {
			ls := newLargeSite(t, first, 3, "")
			data := largeDataFile(t, ls.s, first)
			var fds map[int]int
			for try := 0; try < 3; try++ { // dreaderd closes its data files every 30 s
				c := ls.conn(t)
				for _, cmd := range []string{
					fmt.Sprintf("OVER %d-%d", ls.no(0), ls.no(2)),
					fmt.Sprintf("OVER %d", ls.no(1)),
					fmt.Sprintf("OVER %d", ls.no(2)),
				} {
					c.ExpectCmd(224, "%s", cmd)
					if got := c.ReadDotLines(); len(got) == 0 {
						t.Fatalf("%s: no line", cmd)
					}
				}
				fds = largeDataFds(t, data)
				c.ExpectCmd(205, "QUIT")
				if len(fds) > 0 {
					break
				}
			}
			if len(fds) == 0 {
				t.Fatalf("no process has %s open after reading it", data)
			}
			for pid, n := range fds {
				if n > 1 {
					t.Errorf("process %d has %d descriptors open on %s, want 1", pid, n, filepath.Base(data))
				}
			}
		})
	}
}

// TestDgrpctlMasscancelLargeArtnum: "dgrpctl masscancel" cancels an article numbered above
// 2^31-1: 2^31 (whose overview record holds 0 in its 31 bits), 2^32+1 and 2^63-1. Afterwards
// the reader no longer lists or finds it. **Fails** on ad439cb5: the walk compared the 31-bit
// record with the whole number (oa_ArtNo == artEnd), found nothing and printed no cancel line.
func TestDgrpctlMasscancelLargeArtnum(t *testing.T) {
	for _, no := range []int64{1 << 31, 1<<32 + 1, math.MaxInt64} {
		t.Run(strconv.FormatInt(no, 10), func(t *testing.T) {
			ls := newLargeSite(t, no, 1, "")
			out, err := runWith(t, ls.s, ls.ids[0]+"\n", nil, "dgrpctl", "masscancel", "e2e.test")
			if want := fmt.Sprintf(">> cancelled e2e.test:%d\n", no); err != nil || !strings.Contains(out, want) {
				t.Errorf("dgrpctl masscancel (err %v): %q, want %q", err, out, want)
			}
			if got := ls.list(t, 224, fmt.Sprintf("XOVER %d", no)); len(got) != 0 {
				t.Errorf("XOVER %d after the cancel: %q, want nothing", no, got)
			}
			c := ls.conn(t)
			c.ExpectCmd(423, "STAT %d", no)
			c.ExpectCmd(205, "QUIT")
		})
	}
}

// TestFeederXrefNumberTop: the feeder numbers an article for its Xref: header (active on, no
// Xref slave) with NX + 1, up to 2^63-1; after that a group gets no number, as dreaderd gives
// none when it numbers itself (AssignArticleNo(), "local article numbering exhausted"). With
// NX of e2e.test at 2^63-2: the article to e2e.test and e2e.other gets "e2e.test:<2^63-1>
// e2e.other:2"; the next such article only "e2e.other:3"; an article to e2e.test alone no
// Xref: at all, and is still accepted. NX stays 2^63-1, and general.log says why. End to end,
// an xref slave reader (readerxrefslavehost) fed the three articles as the feeder stored them
// numbers them so: e2e.test ends at 2^63-1 with the first article (STAT), e2e.other at 3, and
// nothing goes below the reader's window. **Fails** on ad439cb5: NX + 1 overflowed and
// "e2e.test:0" went out (NX=0000000000); on a3f3aba8 "e2e.test:1", which the slave reader took
// as article 1 of e2e.test, 2^63-2 below its window, with NB set to 1.
func TestFeederXrefNumberTop(t *testing.T) {
	s := deepRevXrefSite(t, nil)
	p := s.Peer(t)
	const both = "e2e.test,e2e.other"
	id := msgID(t)
	if x, want := deepRevXref(t, p, id, newArticle(id, both, "xref top", "body")), PathHost+" e2e.test:1 e2e.other:1"; x != want {
		t.Fatalf("Xref of the first article: %q, want %q", x, want)
	}
	top := strconv.FormatInt(math.MaxInt64, 10)
	s.Run(t, "dgrpctl", "-s", "adjust", "e2e.test", "NX", "="+strconv.FormatInt(math.MaxInt64-1, 10))
	var ids []string
	var stored [][]string
	for _, a := range []struct{ groups, want string }{
		{both, PathHost + " e2e.test:" + top + " e2e.other:2"},
		{both, PathHost + " e2e.other:3"},
		{"e2e.test", ""},
	} {
		id := msgID(t)
		if x := deepRevXref(t, p, id, newArticle(id, a.groups, "xref top", "body")); x != a.want {
			t.Errorf("Xref of an article to %s: %q, want %q", a.groups, x, a.want)
		}
		p.ExpectCmd(220, "ARTICLE %s", id)
		ids, stored = append(ids, id), append(stored, p.ReadDotLines())
	}
	p.ExpectCmd(205, "QUIT")
	if rec := s.Run(t, "dkp", "-r", filepath.Join(s.Dir, "dactive.kp"), "e2e.test"); !strings.Contains(rec, "NX="+top) {
		t.Errorf("active record of e2e.test: %q, want NX=%s", rec, top)
	}
	if l := generalLog(s); strings.Count(l, "no number for e2e.test: article numbers exhausted") != 2 {
		t.Errorf("general.log: want two notes \"no number for e2e.test: article numbers exhausted\":\n%s", l)
	}

	_, spool := spoolStore(t)
	r := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerxrefslavehost": PathHost}})
	nb := strconv.FormatInt(math.MaxInt64-1, 10)
	r.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(math.MaxInt64-2, 10))
	r.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+nb)
	feedRaw(t, r, ids, stored, false)
	largeGroupHighIn(t, r, "e2e.other", 3)
	if rec := r.Run(t, "dkp", "-r", filepath.Join(r.Dir, "dactive.kp"), "e2e.test"); !strings.Contains(rec, "NB="+nb) ||
		!strings.Contains(rec, "NE="+top) {
		t.Errorf("active record of e2e.test on the slave reader: %q, want NB=%s and NE=%s", rec, nb, top)
	}
	c := r.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	if line := c.ExpectCmd(223, "STAT %s", top); !strings.Contains(line, ids[0]) {
		t.Errorf("STAT %s on the slave reader: %q, want %s", top, line, ids[0])
	}
	c.ExpectCmd(205, "QUIT")
}

// cheNewArt is the offset of che_NewArt in a cache.hits entry (after che_LastHi; see cheSize).
const cheNewArt = 48

// TestReaderLargeArtnumsScoreboard: with the cache scoreboard (cache=scoring) a read that misses
// the article cache weighs the group's new articles, che_NewArt + NE - che_LastHi, where
// che_LastHi keeps 32 bits of NE. A group with the articles 2^63-2 and 2^63-1: the first is
// read (its miss makes the group's entry), che_NewArt is set to 1000 in the shared file (as
// dexpirescoring leaves a count after NE moved), and the second is read. Both are served. Only
// a sanitizer build can tell the base revision apart: **fails** on a3f3aba8 under
// E2E_SANITIZE=undefined, a "signed integer overflow" report at dreaderd/cache.c
// (che_NewArt + NE in long long; NE came from the 32-bit ov_endNo before D-344). A normal
// build passes on both.
func TestReaderLargeArtnumsScoreboard(t *testing.T) {
	s, feed := scoringReaderSite(t, nil)
	path := filepath.Join(s.Dir, "cache.hits")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(math.MaxInt64-2, 10))
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(math.MaxInt64-1, 10))
	ids := []string{msgID(t), msgID(t)}
	feed("e2e.test", newArticle(ids[0], "e2e.test", "subject 0", "body 0"),
		newArticle(ids[1], "e2e.test", "subject 1", "body 1"))
	largeGroupHigh(t, s, math.MaxInt64)
	ls := &largeSite{s: s, first: math.MaxInt64 - 1, ids: ids}
	read := func(i int) {
		t.Helper()
		c := ls.conn(t)
		c.ExpectCmd(220, "ARTICLE %d", ls.no(i))
		if art := c.ReadDotLines(); !containsLine(art, "Message-ID: "+ids[i]) {
			t.Errorf("ARTICLE %d: %q, want %s", ls.no(i), art, ids[i])
		}
		c.ExpectCmd(205, "QUIT")
	}
	read(0)
	var es []cacheHitsEntry
	testkit.WaitFor(t, 10*time.Second, "a scoreboard entry", func() bool {
		es = cacheHitsEntries(t, path)
		return len(es) > 0
	})
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], 1000)
	if _, err := f.WriteAt(b[:], es[0].off+cheNewArt); err != nil {
		t.Fatal(err)
	}
	f.Close()
	read(1)
}

// TestReaderLargeArtnumsUnwrittenSlot: NB = NE = 2^31 (and 2^32), then one article is fed and
// gets NE + 1, so NB is a hole whose overview slot (0 of 512) was never written. The 31 bits
// of an empty record, 0, are those of 2^31 and 2^32 (OA_ARTNOEQ). LISTGROUP lists the one
// article, STAT and OVER of the hole find nothing, and the reader logs no "corrupt overview
// entry". **Fails** on ad439cb5: the empty record was taken for the article NB, its data was
// looked for at offset 0 of the block's data file, and LISTGROUP, XOVER and STAT each logged
// "corrupt overview entry for e2e.test:<NB>".
func TestReaderLargeArtnumsUnwrittenSlot(t *testing.T) {
	for _, nb := range []int64{1 << 31, 1 << 32} {
		t.Run(strconv.FormatInt(nb, 10), func(t *testing.T) {
			ls := newLargeSiteNB(t, nb, nb+1, 1, "")
			ls.wantNumbers(t, "LISTGROUP", ls.list(t, 211, "LISTGROUP e2e.test"), 0)
			if got := ls.list(t, 224, fmt.Sprintf("XOVER %d", nb)); len(got) != 0 {
				t.Errorf("XOVER %d: %q, want nothing", nb, got)
			}
			c := ls.conn(t)
			c.ExpectCmd(423, "STAT %d", nb)
			ls.wantStat(t, c, "NEXT", 0)
			c.ExpectCmd(205, "QUIT")
			for _, l := range strings.Split(generalLog(ls.s), "\n") {
				if strings.Contains(l, "corrupt overview entry") {
					t.Errorf("general.log: %s", l)
				}
			}
		})
	}
}

// capWriter keeps the first 4 KB written to it and counts the rest.
type capWriter struct {
	b bytes.Buffer
	n int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := 4096 - w.b.Len(); room > 0 {
		w.b.Write(p[:min(room, len(p))])
	}
	w.n += len(p)
	return len(p), nil
}

// TestDreadoverLargeArtnum: "dreadover e2e.test:<n>" prints the overview record of the article
// 2^31 (its 31 bits are 0) and of 2^63-1, and ends. **Fails** on ad439cb5: the record of 2^31
// was "(Article not found)" (oa_ArtNo <= 0), and for 2^63-1 the loop's artNo++ wrapped and
// dreadover went on over the negative numbers until it was killed.
func TestDreadoverLargeArtnum(t *testing.T) {
	for _, no := range []int64{1 << 31, math.MaxInt64} {
		t.Run(strconv.FormatInt(no, 10), func(t *testing.T) {
			ls := newLargeSite(t, no, 1, "")
			arg := fmt.Sprintf("e2e.test:%d", no)
			ctx, cancel := context.WithTimeout(context.Background(), largeWait)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(ls.s.Bin, "dreadover"), "-v", arg)
			cmd.Dir = ls.s.Dir
			cmd.Env = append(os.Environ(), ls.s.Env...)
			var w capWriter
			cmd.Stdout, cmd.Stderr = &w, &w
			cmd.WaitDelay = 3 * time.Second
			err := cmd.Run()
			out := w.b.String()
			if ctx.Err() != nil {
				t.Fatalf("dreadover %s did not end within %v (killed, %d bytes of output), first 4 KB:\n%s", arg, largeWait, w.n, out)
			}
			if err != nil || strings.Contains(out, "(Article not found)") || !strings.Contains(out, "dataFilePos=") ||
				!strings.Contains(out, ls.ids[0]) || strings.Count(out, "GROUPINFO:") != 1 {
				t.Errorf("dreadover -v %s (err %v): %q, want the one record with %s", arg, err, out, ls.ids[0])
			}
		})
	}
}

// reply sends cmd on a new connection and returns its status code and line (a dot block after
// it is not read: the connection is closed).
func (ls *largeSite) reply(t *testing.T, cmd string) (int, string) {
	t.Helper()
	c := ls.conn(t)
	defer c.Close()
	code, line, err := c.TryCmd("%s", cmd)
	if err != nil {
		t.Errorf("%s: %v", cmd, err)
	}
	return code, line
}

// TestReaderLargeArtnumsTooBig: an article number above 9223372036854775807 (2^63, and a
// 20-digit number) in STAT, HEAD, BODY, ARTICLE, OVER, XOVER, HDR, XHDR, XPAT and LISTGROUP is
// no number: 501 (RFC 3977 section 3.2.1), alone and as either end of a range. The numbers
// that fit still work, with leading zeroes too (a group whose articles are 2^63-2 and
// 2^63-1). **Fails** on eb042de1: strtoll() gave 9223372036854775807 for the number that does
// not fit (ERANGE not checked), so "STAT 9223372036854775808" answered "223
// 9223372036854775807 <id>" and the lists gave that article.
func TestReaderLargeArtnumsTooBig(t *testing.T) {
	ls := newLargeSite(t, math.MaxInt64-1, 2, "")
	const big, huge = "9223372036854775808", "99999999999999999999"
	for _, cmd := range []string{
		"STAT " + big, "STAT " + huge, "HEAD " + big, "BODY " + huge, "ARTICLE " + big,
		"OVER " + big, "OVER 9223372036854775806-" + big, "OVER " + big + "-", "OVER 1-" + huge,
		"XOVER " + big, "XOVER 9223372036854775806-" + huge, "XOVER " + huge + "-",
		"HDR Subject " + big, "HDR Subject 1-" + huge,
		"XHDR Subject " + huge, "XHDR Subject 9223372036854775806-" + big,
		"XPAT Subject " + big + " *", "XPAT Subject 1-" + huge + " *",
		"LISTGROUP e2e.test " + big, "LISTGROUP e2e.test 1-" + huge, "LISTGROUP e2e.test " + huge + "-",
	} {
		if code, line := ls.reply(t, cmd); code != 501 {
			t.Errorf("%s: %q, want 501", cmd, line)
		}
	}

	// the numbers that fit, also with leading zeroes, are unchanged
	c := ls.conn(t)
	ls.wantStat(t, c, "STAT 9223372036854775807", 1)
	ls.wantStat(t, c, "STAT 0009223372036854775806", 0)
	c.ExpectCmd(205, "QUIT")
	cmd := "OVER 09223372036854775806-009223372036854775807"
	ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0, 1)
	cmd = "XOVER 0009223372036854775807"
	ls.wantOver(t, cmd, ls.list(t, 224, cmd), 1)
	cmd = "HDR Subject 09223372036854775806-"
	ls.wantHdr(t, cmd, ls.list(t, 225, cmd), subjectOf, 0, 1)
	cmd = "LISTGROUP e2e.test 09223372036854775806-09223372036854775807"
	ls.wantNumbers(t, cmd, ls.list(t, 211, cmd), 0, 1)
}

// largeGroupHigh waits until GROUP e2e.test reports the high mark want (the feed is done) and
// returns GROUP's reply.
func largeGroupHigh(t *testing.T, s *Site, want int64) string {
	t.Helper()
	return largeGroupHighIn(t, s, "e2e.test", want)
}

// largeGroupHighIn is largeGroupHigh for group.
func largeGroupHighIn(t *testing.T, s *Site, group string, want int64) string {
	t.Helper()
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	var line string
	testkit.WaitFor(t, 10*time.Second, fmt.Sprintf("GROUP %s up to %d", group, want), func() bool {
		_, line = c.Cmd("GROUP %s", group)
		f := strings.Fields(line)
		return len(f) > 3 && f[3] == strconv.FormatInt(want, 10)
	})
	return line
}

// TestReaderLargeArtnumsTooBigNoGroup: a number above 9223372036854775807 is no number for
// every form of a command, also before a group is selected: OVER, XOVER, HDR, XHDR and XPAT of
// 9223372036854775808 (alone or as a range end) answer 501 on a connection with no group, and
// with requiregroupcmd STAT, HEAD, BODY and ARTICLE of it answer 501 too. A number that fits
// still gets 412 there (OVER 1; STAT 1 with requiregroupcmd), and so does a Message-ID with
// requiregroupcmd. **Fails** on 2a76ee9a: the group check came first, 412.
func TestReaderLargeArtnumsTooBigNoGroup(t *testing.T) {
	const big = "9223372036854775808"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: accessWith("requiregroupcmd yes")})
	c := client.DialWith(t, s.Addr, largeWait)
	for _, r := range []struct {
		code int
		cmd  string
	}{
		{501, "OVER " + big}, {501, "OVER 1-" + big}, {501, "XOVER " + big},
		{501, "HDR Subject " + big}, {501, "XHDR Subject 1-" + big}, {501, "XPAT Subject " + big + " *"},
		{501, "STAT " + big}, {501, "HEAD " + big}, {501, "BODY " + big}, {501, "ARTICLE " + big},
		{412, "OVER 1"}, {412, "XOVER 1-2"}, {412, "STAT 1"}, {412, "STAT " + msgID(t)},
	} {
		if code, line := c.Cmd("%s", r.cmd); code != r.code {
			t.Errorf("%s with no group: %q, want %d", r.cmd, line, r.code)
		}
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderLargeArtnumsAlias: an overview record keeps 31 bits of its number, so the record
// of the article N = 2^32+1 also matches M = N - 2^31 = 2^31+1 on the same slot (512 slots
// divide 2^31). The group has the article M+1 (it writes the data file of M's block) and,
// after NE was moved up to N-1, the article N; NB stays at M, so NB..NE spans 2^31 + 1
// numbers. A reader command by number reads only NB..NE, at most 2^31-1 below NE (no two
// numbers in it share a 31-bit record): STAT, HEAD, BODY and ARTICLE of M, of N+1 (above NE;
// its slot holds M+1's record) and of N - 2^32 answer 423; OVER and HDR of M 423; XOVER, XHDR
// and XPAT of M list nothing. M+1 = N - (2^31-1), a real article below the window GROUP
// reports, is still read (STAT, OVER, XOVER and HDR of M..M+1 give only M+1), and N works;
// general.log has no "corrupt overview entry". **Fails** on eb042de1: STAT M answered 223
// with M+1's Message-ID (N's record read from M's data file), OVER M and HDR M answered 224
// and 225, and XOVER, XHDR and XPAT of M listed it.
func TestReaderLargeArtnumsAlias(t *testing.T) {
	const m int64 = 1<<31 + 1 // not untyped: as a ...any argument that is an int, 32 bits on 386
	const n = m + 1<<31
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	// the same length for both, so N's record (its size) fits M+1's data too
	id := msgID(t)
	idA, idN := strings.Replace(id, "@", ".a@", 1), strings.Replace(id, "@", ".n@", 1)
	groupHigh := func(want int64) string { return largeGroupHigh(t, s, want) }
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(m, 10))
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(m, 10))
	feedReader(t, s, st, "e2e.test", newArticle(idA, "e2e.test", "subject 0", "body 0"))
	groupHigh(m + 1)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(n-1, 10))
	feedReader(t, s, st, "e2e.test", newArticle(idN, "e2e.test", "subject 1", "body 1"))
	line := groupHigh(n)
	if f := strings.Fields(line); len(f) < 4 || f[2] == strconv.FormatInt(m, 10) {
		t.Fatalf("GROUP e2e.test: %q, want a low mark above %d (NE - the slots)", line, m)
	}
	ls := &largeSite{s: s, first: n, ids: []string{idN}}

	for _, no := range []int64{m, n + 1, n - 1<<32} {
		for _, verb := range []string{"STAT", "HEAD", "BODY", "ARTICLE"} {
			if code, line := ls.reply(t, fmt.Sprintf("%s %d", verb, no)); code != 423 {
				t.Errorf("%s %d: %q, want 423", verb, no, line)
			}
		}
	}
	for _, cmd := range []string{fmt.Sprintf("OVER %d", m), fmt.Sprintf("HDR Subject %d", m)} {
		if code, line := ls.reply(t, cmd); code != 423 {
			t.Errorf("%s: %q, want 423", cmd, line)
		}
	}
	for _, r := range []struct {
		code int
		cmd  string
	}{
		{224, fmt.Sprintf("XOVER %d", m)},
		{221, fmt.Sprintf("XHDR Subject %d", m)},
		{221, fmt.Sprintf("XPAT Subject %d *", m)},
	} {
		if got := ls.list(t, r.code, r.cmd); len(got) != 0 {
			t.Errorf("%s: %q, want nothing", r.cmd, got)
		}
	}
	// M+1 = N - (2^31 - 1), the lowest number of the window, is read
	la := &largeSite{s: s, first: m + 1, ids: []string{idA}}
	cmd := fmt.Sprintf("OVER %d-%d", m, m+1)
	la.wantOver(t, cmd, la.list(t, 224, cmd), 0)
	cmd = fmt.Sprintf("XOVER %d-%d", m, m+1)
	la.wantOver(t, cmd, la.list(t, 224, cmd), 0)
	cmd = fmt.Sprintf("HDR Subject %d-%d", m, m+1)
	la.wantHdr(t, cmd, la.list(t, 225, cmd), subjectOf, 0)
	cmd = fmt.Sprintf("OVER %d-%d", n, n+1)
	ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0)
	cmd = fmt.Sprintf("LISTGROUP e2e.test %d-", m)
	ls.wantNumbers(t, cmd, ls.list(t, 211, cmd), 0)

	c := ls.conn(t)
	la.wantStat(t, c, fmt.Sprintf("STAT %d", m+1), 0)
	ls.wantStat(t, c, fmt.Sprintf("STAT %d", n), 0)
	c.ExpectCmd(222, "BODY %d", n)
	if b := c.ReadDotLines(); len(b) != 1 || b[0] != "body 1" {
		t.Errorf("BODY %d: %q, want [body 1]", n, b)
	}
	c.ExpectCmd(205, "QUIT")
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "corrupt overview entry") {
			t.Errorf("general.log: %s", l)
		}
	}
}

// largeRecordSize is the header size of the overview record of <group>:<no> (dreadover's
// "size=" field), or "" when dreadover prints none.
func largeRecordSize(t *testing.T, s *Site, group string, no int64) string {
	t.Helper()
	out := s.Run(t, "dreadover", fmt.Sprintf("%s:%d", group, no))
	_, v, ok := strings.Cut(out, "\tsize=")
	if !ok {
		return ""
	}
	v, _, _ = strings.Cut(v, "\t")
	return v
}

// staleOpts picks a variant of the stale-record fixture (newStaleSite).
type staleOpts struct {
	sameID bool // N is fed with article 1's Message-ID
	slave  bool // xref slave mode: the numbers come from the articles' Xref:
	bareLF bool // control messages (group control.cancel) whose headers end with a bare LF: the
	// Xref: goes after the header (after the body in an oldRecord)
	emptyLine  bool // with bareLF: an empty body line, before which the Xref: of an oldRecord goes
	oldRecord  bool // with bareLF: the two records are written again as up to 7.0.2, with the body
	msgidForms bool // the article's Message-ID: folded onto a second line
	emptyHost  bool // dreaderd -X '': the reader writes "Xref:  e2e.test:<n>" (no host)

	config map[string]string // further lines of diablo.config
}

// startReaderExtra starts dreaderd -d for a reader site written with NoStart, as startReader
// does, with the further arguments extra.
func startReaderExtra(t *testing.T, s *Site, extra ...string) {
	t.Helper()
	o := readerProc(s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
	o.Args = append(append(o.Args, extra...), "-b", listenFDArg)
	s.Proc = startOnListener(t, listenOn(t, s), o, s)
}

// withMsgIDForms puts the Message-ID: header of a (id) on two lines: the feed hashes the value
// joined. (A second Message-ID: header is no longer fed: the feed refuses it since D-402.)
func withMsgIDForms(a []string, id string) []string {
	for k, l := range a {
		if l == "Message-ID: "+id {
			a = append(a[:k:k], append([]string{"Message-ID:", "\t" + id}, a[k+1:]...)...)
			break
		}
	}
	return a
}

// asControlLF makes a an article the reader keeps with its body (a control message: a cancel of
// target, a Message-ID that was never fed; the reader files it in control.cancel), for feedRaw
// with bareLF: its stored header then has no Xref:, which the reader puts after the body when
// it finds no CR LF blank line.
func asControlLF(a []string, target string) []string {
	return append([]string{"Control: cancel " + target}, a...)
}

// feedRaw feeds arts (as built by newArticle) to the reader with IHAVE ids[i] from PeerIP;
// with bareLF the blank line after the headers is a bare LF (the reader stores that line only
// for a control message). No spool copy is kept.
func feedRaw(t *testing.T, s *Site, ids []string, arts [][]string, bareLF bool) {
	t.Helper()
	p := s.dialFrom(t, PeerIP)
	for i, a := range arts {
		p.ExpectCmd(335, "IHAVE %s", ids[i])
		if bareLF {
			head, body := splitArticle(a)
			raw := strings.Join(head, "\r\n") + "\r\n\n"
			for _, l := range body {
				raw += l + "\r\n"
			}
			p.MustSend(raw + ".\r\n")
		} else {
			p.MustSend(client.Stuff(a))
		}
		p.ExpectStatus(235, "IHAVE "+ids[i])
	}
	p.ExpectCmd(205, "QUIT")
}

// staleS and staleN: in the stale-record fixture S = 2^31+1 is never written, N = S+1 is.
const (
	staleS int64 = 1<<31 + 1 // not untyped: as a ...any argument that is an int, 32 bits on 386
	staleN       = staleS + 1
)

// newStaleSite: the article 1 is fed, then (NE moved up to S, or in slave mode by its Xref:)
// the article N. S was never written, and its slot (1 of 512) still holds 1's record, whose 31
// bits match S. S lies inside the window of a command by number (NB = 1, at most 2^31-1 below
// NE, ArtNoWindow()), so the window alone does not keep it out. 1's header and N's are each the
// first in their data file and the same length (1's subject is padded by the 9 digits its Xref:
// number is shorter; dreadover shows the sizes), so 1's record read from S's data file gives
// N's header. It returns the site, the group and the Message-IDs of 1 and N.
func newStaleSite(t *testing.T, o staleOpts) (*Site, string, string, string) {
	t.Helper()
	_, spool := spoolStore(t)
	ro := ReaderOptions{Spool: spool, Config: o.config}
	g := "e2e.test"
	if o.bareLF {
		g = "control.cancel"
		ro.Groups = []string{"e2e.test", "e2e.other", g}
	}
	if o.slave {
		ro.Config = map[string]string{"readerxrefslavehost": PathHost}
		maps.Copy(ro.Config, o.config)
	}
	ro.NoStart = o.emptyHost
	s := NewReaderSite(t, ro)
	if o.emptyHost {
		startReaderExtra(t, s, "-X", "")
	}
	id := msgID(t)
	idA, idN := strings.Replace(id, "@", ".a@", 1), strings.Replace(id, "@", ".n@", 1)
	if o.sameID {
		idN = idA
	}
	pad := strings.Repeat("x", len(strconv.FormatInt(staleN, 10))-1)
	a := newArticle(idA, "e2e.test", "subject 0"+pad, "body A")
	n := newArticle(idN, "e2e.test", "subject 0", "body N")
	if o.emptyLine {
		a, n = append(a, "", "end"), append(n, "", "end")
	}
	if o.msgidForms {
		a, n = withMsgIDForms(a, idA), withMsgIDForms(n, idN)
	}
	if o.bareLF {
		// the same target for both: the two headers stay the same length
		target := strings.Replace(id, "@", ".c@", 1)
		a, n = asControlLF(a, target), asControlLF(n, target)
	}
	if o.slave {
		// e2e.test is not the first entry: the entry of the group counts
		a = append([]string{"Xref: " + PathHost + " e2e.other:4 e2e.test:1"}, a...)
		n = append([]string{fmt.Sprintf("Xref: %s e2e.other:5 e2e.test:%d", PathHost, staleN)}, n...)
	}
	s.Run(t, "dgrpctl", "adjust", g, "NE", "=0")
	s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
	feedRaw(t, s, []string{idA}, [][]string{a}, o.bareLF)
	largeGroupHighIn(t, s, g, 1)
	if !o.slave {
		s.Run(t, "dgrpctl", "adjust", g, "NE", "="+strconv.FormatInt(staleS, 10))
	}
	feedRaw(t, s, []string{idN}, [][]string{n}, o.bareLF)
	largeGroupHighIn(t, s, g, staleN)
	if a, b := largeRecordSize(t, s, g, 1), largeRecordSize(t, s, g, staleN); a == "" || a != b {
		t.Fatalf("overview record sizes of 1 and %d: %q and %q, want the same (the test's premise)", int64(staleN), a, b)
	}
	if o.oldRecord {
		oldRecords(t, s, g, a, n)
	}
	return s, g, idA, idN
}

// oldRecords writes the two records of newStaleSite again as dreaderd up to 7.0.2 wrote them for
// a control message whose header ends with a bare LF: the header, that blank line and the body,
// with the reader's Xref: line after the body, or before its first empty line. Since D-763 a
// record has the header and the Xref: line only. a and n are the two articles as fed. Each
// record is the only one in its data file, at offset 0.
func oldRecords(t *testing.T, s *Site, g string, a, n []string) {
	t.Helper()
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", g))
	if len(f) != 2 || !strings.HasPrefix(filepath.Base(f[0]), "over.0.") {
		t.Fatalf("dgrpctl listgrouphashfile %s: %q", g, f)
	}
	over := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), f[0])
	files, err := filepath.Glob(filepath.Join(filepath.Dir(over), "data.*."+strings.TrimPrefix(filepath.Base(over), "over.0.")))
	if err != nil || len(files) != 2 {
		t.Fatalf("data files of %s: %q %v, want 2", g, files, err)
	}
	index, err := os.ReadFile(over)
	if err != nil || len(index) < 16 {
		t.Fatalf("over file of %s: %v (%d bytes)", g, err, len(index))
	}
	order := binary.NativeEndian
	head := int(order.Uint32(index[8:]))
	slots := int64((len(index) - head) / 32) // sizeof(OverArt)
	write := func(path string, b []byte, off int) {
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteAt(b, int64(off)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	done := 0
	for _, art := range []struct {
		no    int64
		lines []string
	}{{1, a}, {staleN, n}} {
		p := head + int(art.no%slots)*32
		for _, data := range files {
			b, err := os.ReadFile(data)
			if err != nil {
				t.Fatal(err)
			}
			rec, _, _ := bytes.Cut(b, []byte{0})
			if !bytes.HasSuffix(rec, fmt.Appendf(nil, " %s:%d\r\n", g, art.no)) {
				continue
			}
			// oa_SeekPos and oa_Bytes of the slot
			if pos, size := order.Uint32(index[p+4:]), order.Uint32(index[p+8:]); pos != 0 || int(size) != len(rec) {
				t.Fatalf("slot of %d: offset %d, %d bytes, want 0 and %d", art.no, pos, size, len(rec))
			}
			x := bytes.LastIndex(rec[:len(rec)-2], []byte("\r\n")) + 2 // the Xref: line
			_, body := splitArticle(art.lines)
			at := slices.Index(body, "")
			if at < 0 {
				at = len(body)
			}
			old := string(rec[:x]) + "\n"
			for _, l := range body[:at] {
				old += l + "\r\n"
			}
			old += string(rec[x:])
			for _, l := range body[at:] {
				old += l + "\r\n"
			}
			write(data, []byte(old+"\x00"), 0)
			write(over, order.AppendUint32(nil, uint32(len(old))), p+8)
			done++
			break
		}
	}
	if done != 2 {
		t.Fatalf("%d of the 2 records of %s found in %q", done, g, files)
	}
}

// TestReaderLargeArtnumsStaleRecord: in the fixture of newStaleSite, S is no article: above
// 2^31-1 a record counts only if the header read for it is its article's
// (OverHeaderIsArticle()): the Xref: entry of the group gives N, not S, and with no Xref: before
// the blank line the hash of the Message-ID must be the record's. Variants: distinct
// Message-IDs; the same Message-ID fed twice (the reader numbers it again); the same in xref
// slave mode (e2e.test the second Xref: entry); the same with dreaderd -X and an empty host (an Xref: with no
// host, the entry its first word); distinct Message-IDs as control messages (in
// control.cancel) with a bare-LF blank line, in records written as up to 7.0.2, with the body
// (oldRecords()), so the stored header has no Xref: and the Message-ID hash decides; the same
// Message-ID as such control messages, where the reader's own Xref: line decides (after the
// body, or before an empty body line, as WriteOverview() put it). Each: STAT, HEAD, BODY and ARTICLE of S answer 423; OVER, XOVER,
// HDR, XHDR and XPAT of S list nothing (a hole inside the window); OVER, XOVER, HDR and
// LISTGROUP of S-1..N list only N; LAST from N answers 422; STAT and HEAD of N work;
// general.log has no "corrupt overview entry". **Fails** on 6e7519f0 (every variant: STAT S
// answered 223 with N's Message-ID, OVER S listed it, LAST from N gave S), on 3d5a12d8 the
// same-Message-ID variants (the record's hash is that of N's header too), on 20358a03 the two
// same-Message-ID control variants (no Xref: in the header: the hash decided), and on 27b94d16
// sameid-emptyhost (the hostless entry was taken for the host).
func TestReaderLargeArtnumsStaleRecord(t *testing.T) {
	for _, v := range []struct {
		name string
		o    staleOpts
	}{
		{"distinct", staleOpts{}},
		{"sameid", staleOpts{sameID: true}},
		{"sameid-xrefslave", staleOpts{sameID: true, slave: true}},
		{"sameid-emptyhost", staleOpts{sameID: true, emptyHost: true}},
		{"distinct-control-barelf", staleOpts{bareLF: true, oldRecord: true}},
		{"sameid-control-barelf", staleOpts{sameID: true, bareLF: true, oldRecord: true}},
		{"sameid-control-barelf-emptyline", staleOpts{sameID: true, bareLF: true, emptyLine: true, oldRecord: true}},
	} {
		t.Run(v.name, func(t *testing.T) {
			s, g, _, idN := newStaleSite(t, v.o)
			ls := &largeSite{s: s, first: staleN, ids: []string{idN}, group: g}
			for _, verb := range []string{"STAT", "HEAD", "BODY", "ARTICLE"} {
				if code, line := ls.reply(t, fmt.Sprintf("%s %d", verb, staleS)); code != 423 {
					t.Errorf("%s %d: %q, want 423", verb, staleS, line)
				}
			}
			for _, r := range []struct {
				code int
				cmd  string
			}{
				{224, fmt.Sprintf("OVER %d", staleS)},
				{225, fmt.Sprintf("HDR Subject %d", staleS)},
				{224, fmt.Sprintf("XOVER %d", staleS)},
				{221, fmt.Sprintf("XHDR Subject %d", staleS)},
				{221, fmt.Sprintf("XPAT Subject %d *", staleS)},
			} {
				if got := ls.list(t, r.code, r.cmd); len(got) != 0 {
					t.Errorf("%s: %q, want nothing", r.cmd, got)
				}
			}
			cmd := fmt.Sprintf("OVER %d-%d", staleS-1, staleN)
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0)
			cmd = fmt.Sprintf("XOVER %d-%d", staleS-1, staleN)
			ls.wantOver(t, cmd, ls.list(t, 224, cmd), 0)
			cmd = fmt.Sprintf("HDR Subject %d-%d", staleS-1, staleN)
			ls.wantHdr(t, cmd, ls.list(t, 225, cmd), subjectOf, 0)
			cmd = fmt.Sprintf("LISTGROUP %s %d-%d", g, staleS-1, staleN)
			ls.wantNumbers(t, cmd, ls.list(t, 211, cmd), 0)

			c := ls.conn(t)
			ls.wantStat(t, c, fmt.Sprintf("STAT %d", staleN), 0)
			if code, line := c.Cmd("LAST"); code != 422 {
				t.Errorf("LAST from %d: %q, want 422", staleN, line)
			}
			c.ExpectCmd(221, "HEAD %d", staleN)
			c.ReadDotLines()
			c.ExpectCmd(205, "QUIT")
			for _, l := range strings.Split(generalLog(s), "\n") {
				if strings.Contains(l, "corrupt overview entry") {
					t.Errorf("general.log: %s", l)
				}
			}
		})
	}
}

// TestDgrpctlMasscancelStaleRecord: in the fixture of newStaleSite (distinct Message-IDs, each
// article's Message-ID: folded: the record's hash is that of the value, joined),
// "dgrpctl masscancel" of 1's Message-ID cancels 1's record, met on the slot of S, and reports
// it as e2e.test:1, the number the record belongs to (its header is in 1's data file, not S's);
// masscancel of N's Message-ID reports e2e.test:N. Afterwards N is gone (STAT 423). **Fails**
// on 3d5a12d8: it reported ">> cancelled e2e.test:2147483649" (S, never written).
func TestDgrpctlMasscancelStaleRecord(t *testing.T) {
	s, _, idA, idN := newStaleSite(t, staleOpts{msgidForms: true})
	for _, r := range []struct {
		id string
		no int64
	}{{idA, 1}, {idN, staleN}} {
		out, err := runWith(t, s, r.id+"\n", nil, "dgrpctl", "masscancel", "e2e.test")
		if want := fmt.Sprintf(">> cancelled e2e.test:%d\n", r.no); err != nil ||
			!strings.Contains(out, want) || strings.Count(out, ">> cancelled") != 1 {
			t.Errorf("dgrpctl masscancel %s (err %v): %q, want %q", r.id, err, out, want)
		}
	}
	ls := &largeSite{s: s, first: staleN, ids: []string{idN}}
	if code, line := ls.reply(t, fmt.Sprintf("STAT %d", staleN)); code != 423 {
		t.Errorf("STAT %d after the cancel: %q, want 423", staleN, line)
	}
}

// TestReaderLargeArtnumsNextLastWindow: NEXT and LAST step through the range of the last GROUP,
// which is as of GROUP; they take only numbers inside ArtNoWindow() as of the command, as STAT
// does. Articles 1, 2 and 3 (XNUMBERING rfc977, the default, rfc3977 and window): one
// connection at 1, another at 2, both step once each way while NE is 3; then NE moves to
// 2^31+3, so the window is 4..2^31+3: NEXT from 1 answers 421 and LAST from 2 422, as STAT 2
// and STAT 1 answer 423 on the same connections. **Fails** on 6e7519f0: NEXT answered 223 2
// and LAST 223 1.
func TestReaderLargeArtnumsNextLastWindow(t *testing.T) {
	for _, mode := range []string{"rfc977", "rfc3977", "window"} {
		t.Run(mode, func(t *testing.T) {
			ls := newLargeSite(t, 1, 3, "")
			cn, cl := ls.conn(t), ls.conn(t)
			cn.ExpectCmd(203, "XNUMBERING %s", mode)
			cl.ExpectCmd(203, "XNUMBERING %s", mode)
			ls.wantStat(t, cn, "STAT 1", 0)
			ls.wantStat(t, cn, "NEXT", 1)
			ls.wantStat(t, cn, "LAST", 0)
			ls.wantStat(t, cl, "STAT 2", 1)
			ls.wantStat(t, cl, "LAST", 0)
			ls.wantStat(t, cl, "NEXT", 1)
			ls.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(1<<31+3, 10))
			for _, r := range []struct {
				c    *client.Conn
				code int
				cmd  string
			}{{cn, 421, "NEXT"}, {cn, 423, "STAT 2"}, {cl, 422, "LAST"}, {cl, 423, "STAT 1"}} {
				if code, line := r.c.Cmd("%s", r.cmd); code != r.code {
					t.Errorf("%s: %q, want %d", r.cmd, line, r.code)
				}
			}
			cn.ExpectCmd(205, "QUIT")
			cl.ExpectCmd(205, "QUIT")
		})
	}
}

// TestDgrpctlMasscancelRaisedNB: in the fixture of newStaleSite (distinct Message-IDs) NB is
// then raised to 3 by hand (the index unchanged), so NB..NE is less than 2^31 wide. "dgrpctl
// masscancel" of 1's Message-ID still reports e2e.test:1: above 2^31-1 masscancel checks the
// data whatever NB says, as dreaderd does. **Fails** on 2a76ee9a: with NB within 2^31-1 of the
// slot's number it took that number unchecked, ">> cancelled e2e.test:2147483649" (S, never
// written).
func TestDgrpctlMasscancelRaisedNB(t *testing.T) {
	s, _, idA, _ := newStaleSite(t, staleOpts{})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=3")
	out, err := runWith(t, s, idA+"\n", nil, "dgrpctl", "masscancel", "e2e.test")
	if want := ">> cancelled e2e.test:1\n"; err != nil || !strings.Contains(out, want) ||
		strings.Count(out, ">> cancelled") != 1 {
		t.Errorf("dgrpctl masscancel %s (err %v): %q, want %q", idA, err, out, want)
	}
}

// TestDgrpctlMasscancelUnreadableBlock: A = 1, then NE moved and B = S = 2^31+1, on A's slot
// (B's record replaced A's); both are the first in their data files and the same length
// (dreadover), NB stays 1. B's data file is then gzip-compressed, as dexpireover -z leaves an
// old block (masscancel reads plain data files only). "dgrpctl masscancel" of B's Message-ID
// cancels B's record and reports its number as not found. Variants: distinct Message-IDs (the
// header at that offset in 1's data file has 1 in its Xref: but A's Message-ID); the same
// Message-ID for A and B (A's header matches as well, but the slot is B's, the highest number
// that wrote it: masscancel stops at B's unreadable data). **Fails** on 20358a03 (distinct:
// ">> cancelled e2e.test:1", the Xref: number alone decided) and on 27b94d16 (sameid: ">>
// cancelled e2e.test:1", the walk went past B's unreadable block).
func TestDgrpctlMasscancelUnreadableBlock(t *testing.T) {
	for _, sameID := range []bool{false, true} {
		name := "distinct"
		if sameID {
			name = "sameid"
		}
		t.Run(name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			id := msgID(t)
			idA, idB := strings.Replace(id, "@", ".a@", 1), strings.Replace(id, "@", ".b@", 1)
			if sameID {
				idB = idA
			}
			pad := strings.Repeat("x", len(strconv.FormatInt(staleS, 10))-1)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=0")
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
			feedRaw(t, s, []string{idA}, [][]string{newArticle(idA, "e2e.test", "subject 0"+pad, "body A")}, false)
			largeGroupHigh(t, s, 1)
			sizeA := largeRecordSize(t, s, "e2e.test", 1)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(staleS-1, 10))
			feedRaw(t, s, []string{idB}, [][]string{newArticle(idB, "e2e.test", "subject 0", "body B")}, false)
			largeGroupHigh(t, s, staleS)
			if b := largeRecordSize(t, s, "e2e.test", staleS); sizeA == "" || sizeA != b {
				t.Fatalf("overview record sizes of 1 and %d: %q and %q, want the same (the test's premise)", int64(staleS), sizeA, b)
			}
			p := largeDataFile(t, s, staleS)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			var gz bytes.Buffer
			w := gzip.NewWriter(&gz)
			w.Write(data)
			w.Close()
			if err := os.WriteFile(p+".gz", gz.Bytes(), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			out, err := runWith(t, s, idB+"\n", nil, "dgrpctl", "masscancel", "e2e.test")
			want := fmt.Sprintf(">> cancelled e2e.test: the record on the slot of %d ", int64(staleS))
			if err != nil || !strings.Contains(out, want) || strings.Count(out, ">> cancelled") != 1 {
				t.Errorf("dgrpctl masscancel %s (err %v): %q, want %q...", idB, err, out, want)
			}
		})
	}
}

// newSlaveOrderSite constructs the legacy on-disk result of feeding C = 2^31+1 and then
// A = 1 in xref slave mode, when the older arrival could replace the newer slot. The current
// writer correctly keeps C, so capture A's real record first, feed C, then restore only A's
// record with the reader stopped. Both headers are first in their data files and the same
// length: C's own header lies at A's offset in C's data file. NB stays 1 and NE is C.
// The native v4 layout follows dreaderd/defs.h, GetOverArt(), and overHeadMax().
func newSlaveOrderSite(t *testing.T) (*Site, string, string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerxrefslavehost": PathHost}})
	id := msgID(t)
	idA, idC := strings.Replace(id, "@", ".a@", 1), strings.Replace(id, "@", ".c@", 1)
	pad := strings.Repeat("x", len(strconv.FormatInt(staleS, 10))-1)
	c := append([]string{fmt.Sprintf("Xref: %s e2e.test:%d", PathHost, int64(staleS))},
		newArticle(idC, "e2e.test", "subject 0", "body C")...)
	a := append([]string{"Xref: " + PathHost + " e2e.test:1"},
		newArticle(idA, "e2e.test", "subject 0"+pad, "body A")...)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=0")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
	feedRaw(t, s, []string{idA}, [][]string{a}, false)
	largeGroupHigh(t, s, 1)
	sizeA := largeRecordSize(t, s, "e2e.test", 1)
	s.Proc.Stop()
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.test"))
	if len(f) != 2 {
		t.Fatalf("dgrpctl listgrouphashfile e2e.test: %q", f)
	}
	over := filepath.Join(home, f[0])
	o := binary.NativeEndian
	// Read actual writer records, not invented identity metadata. Reject a different
	// layout rather than silently writing a guessed offset into the fixture.
	snapshot := func(no int64, id string) ([]byte, int, []byte) {
		t.Helper()
		b, err := os.ReadFile(over)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) < 276 || o.Uint32(b[0:]) != 4 || o.Uint32(b[4:]) != 0xF1E2D3C4 ||
			o.Uint32(b[8:]) != 276 || o.Uint32(b[272:]) != 256 ||
			string(bytes.TrimRight(b[16:272], "\x00")) != "e2e.test" {
			t.Fatalf("legacy fixture requires a native v4 e2e.test overview header")
		}
		n := int64(o.Uint32(b[12:]))
		if n == 0 || int64(len(b))-276 != n*32 || 1%n != staleS%n {
			t.Fatalf("legacy fixture needs colliding slots and matching header/file capacity: %d slots, %d bytes", n, len(b))
		}
		at := 276 + int(no%n)*32
		r := b[at : at+32]
		if o.Uint32(r[0:]) != uint32(no&0x7fffffff) || o.Uint32(r[4:]) != 0 || o.Uint32(r[24:]) == 0 {
			t.Fatalf("record for %d must be valid and first in its data file: %x", no, r)
		}
		data, err := os.ReadFile(largeDataFile(t, s, no))
		if err != nil {
			t.Fatal(err)
		}
		size := uint64(o.Uint32(r[8:]))
		if size == 0 || size >= uint64(len(data)) || data[int(size)] != 0 {
			t.Fatalf("record for %d must name a complete NUL-terminated header: size %d, file %d", no, size, len(data))
		}
		header := data[:int(size)]
		if !bytes.Contains(header, []byte("Message-ID: "+id+"\r\n")) ||
			!bytes.Contains(header, []byte(fmt.Sprintf("Xref: %s e2e.test:%d\r\n", PathHost, no))) {
			t.Fatalf("record for %d does not point to its own Message-ID and Xref: %q", no, header)
		}
		return b, at, data
	}
	indexA, slotA, dataA := snapshot(1, idA)
	recordA := append([]byte(nil), indexA[slotA:slotA+32]...)
	restartReader(t, s)
	feedRaw(t, s, []string{idC}, [][]string{c}, false)
	largeGroupHigh(t, s, staleS)
	if sizeC := largeRecordSize(t, s, "e2e.test", staleS); sizeA == "" || sizeA != sizeC {
		t.Fatalf("overview record sizes of 1 and %d: %q and %q, want the same (the test's premise)", int64(staleS), sizeA, sizeC)
	}
	s.Proc.Stop()
	// Feeding A then C advances NB; the historical reversed-arrival image kept NB=1.
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
	indexC, slotC, dataC := snapshot(staleS, idC)
	recordC := indexC[slotC : slotC+32]
	if slotA != slotC || !bytes.Equal(indexA[:276], indexC[:276]) ||
		!bytes.Equal(recordA[4:12], recordC[4:12]) || bytes.Equal(recordA[12:20], recordC[12:20]) {
		t.Fatal("legacy fixture needs one slot, equal seek/size, and distinct writer-supplied identity metadata")
	}
	// Preserve C's header/data and every other index byte, reproducing the old writer's
	// slot replacement without asking the fixed writer to lose the newer arrival.
	copy(indexC[slotC:slotC+32], recordA)
	writeOver(t, over, indexC)
	installed, err := os.ReadFile(over)
	if err != nil || !bytes.Equal(installed, indexC) {
		t.Fatalf("legacy overview image not installed exactly: %v", err)
	}
	for _, d := range []struct {
		no   int64
		want []byte
	}{{1, dataA}, {staleS, dataC}} {
		got, err := os.ReadFile(largeDataFile(t, s, d.no))
		if err != nil || !bytes.Equal(got, d.want) {
			t.Fatalf("legacy fixture changed data file of %d: %v", d.no, err)
		}
	}
	// GROUP reports only the window selected by SelectGroup. Check the
	// historical low number in the active file, before restarting the reader.
	fields := kpFields(t, s, "e2e.test")
	if fields["NB"] != "0000000001" || fields["NE"] != strconv.FormatInt(staleS, 10) {
		t.Fatalf("legacy fixture active record: %v, want NB 1 and NE %d", fields, staleS)
	}
	restartReader(t, s)
	conn := s.Reader(t)
	slots := int64(o.Uint32(indexC[12:]))
	want := fmt.Sprintf("211 %d %d %d e2e.test", slots, staleS-slots+1, staleS)
	if _, line := conn.Cmd("GROUP e2e.test"); line != want {
		t.Fatalf("legacy fixture GROUP: %q, want %q", line, want)
	}
	conn.ExpectCmd(205, "QUIT")
	return s, idA, idC
}

// TestDgrpctlMasscancelSlaveOrder: in the fixture of newSlaveOrderSite "dgrpctl masscancel" of
// A's Message-ID meets the slot at C, whose data file holds C's own header at A's offset, with
// C in its Xref:; the Message-ID is C's, not A's, so the walk goes on and reports e2e.test:1.
// Passes on 27b94d16 too (coverage of the Message-ID hash check of massCancelNumber(): with the
// Xref: number alone it reported e2e.test:2147483649).
func TestDgrpctlMasscancelSlaveOrder(t *testing.T) {
	s, idA, _ := newSlaveOrderSite(t)
	out, err := runWith(t, s, idA+"\n", nil, "dgrpctl", "masscancel", "e2e.test")
	if want := ">> cancelled e2e.test:1\n"; err != nil || !strings.Contains(out, want) ||
		strings.Count(out, ">> cancelled") != 1 {
		t.Errorf("dgrpctl masscancel %s (err %v): %q, want %q", idA, err, out, want)
	}
}

// TestReaderLargeArtnumsSlaveOrder: in the fixture of newSlaveOrderSite the slot of C holds A's
// record. C's own header lies at that record's offset in C's data file and names C in its
// Xref:, but the record (its Message-ID hash, size and lines) is A's: above 2^31-1 a record
// counts only if the header read for it also has the record's Message-ID hash
// (OverHeaderIsArticle()). STAT, HEAD, BODY and ARTICLE of C answer 423, and OVER, XOVER, HDR,
// XHDR, XPAT and LISTGROUP of C list nothing, as for any number whose record is gone; A lies
// 2^31 below C, outside the window of a command by number (ArtNoWindow()), and answers 423 too.
// **Fails** on a3f3aba8: the Xref: number alone decided, so STAT C answered "223 2147483649
// <C's Message-ID>" and OVER C listed C's header with A's byte and line counts.
func TestReaderLargeArtnumsSlaveOrder(t *testing.T) {
	s, _, _ := newSlaveOrderSite(t)
	ls := &largeSite{s: s, first: staleS}
	for _, verb := range []string{"STAT", "HEAD", "BODY", "ARTICLE"} {
		for _, no := range []int64{staleS, 1} {
			if code, line := ls.reply(t, fmt.Sprintf("%s %d", verb, no)); code != 423 {
				t.Errorf("%s %d: %q, want 423", verb, no, line)
			}
		}
	}
	for _, r := range []struct {
		code int
		cmd  string
	}{
		{224, fmt.Sprintf("OVER %d", staleS)},
		{224, fmt.Sprintf("XOVER %d-", staleS-1)},
		{225, fmt.Sprintf("HDR Subject %d", staleS)},
		{221, fmt.Sprintf("XHDR Subject %d", staleS)},
		{221, fmt.Sprintf("XPAT Subject %d *", staleS)},
		{211, fmt.Sprintf("LISTGROUP e2e.test %d-", staleS-1)},
	} {
		if got := ls.list(t, r.code, r.cmd); len(got) != 0 {
			t.Errorf("%s: %q, want nothing", r.cmd, got)
		}
	}
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "corrupt overview entry") {
			t.Errorf("general.log: %s", l)
		}
	}
}

// newGzBlockSite: Xref slave mode, dreader.access access ("" = the default). C = 2^31+1 is fed
// (its header padded: before D-625 a .gz of under 256 bytes was refused), dreaderd is stopped,
// C's data file is gzipped in place of the plain one, and dreaderd started again. It returns the
// site, whose ids are C's and D's (D = C+1, not fed), and D's article.
func newGzBlockSite(t *testing.T, access string) (*largeSite, []string) {
	t.Helper()
	const c int64 = 1<<31 + 1
	const d = c + 1
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
		Config: map[string]string{"readerxrefslavehost": PathHost}})
	id := msgID(t)
	idC, idD := strings.Replace(id, "@", ".c@", 1), strings.Replace(id, "@", ".d@", 1)
	artC := append([]string{fmt.Sprintf("Xref: %s e2e.test:%d", PathHost, c), "X-Pad: " + strings.Repeat("x", 400)},
		newArticle(idC, "e2e.test", "subject c", "body C")...)
	artD := append([]string{fmt.Sprintf("Xref: %s e2e.test:%d", PathHost, d)},
		newArticle(idD, "e2e.test", "subject d", "body D")...)
	feedRaw(t, s, []string{idC}, [][]string{artC}, false)
	largeGroupHigh(t, s, c)

	s.Proc.Stop()
	p := largeDataFile(t, s, c)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write(data)
	w.Close()
	if err := os.WriteFile(p+".gz", gz.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	restartReader(t, s)
	return &largeSite{s: s, first: c, ids: []string{idC, idD}}, artD
}

// TestReaderLargeArtnumsGzLateWrite: a reader process that read a block whose data file
// dexpireover -z compressed keeps the inflated temporary copy (unlinked) as that block's open
// data file; since od_ArtBase is an artno_t it does so for a block above 2^31-1 too. A feed
// write into that block in the same process must go to the data file, not to that copy. Xref
// slave mode (a late article can be numbered into an old block), and PeerIP may read as well,
// so its feed goes to the one reader process (readerforks 1). The site of newGzBlockSite();
// STAT C reads the block, then D = C+1 is fed into it. After another restart STAT D answers
// 223 with D's Message-ID.
// C also remains readable after the restart. On a3f3aba8, D's header went to a temporary copy
// and was lost on restart. On fb29bf6e, the new plain data file hid C's header in the .gz.
func TestReaderLargeArtnumsGzLateWrite(t *testing.T) {
	access := strings.Replace(DefaultReaderAccess, "readerdef feed\n    feed yes\n",
		"readerdef feed\n    feed yes\n    read yes\n", 1)
	ls, artD := newGzBlockSite(t, access)
	s, c, d := ls.s, ls.no(0), ls.no(1)

	cc := ls.conn(t)
	ls.wantStat(t, cc, fmt.Sprintf("STAT %d", c), 0) // the reader process inflates the .gz
	cc.ExpectCmd(205, "QUIT")
	feedRaw(t, s, []string{ls.ids[1]}, [][]string{artD}, false)
	largeGroupHigh(t, s, d)

	s.Proc.Stop()
	restartReader(t, s)
	cc = ls.conn(t)
	ls.wantStat(t, cc, fmt.Sprintf("STAT %d", d), 1)
	ls.wantStat(t, cc, fmt.Sprintf("STAT %d", c), 0)
	cc.ExpectCmd(205, "QUIT")
}

// TestReaderLargeArtnumsGzReadLate: the other order. The reader process keeps the inflated
// copy of C's compressed block; the feed, in its own process (PeerIP only feeds), then writes
// the late D = C+1 into that block, which makes its plain data file. A read of D in the reader
// process must open that file, not use the copy, which does not have D's header. The site of
// newGzBlockSite() with the default access; on one connection, which stays open (the reader
// process is not restarted), STAT C reads the block, D is fed, and STAT D answers 223 with D's
// Message-ID.
// **Fails** on 6b504b8d: the reader read D's record in the copy: STAT D answered 423.
func TestReaderLargeArtnumsGzReadLate(t *testing.T) {
	ls, artD := newGzBlockSite(t, "")
	s, c, d := ls.s, ls.no(0), ls.no(1)

	cc := ls.conn(t)
	ls.wantStat(t, cc, fmt.Sprintf("STAT %d", c), 0) // the reader process inflates the .gz
	feedRaw(t, s, []string{ls.ids[1]}, [][]string{artD}, false)
	largeGroupHigh(t, s, d)
	ls.wantStat(t, cc, fmt.Sprintf("STAT %d", d), 1)
	cc.ExpectCmd(205, "QUIT")
}

// xrefOverviewArticle makes an article numbered by the site's Xref master. Its padding
// makes the uncompressed overview block at least 256 bytes long: before D-625 the reader
// refused a shorter one in a .gz.
func xrefOverviewArticle(id string, no int64) []string {
	return append([]string{fmt.Sprintf("Xref: %s e2e.test:%d", PathHost, no),
		"X-Pad: " + strings.Repeat("x", 400)},
		newArticle(id, "e2e.test", "overview compression", "body")...)
}

// newCompressibleOverviewSite feeds an article at first and one a block later. With F1 in
// dexpire.ctl only the old block is eligible for compression. The caller chooses whether reading and feeding share the worker's
// open overview files.
func newCompressibleOverviewSite(t *testing.T, first int64, mixed bool) (*largeSite, []string, string) {
	t.Helper()
	_, spool := spoolStore(t)
	access := DefaultReaderAccess
	if mixed {
		access = strings.Replace(access, "readerdef feed\n    feed yes\n",
			"readerdef feed\n    feed yes\n    read yes\n", 1)
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
		Config: map[string]string{"readerxrefslavehost": PathHost},
		Files:  map[string]string{"dexpire.ctl": "e2e.test:x30:Z0:F1\n"}})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(first-1, 10))
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(first, 10))
	ls := &largeSite{s: s, first: first, ids: []string{msgID(t), msgID(t)}}
	a := xrefOverviewArticle(ls.ids[0], first)
	newest := first + 256
	newestID := msgID(t)
	feedRaw(t, s, []string{ls.ids[0], newestID}, [][]string{a, xrefOverviewArticle(newestID, newest)}, false)
	largeGroupHigh(t, s, newest)
	path := largeDataFile(t, s, first)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return ls, a, path
}

func compressOverviewBlock(t *testing.T, s *Site, path string) {
	t.Helper()
	out := s.Run(t, "dexpireover", "-y", "-z", "-v", "-w", "e2e.test")
	if !strings.Contains(out, "Compressed 1 files") {
		t.Fatalf("dexpireover did not compress one block:\n%s", out)
	}
	if _, err := os.Stat(path + ".gz"); err != nil {
		t.Fatalf("compressed block: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plain block after compression: stat error %v, want missing file", err)
	}
}

// TestReaderOverviewCompressedDuplicate: the same article and Xref number offered to a
// worker that has read the compressed block must leave the article readable after restart.
func TestReaderOverviewCompressedDuplicate(t *testing.T) {
	ls, original, path := newCompressibleOverviewSite(t, 1, true)
	ls.s.Proc.Stop()
	compressOverviewBlock(t, ls.s, path)
	restartReader(t, ls.s)

	c := ls.conn(t)
	ls.wantStat(t, c, "STAT 1", 0) // inflate the block in the mixed reader/feed worker
	feedRaw(t, ls.s, []string{ls.ids[0]}, [][]string{original}, false)
	c.ExpectCmd(205, "QUIT")

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("plain block after duplicate: stat error %v, want missing file", err)
	}
	ls.s.Proc.Stop()
	restartReader(t, ls.s)
	c = ls.conn(t)
	ls.wantStat(t, c, "STAT 1", 0)
	c.ExpectCmd(205, "QUIT")
}

// TestReaderLargeArtnumsCompressWithOpenBlock: while the reader still has a plain overview
// block open, dexpireover replaces it with gzip. A late feed into a hole in that block must
// preserve both articles on disk, including above 2^31-1 where the open file is cached.
func TestReaderLargeArtnumsCompressWithOpenBlock(t *testing.T) {
	ls, _, path := newCompressibleOverviewSite(t, 1<<31+1, true)
	firstCmd, lateCmd := fmt.Sprintf("STAT %d", ls.no(0)), fmt.Sprintf("STAT %d", ls.no(1))
	c := ls.conn(t)
	ls.wantStat(t, c, firstCmd, 0)
	c.ExpectCmd(423, "%s", lateCmd)
	compressOverviewBlock(t, ls.s, path) // the worker keeps the old descriptor

	late := xrefOverviewArticle(ls.ids[1], ls.no(1))
	feedRaw(t, ls.s, []string{ls.ids[1]}, [][]string{late}, false)
	c.ExpectCmd(205, "QUIT")

	ls.s.Proc.Stop()
	restartReader(t, ls.s)
	c = ls.conn(t)
	ls.wantStat(t, c, lateCmd, 1)
	ls.wantStat(t, c, firstCmd, 0)
	c.ExpectCmd(205, "QUIT")
}

// A reader that misses the interval when the block is plain must still see a
// late article after expiry compresses the updated block again.
func TestReaderLargeArtnumsReadsRecompressedBlock(t *testing.T) {
	ls, _, path := newCompressibleOverviewSite(t, 1<<31+1, false)
	compressOverviewBlock(t, ls.s, path)
	c := ls.conn(t)
	ls.wantStat(t, c, fmt.Sprintf("STAT %d", ls.no(0)), 0)

	late := xrefOverviewArticle(ls.ids[1], ls.no(1))
	feedRaw(t, ls.s, []string{ls.ids[1]}, [][]string{late}, false)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	compressOverviewBlock(t, ls.s, path)

	ls.wantStat(t, c, fmt.Sprintf("STAT %d", ls.no(1)), 1)
	ls.wantStat(t, c, fmt.Sprintf("STAT %d", ls.no(0)), 0)
	c.ExpectCmd(205, "QUIT")
}

// TestReaderLargeArtnumsMessageIDForms: three articles from 2^31+1 in control.cancel, control
// messages with a bare-LF blank line (the reader's Xref: then goes after the body, and
// OverHeaderIsArticle() reads it there): a plain Message-ID: header; the header name spelled
// "Message-Id:"; and the Message-ID folded onto the next line. (Another Message-ID: header
// before the article's own is no longer fed: the feed refuses it since D-402.) LISTGROUP and XOVER of the three list all three, and STAT of the first two answers
// 223. Passes on 6e7519f0 too (coverage: no form of header hides the article; the Message-ID
// forms in the hash check are covered by TestDgrpctlMasscancelStaleRecord).
func TestReaderLargeArtnumsMessageIDForms(t *testing.T) {
	const first = 1<<31 + 1
	_, spool := spoolStore(t) // no body is read
	const g = "control.cancel"
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.other", g}})
	s.Run(t, "dgrpctl", "adjust", g, "NE", "="+strconv.FormatInt(first-1, 10))
	s.Run(t, "dgrpctl", "adjust", g, "NB", "="+strconv.FormatInt(first, 10))
	ids := []string{msgID(t), msgID(t), msgID(t)}
	arts := make([][]string, len(ids))
	for i, id := range ids {
		arts[i] = newArticle(id, "e2e.test", subjectOf(i), fmt.Sprintf("body %d", i))
	}
	for k, l := range arts[1] {
		if l == "Message-ID: "+ids[1] {
			arts[1][k] = "Message-Id: " + ids[1]
			break
		}
	}
	for i := range arts {
		arts[i] = asControlLF(arts[i], strings.Replace(ids[i], "@", ".c@", 1))
	}
	for k, l := range arts[2] {
		if l == "Message-ID: "+ids[2] {
			arts[2] = append(arts[2][:k:k], append([]string{"Message-ID:", "\t" + ids[2]}, arts[2][k+1:]...)...)
			break
		}
	}
	feedRaw(t, s, ids, arts, true)
	ls := &largeSite{s: s, first: first, ids: ids, group: g}
	largeGroupHighIn(t, s, g, ls.no(2))

	cmd := fmt.Sprintf("LISTGROUP %s %d-%d", g, ls.no(0), ls.no(2))
	ls.wantNumbers(t, cmd, ls.list(t, 211, cmd), 0, 1, 2)
	cmd = fmt.Sprintf("XOVER %d-%d", ls.no(0), ls.no(2))
	var nos []string
	for _, l := range ls.list(t, 224, cmd) {
		nos = append(nos, strings.SplitN(l, "\t", 2)[0])
	}
	ls.wantNumbers(t, cmd, nos, 0, 1, 2)
	c := ls.conn(t)
	for i := 0; i < 2; i++ {
		if code, line := c.Cmd("STAT %d", ls.no(i)); code != 223 || !strings.HasPrefix(line, fmt.Sprintf("223 %d ", ls.no(i))) {
			t.Errorf("STAT %d: %q, want 223 %d", ls.no(i), line, ls.no(i))
		}
	}
	c.ExpectCmd(205, "QUIT")
}
