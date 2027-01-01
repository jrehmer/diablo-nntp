package e2e

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// The wildmat of LIST ACTIVE, LIST NEWSGROUPS, LIST ACTIVE.TIMES and XGTITLE is matched against
// every active group (NNListActiveScan() in dreaderd/list.c). readerlistmaxlen bounds its length
// (default 497 bytes, the longest argument of RFC 3977 3.1), and a pass of the scan looks at a
// bounded number of active records before the reader process serves its other clients again.

// listCommands are the commands whose wildmat readerlistmaxlen bounds, with their reply code.
var listCommands = []struct {
	cmd  string
	code int
}{
	{"LIST ACTIVE", 215},
	{"LIST NEWSGROUPS", 215},
	{"LIST ACTIVE.TIMES", 215},
	{"XGTITLE", 282},
}

// listWildmat returns a wildmat of n bytes that matches e2e.test and no other group of a
// default reader site (e2e.test, e2e.other): "e2e.t" and n-5 '*'.
func listWildmat(n int) string { return "e2e.t" + strings.Repeat("*", n-5) }

// listGroupNames returns the first field of each line of a LIST, XGTITLE or NEWGROUPS reply.
func listGroupNames(lines []string) []string {
	var names []string
	for _, l := range lines {
		if f := strings.Fields(l); len(f) > 0 {
			names = append(names, f[0])
		}
	}
	return names
}

// checkListWildmat sends cmd with the wildmat w. refused: the reply must be "501 Argument too
// long"; else it must be code with e2e.test as the only group. A list that comes instead of the
// 501 is read, so the connection stays in step. Then DATE must get 111: the connection goes on.
func checkListWildmat(t *testing.T, c *client.Conn, cmd string, code int, w string, refused bool) {
	t.Helper()
	got, line, err := c.TryCmd("%s %s", cmd, w)
	if err != nil {
		t.Fatalf("%s with a %d-byte wildmat: %q %v", cmd, len(w), line, err)
	}
	var names []string
	if got/100 == 2 {
		names = listGroupNames(c.ReadDotLines())
	}
	switch {
	case refused && (got != 501 || !strings.Contains(line, "Argument too long")):
		t.Errorf("%s with a %d-byte wildmat: %q (groups %q), want 501 Argument too long", cmd, len(w), line, names)
	case !refused && (got != code || !slices.Equal(names, []string{"e2e.test"})):
		t.Errorf("%s with a %d-byte wildmat: %q, groups %q, want %d and e2e.test", cmd, len(w), line, names, code)
	}
	c.ExpectCmd(111, "DATE")
}

// TestReaderListWildmatMaxLen: without readerlistmaxlen in diablo.config (the default, 497),
// LIST ACTIVE, LIST NEWSGROUPS, LIST ACTIVE.TIMES and XGTITLE with a 498-byte wildmat get
// "501 Argument too long" and the connection goes on (DATE gets 111); with a 497-byte wildmat
// they get 215 (XGTITLE 282) and list e2e.test. "drcmd config readerlistmaxlen" shows
// "readerlistmaxlen: 497".
func TestReaderListWildmatMaxLen(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	if out, err := s.TryRun("drcmd", "config", "readerlistmaxlen"); !strings.Contains(out, "readerlistmaxlen: 497\n") {
		t.Errorf("drcmd config readerlistmaxlen: %q %v, want readerlistmaxlen: 497", out, err)
	}
	c := s.Reader(t)
	defer c.Close()
	for _, lc := range listCommands {
		checkListWildmat(t, c, lc.cmd, lc.code, listWildmat(498), true)
		checkListWildmat(t, c, lc.cmd, lc.code, listWildmat(497), false)
	}
}

// TestReaderListWildmatMaxLenOption: with readerlistmaxlen 100 the four commands refuse a
// 101-byte wildmat with 501 and serve a 100-byte one; with readerlistmaxlen 0 (no limit) they
// serve a 100,000-byte wildmat (215, XGTITLE 282, e2e.test listed).
func TestReaderListWildmatMaxLenOption(t *testing.T) {
	for _, tc := range []struct {
		limit string
		ok    int // longest wildmat served
		long  int // a longer one: refused unless 0
	}{
		{"100", 100, 101},
		{"0", 100000, 0},
	} {
		t.Run(tc.limit, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool,
				Config: map[string]string{"readerlistmaxlen": tc.limit}})
			c := s.Reader(t)
			defer c.Close()
			for _, lc := range listCommands {
				if tc.long > 0 {
					checkListWildmat(t, c, lc.cmd, lc.code, listWildmat(tc.long), true)
				}
				checkListWildmat(t, c, lc.cmd, lc.code, listWildmat(tc.ok), false)
			}
		})
	}
}

// listScanGroups is how many groups newListScanSite adds.
const listScanGroups = 3000

// listScanGroup is the name of the i-th added group, g00000.list .. g02999.list.
func listScanGroup(i int) string { return fmt.Sprintf("g%05d.list", i) }

// newListScanSite writes a reader site (readerforks 1) with options o (and a spool server of
// its own unless o.Spool is set), adds listScanGroups groups with a description and a creation
// time, and starts dreaderd. dgrpctl checkgroups adds them, 1000 a run, as
// TestReaderNewnewsManyPlainNamesAndWild does: a run removes the groups of its first group's
// hierarchy that are not in its list, and each name here is a hierarchy of its own, so no run
// removes a group of another.
func newListScanSite(t *testing.T, o ReaderOptions) *Site {
	t.Helper()
	const chunk = 1000
	if o.Spool == nil {
		_, o.Spool = spoolStore(t)
	}
	o.NoStart = true
	s := NewReaderSite(t, o)
	for from := 0; from < listScanGroups; from += chunk {
		var cg strings.Builder
		for i := from; i < from+chunk && i < listScanGroups; i++ {
			fmt.Fprintf(&cg, "%s scan group %d\n", listScanGroup(i), i)
		}
		s.WriteFile(t, "bulk.groups", cg.String())
		s.Run(t, "dgrpctl", "checkgroups", "exec", filepath.Join(s.Dir, "bulk.groups"))
	}
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
	return s
}

// listProbe connects to the reader, reads the greeting and asks for the DATE; it returns how long
// that took, which is what another client of a reader process busy with a LIST waits.
func listProbe(t *testing.T, addr string) time.Duration {
	t.Helper()
	start := time.Now()
	nc, err := net.DialTimeout("tcp", addr, 60*time.Second)
	if err != nil {
		t.Fatalf("probe connection: %v", err)
	}
	defer nc.Close()
	nc.SetDeadline(start.Add(60 * time.Second))
	r := bufio.NewReader(nc)
	if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "20") {
		t.Fatalf("probe greeting %q %v after %v", l, err, time.Since(start))
	}
	if _, err := nc.Write([]byte("DATE\r\n")); err != nil {
		t.Fatalf("probe DATE: %v", err)
	}
	if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "111 ") {
		t.Fatalf("probe DATE: %q %v after %v", l, err, time.Since(start))
	}
	took := time.Since(start)
	// the QUIT ends the session before the next probe connects (readerthreads)
	if _, err := nc.Write([]byte("QUIT\r\n")); err == nil {
		r.ReadString('\n')
	}
	return took
}

// TestReaderListScanYields: readerlistmaxlen 0 (no limit), readerforks 1 and 3000 more groups.
// A LIST ACTIVE whose 999,000-byte wildmat matches no group writes nothing before its final ".",
// so the output buffer never ended a pass of the scan: one pass went through the whole active
// file, a match over the whole wildmat for each group, and another client of the reader process
// waited for the end of it. Now a pass looks at about 128 KiB of wildmat, and at one group when
// the wildmat is longer, as here. The reader serves its other clients between passes.
//
// While the LIST runs, the test connects again and again (50 ms apart), reads the greeting and
// asks for the DATE (listProbe). The longest of these must take less than a quarter of the
// LIST's own time. Without the bounded passes one probe waits for the rest of the scan, nearly
// all of the LIST's time, on a host of any speed. The bound has no fixed part: a slow or loaded
// host makes both the LIST and the probes slower, and a fixed bound (it was 1 s) would fail
// there with the bounded passes in place. On the Debian test VM (4 CPU) the LIST took 2.24 s
// with the bounded passes and had 24 probes, median 49 ms, the longest 50 ms (0.7 ms before the
// LIST), a quarter of the LIST 11 times the longest probe; in earlier runs on that VM the LIST
// took 4.3 to 5.3 s and its longest probe 43 to 48 ms. Without the bounded passes one probe
// waits for the rest of the scan (below). The LIST must end with 215 and an empty list.
//
// On main the test fails at once: dreaderd does not start with readerlistmaxlen, an option it
// does not know. Main has no limit on the wildmat, so without that line the LIST runs there,
// and one probe waited 4.2 to 4.4 s (one pass of the scan went through the whole active file).
// With the option and without the bounded passes (the first version of this change) the one
// probe during the LIST waited 4.06 s of its 4.06 s.
func TestReaderListScanYields(t *testing.T) {
	const (
		patLen  = 999000 // the line stays within CLIENT_MAXLINE (1 MiB)
		gap     = 50 * time.Millisecond
		listMax = 120 * time.Second
	)
	s := newListScanSite(t, ReaderOptions{Config: map[string]string{
		"readerlistmaxlen": "0",
		"readerthreads":    "16", // room for the probes' sessions while they close
	}})

	var idle time.Duration
	for range 3 {
		idle = max(idle, listProbe(t, s.Addr))
	}

	nc, err := net.DialTimeout("tcp", s.Addr, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	r := bufio.NewReaderSize(nc, 1<<16)
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "20") {
		t.Fatalf("greeting %q %v", l, err)
	}
	// no group name has an upper case X
	line := "LIST ACTIVE " + strings.Repeat("*", patLen-1) + "X\r\n"
	start := time.Now()
	nc.SetDeadline(start.Add(listMax))
	if _, err := nc.Write([]byte(line)); err != nil {
		t.Fatalf("writing the LIST ACTIVE line (%d bytes): %v", len(line), err)
	}

	type listReply struct {
		status string
		lines  []string
		err    error
		took   time.Duration
	}
	done := make(chan listReply, 1)
	go func() {
		var res listReply
		res.status, res.err = r.ReadString('\n')
		for res.err == nil {
			l, err := r.ReadString('\n')
			if err != nil {
				res.err = err
				break
			}
			if l == ".\r\n" {
				break
			}
			res.lines = append(res.lines, l)
		}
		res.took = time.Since(start)
		done <- res
	}()

	var probes []time.Duration
	var res listReply
	for finished := false; !finished; {
		probes = append(probes, listProbe(t, s.Addr))
		select {
		case res = <-done:
			finished = true
		case <-time.After(gap):
		}
	}
	slices.Sort(probes)
	worst := probes[len(probes)-1]
	t.Logf("LIST ACTIVE with a %d-byte wildmat over %d groups took %v; %d probes during it, median %v, the longest %v (before it: %v)",
		patLen, listScanGroups+2, res.took, len(probes), probes[len(probes)/2], worst, idle)
	if res.err != nil || !strings.HasPrefix(res.status, "215 ") || len(res.lines) != 0 {
		t.Errorf("LIST ACTIVE with a %d-byte wildmat: %q, lines %q, %v; want 215 and an empty list", patLen, res.status, res.lines, res.err)
	}
	if worst >= res.took/4 {
		t.Errorf("another client of the reader process waited %v, a quarter or more of the LIST ACTIVE's own %v, for its greeting and DATE", worst, res.took)
	}
}

// rewriteDactive rewrites the dactive.kp of a site that is not running: the control line with
// its append count set to 0FFFFFFF, the value a new file and an interrupted sort have, so that
// dreaderd sorts the file when it opens it, as after a hand edit; then rows writes the rows,
// given the site's own records (e2e.test, e2e.other) to put where it wants them. A deleted row
// is one as KPDBDelete() leaves it: the status byte '-', the rest of the record as it was (here
// a name, S=y and, for a long one, a field X of x's). Every replacement of a record by a longer
// or shorter one leaves such a row until the file is trimmed (dkp -t,
// samples/adm/biweekly.atrim). Millions of them made by dgrpctl would take hours (an append
// resorts the file every 128 appends), so the tests write them.
func rewriteDactive(t *testing.T, s *Site, rows func(w *bufio.Writer, records string)) {
	t.Helper()
	data := s.ReadFile(t, "dactive.kp")
	nl := strings.IndexByte(data, '\n')
	if nl != 34 || !strings.HasPrefix(data, "$V") {
		t.Fatalf("dactive.kp: control line %q, want $Vvv.vv aaaaaaaa mmmmmmmm cccccccc", data[:max(nl, 0)])
	}
	f, err := os.Create(filepath.Join(s.Dir, "dactive.kp"))
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	w.WriteString(data[:26] + "0FFFFFFF" + data[34:nl+1])
	rows(w, data[nl+1:])
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// writeDeletedRuns rewrites dactive.kp (rewriteDactive) with lead short deleted rows (32 bytes
// each) before the site's records, tail after them, then the valid group zz.after. Nothing but
// short deleted rows between the records: a pass that stops only after a number of records
// (LIST_PASS_RECORDS) walks a whole run in one go.
func writeDeletedRuns(t *testing.T, s *Site, lead, tail int) {
	t.Helper()
	rewriteDactive(t, s, func(w *bufio.Writer, records string) {
		for i := 0; i < lead; i++ {
			fmt.Fprintf(w, "-00000000.0000:del.a%07d S=y\n", i)
		}
		w.WriteString(records)
		for i := 0; i < tail; i++ {
			fmt.Fprintf(w, "-00000000.0000:del.b%07d S=y\n", i)
		}
		w.WriteString("+00000000.0000:zz.after NB=0000000001 NE=0000000000 S=y\n")
	})
}

// writeMixedDeletedRows rewrites dactive.kp (rewriteDactive) and returns the valid groups it
// added. In this order (about 45 MB):
//
//   - 100,000 short deleted rows (32 bytes) before the site's records: the first step of the
//     scan (KPDBScanFirstMax()) starts in a run;
//   - the site's records;
//   - 2,000 valid groups zz.m0000 .. zz.m1999, each followed by 0-4 short deleted rows (i % 5),
//     and after every 100th group a deleted row of 64 KiB: deleted rows between records;
//   - 1,000 long deleted rows of 4-64 KiB (4096 * (1 + i % 16) bytes), each followed by a valid
//     group zz.l0000 .. zz.l0999, and after zz.l0500 a deleted row of 1.5 MiB, more than a
//     pass's budget, followed by the valid group zz.huge: a pass that runs out of its budget in
//     this stretch stops on a long row, and the row after it is a valid group;
//   - 100,000 short deleted rows, then the valid group zz.after.
func writeMixedDeletedRows(t *testing.T, s *Site) []string {
	t.Helper()
	const (
		lead     = 100000
		mixed    = 2000
		long     = 1000
		hugeAt   = 500
		huge     = 1536 * 1024
		tail     = 100000
		mixedBig = 64 * 1024
	)
	var groups []string
	rewriteDactive(t, s, func(w *bufio.Writer, records string) {
		pad := strings.Repeat("x", huge)
		short := 0
		deleted := func() { fmt.Fprintf(w, "-00000000.0000:del.s%07d S=y\n", short); short++ }
		longs := 0
		longRow := func(size int) {
			head := fmt.Sprintf("-00000000.0000:del.l%07d S=y X=", longs)
			longs++
			w.WriteString(head)
			w.WriteString(pad[:size-len(head)-1])
			w.WriteString("\n")
		}
		for i := 0; i < lead; i++ {
			deleted()
		}
		w.WriteString(records)
		for i := 0; i < mixed; i++ {
			g := fmt.Sprintf("zz.m%04d", i)
			groups = append(groups, g)
			fmt.Fprintf(w, "+00000000.0000:%s NB=0000000001 NE=0000000000 S=y\n", g)
			for j := 0; j < i%5; j++ {
				deleted()
			}
			if i%100 == 99 {
				longRow(mixedBig)
			}
		}
		valid := func(g string) {
			groups = append(groups, g)
			fmt.Fprintf(w, "+00000000.0000:%s NB=0000000001 NE=0000000000 S=y\n", g)
		}
		for i := 0; i < long; i++ {
			longRow(4096 * (1 + i%16))
			valid(fmt.Sprintf("zz.l%04d", i))
			if i == hugeAt {
				longRow(huge)
				valid("zz.huge")
			}
		}
		for i := 0; i < tail; i++ {
			deleted()
		}
		w.WriteString("+00000000.0000:zz.after NB=0000000001 NE=0000000000 S=y\n")
		groups = append(groups, "zz.after")
	})
	return groups
}

// TestReaderListDeletedRowsMixed: content only, no timing. dactive.kp has short and long
// deleted rows before, between and after its 3,004 records, with one deleted row larger than a
// pass's budget (writeMixedDeletedRows). LIST ACTIVE must answer 215 and list every group once
// and nothing else; LIST ACTIVE zz.m*<d>, for each digit d, the 200 zz.m groups whose number
// ends in d, each once. What the placements catch:
//
//   - a resume that steps over the row after the one a pass stopped on (the deleted row
//     KPDBScanNextMax() returned when the budget ran out), two rows instead of one: zz.huge is
//     dropped, whatever was charged before, as the 1.5 MiB row before it exceeds a whole
//     budget and a pass always stops on it; so is the zz.l group after each long row a pass of
//     LIST ACTIVE stopped on (the stretch has some 36 MB of long rows, so some 35 stops);
//   - a resume at the right row but with the stop row's length kept for the next step: after
//     the 1.5 MiB row it lists zz.huge and then jumps about 1.5 MiB on, so some 44 zz.l groups
//     are not listed; after a shorter stop row it jumps that row's length past the next group;
//   - a resume that starts again at the last valid record before the stop instead of after the
//     stop row: that group is listed twice;
//   - a pass that ends after LIST_PASS_RECORDS records but moves past the record it has not
//     looked at, or looks at it again: the group at that boundary is dropped or repeated. The
//     scans with a pattern match few groups and write little, so their passes end at the
//     1000-record bound among the zz.m groups (the deleted rows there stay under the byte
//     budget), at the same records in all ten scans; the group at each boundary is in one of
//     the ten lists (as in TestReaderListScanComplete).
//
// A resume that goes back to the start of the run of deleted rows it stopped in never gets past
// a run longer than a budget: the 100,000-row runs before the records and at the end, and the
// 1.5 MiB row, a run of one row longer than a budget on its own (the 4-64 KiB rows of the
// stretch are passed on the next try). The LIST does not end, and the test fails on the
// client's deadline, as TestReaderListDeletedRowsYield does.
//
// Not caught here: how much a row is charged, or a budget that is reset or never runs out.
// They move or remove the stop points but list the same groups; the timing test
// (TestReaderListDeletedRowsYield) sees a scan that does not stop. It passes on main and on
// the change before the bounded walk too (their scans do not stop in runs of deleted rows);
// it guards the bounded walk.
func TestReaderListDeletedRowsMixed(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	added := writeMixedDeletedRows(t, s)
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])

	all := append([]string{"e2e.other", "e2e.test"}, added...)
	slices.Sort(all)
	type listCase struct {
		cmd  string
		want []string
	}
	cases := []listCase{{"LIST ACTIVE", all}}
	for d := 0; d < 10; d++ {
		var g []string
		for _, n := range added {
			if strings.HasPrefix(n, "zz.m") && strings.HasSuffix(n, fmt.Sprint(d)) {
				g = append(g, n)
			}
		}
		cases = append(cases, listCase{fmt.Sprintf("LIST ACTIVE zz.m*%d", d), g})
	}
	c := s.Reader(t)
	defer c.Close()
	for _, tc := range cases {
		c.ExpectCmd(215, "%s", tc.cmd)
		checkListOnce(t, tc.cmd+" over the mixed deleted rows", listGroupNames(c.ReadDotLines()), tc.want)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderListDeletedRowsYield: dactive.kp has 100,000 short deleted rows before its records
// (e2e.test, e2e.other) and 2,400,000 after them, then the record zz.after (writeDeletedRuns;
// about 80 MB), nothing else between them. readerforks 1. A pass of the LIST scan stopped
// after LIST_PASS_RECORDS records, but KPDBScanNext() walks a run of deleted rows in one call,
// so a whole run was one pass and the other clients of the reader process waited for it. Now a
// pass steps over no more than about LIST_PASS_SKIPBYTES (1 MiB) of deleted rows
// (KPDBScanNextMax() in lib/kpdb.c), some 80 passes for this file. Long rows and rows between
// records are TestReaderListDeletedRowsMixed's (content only).
//
// Another client, connected before, asks for the DATE again and again while LIST ACTIVE runs,
// the next one as soon as the last is answered. (With a pause of 2 ms between them, which takes
// 10-20 ms on NetBSD, only 2 or 3 were sent there during a LIST of 19-39 ms.) The LIST runs
// three times on one connection. A run passes when at least listYieldMinDates (4) DATEs were
// answered while the LIST ran (their answer came before the LIST's final "."; one sent after it
// is not counted) and the median wait of those DATEs is
// below a quarter of the LIST's own time (no fixed bound, as in TestReaderListScanYields: a
// slow or loaded host slows both); at least 2 of the 3 runs must pass. Each LIST must end with
// 215 and list e2e.other, e2e.test and zz.after, each once.
//
// Why the scan without the bounded walk cannot pass: with only three records in the file, it
// takes the LIST in one round of the reader loop, the round that reads the command: the first
// step walks the 100,000 leading rows, the pass looks at the three records (far from 1000) and
// writes three lines (far from the output buffer), and walks the 2,400,000 rows in between in
// the same call. A DATE is answered only before that round or after it. The DATEs are sent one
// at a time, so at most the first gets in before the LIST's command is read, and the next waits
// for the whole walk: at most 2 are counted (3 if the two clocks are skewed by a DATE), against 4, and the median of 2 is the long one,
// about the LIST's time against a quarter of it. This holds on any host. The data must stay
// like that: valid records between the runs (as in writeMixedDeletedRows) end that scan's
// passes after 1000 records, and it then answers several DATEs fast before the long walk
// (pool runs with the mixed data: 1-4 DATEs, medians 0.26-2.4 ms, one run on main counted as
// ok).
//
// The longest wait is logged, not asserted. The test VMs of the mbox-mo1 pool have a CPU quota
// of 50 ms per 100 ms for each vCPU (libvirt cputune): a vCPU that runs more than 50 ms in a
// period is paused for the rest of it, and a DATE that waits on the reader then waits up to
// about 50 ms. The reader shares the vCPUs with the test's own DATE loop and the Go runtime; in
// pool runs with this layout (four Debian 12 VMs, three LISTs each) 5 of 12 LISTs had a longest
// wait of 46-53 ms, the other 7 had 0.42-8.1 ms. An assertion on the single longest wait would
// test the quota, not dreaderd. The price: one long stall amid many short passes (say one
// unbounded walk left in an otherwise bounded scan) keeps the count and the median and is not
// caught here.
//
// When a pass stopped after 1000 deleted rows, the LIST took about 2,500 passes, a round of the
// reader loop each, and 60-107 ms where the walk alone took 27-35 ms. With the bound in bytes
// the pool runs with this layout had LISTs of 22-175 ms, 9-26 DATEs answered during each (sent
// 2 ms apart then), medians of 0.23-0.75 ms. On main and on the change before the bounded walk
// 0-1 DATEs were answered during each LIST (0 of 12 runs ok), and the test fails there.
func TestReaderListDeletedRowsYield(t *testing.T) {
	const runs = 3
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	writeDeletedRuns(t, s, 100000, 2400000)
	want := []string{"e2e.other", "e2e.test", "zz.after"}
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])

	dial := func() (net.Conn, *bufio.Reader) {
		nc, err := net.DialTimeout("tcp", s.Addr, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { nc.Close() })
		r := bufio.NewReader(nc)
		nc.SetDeadline(time.Now().Add(20 * time.Second))
		if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "20") {
			t.Fatalf("greeting %q %v", l, err)
		}
		return nc, r
	}
	pc, pr := dial()
	// date sends a DATE and returns how long its answer took and when it came
	date := func() (time.Duration, time.Time) {
		start := time.Now()
		pc.SetDeadline(start.Add(60 * time.Second))
		if _, err := pc.Write([]byte("DATE\r\n")); err != nil {
			t.Fatalf("probe DATE: %v", err)
		}
		if l, err := pr.ReadString('\n'); err != nil || !strings.HasPrefix(l, "111 ") {
			t.Fatalf("probe DATE: %q %v after %v", l, err, time.Since(start))
		}
		end := time.Now()
		return end.Sub(start), end
	}
	idle, _ := date()
	lc, lr := dial()

	passed := 0
	for run := 1; run <= runs; run++ {
		type listReply struct {
			status string
			lines  []string
			err    error
			end    time.Time
		}
		done := make(chan listReply, 1)
		start := time.Now()
		lc.SetDeadline(start.Add(120 * time.Second))
		if _, err := lc.Write([]byte("LIST ACTIVE\r\n")); err != nil {
			t.Fatalf("LIST ACTIVE: %v", err)
		}
		go func() {
			var res listReply
			res.status, res.err = lr.ReadString('\n')
			for res.err == nil {
				l, err := lr.ReadString('\n')
				if err != nil {
					res.err = err
					break
				}
				if l == ".\r\n" {
					break
				}
				res.lines = append(res.lines, l)
			}
			res.end = time.Now()
			done <- res
		}()
		type probe struct {
			wait time.Duration
			at   time.Time
		}
		var all []probe
		var res listReply
		for finished := false; !finished; {
			wait, at := date()
			all = append(all, probe{wait, at})
			select {
			case res = <-done:
				finished = true
			default: // no pause: see the comment above
			}
		}
		took := res.end.Sub(start)
		var probes []time.Duration // answered before the LIST's final "."
		for _, p := range all {
			if !p.at.After(res.end) {
				probes = append(probes, p.wait)
			}
		}
		slices.Sort(probes)
		var worst, median time.Duration
		if len(probes) > 0 {
			worst = probes[len(probes)-1]
			median = probes[len(probes)/2] // the upper one of an even count
		}
		ok := len(probes) >= listYieldMinDates && median < took/4
		t.Logf("run %d: LIST ACTIVE took %v; %d DATEs answered during it (want >= %d; %d sent), median %v (want < %v), the longest %v (not asserted; before: %v); pass: %v",
			run, took, len(probes), listYieldMinDates, len(all), median, took/4, worst, idle, ok)
		if res.err != nil || !strings.HasPrefix(res.status, "215 ") {
			t.Fatalf("run %d: LIST ACTIVE: %q %v, want 215", run, res.status, res.err)
		}
		checkListOnce(t, fmt.Sprintf("run %d: LIST ACTIVE over the deleted rows", run), listGroupNames(res.lines), want)
		if ok {
			passed++
		}
	}
	if passed < 2 {
		t.Errorf("%d of %d runs had %d or more DATEs answered during the LIST ACTIVE with a median wait below a quarter of the LIST's time; want 2 or more: the reader process did not serve its other client while it walked the deleted rows",
			passed, runs, listYieldMinDates)
	}
}

// listYieldMinDates is how many DATEs TestReaderListDeletedRowsYield wants answered during a
// LIST. Its DATE loop sends the next one when the last is answered, so a reader that serves it
// between passes (some 80 for this file) answers far more than 4. Without the bounded walk, and
// with this test's data (short deleted rows only between the records), at most 2 are answered
// during the LIST (pool runs: 0-2): the first DATE can get in before the LIST's command is read, the
// next waits for the whole walk.
// A minimum that grows with the LIST's time was not taken: a quota pause (up to 50 ms, see the
// test) takes DATEs out of a LIST without making the scan any worse.
const listYieldMinDates = 4

// TestReaderListScanComplete: 3000 more groups, so a scan takes several passes, each ended by
// the output buffer, after LIST_PASS_RECORDS (1000) records or after about LIST_PASS_SKIPBYTES
// of deleted rows, whichever comes first; the next pass starts at the record the last one did
// not look at. Each reply must list every group it
// should once and no other. The groups are split by the last digit of their number: a pass
// boundary falls on some group, and the reply for that group's digit shows it if the group is
// lost or listed twice there. A LIST for one digit (about 100 lines of 37 bytes per 1000
// records) and a NEWGROUPS for three (about 300 lines of 20 bytes) stay below the output buffer
// (7 KB without BIG_MBUF), so their passes end after 1000 records.
//
// From 127.0.0.1 (no listgroups): LIST ACTIVE without a wildmat (all 3002 groups; its passes
// end at the output buffer); LIST ACTIVE g*<d>.list for each digit d (300 groups); LIST
// NEWSGROUPS, LIST ACTIVE.TIMES and XGTITLE g*0.list; and LIST ACTIVE g*0.list sent in one
// write with DATE and QUIT, which get 111 and 205 after the list. From 127.0.0.2 to 127.0.0.5,
// whose listgroups are the digits 0-2, 3-5, 6-8 and 9: LIST ACTIVE from 127.0.0.2 lists its 900
// groups; for each address dgrpctl adds a group outside every listgroups, which leaves the
// creation-time cache of NEWGROUPS out of date, then a NEWGROUPS scans the active file while it
// builds the cache and a second one walks the cache.
func TestReaderListScanComplete(t *testing.T) {
	type reader struct {
		ip     string
		digits []int
	}
	readers := []reader{{"127.0.0.2", []int{0, 1, 2}}, {"127.0.0.3", []int{3, 4, 5}},
		{"127.0.0.4", []int{6, 7, 8}}, {"127.0.0.5", []int{9}}}
	var access strings.Builder
	access.WriteString("vserverdef DEFAULT\n    hostname " + PathHost + "\nend\nreaderdef rp\n    read yes\nend\n")
	for i, r := range readers {
		fmt.Fprintf(&access, "groupdef digits%d\n", i)
		for _, d := range r.digits {
			fmt.Fprintf(&access, "    group g*%d.list\n", d)
		}
		fmt.Fprintf(&access, "end\nreaderdef digits%d\n    read yes\n    listgroups digits%d\nend\n", i, i)
	}
	access.WriteString("access 127.0.0.1 rp\n")
	for i, r := range readers {
		fmt.Fprintf(&access, "access %s digits%d\n", r.ip, i)
	}
	s := newListScanSite(t, ReaderOptions{Access: access.String()})

	all := []string{"e2e.other", "e2e.test"}
	byDigit := make([][]string, 10)
	for i := 0; i < listScanGroups; i++ {
		all = append(all, listScanGroup(i))
		byDigit[i%10] = append(byDigit[i%10], listScanGroup(i))
	}
	slices.Sort(all)
	digits := func(ds []int) []string {
		var g []string
		for _, d := range ds {
			g = append(g, byDigit[d]...)
		}
		slices.Sort(g)
		return g
	}
	list := func(ip, cmd string, code int, want []string, note string) {
		t.Helper()
		c := s.dialFrom(t, ip)
		c.ExpectCmd(code, "%s", cmd)
		checkListOnce(t, cmd+" from "+ip+note, listGroupNames(c.ReadDotLines()), want)
		c.ExpectCmd(205, "QUIT")
	}

	list("127.0.0.1", "LIST ACTIVE", 215, all, "")
	for d := 0; d < 10; d++ {
		list("127.0.0.1", fmt.Sprintf("LIST ACTIVE g*%d.list", d), 215, byDigit[d], "")
	}
	list("127.0.0.1", "LIST NEWSGROUPS g*0.list", 215, byDigit[0], "")
	list("127.0.0.1", "LIST ACTIVE.TIMES g*0.list", 215, byDigit[0], "")
	list("127.0.0.1", "XGTITLE g*0.list", 282, byDigit[0], "")
	list(readers[0].ip, "LIST ACTIVE", 215, digits(readers[0].digits), "")
	for i, r := range readers {
		// a new group, outside every listgroups, leaves the cache out of date
		s.Run(t, "dgrpctl", "newgroup", fmt.Sprintf("e2e.extra%d", i), "y")
		list(r.ip, "NEWGROUPS 20000101 000000 GMT", 231, digits(r.digits), " (building the cache)")
		list(r.ip, "NEWGROUPS 20000101 000000 GMT", 231, digits(r.digits), " (walking the cache)")
	}

	// sent in one write with the LIST, DATE and QUIT are answered after its final "."
	c := s.dialFrom(t, "127.0.0.1")
	c.MustSend("LIST ACTIVE g*0.list\r\nDATE\r\nQUIT\r\n")
	c.ExpectStatus(215, "LIST ACTIVE g*0.list pipelined with DATE and QUIT")
	checkListOnce(t, "LIST ACTIVE g*0.list pipelined with DATE and QUIT", listGroupNames(c.ReadDotLines()), byDigit[0])
	c.ExpectStatus(111, "DATE after LIST ACTIVE g*0.list")
	c.ExpectStatus(205, "QUIT after LIST ACTIVE g*0.list and DATE")
}

// TestReaderListPipelinedPatterns: 3000 more groups; LIST ACTIVE g*0.list, LIST ACTIVE
// g*1.list, LIST NEWSGROUPS g*2.list, XGTITLE g*3.list, DATE and QUIT in one write. Each list
// must have the 300 groups of its digit, each once and no other, then come 111 and 205. The
// end of a scan freed its pattern after NNCommand() had started the next command: when that
// was a LIST whose scan went on in a later pass, its own pattern was freed, and the rest of its
// scan listed every group. Failed with the bounded passes before the pattern was freed ahead of
// NNCommand(): the second to fourth lists had 2102 groups each; and on main, where a pass ended
// only at the output buffer: 1271, 757 and 747 groups.
func TestReaderListPipelinedPatterns(t *testing.T) {
	s := newListScanSite(t, ReaderOptions{})
	digit := func(d int) []string {
		var g []string
		for i := d; i < listScanGroups; i += 10 {
			g = append(g, listScanGroup(i))
		}
		return g
	}
	cmds := []struct {
		cmd   string
		code  int
		digit int
	}{
		{"LIST ACTIVE g*0.list", 215, 0},
		{"LIST ACTIVE g*1.list", 215, 1},
		{"LIST NEWSGROUPS g*2.list", 215, 2},
		{"XGTITLE g*3.list", 282, 3},
	}
	var b strings.Builder
	for _, x := range cmds {
		b.WriteString(x.cmd + "\r\n")
	}
	b.WriteString("DATE\r\nQUIT\r\n")
	c := s.Reader(t)
	defer c.Close()
	c.MustSend(b.String())
	for _, x := range cmds {
		c.ExpectStatus(x.code, x.cmd+" (pipelined)")
		checkListOnce(t, x.cmd+" (pipelined)", listGroupNames(c.ReadDotLines()), digit(x.digit))
	}
	c.ExpectStatus(111, "DATE after the pipelined lists")
	c.ExpectStatus(205, "QUIT after the pipelined lists")
}

// TestReaderListPassThenXpat: e2e.test holds 120 articles, the site 3002 groups; GROUP
// e2e.test, a LIST ACTIVE, XPAT Subject 1-120 * and DATE in one write. A scan that ends in a
// later pass starts the next command from there (in the pass that read the LIST, NNCommand()
// leaves it to the next pass), so the XPAT starts in the last pass of the LIST. It looks at 50
// article numbers a pass (OverviewRangeCanContinue() in dreaderd/xover.c) and goes on in later
// passes. The end of the scan freed the pattern after NNCommand() had started the XPAT: the
// XPAT's pattern, and its next pass called wildmat() with none, which ended the reader process
// and every client it served. The replies must be whole: 211, the list, 221 and the line of
// every article with the final "."; then 111 for the DATE, and the general log has no lost
// reader process.
//
//   - list: LIST ACTIVE without a wildmat, all 3002 groups (about 110 KB); its passes end at
//     the output buffer (7 KB), here and on main; with BIG_MBUF (62 KB) the 1000-record bound
//     ends a pass first here, the buffer on main.
//   - pattern: LIST ACTIVE g0000*.list (10 groups); its passes end after 1000 records, 4 a
//     list. On main the scan took one pass.
//
// On main list fails: the XPAT reply ends after its first 50 lines without its ".", the DATE
// gets no reply and the general log has "Lost reader process". pattern passes on main (the
// XPAT starts in a pass of its own); with the bounded passes and the old order of the freeing it
// is expected to fail the same way (worked out from the code, not run). So on main only list
// is the control (it fails there); pattern is not: it guards the order of the freeing in the
// bounded passes, which main does not have.
func TestReaderListPassThenXpat(t *testing.T) {
	const arts = 120
	all := []string{"e2e.other", "e2e.test"}
	var first10 []string
	for i := 0; i < listScanGroups; i++ {
		all = append(all, listScanGroup(i))
		if i < 10 {
			first10 = append(first10, listScanGroup(i))
		}
	}
	slices.Sort(all)
	for _, tc := range []struct {
		name, list string
		groups     []string
	}{
		{"list", "LIST ACTIVE", all},
		{"pattern", "LIST ACTIVE g0000*.list", first10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := newListScanSite(t, ReaderOptions{Spool: spool})
			var feed [][]string
			var want []string
			for i := 1; i <= arts; i++ {
				subject := fmt.Sprintf("list then xpat %03d", i)
				feed = append(feed, newArticle(msgID(t), "e2e.test", subject, "body"))
				want = append(want, fmt.Sprintf("%d %s", i, subject))
			}
			feedReader(t, s, st, "e2e.test", feed...)
			waitGroup(t, s, fmt.Sprintf("211 %d 1 %d", arts, arts))

			c := s.Reader(t)
			defer c.Close()
			c.MustSend(fmt.Sprintf("GROUP e2e.test\r\n%s\r\nXPAT Subject 1-%d *\r\nDATE\r\n", tc.list, arts))
			c.ExpectStatus(211, "GROUP e2e.test")
			c.ExpectStatus(215, tc.list+" (pipelined with XPAT)")
			checkListOnce(t, tc.list+" (pipelined with XPAT)", listGroupNames(c.ReadDotLines()), tc.groups)
			c.ExpectStatus(221, "XPAT Subject after "+tc.list)
			got, err := c.TryReadDotLines()
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("XPAT Subject 1-%d * after %s: %d lines (last %q), %v; want %d lines and the final \".\"",
					arts, tc.list, len(got), got[max(len(got)-1, 0):], err, arts)
			}
			if code, line, err := c.ReadStatus(); code != 111 {
				t.Errorf("DATE after the XPAT: %q %v, want 111", line, err)
			}
			if t.Failed() {
				// the main process logs the lost reader process a moment later
				testkit.Poll(5*time.Second, func() bool { return strings.Contains(generalLog(s), "Lost reader process") })
			}
			if strings.Contains(generalLog(s), "Lost reader process") {
				t.Errorf("general log: a lost reader process after %s and XPAT", tc.list)
			}
		})
	}
}

// checkListOnce fails t unless the group names got are want (sorted), each once.
func checkListOnce(t *testing.T, what string, got, want []string) {
	t.Helper()
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if slices.Equal(sorted, want) {
		return
	}
	var dups []string
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			dups = append(dups, sorted[i])
		}
	}
	t.Errorf("%s: %d groups, want %d, each once; listed twice: %q", what, len(got), len(want), dups)
}

// halfCloseStep is a command a half-closing client sends and the reply it must get.
type halfCloseStep struct {
	cmd   string // without CR LF
	code  int    // the status code
	lines int    // the lines of its list before the final "."; -1: no list
}

// checkHalfClose dials s and sends the commands of steps, n times over, and QUIT in one write,
// then half-closes the connection: it shuts down its sending side and goes on reading. Every
// reply must come, each list whole with its final ".", and then the 205 of the QUIT.
func checkHalfClose(t *testing.T, s *Site, n int, steps ...halfCloseStep) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	var all []halfCloseStep
	var cmds strings.Builder
	for range n {
		for _, st := range steps {
			all = append(all, st)
			cmds.WriteString(st.cmd + "\r\n")
		}
	}
	cmds.WriteString("QUIT\r\n")
	c.MustSend(cmds.String())
	if err := c.Conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("half-close: %v", err)
	}
	start := time.Now()
	lines := 0
	for i, st := range all {
		code, line, err := c.ReadStatus()
		if err != nil || code != st.code {
			t.Fatalf("half-closed client, reply %d of %d (%s): %q %v, want %d", i+1, len(all), st.cmd, line, err, st.code)
		}
		if st.lines < 0 {
			continue
		}
		got, err := c.TryReadDotLines()
		lines += len(got)
		if err != nil || len(got) != st.lines {
			t.Fatalf("half-closed client, reply %d of %d (%s): %d lines, %v; want %d lines and the final \".\"",
				i+1, len(all), st.cmd, len(got), err, st.lines)
		}
	}
	if code, line, err := c.ReadStatus(); code != 205 {
		t.Fatalf("half-closed client, QUIT after %d replies: %q %v, want 205", len(all), line, err)
	}
	t.Logf("half-closed client: %d replies (%d list lines) and the 205 of its QUIT in %v", len(all), lines, time.Since(start))
}

// wideOverSite starts a reader site (readerforks 1) with dreader.access access ("" = the
// default) and one article, number 1, in e2e.test, and sets the group's NE to ne: OVER walks
// the numbers up to ne, 10,000 a pass of the reader loop (OVERVIEW_PASS_RECORDS in
// dreaderd/xover.c), and writes nothing for the numbers without an article.
func wideOverSite(t *testing.T, access string, ne int) *Site {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "wide range", "body"))
	c := client.DialUntil(t, s.Addr, "200", 20*time.Second)
	testkit.WaitFor(t, 10*time.Second, "the article in GROUP", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		return strings.HasPrefix(line, "211 1")
	})
	c.ExpectCmd(205, "QUIT")
	c.Close()
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", fmt.Sprintf("=%d", ne))
	return s
}

// TestReaderHalfCloseWholeReply: a client that sends its commands and QUIT in one write and
// then half-closes its connection (shuts down its sending side and goes on reading) gets every
// reply, each list whole with its final ".", and the 205 of its QUIT, also when the replies
// take many passes of the reader loop. Every 50 passes the reader peeks at the sockets it only
// writes to (dreaderd/reader.c), and it took the EOF of such a client for a client gone: it
// closed the connection between two passes of a reply, which ended without its "." and
// without the 205. A client is now let go there on EOF only once a write to it failed or its
// reset came (TestReaderClosedClientLetGo). readerforks 1, so all passes are those of one
// reader loop:
//
//   - list: LIST ACTIVE without a wildmat, 5 times, over 3002 groups (3002 lines each). Its
//     passes end at the output buffer (7 KB without BIG_MBUF), about 16 a list.
//   - pattern: LIST ACTIVE g0000*.list, 25 times (10 groups each). Its passes end after 1000
//     records, 4 a list (3 a list in the loop: the last pass of one list starts the next).
//     Before the bounded passes a scan took one pass, and two lists one pass of the loop.
//   - over: e2e.test has one article and NE 2,000,000; GROUP e2e.test and OVER 1- (224, the
//     article's line and "."), whose walk takes 200 passes of 10,000 numbers.
//
// Failed with the bounded passes before the half-close fix: reply 3 of 5 of list ended after
// 2521 of 3002 lines without its ".", over after its line, and reply 2 of pattern had 2012
// lines (TestReaderListPipelinedPatterns; with that fixed alone, reply 15 of 25 ended without
// its "."). On main list and over fail the same way; pattern passes there.
func TestReaderHalfCloseWholeReply(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		s := newListScanSite(t, ReaderOptions{})
		checkHalfClose(t, s, 5, halfCloseStep{"LIST ACTIVE", 215, listScanGroups + 2})
	})
	t.Run("pattern", func(t *testing.T) {
		s := newListScanSite(t, ReaderOptions{})
		checkHalfClose(t, s, 25, halfCloseStep{"LIST ACTIVE g0000*.list", 215, 10})
	})
	t.Run("over", func(t *testing.T) {
		s := wideOverSite(t, "", 2000000)
		checkHalfClose(t, s, 1, halfCloseStep{"GROUP e2e.test", 211, -1}, halfCloseStep{"OVER 1-", 224, 1})
	})
}

// closedLetGo closes c and waits until dreaderd has let it go: the main process logs "closed
// from" with the client's address when it takes the connection off its count. Then a new
// client from the same address must get the 200 greeting, which maxconnperhost 1 gives only
// once the closed client is off the count, and 111 for DATE. It returns the time from the
// close to the log line (polled every 50 ms). from is the length of the log before c connected.
func closedLetGo(t *testing.T, s *Site, from int, c *client.Conn) time.Duration {
	t.Helper()
	tag := "(" + c.Conn.LocalAddr().String() + ")"
	start := time.Now()
	c.Close()
	testkit.WaitFor(t, 60*time.Second, "dreaderd to let the closed client "+tag+" go", func() bool {
		return letGo(s, from, tag)
	})
	took := time.Since(start)
	n := s.Reader(t)
	defer n.Close()
	if !strings.HasPrefix(n.Greeting, "200") {
		t.Fatalf("next client: greeting %q, want 200 (maxconnperhost 1: the closed client still counts)", n.Greeting)
	}
	n.ExpectCmd(111, "DATE")
	n.ExpectCmd(205, "QUIT")
	return took
}

// TestReaderClosedClientLetGo: a client that closes its whole connection while a reply to it is
// still being made is let go, and the reader process serves the next client from its address,
// with maxconnperhost 1 (closedLetGo). It guards the other side of
// TestReaderHalfCloseWholeReply: an EOF alone no longer lets a client go at the peek every 50
// passes; a socket error does, and an EOF after a write failed or the client's reset came.
//
//   - list: the client reads the 215 of a LIST ACTIVE over 3002 groups and closes with the
//     rest unread; its system answers with a reset, and the next write fails.
//   - over: e2e.test has one article, number 1, and NE 100,000,000, so OVER 2- walks 10,000
//     passes without writing anything before its final ".". A client that waits for that "."
//     shows how long the walk takes. A client that sends OVER 2- and closes before the
//     224 is written (the reader is stopped until then; the client's system answers the 224
//     with a reset) must be let go within a quarter of that time, at the next peek. With the
//     224 in its buffer unread, Linux answers the close itself with a reset, but FreeBSD and
//     NetBSD send only an EOF: such a client is let go after the final ".", like the next one, so the order
//     must not be left to chance. A client that reads the 224 and then closes cleanly gets no
//     reset before the final ".", which is the next thing written to it; until
//     then it looks like a half-closed client, which is owed that "."; it is let go after it.
//     Before, the peek let it go on its EOF within 50 passes. Without the SO_ERROR look of
//     peekGone() the client that closed before the 224 was let go after 2.08 s of a 2.34 s walk.
//     The bound is relative to the walk on the same host, not a fixed time: a slow or loaded
//     host makes both slower. It tells "at the next peek" (a few passes) from "at the end of
//     the walk" only while the walk is long against the time from the close to the log line
//     (polled every 50 ms): with 100,000,000 numbers it took 2.34 s, so the bound was 585 ms.
//     A host that walks it in less than about 0.4 s cannot tell the two apart; the test then
//     fails with the fix in place rather than passing without it.
func TestReaderClosedClientLetGo(t *testing.T) {
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    maxconnperhost 1\n", 1)
	t.Run("list", func(t *testing.T) {
		s := newListScanSite(t, ReaderOptions{Access: access})
		from := len(generalLog(s))
		c := client.DialUntil(t, s.Addr, "200", 20*time.Second)
		c.ExpectCmd(215, "LIST ACTIVE")
		t.Logf("closed during LIST ACTIVE: let go within %v", closedLetGo(t, s, from, c))
	})
	t.Run("over", func(t *testing.T) {
		s := wideOverSite(t, access, 100000000)
		from := 0
		dial := func() *client.Conn {
			from = len(generalLog(s))
			// the client before must be off the count first (maxconnperhost 1)
			c := client.DialUntil(t, s.Addr, "200", 20*time.Second)
			c.ExpectCmd(211, "GROUP e2e.test")
			return c
		}

		c := dial()
		start := time.Now()
		c.ExpectCmd(224, "OVER 2-")
		c.BlockTime = -1
		c.Deadline = 5 * time.Minute
		if got, err := c.TryReadDotLines(); err != nil || len(got) != 0 {
			t.Fatalf("OVER 2-: %q %v, want an empty list", got, err)
		}
		walk := time.Since(start)
		c.ExpectCmd(205, "QUIT")
		c.Close()

		// the client must have closed before the 224 is written (see above)
		c = dial()
		reader := readerPids(t, s, 1)[0]
		signalReader(t, s, reader, syscall.SIGSTOP)
		defer syscall.Kill(reader, syscall.SIGCONT) // also when the test stops below
		c.MustSend("OVER 2-\r\n")
		c.Close()
		signalReader(t, s, reader, syscall.SIGCONT)
		unread := closedLetGo(t, s, from, c)

		c = dial()
		c.ExpectCmd(224, "OVER 2-")
		read := closedLetGo(t, s, from, c)

		t.Logf("OVER 2- took %v for a client that waits; a client that closed was let go within %v (before the 224), %v (224 read)",
			walk, unread, read)
		if unread >= walk/4 {
			t.Errorf("a client that closed before the 224 of OVER 2- was let go within %v, a quarter or more of the walk's %v: not at the peek",
				unread, walk)
		}
	})
}
