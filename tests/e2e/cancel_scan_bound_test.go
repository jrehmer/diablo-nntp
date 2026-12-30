package e2e

// dreaderd finds the target of a cancel (or of a Supersedes:) by scanning the overview index
// of each group the article's Newsgroups names, newest article first (FindCanceledMsg()). It
// looks each name up once, and one cancel scans no more than cancelScanLimit index records in
// all, shared out so that every group is searched: if all the groups fit within the limit,
// each is searched to its end; otherwise every group gets an equal share, a group needing
// less gets what it needs, and what a group leaves unused goes to the groups after it. Once a
// copy is found, its Xref: header (the reader's own numbers: the Xref dreaderd writes, or in
// xref slave mode the feed's Xref it numbered the article by) lists the groups the article is
// in: a group it does not name is not searched, and the others are looked up by its numbers,
// checked against the Message-ID, and scanned only where that does not find the article. A
// group whose share ran out without the article being found is logged in the general log.
//
// Not tested, because no test can order it: articles stored by another feed process (with
// readerfeedforks) between the cancel's size pass and its scan of a group. The scan keeps to
// the range the share was counted on (CancelScanSize(), FindCanceledMsg()), and a group that was
// empty at the size pass is looked up only by the Xref numbers. To show either, an article
// would have to be stored inside one control message's processing, between two steps a few
// milliseconds apart (a cancel scans at most 1,000,000 sparse index records), by a feed
// connection whose fork the test cannot choose; no hook in dreaderd stops the cancel there, and
// a sleep-based race would only pass by timing.

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// cancelScanLimit is CANCEL_MSGID_SCAN in dreaderd/control.c.
const cancelScanLimit = 1000000

// cancelScanBigNE is the high mark of a big group before its one article: the article gets
// number cancelScanBigNE+1, and a lookup of a Message-ID that is not there scans
// cancelScanBigNE+1 index records in that group (NB 1 to NE, all within its 1,000,000 slots).
const cancelScanBigNE = 900000

// cancelScanSite starts a reader site with the groups e2e.test, e2e.other and e2e.third,
// readercanlock all and a dcontrol.ctl that executes cancels. Each group in big gets an
// overview index of 1,000,000 slots (dexpire.ctl a1000000), its high mark set to
// cancelScanBigNE and one article. The other groups have no article.
func cancelScanSite(t *testing.T, big ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	return cancelScanSiteMode(t, "all", "cancel:*:*:doit,break\n", big...)
}

// cancelScanSiteMode is cancelScanSite with readercanlock mode ("" leaves it out of
// diablo.config: the default require-auth) and the dcontrol.ctl text ctl.
func cancelScanSiteMode(t *testing.T, mode, ctl string, big ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	skipWithoutCanLockMode(t)
	st, spool := spoolStore(t)
	dexp := "*:x30\n"
	for _, g := range big {
		dexp += g + ":a1000000\n"
	}
	cfg := map[string]string{}
	if mode != "" {
		cfg["readercanlock"] = mode
	}
	s := NewReaderSite(t, ReaderOptions{
		Spool:   spool,
		Groups:  []string{"e2e.test", "e2e.other", "e2e.third"},
		Config:  cfg,
		Files:   map[string]string{"dcontrol.ctl": ctl, "dexpire.ctl": dexp},
		NoStart: true,
	})
	for _, g := range big {
		s.Run(t, "dgrpctl", "adjust", g, "NE", "="+strconv.Itoa(cancelScanBigNE))
	}
	_, port, _ := strings.Cut(s.Addr, ":")
	startReader(t, s, "[127.0.0.1]:"+port)
	for _, g := range big {
		feedReader(t, s, st, g, newArticle(msgID(t), g, "fills "+g, "x"))
	}
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	for _, g := range big {
		high := strconv.Itoa(cancelScanBigNE + 1)
		testkit.WaitFor(t, testkit.Deadline(), "article "+high+" in "+g, func() bool {
			code, line := r.Cmd("GROUP %s", g)
			return code == 211 && strings.HasSuffix(line, " 1 "+high+" "+g)
		})
	}
	return s, st
}

// sendCancel feeds a cancel of target naming groups over the feed connection p and returns
// the time until its 235: dreaderd answers once the control has been run.
func sendCancel(t *testing.T, p *client.Conn, target, groups string) time.Duration {
	t.Helper()
	art := cancelArticle(t, target, groups)
	head, _ := splitArticle(art)
	id := headerValue(head, "Message-ID")
	start := time.Now()
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(art))
	code, line, err := p.ReadStatus()
	el := time.Since(start)
	if err != nil || code != 235 {
		t.Fatalf("cancel of %s naming %d group(s): %d %q %v after %v", target, strings.Count(groups, ",")+1, code, line, err, el)
	}
	return el
}

// storedIn reports whether article n of group g is there (STAT n).
func storedIn(t *testing.T, c *client.Conn, g string, n int) bool {
	t.Helper()
	c.ExpectCmd(211, "GROUP %s", g)
	code, _ := c.Cmd("STAT %d", n)
	return code == 223
}

// TestCancelScanRepeatedGroupTime: a cancel of a Message-ID that is not there, naming e2e.test
// (900,001 index records to scan) 4000 times in its Newsgroups (36 KB), is answered about as
// fast as one naming it once, and logs no lookup limit: the group is looked up once. Bound:
// at most ten times the single-name time plus 1 s. So that one stall of a loaded host does not
// fail it, the single-name time is the median of three, and a 4000-name cancel over the bound
// is sent once more with another Message-ID: the test fails only if both are over it. On main
// every name was scanned again (46 to 49 s on the test VM, 20 ms naming it once), each try
// is far over the bound, and the feed process took no other article meanwhile.
func TestCancelScanRepeatedGroupTime(t *testing.T) {
	s, _ := cancelScanSite(t, "e2e.test")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute

	sendCancel(t, p, msgID(t), "e2e.test") // the first scan pages the index in
	// the median of three cancels naming the group once: one slow cancel neither shrinks
	// nor stretches the bound
	var ones []time.Duration
	for i := 0; i < 3; i++ {
		ones = append(ones, sendCancel(t, p, msgID(t), "e2e.test"))
	}
	slices.Sort(ones)
	one := ones[1]
	bound := 10*one + time.Second
	groups := strings.TrimSuffix(strings.Repeat("e2e.test,", 4000), ",")
	var absent []string
	var times []time.Duration
	for try := 0; try < 2; try++ {
		id := msgID(t)
		absent = append(absent, id)
		times = append(times, sendCancel(t, p, id, groups))
		t.Logf("cancel of an absent Message-ID: e2e.test named once %v (median of 3), 4000 times (Newsgroups %d bytes) %v", one, len(groups), times[try])
		if times[try] <= bound {
			break
		}
	}
	if times[len(times)-1] > bound {
		t.Errorf("the cancels naming e2e.test 4000 times took %v, the one naming it once at most %v (bound %v): the group was scanned for each name", times, one, bound)
	}
	log := generalLog(s)
	for _, id := range absent {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of %s naming e2e.test 4000 times reached the lookup limit (the group was scanned more than once):\n%s", id, log)
		}
	}
}

// TestCancelScanRepeatedGroupCancels: a cancel naming a group twice still cancels its target:
// e2e.third twice, and the big e2e.test twice before e2e.third. Each group is looked up once,
// so both cancels fit within the lookup limit and every group is searched to its end.
func TestCancelScanRepeatedGroupCancels(t *testing.T) {
	s, st := cancelScanSite(t, "e2e.test")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute

	for n, groups := range []string{"e2e.third,e2e.third", "e2e.test,e2e.test,e2e.third"} {
		target := msgID(t)
		feedReader(t, s, st, "e2e.third", newArticle(target, "e2e.third", "target", "body"))
		testkit.WaitFor(t, testkit.Deadline(), "the target in e2e.third", func() bool {
			return storedIn(t, r, "e2e.third", n+1)
		})
		sendCancel(t, p, target, groups)
		if storedIn(t, r, "e2e.third", n+1) {
			t.Errorf("a cancel naming %s did not cancel its target, article %d of e2e.third", groups, n+1)
		}
	}
	if t.Failed() {
		t.Logf("general log:\n%s", generalLog(s))
	}
}

// TestCancelScanLimitLogged: e2e.test and e2e.other are big (900,001 index records each to
// scan for a Message-ID that is not there), the targets are articles 1 and 2 of e2e.third.
//   - a cancel of an absent Message-ID naming e2e.test alone scans 900,001 records: no limit;
//   - a cancel of target 1 naming e2e.test,e2e.other,e2e.third: the big groups get about half
//     of the limit each and are searched in part, e2e.third is still searched and the target
//     goes; the Xref of that copy names e2e.third alone, so the big groups do not hold it and
//     no lookup limit is logged;
//   - a cancel of target 2 naming e2e.third first: it goes, the big groups (not in its Xref)
//     are not searched, nothing is logged;
//   - a cancel of another absent Message-ID naming e2e.test,e2e.other,e2e.third searches the
//     big groups in part and logs "cancel <id>: lookup limit of 1000000 overview index records
//     reached, 2 group(s) searched in part, the first e2e.test". It is waited for, and the
//     cancels before it, logged earlier if at all, are then checked for no limit line.
//
// Fails on main (the last cancel logs no limit: each cancel scans 1.8 million records), on
// 11fef03f (one limit for the whole cancel, spent in list order: the limit is reached in
// e2e.other, e2e.third is not searched and target 1 stays) and on 193f3d50 (a group not in the
// copy's Xref was still searched and logged: both target cancels log the limit).
func TestCancelScanLimitLogged(t *testing.T) {
	s, st := cancelScanSite(t, "e2e.test", "e2e.other")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	targets := []string{msgID(t), msgID(t)}
	for n, target := range targets {
		feedReader(t, s, st, "e2e.third", newArticle(target, "e2e.third", "target", "body"))
		testkit.WaitFor(t, testkit.Deadline(), "the target in e2e.third", func() bool {
			return storedIn(t, r, "e2e.third", n+1)
		})
	}
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.test")
	for n, groups := range []string{"e2e.test,e2e.other,e2e.third", "e2e.third,e2e.test,e2e.other"} {
		sendCancel(t, p, targets[n], groups) // its 235 comes after it has run
		if storedIn(t, r, "e2e.third", n+1) {
			t.Errorf("the cancel naming %s did not cancel its target, article %d of e2e.third", groups, n+1)
		}
	}
	last := msgID(t)
	sendCancel(t, p, last, "e2e.test,e2e.other,e2e.third")
	want := cancelLimitLine("cancel "+last, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID naming the three groups", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	log := generalLog(s)
	if strings.Contains(log, "cancel "+absent+": lookup limit") {
		t.Errorf("a cancel naming e2e.test alone (%d records) reached the lookup limit", cancelScanBigNE+1)
	}
	for n, id := range targets {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of target %d logged the lookup limit for groups its Xref does not name", n+1)
		}
	}
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "lookup limit") {
			t.Logf("general log: %s", l)
		}
	}
}

// TestCancelScanLimitReason: a cancel of a Message-ID that is not here, naming the big e2e.test
// and e2e.other (900,001 index records each) and e2e.third, searches the big groups in part (the
// lookup limit), and the cancel's result says so instead of "target not here yet":
//   - under the default readercanlock require-auth the general log has "cancel <id>: lookup
//     limit reached, dropped (readercanlock), 0 item(s)";
//   - under readercanlock all (which logs no result in the general log) the dcontrol.ctl log
//     has ">> control cancel, 0 items found, lookup limit reached, pre-cancel cached". The
//     pre-cancel entry is made, as for any target not found: an article with that Message-ID
//     fed later is refused with 437.
//
// On main the lookup goes through both groups and the result reads "target not here yet,
// dropped (readercanlock)" and "target not here yet, pre-cancel cached" (the 437 is the same).
func TestCancelScanLimitReason(t *testing.T) {
	for _, tc := range []struct{ name, mode, result string }{
		{"require-auth", "", "dropped (readercanlock)"},
		{"all", "all", "pre-cancel cached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := cancelScanSiteMode(t, tc.mode, "cancel:*:*:doit,break,log=cancel.log\n", "e2e.test", "e2e.other")
			p := s.dialFrom(t, PeerIP)
			defer p.ExpectCmd(205, "QUIT")
			p.Deadline = 2 * time.Minute
			ctlLog := func() string {
				b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
				return string(b)
			}
			defer func() {
				if t.Failed() {
					t.Logf("general log:\n%s\ndcontrol.ctl log:\n%s", generalLog(s), ctlLog())
				}
			}()

			absent := msgID(t)
			sendCancel(t, p, absent, "e2e.test,e2e.other,e2e.third")
			testkit.WaitFor(t, 10*time.Second, "the result of the cancel in the dcontrol.ctl log", func() bool {
				return strings.Contains(ctlLog(), " items found, ")
			})
			if want := ">> control cancel, 0 items found, lookup limit reached, " + tc.result; !strings.Contains(ctlLog(), want) {
				t.Errorf("dcontrol.ctl log lacks %q", want)
			}
			if tc.mode == "" {
				want := "cancel " + absent + ": lookup limit reached, " + tc.result + ", 0 item(s)"
				testkit.WaitFor(t, 10*time.Second, "the result of the cancel in the general log", func() bool {
					log := generalLog(s)
					return strings.Contains(log, want) || strings.Contains(log, "cancel "+absent+": target not here yet")
				})
				if !strings.Contains(generalLog(s), want) {
					t.Errorf("general log lacks %q", want)
				}
			}
			for name, log := range map[string]string{"general log": generalLog(s), "dcontrol.ctl log": ctlLog()} {
				if strings.Contains(log, "target not here yet") {
					t.Errorf("the %s gives the cancel stopped by the lookup limit as \"target not here yet\"", name)
				}
			}
			if tc.mode == "all" {
				p.ExpectCmd(335, "IHAVE %s", absent)
				p.MustSend(client.Stuff(newArticle(absent, "e2e.third", "fed after its cancel", "body")))
				if code, line, err := p.ReadStatus(); err != nil || code != 437 {
					t.Errorf("IHAVE %s after its cancel stopped at the lookup limit: %d %q %v, want 437 (pre-cancel cached)", absent, code, line, err)
				}
			}
		})
	}
}

// cancelScanBare starts a reader site with the groups e2e.test, e2e.other and e2e.third,
// readercanlock all, a dcontrol.ctl that executes cancels and the diablo.config settings cfg.
// Each group in big gets an overview index of 1,000,000 slots. Nothing is fed.
func cancelScanBare(t *testing.T, cfg map[string]string, big ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	return cancelScanBareCtl(t, cfg, "cancel:*:*:doit,break\n", big...)
}

// cancelScanBareCtl is cancelScanBare with the dcontrol.ctl text ctl.
func cancelScanBareCtl(t *testing.T, cfg map[string]string, ctl string, big ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	skipWithoutCanLockMode(t)
	st, spool := spoolStore(t)
	dexp := "*:x30\n"
	for _, g := range big {
		dexp += g + ":a1000000\n"
	}
	conf := map[string]string{"readercanlock": "all"}
	for k, v := range cfg {
		conf[k] = v
	}
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.other", "e2e.third"},
		Config: conf,
		Files:  map[string]string{"dcontrol.ctl": ctl, "dexpire.ctl": dexp},
	})
	return s, st
}

// cancelScanCtlLog is a dcontrol.ctl that executes cancels and logs each to log/cancel.log.
const cancelScanCtlLog = "cancel:*:*:doit,break,log=cancel.log\n"

// cancelLimitLine is the general log line of a cancel ("cancel <id>") or a supersede
// ("supersede <old id> by <new id>") whose share of the lookup limit ran out in n groups
// without the target being found there, first the first of them.
func cancelLimitLine(what string, n int, first string) string {
	return what + ": lookup limit of " + strconv.Itoa(cancelScanLimit) +
		" overview index records reached, " + strconv.Itoa(n) + " group(s) searched in part, the first " + first
}

// cancelResults returns the result lines of the cancels in the dcontrol.ctl log cancel.log
// (cancelScanCtlLog), in the order the cancels ran: ">> control cancel, <n> items found, <why>".
func cancelResults(s *Site) []string {
	b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
	var res []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, ">> control ") && strings.Contains(l, " items found, ") {
			res = append(res, strings.TrimRight(l, "\r"))
		}
	}
	return res
}

// cancelResult waits for the result of the kth cancel (from 1) in the dcontrol.ctl log and
// returns it.
func cancelResult(t *testing.T, s *Site, k int) string {
	t.Helper()
	var res []string
	testkit.WaitFor(t, 10*time.Second, "the result of cancel "+strconv.Itoa(k)+" in the dcontrol.ctl log", func() bool {
		res = cancelResults(s)
		return len(res) >= k
	})
	return res[k-1]
}

// waitTop waits until GROUP gives high as the high mark of each of groups.
func waitTop(t *testing.T, s *Site, high int, groups ...string) {
	t.Helper()
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	for _, g := range groups {
		testkit.WaitFor(t, testkit.Deadline(), "article "+strconv.Itoa(high)+" in "+g, func() bool {
			code, line := r.Cmd("GROUP %s", g)
			f := strings.Fields(line)
			return code == 211 && len(f) == 5 && f[3] == strconv.Itoa(high)
		})
	}
}

// fillAbove sets the high mark of each of groups to ne (dgrpctl adjust, dreaderd running) and
// feeds one article to all of them, which gets number ne+1 in each. An article fed before it
// as number n (NB 1) is then the (ne+2-n)th index record a cancel's scan of that group looks
// at, and the scan of a Message-ID that is not there looks at ne+1 records.
func fillAbove(t *testing.T, s *Site, st *fakeserver.Store, ne int, groups ...string) {
	t.Helper()
	for _, g := range groups {
		s.Run(t, "dgrpctl", "adjust", g, "NE", "="+strconv.Itoa(ne))
	}
	list := strings.Join(groups, ",")
	feedReader(t, s, st, groups[0], newArticle(msgID(t), list, "fills "+list, "x"))
	waitTop(t, s, ne+1, groups...)
}

// cancelShareSite: e2e.test and e2e.other are big with 900,001 index records to scan each
// (fillAbove), and e2e.third, also with an index of 1,000,000 slots, holds the returned target
// as article 1 below a filler at 200,001: the target is the 200,001st and last record of its
// scan. A cancel naming e2e.test,e2e.other,e2e.third needs 2,000,003 records to search them all;
// shared out, e2e.third gets the 200,001 it needs and the big groups 399,999 each, plus one
// record left over to e2e.test.
func cancelShareSite(t *testing.T) (*Site, *fakeserver.Store, string) {
	t.Helper()
	s, st := cancelScanBare(t, nil, "e2e.test", "e2e.other", "e2e.third")
	target := msgID(t)
	feedReader(t, s, st, "e2e.third", newArticle(target, "e2e.third", "target", "body"))
	waitTop(t, s, 1, "e2e.third")
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test", "e2e.other")
	fillAbove(t, s, st, 200000, "e2e.third")
	return s, st, target
}

// TestCancelScanShareLaterGroup: a cancel naming two huge groups first still searches the
// group after them (cancelShareSite): the target, 200,001 records down in e2e.third, goes. The
// big groups are searched in part, but the copy's Xref names e2e.third alone, so they do not
// count as searched in part and no lookup limit is logged for it. A cancel of an absent
// Message-ID naming the same groups then logs "cancel <id>: lookup limit of 1000000 overview
// index records reached, 2 group(s) searched in part, the first e2e.test" (e2e.third, needing
// less than the level, is searched to its end); it is waited for, then the target's cancel is
// checked for no limit line. Fails on 11fef03f: e2e.test takes 900,001 records of the limit,
// the limit is reached in e2e.other, e2e.third is not searched and the target stays. Fails on
// main: no limit line for the absent Message-ID (all 2,000,003 records scanned). Fails on
// 193f3d50: the target's cancel logs the two big groups as searched in part.
func TestCancelScanShareLaterGroup(t *testing.T) {
	s, _, target := cancelShareSite(t)
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	sendCancel(t, p, target, "e2e.test,e2e.other,e2e.third")
	if storedIn(t, r, "e2e.third", 1) {
		t.Errorf("the cancel naming e2e.test,e2e.other,e2e.third did not cancel its target, article 1 of e2e.third (200,001 records down)")
	}
	if !storedIn(t, r, "e2e.third", 200001) {
		t.Errorf("article 200001 of e2e.third, the filler, is gone")
	}
	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.test,e2e.other,e2e.third")
	want := cancelLimitLine("cancel "+absent, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	if strings.Contains(generalLog(s), "cancel "+target+": lookup limit") {
		t.Errorf("the cancel of the target logged the lookup limit for the big groups, which its Xref does not name")
	}
}

// TestCancelScanHostileTime: a hostile cancel of a Message-ID that is not there, naming the
// three big groups of cancelShareSite (2,000,003 records to search them all) 1000 times each
// (3000 names, 31 KB), is answered within ten times the time of a cancel naming e2e.test once
// (900,001 records; the median of three) plus 1 s: it scans no more than the 1,000,000 records
// of the limit, shared among all three groups, and logs "cancel <id>: lookup limit of 1000000
// overview index records reached, 2 group(s) searched in part, the first e2e.test" (e2e.third
// is searched to its end). One over the bound is sent once more with another Message-ID, and
// the test fails only if both are over it (serial). Fails on main: every name is scanned again
// (about 2 million records for each three names). Fails on 11fef03f: the time is within the
// bound, but the limit is reached in e2e.other and e2e.third is not searched ("reached in
// e2e.other, later groups not searched").
func TestCancelScanHostileTime(t *testing.T) {
	s, _, _ := cancelShareSite(t)
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute

	sendCancel(t, p, msgID(t), "e2e.test") // the first scan pages the index in
	var ones []time.Duration
	for i := 0; i < 3; i++ {
		ones = append(ones, sendCancel(t, p, msgID(t), "e2e.test"))
	}
	slices.Sort(ones)
	one := ones[1]
	bound := 10*one + time.Second
	groups := strings.TrimSuffix(strings.Repeat("e2e.test,e2e.other,e2e.third,", 1000), ",")
	var absent []string
	var times []time.Duration
	for try := 0; try < 2; try++ {
		id := msgID(t)
		absent = append(absent, id)
		times = append(times, sendCancel(t, p, id, groups))
		t.Logf("cancel of an absent Message-ID: e2e.test named once %v (median of 3), the three groups 1000 times each (Newsgroups %d bytes) %v", one, len(groups), times[try])
		if times[try] <= bound {
			break
		}
	}
	if times[len(times)-1] > bound {
		t.Errorf("the cancels naming the three groups 1000 times each took %v, the one naming e2e.test once at most %v (bound %v)", times, one, bound)
	}
	for _, id := range absent {
		want := "cancel " + id + ": lookup limit of " + strconv.Itoa(cancelScanLimit) +
			" overview index records reached, 2 group(s) searched in part, the first e2e.test"
		testkit.WaitFor(t, 10*time.Second, "the lookup limit of "+id+" in the general log", func() bool {
			return strings.Contains(generalLog(s), want)
		})
	}
	if t.Failed() {
		t.Logf("general log:\n%s", generalLog(s))
	}
}

// TestCancelScanXrefCopies: the other copies of a target are found by the numbers in the Xref:
// header dreaderd wrote for it (the reader's own numbers, no xref slave mode). Targets 1 and 2
// are crossposted to e2e.test, e2e.other and e2e.third, as articles 1 and 2 of each; e2e.test
// and e2e.other are then filled up to 900,001 (fillAbove), so target 1 is their 900,001st and
// last index record and target 2 the 900,000th, deeper than their share of the lookup limit
// (499,999 each), while in e2e.third they are on top.
//   - a cancel of target 1 naming e2e.test,e2e.other,e2e.third: the big groups are searched in
//     part, e2e.third finds the target, and its Xref gives e2e.test:1 and e2e.other:1: the
//     target goes from all three;
//   - a cancel of target 2 naming e2e.third,e2e.test,e2e.other: found in e2e.third first, the
//     others by number: it goes from all three.
//
// No lookup limit is logged (no group is left searched in part), the fillers stay. Fails on
// 11fef03f: target 1 is found at the end of the scan of e2e.test, the limit is reached in
// e2e.other and the copies in e2e.other and e2e.third stay; target 2 likewise stays in
// e2e.other. On main every group is scanned to the end and all copies go.
func TestCancelScanXrefCopies(t *testing.T) {
	s, st := cancelScanBare(t, nil, "e2e.test", "e2e.other")
	targets := []string{msgID(t), msgID(t)}
	all := []string{"e2e.test", "e2e.other", "e2e.third"}
	for n, target := range targets {
		feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.test,e2e.other,e2e.third", "target", "body"))
		waitTop(t, s, n+1, all...)
	}
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test", "e2e.other")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	for n, groups := range []string{"e2e.test,e2e.other,e2e.third", "e2e.third,e2e.test,e2e.other"} {
		sendCancel(t, p, targets[n], groups)
		for _, g := range all {
			if storedIn(t, r, g, n+1) {
				t.Errorf("the cancel of target %d naming %s left its copy, article %d of %s", n+1, groups, n+1, g)
			}
		}
	}
	for _, g := range []string{"e2e.test", "e2e.other"} {
		if !storedIn(t, r, g, cancelScanBigNE+1) {
			t.Errorf("article %d of %s, the filler, is gone", cancelScanBigNE+1, g)
		}
	}
	log := generalLog(s)
	for _, id := range targets {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of %s logged the lookup limit: a copy was searched for, not looked up by its Xref number", id)
		}
	}
}

// TestCancelScanXrefSlaveCopies: as TestCancelScanXrefCopies in xref slave mode
// (readerxrefslavehost), where dreaderd numbers each article by the feed's Xref: header. Target
// 1 comes with "e2e.test:3 e2e.other:5 e2e.third:1", target 2 with "e2e.test:4 e2e.other:6
// e2e.third:2", then a filler with "e2e.test:900005 e2e.other:900007": the targets are 900,002
// or more records down in the big groups, beyond their share of the lookup limit.
//   - target 1 naming e2e.test,e2e.other,e2e.third and target 2 naming e2e.third,e2e.test,
//     e2e.other go from all three groups, found in e2e.third and by the Xref numbers;
//   - target 3, in e2e.third only, comes with "e2e.third:3 e2e.test:900005": e2e.test:900005 is
//     the filler. A cancel of target 3 naming e2e.third,e2e.test removes target 3 and leaves the
//     filler: the Message-ID of the article at an Xref number is checked, and e2e.test, which
//     fits within the limit, is scanned instead.
//
// No lookup limit is logged. Fails on 11fef03f: the limit is reached in e2e.other and the copy
// of target 1 there and in e2e.third stays, and that of target 2 in e2e.other. On main every
// group is scanned to the end and all copies go.
func TestCancelScanXrefSlaveCopies(t *testing.T) {
	s, st := cancelScanBare(t, map[string]string{"readerxrefslavehost": PathHost}, "e2e.test", "e2e.other")
	xref := func(nums string) string { return "Xref: " + PathHost + " " + nums }
	targets := []string{msgID(t), msgID(t), msgID(t)}
	feedReader(t, s, st, "e2e.test",
		withHeader(newArticle(targets[0], "e2e.test,e2e.other,e2e.third", "target 1", "body"),
			xref("e2e.test:3 e2e.other:5 e2e.third:1")),
		withHeader(newArticle(targets[1], "e2e.test,e2e.other,e2e.third", "target 2", "body"),
			xref("e2e.test:4 e2e.other:6 e2e.third:2")),
		withHeader(newArticle(msgID(t), "e2e.test,e2e.other", "filler", "x"),
			xref("e2e.test:900005 e2e.other:900007")),
		withHeader(newArticle(targets[2], "e2e.third", "target 3", "body"),
			xref("e2e.third:3 e2e.test:900005")))
	waitTop(t, s, 900005, "e2e.test")
	waitTop(t, s, 900007, "e2e.other")
	waitTop(t, s, 3, "e2e.third")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	copies := []map[string]int{
		{"e2e.test": 3, "e2e.other": 5, "e2e.third": 1},
		{"e2e.test": 4, "e2e.other": 6, "e2e.third": 2},
		{"e2e.third": 3},
	}
	for n, groups := range []string{"e2e.test,e2e.other,e2e.third", "e2e.third,e2e.test,e2e.other", "e2e.third,e2e.test"} {
		sendCancel(t, p, targets[n], groups)
		for g, num := range copies[n] {
			if storedIn(t, r, g, num) {
				t.Errorf("the cancel of target %d naming %s left its copy, article %d of %s", n+1, groups, num, g)
			}
		}
	}
	for g, num := range map[string]int{"e2e.test": 900005, "e2e.other": 900007} {
		if !storedIn(t, r, g, num) {
			t.Errorf("article %d of %s, the filler, is gone", num, g)
		}
	}
	log := generalLog(s)
	for _, id := range targets {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of %s logged the lookup limit", id)
		}
	}
}

// TestCancelScanXrefOddNumbers: in xref slave mode (readerxrefslavehost) dreaderd numbers an
// article in each group by the feed's (last) Xref: header: at the first place right after a ' '
// that starts with "<group>:", a positive decimal that fits an article number, ended by a
// space, a tab or the end; anything else there gives the group no number, and the article is
// not stored in it (PR #581). The cancel reads the stored Xref the same way (cancelXrefFind()):
// it looks a group up at the number the feed took (where that gives none, at the number a feed
// before #581 took there, strtoll() and 1 if below 1: TestCancelScanXrefPre581Number) and, if
// another, at the first number written as plain digits anywhere, and checks the Message-ID of
// each. The slots those older readings point at are empty here. e2e.test and e2e.other have a
// 1,000,000-slot index; a decoy is article 7 of both, a filler article 900005 of e2e.test and
// 900007 of e2e.other; the targets are articles 1 to 11 of e2e.third.
//   - target 1, "e2e.third:1 e2e.test:+3 e2e.test:999999": the feed drops e2e.test (its first
//     "e2e.test:" has a '+'); the cancel looks at 3 (the older reading: no article there) and
//     999999 (above NE, refused), scans e2e.test, which holds nothing, and the copy in
//     e2e.third goes;
//   - target 2, "e2e.third:2 e2e.test:<4 in 19 digits> e2e.test:<2^64+7, 20 digits>": stored as
//     e2e.test:4 (leading zeros are digits), looked up there;
//   - target 3, "e2e.third:3<TAB>e2e.test:7": only e2e.third is in Newsgroups, so e2e.test
//     holds no copy; the cancel counts e2e.test as named, looks at 7, the decoy, which its
//     Message-ID check refuses, and scans e2e.test;
//   - target 7, "e2e.third:7 e2e.test 7 :7 e2e.test:10": stored as e2e.test:10 (the words
//     without "e2e.test:" do not count), looked up there;
//   - target 9, "e2e.third:9 e2e.test:<20 digits, over LLONG_MAX>", in e2e.third only: no number
//     for e2e.test, which is scanned.
//     A cancel of each naming e2e.third,e2e.test (900,016 records, within the limit) removes
//     the target from both groups (from e2e.third alone for targets 1, 3 and 9).
//   - target 4 has two Xref: headers, "e2e.third:4 e2e.test:7 e2e.other:7" (the decoy), then
//     "e2e.third:4<TAB>e2e.test:6 e2e.other:6", and is stored by the last. A cancel naming
//     e2e.third,e2e.test,e2e.other (over the limit: the big groups get 499,994 records each,
//     the copies are 900,000 and more down) reaches the big groups' copies only by the last
//     header's numbers: the target goes from all three, no lookup limit is logged.
//   - target 8, "e2e.third:8 e2e.test:<11 in 19 digits> e2e.other:<11 in 19 digits>": stored as
//     11 in both. A cancel naming e2e.test,e2e.other,e2e.third searches the big groups in part,
//     finds the target in e2e.third and looks the big groups up again at 11: gone from all
//     three, no lookup limit logged.
//   - target 5, "e2e.third:5 e2e.test:+8 e2e.test:7 e2e.other:8": the feed drops e2e.test and
//     stores e2e.other:8. Named the same way, e2e.other:8 goes on the second look-up; for
//     e2e.test the older reading 8 finds no article and the plain number 7 is the decoy, refused,
//     so e2e.test stays searched in part: "... 1 group(s) searched in part, the first e2e.test".
//   - targets 10, "e2e.test:-5 e2e.other:0", and 11, "e2e.test: 5 e2e.other: 9" (a blank after
//     the ':'): the feed drops both big groups; named the same way, the cancel's older readings
//     (1 and 1; 5 and 9) find no article there, it removes the copy in e2e.third and logs "... 2
//     group(s) searched in part, the first e2e.test".
//   - target 6, "e2e.third:6 e2e.test:9", is not in e2e.other, which its Xref does not name. A
//     cancel naming e2e.third,e2e.other,e2e.test finds it in e2e.third, skips e2e.other (not
//     searched: nothing logged, the decoy and filler there stay) and removes e2e.test:9 by its
//     number.
//
// Before the cancels the test checks that the feed stored none of the dropped numbers. A
// cancel of an absent Message-ID naming the big groups, logged after all the others, anchors
// the checks for no limit line. The decoy and the fillers stay throughout.
// Before D-431 added the tab in target 4, this test failed on e58257fa
// (#581 alone: no limit, so no line for targets 5, 10, 11 or the absent Message-ID; the big
// groups are scanned to their end).
func TestCancelScanXrefOddNumbers(t *testing.T) {
	s, st := cancelScanBare(t, map[string]string{"readerxrefslavehost": PathHost}, "e2e.test", "e2e.other")
	xref := func(nums string) string { return "Xref: " + PathHost + " " + nums }
	art := func(id, groups, subject, nums string) []string {
		return withHeader(newArticle(id, groups, subject, "body"), xref(nums))
	}
	decoy := msgID(t)
	var tg []string
	for range 11 {
		tg = append(tg, msgID(t))
	}
	pad19 := func(n string) string { return strings.Repeat("0", 19-len(n)) + n }
	digits20 := "18446744073709551623" // 2^64 + 7, over LLONG_MAX
	feedReader(t, s, st, "e2e.test",
		art(decoy, "e2e.test,e2e.other", "decoy", "e2e.test:7 e2e.other:7"),
		art(tg[0], "e2e.test,e2e.third", "target 1", "e2e.third:1 e2e.test:+3 e2e.test:999999"),
		art(tg[1], "e2e.test,e2e.third", "target 2", "e2e.third:2 e2e.test:"+pad19("4")+" e2e.test:"+digits20),
		art(tg[2], "e2e.third", "target 3", "e2e.third:3\te2e.test:7"),
		withHeader(art(tg[3], "e2e.test,e2e.other,e2e.third", "target 4", "e2e.third:4 e2e.test:7 e2e.other:7"),
			xref("e2e.third:4\te2e.test:6 e2e.other:6")),
		art(tg[4], "e2e.test,e2e.other,e2e.third", "target 5", "e2e.third:5 e2e.test:+8 e2e.test:7 e2e.other:8"),
		art(tg[5], "e2e.test,e2e.third", "target 6", "e2e.third:6 e2e.test:9"),
		art(tg[6], "e2e.test,e2e.third", "target 7", "e2e.third:7 e2e.test 7 :7 e2e.test:10"),
		art(tg[7], "e2e.test,e2e.other,e2e.third", "target 8", "e2e.third:8 e2e.test:"+pad19("11")+" e2e.other:"+pad19("11")),
		art(tg[8], "e2e.third", "target 9", "e2e.third:9 e2e.test:"+digits20),
		art(tg[9], "e2e.test,e2e.other,e2e.third", "target 10", "e2e.third:10 e2e.test:-5 e2e.other:0"),
		art(tg[10], "e2e.test,e2e.other,e2e.third", "target 11", "e2e.third:11 e2e.test: 5 e2e.other: 9"),
		art(msgID(t), "e2e.test,e2e.other", "filler", "e2e.test:900005 e2e.other:900007"))
	waitTop(t, s, 900005, "e2e.test")
	waitTop(t, s, 900007, "e2e.other")
	waitTop(t, s, 11, "e2e.third")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	if !storedIn(t, r, "e2e.test", 6) {
		t.Fatal("target 4 missing at the number after a tab before its cancel")
	}
	// the numbers the feed refuses: "+3", "+8", "-5", "0", " 5", " 9"
	for _, gn := range []struct {
		g   string
		num int
	}{{"e2e.test", 3}, {"e2e.test", 8}, {"e2e.test", 1}, {"e2e.other", 1}, {"e2e.test", 5}, {"e2e.other", 9}} {
		if storedIn(t, r, gn.g, gn.num) {
			t.Errorf("article %d of %s is there: the feed took an Xref number it should refuse", gn.num, gn.g)
		}
	}

	for n, c := range []struct {
		groups string
		gone   map[string]int
	}{
		{"e2e.third,e2e.test", map[string]int{"e2e.third": 1}},
		{"e2e.third,e2e.test", map[string]int{"e2e.third": 2, "e2e.test": 4}},
		{"e2e.third,e2e.test", map[string]int{"e2e.third": 3}},
		{"e2e.third,e2e.test,e2e.other", map[string]int{"e2e.third": 4, "e2e.test": 6, "e2e.other": 6}},
		{"e2e.test,e2e.other,e2e.third", map[string]int{"e2e.third": 5, "e2e.other": 8}},
		{"e2e.third,e2e.other,e2e.test", map[string]int{"e2e.third": 6, "e2e.test": 9}},
		{"e2e.third,e2e.test", map[string]int{"e2e.third": 7, "e2e.test": 10}},
		{"e2e.test,e2e.other,e2e.third", map[string]int{"e2e.third": 8, "e2e.test": 11, "e2e.other": 11}},
		{"e2e.third,e2e.test", map[string]int{"e2e.third": 9}},
		{"e2e.test,e2e.other,e2e.third", map[string]int{"e2e.third": 10}},
		{"e2e.test,e2e.other,e2e.third", map[string]int{"e2e.third": 11}},
	} {
		sendCancel(t, p, tg[n], c.groups)
		for g, num := range c.gone {
			if storedIn(t, r, g, num) {
				t.Errorf("the cancel of target %d naming %s left its copy, article %d of %s", n+1, c.groups, num, g)
			}
		}
		for _, g := range []string{"e2e.test", "e2e.other"} {
			if !storedIn(t, r, g, 7) {
				t.Fatalf("the cancel of target %d naming %s removed the decoy, article 7 of %s", n+1, c.groups, g)
			}
		}
	}
	for g, num := range map[string]int{"e2e.test": 900005, "e2e.other": 900007} {
		if !storedIn(t, r, g, num) {
			t.Errorf("article %d of %s, the filler, is gone", num, g)
		}
	}
	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.test,e2e.other")
	want := cancelLimitLine("cancel "+absent, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	log := generalLog(s)
	limits := map[int]string{
		4:  cancelLimitLine("cancel "+tg[4], 1, "e2e.test"),
		9:  cancelLimitLine("cancel "+tg[9], 2, "e2e.test"),
		10: cancelLimitLine("cancel "+tg[10], 2, "e2e.test"),
	}
	for n, id := range tg {
		if line, ok := limits[n]; ok {
			if !strings.Contains(log, line) {
				t.Errorf("general log lacks %q", line)
			}
		} else if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of target %d logged the lookup limit", n+1)
		}
	}
}

// TestCancelScanSupersedeLimit: a Supersedes: is looked up as a cancel of the old article,
// within the same lookup limit, and its limit line names the supersede. The old article is
// article 1 of the big e2e.test and e2e.other (filled up to 900,001 with fillAbove); the new one,
// fed to both groups, becomes their article 900002, so the lookup needs 900,002 records in each,
// over the limit: each group gets 500,000, the old article (the last record of each) is not
// reached and stays, the new one is stored, and the general log has "supersede <old> by <new>:
// lookup limit of 1000000 overview index records reached, 2 group(s) searched in part, the
// first e2e.test" (control.c cancelLookupStopped(), cancelWhat()). The line is waited for
// without stopping the test, so the article checks run either way. Fails on main (no limit:
// the old article goes from both groups, no line) and on 11fef03f (e2e.test is scanned to its
// end and the old article goes from it; the line reads "... reached in e2e.other, later groups
// not searched").
func TestCancelScanSupersedeLimit(t *testing.T) {
	s, st := cancelScanBare(t, nil, "e2e.test", "e2e.other")
	both := []string{"e2e.test", "e2e.other"}
	old, newer := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(old, "e2e.test,e2e.other", "version 1", "old"))
	waitTop(t, s, 1, both...)
	fillAbove(t, s, st, cancelScanBigNE, both...)
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()
	feedReader(t, s, st, "e2e.test",
		withHeader(newArticle(newer, "e2e.test,e2e.other", "version 2", "new"), "Supersedes: "+old))
	// Poll, not WaitFor: where the line never comes (main, 11fef03f) the article checks below
	// still run, by then long after the supersede ran
	want := cancelLimitLine("supersede "+old+" by "+newer, 2, "e2e.test")
	if !testkit.Poll(10*time.Second, func() bool { return strings.Contains(generalLog(s), want) }) {
		t.Errorf("general log lacks %q", want)
	}
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	for _, g := range both {
		if !storedIn(t, r, g, 1) {
			t.Errorf("the old article, article 1 of %s (900,002 records down, beyond the share of %s), is gone", g, g)
		}
		if !storedIn(t, r, g, cancelScanBigNE+2) {
			t.Errorf("the new article, article %d of %s, is not there", cancelScanBigNE+2, g)
		}
	}
}

// TestCancelScanEmptyAndRepeatedNames: a Newsgroups list with empty names and groups named
// again later, not next to themselves, looks each group up once. Targets 1 to 3 are articles 1
// to 3 of e2e.test, filled up to 900,001 (fillAbove): 900,001 to 899,999 records down. The
// cancels name:
//   - target 1: "e2e.third,,e2e.test" (the group after an empty name);
//   - target 2: ",,e2e.test," (empty names only around it);
//   - target 3: "e2e.test,e2e.third,,e2e.test,e2e.third" (both groups named twice).
//
// Each needs 900,001 records (e2e.third has no article, an empty name is no group), within
// the limit: e2e.test is searched to its end once and every target goes. A parse that stopped
// at the first empty name would miss targets 1 and 2; were e2e.test counted each time it is
// named, its share would be 500,000 records and target 3 would not be found. Each cancel's result
// in the dcontrol.ctl log is waited for ("1 items found"), and the lookup limit is then in
// neither log (in the dcontrol.ctl log it would come before the result). Passes on main (every
// name scanned, no limit) and on 11fef03f (repeats looked up once, within its limit).
//
// CtlCancel() splits its own copy of the list (ExecuteControl() makes it with zallocStrTrim2()
// and frees it with zfreeStr()) and puts the commas back; nothing else reads that copy, so this
// test can check the lookups but not the restored commas.
func TestCancelScanEmptyAndRepeatedNames(t *testing.T) {
	s, st := cancelScanBareCtl(t, nil, cancelScanCtlLog, "e2e.test")
	targets := []string{msgID(t), msgID(t), msgID(t)}
	for n, target := range targets {
		feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.test", "target", "body"))
		waitTop(t, s, n+1, "e2e.test")
	}
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	ctlLog := func() string {
		b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
		return string(b)
	}
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s\ndcontrol.ctl log:\n%s", generalLog(s), ctlLog())
		}
	}()

	for n, groups := range []string{"e2e.third,,e2e.test", ",,e2e.test,", "e2e.test,e2e.third,,e2e.test,e2e.third"} {
		sendCancel(t, p, targets[n], groups)
		want := ">> control cancel, 1 items found, "
		if got := cancelResult(t, s, n+1); !strings.HasPrefix(got, want) {
			t.Errorf("the cancel naming %q: %q, want %q...", groups, got, want)
		}
		if storedIn(t, r, "e2e.test", n+1) {
			t.Errorf("the cancel naming %q did not cancel its target, article %d of e2e.test (%d records down)", groups, n+1, cancelScanBigNE+2-(n+1))
		}
	}
	if !storedIn(t, r, "e2e.test", cancelScanBigNE+1) {
		t.Errorf("article %d of e2e.test, the filler, is gone", cancelScanBigNE+1)
	}
	if strings.Contains(ctlLog(), "lookup limit") {
		t.Errorf("the dcontrol.ctl log has a lookup limit: a group was counted more than once")
	}
	log := generalLog(s)
	for n, id := range targets {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of target %d logged the lookup limit: e2e.test was counted more than once", n+1)
		}
	}
}

// TestCancelScanTrackonlyCarryOver: with readerxover trackonly (and readercanlock all) no header
// is kept, so a copy found gives no Xref: to look the other groups up by, and every group is
// scanned within its share; what a group leaves unused goes to the groups after it. All three
// groups have a 1,000,000-slot index. e2e.third is filled up to 300,001 first; then target A is
// fed to all three groups (article 300002 of e2e.third, article 1 of e2e.test and e2e.other),
// target B to e2e.test and e2e.third (e2e.third:300003, e2e.test:2), and e2e.test and e2e.other
// are filled up to 580,001. A lookup needs 300,003 records in e2e.third and 580,001 in each big
// group. STAT gives nothing without a header, so the copies each cancel found are read from the
// dcontrol.ctl log (">> control cancel, <n> items found, ...").
//   - B naming e2e.third,e2e.test: 880,004 records, within the limit: found on top of e2e.third
//     and 580,000 records down e2e.test, "2 items found", no lookup limit; a second cancel of B
//     finds "0 items" (both copies were cancelled).
//   - A naming e2e.other,e2e.third,e2e.test: 1,460,005 records, over the limit. e2e.third needs
//     less than the level and gets its 300,003, the big groups get the level, 349,998 each
//     (e2e.other, the first, may scan 349,999, with the one record left over). e2e.other is
//     searched in part. e2e.third finds A two records down and leaves 300,001 of its share to
//     e2e.test, which may then scan 649,999 records and reaches A 580,001 down (its share alone
//     would not). So "2 items found" and "cancel <A>: lookup limit of 1000000 overview index
//     records reached, 1 group(s) searched in part, the first e2e.other"; a cancel of A naming
//     e2e.other alone then finds the copy left there ("1 items found").
//
// Fails on main (A: "3 items found" and no limit; the cancel of A naming e2e.other then finds
// none). Fails on 11fef03f (one limit spent in list order: e2e.other is scanned to its end and A
// goes from it, the limit is reached in e2e.test, the line reads "reached in e2e.test, later
// groups not searched", and the cancel naming e2e.other finds none).
func TestCancelScanTrackonlyCarryOver(t *testing.T) {
	s, st := cancelScanBareCtl(t, map[string]string{"readerxover": "trackonly"}, cancelScanCtlLog, "e2e.test", "e2e.other", "e2e.third")
	a, b := msgID(t), msgID(t)
	fillAbove(t, s, st, 300000, "e2e.third")
	feedReader(t, s, st, "e2e.test", newArticle(a, "e2e.test,e2e.other,e2e.third", "target A", "body"))
	waitTop(t, s, 300002, "e2e.third")
	feedReader(t, s, st, "e2e.test", newArticle(b, "e2e.test,e2e.third", "target B", "body"))
	waitTop(t, s, 300003, "e2e.third")
	waitTop(t, s, 2, "e2e.test")
	waitTop(t, s, 1, "e2e.other")
	fillAbove(t, s, st, 580000, "e2e.test", "e2e.other")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			cl, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
			t.Logf("general log:\n%s\ndcontrol.ctl log:\n%s", generalLog(s), cl)
		}
	}()

	for k, c := range []struct {
		target, name, groups string
		found                int
	}{
		{b, "B", "e2e.third,e2e.test", 2},
		{b, "B", "e2e.third,e2e.test", 0},
		{a, "A", "e2e.other,e2e.third,e2e.test", 2},
		{a, "A", "e2e.other", 1},
	} {
		sendCancel(t, p, c.target, c.groups)
		want := ">> control cancel, " + strconv.Itoa(c.found) + " items found, "
		if got := cancelResult(t, s, k+1); !strings.HasPrefix(got, want) {
			t.Errorf("cancel %d, of %s naming %s: %q, want %q...", k+1, c.name, c.groups, got, want)
		}
	}
	want := cancelLimitLine("cancel "+a, 1, "e2e.other")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the cancel of A in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	if strings.Contains(generalLog(s), "cancel "+b+": lookup limit") {
		t.Errorf("a cancel of B (880,004 records, within the limit) logged the lookup limit")
	}
}

// TestCancelScanRefusedXrefCopies: each copy found is checked against its own Cancel-Lock
// (canLockDecide(), #546), the copies found after the first by Xref: number too, and none of
// them is cancelled when each is refused. readercanlock require-auth;
// the targets have no Cancel-Lock (refused: "target has no Cancel-Lock") and are crossposted to
// e2e.test, e2e.other and e2e.third as articles 1 and 2; then e2e.test and e2e.other are filled
// up to 900,001, so the targets lie beyond the share of the big groups (499,999 each).
//   - target 1 naming e2e.third,e2e.test,e2e.other: found in e2e.third and refused, the big
//     groups looked up by the Xref numbers: ">> control cancel, 3 items found, refused, target
//     has no Cancel-Lock" in the dcontrol.ctl log;
//   - target 2 naming e2e.test,e2e.other,e2e.third: the big groups searched in part, found in
//     e2e.third and refused, the big groups looked up again by number: "3 items found" likewise.
//
// Every copy stays, the general log has "cancel <id>: refused, target has no Cancel-Lock, 0
// item(s)" for both and no lookup limit (no group is left searched in part). Passes on main
// (every group scanned to its end: 3 copies found, none cancelled). Fails on 11fef03f: the limit
// is reached in e2e.other, target 1 finds "2 items" and target 2 "1 items" (e2e.third not
// searched), and the limit is logged.
func TestCancelScanRefusedXrefCopies(t *testing.T) {
	s, st := cancelScanBareCtl(t, map[string]string{"readercanlock": "require-auth"}, cancelScanCtlLog, "e2e.test", "e2e.other")
	all := []string{"e2e.test", "e2e.other", "e2e.third"}
	targets := []string{msgID(t), msgID(t)}
	for n, target := range targets {
		feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.test,e2e.other,e2e.third", "target", "body"))
		waitTop(t, s, n+1, all...)
	}
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test", "e2e.other")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			cl, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
			t.Logf("general log:\n%s\ndcontrol.ctl log:\n%s", generalLog(s), cl)
		}
	}()

	for n, groups := range []string{"e2e.third,e2e.test,e2e.other", "e2e.test,e2e.other,e2e.third"} {
		sendCancel(t, p, targets[n], groups)
		want := ">> control cancel, 3 items found, refused, target has no Cancel-Lock"
		if got := cancelResult(t, s, n+1); got != want {
			t.Errorf("the cancel of target %d naming %s: %q, want %q", n+1, groups, got, want)
		}
		for _, g := range all {
			if !storedIn(t, r, g, n+1) {
				t.Errorf("the refused cancel of target %d naming %s removed its copy, article %d of %s", n+1, groups, n+1, g)
			}
		}
	}
	for n, id := range targets {
		want := "cancel " + id + ": refused, target has no Cancel-Lock, 0 item(s)"
		testkit.WaitFor(t, 10*time.Second, "the refusal of target "+strconv.Itoa(n+1)+" in the general log", func() bool {
			return strings.Contains(generalLog(s), want)
		})
		if strings.Contains(generalLog(s), "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of target %d logged the lookup limit", n+1)
		}
	}
}

// TestCancelScanXrefSkipsUnlisted: once a copy is found, a named group that its Xref: does not
// list is not searched. xref slave mode; e2e.test and e2e.other are big (a filler at 900,001
// in both, 1,000,000-slot indexes). Target A is e2e.third:1 alone, its Xref
// "e2e.third:1<TAB>e2e.other:3": only e2e.third is in Newsgroups, but the cancel counts
// e2e.other as named, finds nothing at e2e.other:3 and scans it. Target B is e2e.third:2 alone,
// Xref "e2e.third:2". The level is 499,999.
//   - A naming e2e.third,e2e.test,e2e.other: found in e2e.third; e2e.test, not in the Xref, is
//     skipped and its share goes on, so e2e.other may scan 999,998 records and is searched to
//     its end (900,001): no lookup limit is logged. Had e2e.test been scanned, even only within
//     its share, e2e.other would have had 499,999 records and been logged as searched in part.
//   - B naming e2e.test,e2e.other,e2e.third: the big groups are searched in part, B is found in
//     e2e.third, and as its Xref lists neither big group they do not count as searched in part:
//     no lookup limit is logged.
//   - a cancel of an absent Message-ID naming e2e.test,e2e.other,e2e.third logs "... 2 group(s)
//     searched in part, the first e2e.test"; it is waited for, then the cancels of A and B are
//     checked for no limit line.
//
// The fillers stay. Fails on main (no line for the absent Message-ID). Fails on 11fef03f (old
// line format; e2e.test is scanned to its end). Fails on 193f3d50: e2e.test is scanned for A
// (499,999 records), e2e.other is left 499,999, and both cancels log the limit. Passes on
// d1014878 (same skip and carry-over).
func TestCancelScanXrefSkipsUnlisted(t *testing.T) {
	s, st := cancelScanBare(t, map[string]string{"readerxrefslavehost": PathHost}, "e2e.test", "e2e.other")
	xref := func(nums string) string { return "Xref: " + PathHost + " " + nums }
	a, b := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test",
		withHeader(newArticle(a, "e2e.third", "target A", "body"), xref("e2e.third:1\te2e.other:3")),
		withHeader(newArticle(b, "e2e.third", "target B", "body"), xref("e2e.third:2")),
		withHeader(newArticle(msgID(t), "e2e.test,e2e.other", "filler", "x"), xref("e2e.test:900001 e2e.other:900001")))
	waitTop(t, s, 900001, "e2e.test", "e2e.other")
	waitTop(t, s, 2, "e2e.third")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	sendCancel(t, p, a, "e2e.third,e2e.test,e2e.other")
	if storedIn(t, r, "e2e.third", 1) {
		t.Errorf("the cancel of A naming e2e.third,e2e.test,e2e.other left its copy, article 1 of e2e.third")
	}
	sendCancel(t, p, b, "e2e.test,e2e.other,e2e.third")
	if storedIn(t, r, "e2e.third", 2) {
		t.Errorf("the cancel of B naming e2e.test,e2e.other,e2e.third left its copy, article 2 of e2e.third")
	}
	for _, g := range []string{"e2e.test", "e2e.other"} {
		if !storedIn(t, r, g, 900001) {
			t.Errorf("article 900001 of %s, the filler, is gone", g)
		}
	}
	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.test,e2e.other,e2e.third")
	want := cancelLimitLine("cancel "+absent, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	log := generalLog(s)
	for name, id := range map[string]string{"A": a, "B": b} {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of %s logged the lookup limit for a group its Xref does not name", name)
		}
	}
}

// TestCancelScanTrackonlyScansUnlisted: without a stored header (readerxover trackonly,
// readercanlock all) a copy found gives no Xref, so no group is skipped: every named group is
// searched within its share. e2e.test and e2e.other are big (filled up to 900,001), the target
// is article 1 of e2e.third alone. A cancel naming e2e.third,e2e.test,e2e.other finds it on top
// of e2e.third (">> control cancel, 1 items found, ..." in the dcontrol.ctl log), then searches
// e2e.test (500,000 records) and e2e.other (499,999) in part, and logs "cancel <id>: lookup
// limit of 1000000 overview index records reached, 2 group(s) searched in part, the first
// e2e.test". Passes on 193f3d50 (no Xref there either). Fails on main (no limit line: both
// groups scanned to their end) and on 11fef03f (e2e.test scanned to its end, the line reads
// "reached in e2e.other, later groups not searched").
func TestCancelScanTrackonlyScansUnlisted(t *testing.T) {
	s, st := cancelScanBareCtl(t, map[string]string{"readerxover": "trackonly"}, cancelScanCtlLog, "e2e.test", "e2e.other")
	target := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.third", "target", "body"))
	waitTop(t, s, 1, "e2e.third")
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test", "e2e.other")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			cl, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cancel.log"))
			t.Logf("general log:\n%s\ndcontrol.ctl log:\n%s", generalLog(s), cl)
		}
	}()

	sendCancel(t, p, target, "e2e.third,e2e.test,e2e.other")
	if got, want := cancelResult(t, s, 1), ">> control cancel, 1 items found, "; !strings.HasPrefix(got, want) {
		t.Errorf("the cancel naming e2e.third,e2e.test,e2e.other: %q, want %q...", got, want)
	}
	want := cancelLimitLine("cancel "+target, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the cancel in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
}

// TestCancelScanXrefBareCR: the feed takes an Xref: value with its CR and LF bytes removed, so
// a bare CR inside a token does not split it: in xref slave mode "e2e.third:1 e2e.<CR>test:5"
// numbers the target as e2e.third:1 and e2e.test:5. A cancel naming e2e.third,e2e.test finds it
// in e2e.third and must read the same "e2e.test:5" from that copy's Xref, so e2e.test counts as
// listed and the copy there goes (by its number). Fails on 369fed0e, where the cancel split the
// value at the CR ("e2e." and "test:5"), counted e2e.test as not listed and skipped it. Passes on
// main, 11fef03f and 193f3d50 (no skip: e2e.test is scanned and the copy found).
func TestCancelScanXrefBareCR(t *testing.T) {
	s, st := cancelScanBare(t, map[string]string{"readerxrefslavehost": PathHost})
	target := msgID(t)
	feedReader(t, s, st, "e2e.test",
		withHeader(newArticle(target, "e2e.third,e2e.test", "target", "body"),
			"Xref: "+PathHost+" e2e.third:1 e2e.\rtest:5"))
	waitTop(t, s, 5, "e2e.test")
	waitTop(t, s, 1, "e2e.third")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	sendCancel(t, p, target, "e2e.third,e2e.test")
	for g, num := range map[string]int{"e2e.third": 1, "e2e.test": 5} {
		if storedIn(t, r, g, num) {
			t.Errorf("the cancel naming e2e.third,e2e.test left its copy, article %d of %s", num, g)
		}
	}
}

// TestCancelScanXrefColonGroup: a group name may hold a ':' (ValidGroupName() allows it), and
// dreaderd's own Xref: then has a token like "e2e.co:lon:1". A group counts as listed by any
// token that starts with "<group>:", so a cancel naming e2e.third,e2e.co:lon finds the target in
// e2e.third and removes its copy from e2e.co:lon by the number there. Fails on 369fed0e, which
// took a token's name up to its first ':' ("e2e.co"), counted e2e.co:lon as not listed and
// skipped it. The group :e2e.lead (a name that starts with ':') is named by ":e2e.lead:1": f0ace992
// dropped every token starting with ':', counted it as not listed and skipped it (review r7 F1).
// The group e2e.co holds a decoy as article 1 and the target as article 2. The stored Xref is
// "<host> :e2e.lead:1 e2e.co:lon:1 e2e.third:1 e2e.co:2": its first word that starts with
// "e2e.co:" is "e2e.co:lon:1", which gives e2e.co no number under the feed's rule ("lon:1" is
// not a decimal); the older reading (strtoll(), 1 if below 1) gives 1, the decoy, refused by
// its Message-ID; the target is found at the number written as plain digits, "e2e.co:2". Passes
// on main, e58257fa, 11fef03f and 193f3d50 (no skip: the groups are scanned).
func TestCancelScanXrefColonGroup(t *testing.T) {
	skipWithoutCanLockMode(t)
	const colon = "e2e.co:lon"
	const lead = ":e2e.lead" // a name that starts with ':' (ValidGroupName allows it)
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.third", "e2e.co", colon, lead},
		Config: map[string]string{"readercanlock": "all"},
		Files:  map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n", "dexpire.ctl": "*:x30\n"},
	})
	target := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.co", "decoy", "x"))
	waitTop(t, s, 1, "e2e.co")
	// e2e.co first: dreaderd writes the Xref in the reverse order (AssignArticleNo() prepends),
	// so "e2e.co:2" comes after "e2e.co:lon:1"
	feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.co,e2e.third,"+colon+","+lead, "target", "body"))
	waitTop(t, s, 1, "e2e.third", colon, lead)
	waitTop(t, s, 2, "e2e.co")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	groups := "e2e.third," + colon + "," + lead + ",e2e.co"
	sendCancel(t, p, target, groups)
	for g, num := range map[string]int{"e2e.third": 1, colon: 1, lead: 1, "e2e.co": 2} {
		if storedIn(t, r, g, num) {
			t.Errorf("the cancel naming %s left its copy, article %d of %s", groups, num, g)
		}
	}
	if !storedIn(t, r, "e2e.co", 1) {
		t.Errorf("the cancel naming %s removed the decoy, article 1 of e2e.co", groups)
	}
}

// TestCancelScanXrefPlainNumber: the second number cancelXrefFind() gives a group, the first
// word written as "<group>:<digits>" (dreaderd's own Xref form), is the only way to a copy when
// the first, taken as a feed in xref slave mode would take it, gives none. Groups e2e.co and
// e2e.co:lon (a ':' is allowed in group names), no slave mode. e2e.co holds a decoy as article
// 1 and the target as article 2 and is filled up to 900,001 (1,000,000-slot index), as is
// e2e.other; the target is also e2e.third:1 and e2e.co:lon:1. dreaderd writes the Xref with its
// host word first and the groups in the reverse order of Newsgroups (AssignArticleNo()
// prepends): "<host> e2e.co:lon:1 e2e.third:1 e2e.co:2". A cancel naming e2e.co,e2e.other,
// e2e.third gives the big groups 499,999 records each: e2e.co is searched in part (the target is
// 900,000 down), e2e.other too, and the target is found in e2e.third. On the second look-up the
// first word for e2e.co is "e2e.co:lon:1": under the feed's rule (#581: a positive decimal only)
// it gives no number, and the older reading kept for articles stored before #581 (strtoll() of
// "lon:1", below 1, so 1) gives the decoy, refused by its Message-ID; the second number, from
// "e2e.co:2", is the target, which goes. e2e.other is not in the Xref: not counted. No limit is
// logged (an absent Message-ID's line anchors that check); the fillers, the copy in e2e.co:lon
// (not named by the cancel) and the decoy stay. Fails without
// the second number (the copy in e2e.co stays and the limit is logged), on main and on e58257fa
// (no line for the absent Message-ID), on 11fef03f (e2e.third not searched) and on 193f3d50
// (e2e.other logged); passes on d1014878, abae8581, 8678a564 and this branch.
func TestCancelScanXrefPlainNumber(t *testing.T) {
	skipWithoutCanLockMode(t)
	const colon = "e2e.co:lon"
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.other", "e2e.third", "e2e.co", colon},
		Config: map[string]string{"readercanlock": "all"},
		Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n",
			"dexpire.ctl": "*:x30\ne2e.co:a1000000\ne2e.other:a1000000\n"},
	})
	target := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.co", "decoy", "x"))
	waitTop(t, s, 1, "e2e.co")
	feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.co,e2e.third,"+colon, "target", "body"))
	waitTop(t, s, 2, "e2e.co")
	waitTop(t, s, 1, "e2e.third", colon)
	fillAbove(t, s, st, cancelScanBigNE, "e2e.co", "e2e.other")
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	sendCancel(t, p, target, "e2e.co,e2e.other,e2e.third")
	for g, num := range map[string]int{"e2e.co": 2, "e2e.third": 1} {
		if storedIn(t, r, g, num) {
			t.Errorf("the cancel naming e2e.co,e2e.other,e2e.third left its copy, article %d of %s", num, g)
		}
	}
	for g, num := range map[string]int{"e2e.co": 1, colon: 1} {
		if !storedIn(t, r, g, num) {
			t.Errorf("article %d of %s (the decoy, or the copy in a group the cancel does not name) is gone", num, g)
		}
	}
	for _, g := range []string{"e2e.co", "e2e.other"} {
		if !storedIn(t, r, g, cancelScanBigNE+1) {
			t.Errorf("article %d of %s, the filler, is gone", cancelScanBigNE+1, g)
		}
	}
	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.co,e2e.other")
	want := cancelLimitLine("cancel "+absent, 2, "e2e.co")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	if strings.Contains(generalLog(s), "cancel "+target+": lookup limit") {
		t.Errorf("the cancel of the target logged the lookup limit: e2e.co was not reached by its second number")
	}
}

// patchOverData replaces old by repl, of the same length, in the overview data files of the
// reader site s (dreaderd stopped), as an older dreaderd would have written them, and returns
// how many places it changed. Index records keep their offsets and lengths.
func patchOverData(t *testing.T, s *Site, old, repl string) int {
	t.Helper()
	if len(old) != len(repl) {
		t.Fatalf("patchOverData: %q and %q differ in length", old, repl)
	}
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	n := 0
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "data.") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if c := bytes.Count(b, []byte(old)); c > 0 {
			n += c
			return os.WriteFile(path, bytes.ReplaceAll(b, []byte(old), []byte(repl)), 0)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("patchOverData under %s: %v", home, err)
	}
	return n
}

// TestCancelScanXrefPre581Number: a feed before the Xref number validation (#581) numbered a
// group in xref slave mode by strtoll() of what follows "<group>:", 1 if below 1, and articles
// it stored keep that Xref in the overview after an upgrade. The cancel still looks such a group
// up at that number when the validated reading gives none. The articles are fed with numbers
// today's feed takes ("e2e.test:0001", "e2e.test:0003", "e2e.test:0005": leading zeros are
// digits) and their stored headers are then changed, dreaderd stopped, to forms only the older
// feed took, "-001", "+003" and "-005" (same length; the index is untouched). e2e.test and
// e2e.other are big (1,000,000-slot indexes, fillers at 900,005 and 900,007). Target A is
// e2e.third:1 and e2e.test:3, target B e2e.third:2 and e2e.test:5, target C e2e.third:3 and
// e2e.test:1. Each is cancelled naming e2e.test,e2e.other,e2e.third, in the order A, B, C: the big
// groups get 499,998 records each and are searched in part (the copies are about 900,000 down),
// the target is found in e2e.third, and e2e.test is then looked up at its Xref number by the
// older reading:
//   - A, "+003": 3, A's copy, which goes; no lookup limit is logged;
//   - B, "-005": below 1, so 1, which is C's copy: refused by its Message-ID, so C stays; B's
//     copy at e2e.test:5 stays and "cancel <B>: lookup limit ... 1 group(s) searched in part,
//     the first e2e.test" is logged;
//   - C, "-001": below 1, so 1, C's copy, which goes; no lookup limit is logged. Without the
//     clamp to 1 (the raw -1, or no number) C's copy, 900,005 records down, would stay and C
//     would log the limit.
//
// A cancel of an absent Message-ID naming the big groups, logged last, anchors the checks for no
// line. The fillers stay. Fails on e6556e4b (only the validated reading: the copies of A and C
// stay and both log the limit). Passes on the heads before the rebase onto #581 (421a2150: the
// lenient reading). Fails on main (no limit: B's copy goes, no lines).
func TestCancelScanXrefPre581Number(t *testing.T) {
	s, st := cancelScanBare(t, map[string]string{"readerxrefslavehost": PathHost}, "e2e.test", "e2e.other")
	xref := func(nums string) string { return "Xref: " + PathHost + " " + nums }
	a, b, c := msgID(t), msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test",
		withHeader(newArticle(a, "e2e.test,e2e.third", "target A", "body"), xref("e2e.third:1 e2e.test:0003")),
		withHeader(newArticle(b, "e2e.test,e2e.third", "target B", "body"), xref("e2e.third:2 e2e.test:0005")),
		withHeader(newArticle(c, "e2e.test,e2e.third", "target C", "body"), xref("e2e.third:3 e2e.test:0001")),
		withHeader(newArticle(msgID(t), "e2e.test,e2e.other", "filler", "x"), xref("e2e.test:900005 e2e.other:900007")))
	waitTop(t, s, 900005, "e2e.test")
	waitTop(t, s, 900007, "e2e.other")
	waitTop(t, s, 3, "e2e.third")
	s.Proc.Stop()
	// each target has its header in the data files of e2e.test and e2e.third
	for _, pc := range [][2]string{{" e2e.test:0003", " e2e.test:+003"}, {" e2e.test:0005", " e2e.test:-005"},
		{" e2e.test:0001", " e2e.test:-001"}} {
		if n := patchOverData(t, s, pc[0], pc[1]); n != 2 {
			t.Fatalf("%q found %d times in the overview data, want 2 (e2e.test and e2e.third)", pc[0], n)
		}
	}
	restartReader(t, s)
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	p := s.dialFrom(t, PeerIP)
	defer p.ExpectCmd(205, "QUIT")
	p.Deadline = 2 * time.Minute
	defer func() {
		if t.Failed() {
			t.Logf("general log:\n%s", generalLog(s))
		}
	}()

	const groups = "e2e.test,e2e.other,e2e.third"
	sendCancel(t, p, a, groups)
	for g, num := range map[string]int{"e2e.third": 1, "e2e.test": 3} {
		if storedIn(t, r, g, num) {
			t.Errorf("the cancel of A naming %s left its copy, article %d of %s", groups, num, g)
		}
	}
	sendCancel(t, p, b, groups)
	if storedIn(t, r, "e2e.third", 2) {
		t.Errorf("the cancel of B naming %s left its copy, article 2 of e2e.third", groups)
	}
	if !storedIn(t, r, "e2e.test", 5) {
		t.Errorf("B's copy, article 5 of e2e.test (900,001 records down, its older number pointing at C's copy), is gone")
	}
	if !storedIn(t, r, "e2e.test", 1) {
		t.Fatalf("the cancel of B removed C's copy, article 1 of e2e.test (B's older number points at it)")
	}
	sendCancel(t, p, c, groups)
	for g, num := range map[string]int{"e2e.third": 3, "e2e.test": 1} {
		if storedIn(t, r, g, num) {
			t.Errorf("the cancel of C naming %s left its copy, article %d of %s", groups, num, g)
		}
	}
	for g, num := range map[string]int{"e2e.test": 900005, "e2e.other": 900007} {
		if !storedIn(t, r, g, num) {
			t.Errorf("article %d of %s, the filler, is gone", num, g)
		}
	}
	absent := msgID(t)
	sendCancel(t, p, absent, "e2e.test,e2e.other")
	want := cancelLimitLine("cancel "+absent, 2, "e2e.test")
	testkit.WaitFor(t, 10*time.Second, "the lookup limit of the absent Message-ID in the general log", func() bool {
		return strings.Contains(generalLog(s), want)
	})
	log := generalLog(s)
	if line := cancelLimitLine("cancel "+b, 1, "e2e.test"); !strings.Contains(log, line) {
		t.Errorf("general log lacks %q", line)
	}
	for name, id := range map[string]string{"A": a, "C": c} {
		if strings.Contains(log, "cancel "+id+": lookup limit") {
			t.Errorf("the cancel of %s logged the lookup limit: e2e.test was not reached by the older number", name)
		}
	}
}
