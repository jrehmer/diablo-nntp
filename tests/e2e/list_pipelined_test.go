package e2e

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// A scan of the active file (NNListActiveScan() in dreaderd/list.c: LIST ACTIVE, LIST
// NEWSGROUPS, XGTITLE, NEWGROUPS) ends with NNCommand(), which starts the next command the
// client has already sent. It freed the scan's pattern (co_ListPat) after that call, and LIST
// and XPAT keep their own pattern in the same field. When the scan had taken more than one
// pass of the reader loop (a pass ends when the output buffer is full, about 7 KB) and the
// next command was not done in its first pass, the scan freed that command's pattern: an XPAT
// went on with none and the reader process died in wildmat(), a LIST with a pattern listed
// every group in the rest of its scan. The tests below send such a command in the same write
// as a long scan.

// pipedListPairs is how many pairs of groups newPipedListSite adds: g0000a.pipe, g0000b.pipe,
// g0001a.pipe ... g1999b.pipe. The two halves alternate in the active file, so a pattern that is
// lost in the middle of a scan shows in the reply; each half takes about 74 KB in LIST ACTIVE,
// more than the 62 KB a pass holds with BIG_MBUF (7 KB without), so a scan for it takes several
// passes on either build.
const pipedListPairs = 2000

// pipedListGroup is the name of the group of pair i in half 'a' or 'b'.
func pipedListGroup(i int, half byte) string { return fmt.Sprintf("g%04d%c.pipe", i, half) }

// pipedListHalf returns the groups of one half, sorted; the wildmat "g*<half>.pipe" matches them.
func pipedListHalf(half byte) []string {
	g := make([]string, 0, pipedListPairs)
	for i := 0; i < pipedListPairs; i++ {
		g = append(g, pipedListGroup(i, half))
	}
	return g
}

// pipedListAll returns every group of a piped-list site, sorted: both halves and the default
// groups e2e.test and e2e.other.
func pipedListAll() []string {
	all := append(append([]string{"e2e.other", "e2e.test"}, pipedListHalf('a')...), pipedListHalf('b')...)
	slices.Sort(all)
	return all
}

// newPipedListSite writes a reader site (readerforks 1: one reader process serves every
// client), adds the pipedListPairs pairs of groups with dgrpctl checkgroups (500 pairs in a run,
// a run of all takes most of the time a command gets; they get a creation time, so NEWGROUPS
// lists them) and starts dreaderd. It returns the site and the store of its spool server (group
// e2e.test).
func newPipedListSite(t *testing.T) (*Site, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	for from := 0; from < pipedListPairs; from += 500 {
		var cg strings.Builder
		for i := from; i < min(from+500, pipedListPairs); i++ {
			for _, half := range []byte{'a', 'b'} {
				fmt.Fprintf(&cg, "%s piped list group\n", pipedListGroup(i, half))
			}
		}
		s.WriteFile(t, "piped.groups", cg.String())
		s.Run(t, "dgrpctl", "checkgroups", "exec", filepath.Join(s.Dir, "piped.groups"))
	}
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
	return s, st
}

// pipedListNames returns the first field of each line of a LIST ACTIVE or NEWGROUPS reply.
func pipedListNames(lines []string) []string {
	var names []string
	for _, l := range lines {
		if f := strings.Fields(l); len(f) > 0 {
			names = append(names, f[0])
		}
	}
	return names
}

// checkPipedList fails t unless the group names got are those of want (sorted), each once.
// The message gives the counts and the first few names that should not be there.
func checkPipedList(t *testing.T, what string, got, want []string) {
	t.Helper()
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if slices.Equal(sorted, want) {
		return
	}
	var extra, twice []string
	for i, g := range sorted {
		if i > 0 && g == sorted[i-1] {
			twice = append(twice, g)
		} else if _, ok := slices.BinarySearch(want, g); !ok {
			extra = append(extra, g)
		}
	}
	missing := 0
	for _, w := range want {
		if _, ok := slices.BinarySearch(sorted, w); !ok {
			missing++
		}
	}
	t.Errorf("%s: %d groups, want %d: %d not asked for (first %q), %d missing, %d listed twice",
		what, len(got), len(want), len(extra), extra[:min(len(extra), 4)], missing, len(twice))
}

// pipedListLost returns the lines of the site's general log that say a reader process was
// lost. A reader process that dies (SIGSEGV with the default readercrash none) is reported by
// the dreaderd main process as "Lost reader process <pid>"; wait (if not 0) gives it that long
// to do so.
func pipedListLost(s *Site, wait time.Duration) []string {
	if wait > 0 {
		testkit.Poll(wait, func() bool { return strings.Contains(generalLog(s), "Lost reader process") })
	}
	var lost []string
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "Lost reader process") || strings.Contains(l, "crash handler") {
			lost = append(lost, l)
		}
	}
	return lost
}

// TestReaderListThenXpatPipelined: e2e.test holds 120 articles, the site 4002 groups. GROUP
// e2e.test, LIST ACTIVE and XPAT Subject 1-120 * in one write: LIST ACTIVE (148 KB) takes
// several passes, and its last pass starts the XPAT, which handles 50 article numbers a pass
// (OverviewRangeCanContinue() in dreaderd/xover.c), so it goes on in later passes. The LIST
// freed the XPAT's pattern when its first pass returned, and the next pass of the XPAT called
// wildmat() with a NULL pattern. The replies must be whole: 211, the 4002 groups, 221 and the
// line of every article; then DATE on the same connection gets 111 (the same reader process
// goes on), a second client gets 200 and 111 for DATE, and the general log has no lost reader
// process.
func TestReaderListThenXpatPipelined(t *testing.T) {
	const arts = 120
	s, st := newPipedListSite(t)
	var feed [][]string
	var want []string
	for i := 1; i <= arts; i++ {
		subject := fmt.Sprintf("piped xpat %03d", i)
		feed = append(feed, newArticle(msgID(t), "e2e.test", subject, "body"))
		want = append(want, fmt.Sprintf("%d %s", i, subject))
	}
	feedReader(t, s, st, "e2e.test", feed...)
	waitGroup(t, s, fmt.Sprintf("211 %d 1 %d", arts, arts))

	c := s.Reader(t)
	defer c.Close()
	c.MustSend(fmt.Sprintf("GROUP e2e.test\r\nLIST ACTIVE\r\nXPAT Subject 1-%d *\r\n", arts))
	c.ExpectStatus(211, "GROUP e2e.test")
	c.ExpectStatus(215, "LIST ACTIVE")
	checkPipedList(t, "LIST ACTIVE (pipelined with XPAT)", pipedListNames(c.ReadDotLines()), pipedListAll())
	c.ExpectStatus(221, "XPAT Subject after LIST ACTIVE")
	got, err := c.TryReadDotLines()
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("XPAT Subject 1-%d * after LIST ACTIVE: %d lines (last %q), %v; want %d lines and the final \".\"",
			arts, len(got), got[max(len(got)-1, 0):], err, arts)
	}
	if code, line, err := c.TryCmd("DATE"); code != 111 {
		t.Errorf("DATE after the XPAT on the same connection: %q %v, want 111", line, err)
	}

	n, err := client.TryDial(s.Addr, testkit.Deadline())
	if err != nil {
		t.Errorf("a second client: %v", err)
	} else {
		defer n.Close()
		if !strings.HasPrefix(n.Greeting, "200") {
			t.Errorf("a second client: greeting %q, want 200", n.Greeting)
		} else if code, line, err := n.TryCmd("DATE"); code != 111 {
			t.Errorf("a second client: DATE %q %v, want 111", line, err)
		}
	}
	wait := time.Duration(0)
	if t.Failed() {
		wait = 5 * time.Second // the main process may log the lost reader a moment later
	}
	if lost := pipedListLost(s, wait); len(lost) > 0 {
		t.Errorf("general log: %q, want no lost reader process", lost)
	}
}

// TestReaderListPatternAfterList: LIST ACTIVE g*a.pipe, LIST ACTIVE g*b.pipe, LIST ACTIVE
// g*a.pipe and DATE in one write. Each LIST takes several passes; the last pass of one starts
// the next, whose scan goes on in later passes. The end of the first freed the pattern of the
// second, which then listed every group in the rest of its scan (and so on down the line).
// Each list must have the 2000 groups of its half, each once and no other, then DATE gets 111.
func TestReaderListPatternAfterList(t *testing.T) {
	s, _ := newPipedListSite(t)
	cmds := []struct {
		pat  string
		half byte
	}{{"g*a.pipe", 'a'}, {"g*b.pipe", 'b'}, {"g*a.pipe", 'a'}}
	var b strings.Builder
	for _, x := range cmds {
		b.WriteString("LIST ACTIVE " + x.pat + "\r\n")
	}
	b.WriteString("DATE\r\n")
	c := s.Reader(t)
	defer c.Close()
	c.MustSend(b.String())
	for i, x := range cmds {
		what := fmt.Sprintf("LIST ACTIVE %s (%d of %d, pipelined)", x.pat, i+1, len(cmds))
		c.ExpectStatus(215, what)
		checkPipedList(t, what, pipedListNames(c.ReadDotLines()), pipedListHalf(x.half))
	}
	c.ExpectStatus(111, "DATE after the pipelined lists")
}

// TestReaderNewgroupsThenListPattern: NEWGROUPS 20000101 000000 GMT and LIST ACTIVE with a
// pattern in one write, twice on one connection. The first NEWGROUPS of the reader process
// builds the creation-time cache while it scans the active file (ACMODE_WRITE in
// dreaderd/list.c); the second finds the cache up to date and walks it (ACMODE_READ), which
// lists the groups in another order: that order must differ, or the test did not reach the
// walk. Each NEWGROUPS lists the 4002 groups (76 KB, several passes also with BIG_MBUF),
// and its end started the LIST and then freed the LIST's pattern: the LIST listed every group in the rest of its scan.
// Each reply must list its own groups, each once: all of them for NEWGROUPS, the 2000 of the
// pattern's half for LIST ACTIVE. DATE then gets 111.
func TestReaderNewgroupsThenListPattern(t *testing.T) {
	s, _ := newPipedListSite(t)
	all := pipedListAll()
	c := s.Reader(t)
	defer c.Close()
	var orders [][]string
	for _, x := range []struct {
		note string
		pat  string
		half byte
	}{
		{"building the cache", "g*b.pipe", 'b'},
		{"walking the cache", "g*a.pipe", 'a'},
	} {
		c.MustSend("NEWGROUPS 20000101 000000 GMT\r\nLIST ACTIVE " + x.pat + "\r\n")
		c.ExpectStatus(231, "NEWGROUPS ("+x.note+")")
		names := pipedListNames(c.ReadDotLines())
		checkPipedList(t, "NEWGROUPS 20000101 000000 GMT ("+x.note+")", names, all)
		orders = append(orders, names)
		what := "LIST ACTIVE " + x.pat + " after NEWGROUPS (" + x.note + "), pipelined"
		c.ExpectStatus(215, what)
		checkPipedList(t, what, pipedListNames(c.ReadDotLines()), pipedListHalf(x.half))
	}
	if slices.Equal(orders[0], orders[1]) {
		t.Errorf("the second NEWGROUPS listed the groups in the order of the first (the active file): it did not walk the creation-time cache")
	}
	c.ExpectCmd(111, "DATE")
}
