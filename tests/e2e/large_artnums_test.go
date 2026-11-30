package e2e

// D-344: article numbers above RFC 3977 section 6's 2,147,483,647, up to 2^63-1 (artno_t is
// long long). The overview record keeps 31 bits of the number by design; the reader keeps the
// whole number in the active file (NB, NE) and in its ranges.

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	c.ExpectCmd(211, "GROUP e2e.test")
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

// TestFeederXrefNumberWraps: the feeder numbers an article for its Xref: header (active on,
// no Xref slave) with NX + 1, up to 2^63-1, and the number after 2^63-1 is 1, never 0 (RFC
// 3977 section 6: numbers start at 1). **Fails** on ad439cb5: NX + 1 overflowed and the
// masked result gave "Xref: ... e2e.test:0" and NX=0000000000.
func TestFeederXrefNumberWraps(t *testing.T) {
	s := deepRevXrefSite(t, nil)
	p := s.Peer(t)
	id := msgID(t)
	if x, want := deepRevXref(t, p, id, newArticle(id, "e2e.test", "xref top", "body")), PathHost+" e2e.test:1"; x != want {
		t.Fatalf("Xref of the first article: %q, want %q", x, want)
	}
	s.Run(t, "dgrpctl", "-s", "adjust", "e2e.test", "NX", "="+strconv.FormatInt(math.MaxInt64-1, 10))
	for _, want := range []string{strconv.FormatInt(math.MaxInt64, 10), "1"} {
		id := msgID(t)
		if x := deepRevXref(t, p, id, newArticle(id, "e2e.test", "xref top", "body")); x != PathHost+" e2e.test:"+want {
			t.Errorf("Xref: %q, want %q", x, PathHost+" e2e.test:"+want)
		}
	}
	p.ExpectCmd(205, "QUIT")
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
