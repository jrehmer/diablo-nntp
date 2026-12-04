package e2e

// D-373: with readernocem on, a NoCeM notice fed to dreaderd header-only (MODE HEADFEED, as
// dnewslink -H sends it: the header with a Bytes: line, the blank line, no body) has no
// "@@BEGIN NCM HEADERS" line, so it cannot be queued. The drop is logged; with readernocemfetch
// on, the feed fetches the notice's body from the reader's spool server (dserver.hosts, the
// fake spool here) first, as for a reader's ARTICLE, and then queues it. The feed connection
// comes from PeerIP, which may only feed (DefaultReaderAccess), so it is served by the feed-only
// fork (readerfeedforks 1).

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// headFeedReader feeds articles (lines as newArticle or noticeLines make them) to the reader
// as a header-only feed from PeerIP, on one connection: MODE HEADFEED (250), then per article
// IHAVE with its header, a "Bytes: <size> <lines>" line and the blank line, and no body (235).
// With spool set, each whole article is first put in the spool st under group, where dreaderd
// fetches bodies.
func headFeedReader(tb testing.TB, s *Site, st *fakeserver.Store, group string, spool bool, arts ...[]string) {
	tb.Helper()
	p := s.dialFrom(tb, PeerIP)
	p.ExpectCmd(250, "MODE HEADFEED")
	for _, a := range arts {
		headFeedArticle(tb, p, st, group, spool, a)
	}
	p.ExpectCmd(205, "QUIT")
}

// headFeedArticle feeds one article header-only over p, a feed connection after MODE HEADFEED,
// as headFeedReader does (IHAVE, the header with its Bytes: line, 235); with spool set the
// whole article is first put in the spool st under group.
func headFeedArticle(tb testing.TB, p *client.Conn, st *fakeserver.Store, group string, spool bool, a []string) {
	tb.Helper()
	head, body := splitArticle(a)
	id := headerValue(head, "Message-ID")
	if spool {
		st.AddArticle(group, fakeserver.Article{MessageID: id, Headers: head, Body: body})
	}
	size := len(strings.Join(a, "\r\n")) + 2
	lines := append(slices.Clone(head), fmt.Sprintf("Bytes: %d %d", size, len(body)), "")
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(lines))
	p.ExpectStatus(235, "IHAVE "+id)
}

// nocemReaderSite starts a reader (e2e.test, e2e.other) with readernocem on and config, the
// fake spool st, dbin/ (dnocem) and the issuer's key, and feeds it one plain article in
// e2e.test, whose Message-ID it returns with a reader connection.
func nocemReaderSite(t *testing.T, k *nocemKeys, config map[string]string) (*Site, *fakeserver.Store, *fakeserver.Server, *client.Conn, string) {
	t.Helper()
	conf := map[string]string{"readernocem": "on"}
	for n, v := range config {
		conf[n] = v
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: conf})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "spam", "body"))
	c := s.Reader(t)
	t.Cleanup(func() { c.Cmd("QUIT") })
	waitCount(t, c, "e2e.test", 1)
	return s, st, spool, c, id
}

// spoolAsked: did dreaderd ask the spool server for the article id ("article <id>")?
func spoolAsked(spool *fakeserver.Server, id string) bool {
	for _, l := range spool.Lines() {
		if strings.EqualFold(l, "article "+id) {
			return true
		}
	}
	return false
}

// logNotice logs the general log lines of s that contain what (a notice's Message-ID).
func logNotice(t *testing.T, s *Site, what string) {
	t.Helper()
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, what) {
			t.Logf("log: %s", l)
		}
	}
}

// nocemNotQueued checks that nothing is queued, dnocem did not run and id is still listed.
func nocemNotQueued(t *testing.T, s *Site, c *client.Conn, id string) {
	t.Helper()
	if names, _ := queueFiles(t, s, "reader"); len(names) > 0 {
		t.Errorf("queued: %v", names)
	}
	if strings.Contains(generalLog(s), "run started") {
		t.Errorf("dnocem ran")
	}
	if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id) {
		t.Errorf("%s was hidden", id)
	}
}

// TestNocemReaderHeadFeedDropLogged: D-373 (1). readernocem on, readernocemfetch off (the
// default): a notice fed header-only is taken (235) but cannot be queued, as it has no body. The
// general log says so once, naming the notice: "notice <id> dropped: no @@BEGIN NCM HEADERS line
// (header-only feed)". Nothing is queued, dnocem does not run, the listed article stays, the
// spool server is not asked for the notice, and a plain article fed after it on the same
// connection is taken. Fails on main: the drop was not logged.
func TestNocemReaderHeadFeedDropLogged(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	s, st, spool, c, id := nocemReaderSite(t, k, nil)
	notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	after := msgID(t)
	headFeedReader(t, s, st, "news.lists.filters", true, notice, newArticle(after, "e2e.test", "after the notice", "body"))
	waitCount(t, c, "e2e.test", 2)

	logNotice(t, s, nid)
	want := "notice " + nid + " dropped: no @@BEGIN NCM HEADERS line (header-only feed)"
	if n := strings.Count(generalLog(s), want); n != 1 {
		t.Errorf("general log has %q %d times, want once", want, n)
	}
	nocemNotQueued(t, s, c, id)
	if spoolAsked(spool, nid) {
		t.Errorf("the spool server was asked for the notice %s (readernocemfetch is off)", nid)
	}
}

// TestNocemReaderFetch: D-373 (3). readernocem and readernocemfetch on.
//   - fetched: a notice fed header-only whose whole article is on the spool server (its signed
//     text starts with a line ".dot line", sent dot-stuffed) is fetched from there ("article
//     <id>"), queued and acted on: the listed article is no longer listed by XOVER, the queue
//     ends empty, the log says "notice <id>: body fetched from"; a plain article fed after the
//     notice on the same connection is taken, so the feed goes on after the fetch.
//   - not on the spool: the spool server answers 430: "notice <id> dropped: its body was not
//     fetched (...: 430 ...)" is logged, nothing is queued, dnocem does not run, the article stays.
//   - no marker: the spool server's article has "@@BEGIN NCM HEADER" instead of the marker:
//     "notice <id> dropped: no @@BEGIN NCM HEADERS line in the body fetched from" is logged,
//     nothing is queued.
//   - too large: with feedermaxartsize 4096 a fetched notice of about 7 KB is dropped, logged
//     with the limit, as a fed one is (TestNocemTriggerReaderMaxArt); nothing is queued.
//   - full feed (control): the notice fed whole with IHAVE (no MODE HEADFEED) is queued and acted
//     on as before, without a fetch (the spool server is not asked for it, no "body fetched").
//
// Fails on main: readernocemfetch is not known there, and dreaderd does not start.
func TestNocemReaderFetch(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	fetch := map[string]string{"readernocemfetch": "on"}

	t.Run("fetched", func(t *testing.T) {
		s, st, spool, c, id := nocemReaderSite(t, k, fetch)
		notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, ".dot line\n"+nocemText(nocemFields{}, id+" e2e.test"))))
		after := msgID(t)
		headFeedReader(t, s, st, "news.lists.filters", true, notice, newArticle(after, "e2e.test", "after the notice", "body"))
		testkit.WaitFor(t, testkit.Deadline(), "the article hidden", func() bool {
			got, _ := readerIds(t, c, "e2e.test")
			return !hasString(got, id) && hasString(got, after)
		})
		testkit.WaitFor(t, testkit.Deadline(), "the queue empty", func() bool {
			names, _ := queueFiles(t, s, "reader")
			return len(names) == 0 && strings.Contains(generalLog(s), ": run done, 1 notices, 0 left")
		})
		logNotice(t, s, nid)
		g := generalLog(s)
		if !strings.Contains(g, "notice "+nid+": body fetched from") {
			t.Errorf("general log has no \"body fetched\" line for %s", nid)
		}
		if strings.Contains(g, "notice "+nid+" dropped") {
			t.Errorf("general log has a drop of %s", nid)
		}
		if !spoolAsked(spool, nid) {
			t.Errorf("the spool server was not asked for %s", nid)
		}
		noZombies(t, s)
	})

	t.Run("not on the spool", func(t *testing.T) {
		s, st, _, c, id := nocemReaderSite(t, k, fetch)
		notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
		after := msgID(t)
		// the plain article after it is not on the spool either: only its header is needed
		headFeedReader(t, s, st, "news.lists.filters", false, notice, newArticle(after, "e2e.test", "after the notice", "body"))
		waitCount(t, c, "e2e.test", 2)
		logNotice(t, s, nid)
		want := "notice " + nid + " dropped: its body was not fetched ("
		if g := generalLog(s); strings.Count(g, want) != 1 || !strings.Contains(g, ": 430 ") {
			t.Errorf("general log: want one %q with the 430", want)
		}
		nocemNotQueued(t, s, c, id)
	})

	t.Run("no marker", func(t *testing.T) {
		s, st, _, c, id := nocemReaderSite(t, k, fetch)
		signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))
		notice, nid := noticeLines(nocemArticle(strings.Replace(signed, "@@BEGIN NCM HEADERS", "@@BEGIN NCM HEADER", 1)))
		headFeedReader(t, s, st, "news.lists.filters", true, notice)
		want := "notice " + nid + " dropped: no @@BEGIN NCM HEADERS line in the body fetched from"
		testkit.WaitFor(t, testkit.Deadline(), "the drop logged", func() bool {
			return strings.Contains(generalLog(s), want)
		})
		logNotice(t, s, nid)
		if n := strings.Count(generalLog(s), want); n != 1 {
			t.Errorf("general log has %q %d times, want once", want, n)
		}
		nocemNotQueued(t, s, c, id)
	})

	t.Run("too large", func(t *testing.T) {
		s, st, _, c, id := nocemReaderSite(t, k, map[string]string{"readernocemfetch": "on", "feedermaxartsize": "4096"})
		notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer,
			nocemText(nocemFields{}, append(nocemPadding(), id+" e2e.test")...))))
		headFeedReader(t, s, st, "news.lists.filters", true, notice)
		want := "notice dropped: more than 4096 bytes (feedermaxartsize)"
		testkit.WaitFor(t, testkit.Deadline(), "the drop logged", func() bool {
			return strings.Contains(generalLog(s), want)
		})
		logNotice(t, s, "nocem: ")
		if g := generalLog(s); strings.Contains(g, "notice "+nid+" dropped") || strings.Contains(g, "body fetched") {
			t.Errorf("general log has a second line for %s", nid)
		}
		nocemNotQueued(t, s, c, id)
	})

	t.Run("full feed", func(t *testing.T) {
		s, st, spool, c, id := nocemReaderSite(t, k, fetch)
		notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
		feedReader(t, s, st, "news.lists.filters", notice)
		testkit.WaitFor(t, testkit.Deadline(), "the article hidden", func() bool {
			got, _ := readerIds(t, c, "e2e.test")
			return !hasString(got, id)
		})
		testkit.WaitFor(t, testkit.Deadline(), "the queue empty", func() bool {
			names, _ := queueFiles(t, s, "reader")
			return len(names) == 0 && strings.Contains(generalLog(s), ": run done, 1 notices, 0 left")
		})
		logNotice(t, s, nid)
		if spoolAsked(spool, nid) {
			t.Errorf("the spool server was asked for %s, which was fed whole", nid)
		}
		if strings.Contains(generalLog(s), "body fetched") {
			t.Errorf("general log has a \"body fetched\" line")
		}
	})
}

// TestNocemReaderFetchSpoolStalls: D-373, review of #553. readernocem and readernocemfetch on,
// one spool server in dserver.hosts and no T flag (no timeout for its answers, the default).
// The spool server takes the ARTICLE request for the body of a first notice fed header-only
// and never answers it, but keeps the connection open; it answers everything else. Expected:
// after the 60-second limit the notice is dropped ("notice <id> dropped: no spool server sent
// its body within 60 seconds"), dreaderd closes that connection ("did not answer request <id>
// within 60 seconds, closing it") and opens a new one, and a second notice fed then on the same
// feed connection is fetched, queued and acted on (the article it lists is no longer listed).
// The first notice is asked for once and not queued: the article it lists stays. Takes 70 to
// 130 s (the limit is checked in the 30-second pass). Fails on d7e038b6: the connection stays
// open with the first request on it, and the second notice's fetch waits behind it until that
// notice is dropped too.
func TestNocemReaderFetchSpoolStalls(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	id1, id2 := msgID(t), msgID(t)
	notice1, nid1 := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: "e2e-stall-1"}, id1+" e2e.test"))))
	notice2, nid2 := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: "e2e-stall-2"}, id2+" e2e.test"))))

	// ARTICLE for the first notice gets no reply at all, and the store handler reads on
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	spool := fakeserver.New(t, fakeserver.Options{Store: st,
		Faults: fakeserver.Faults{OverrideLine: map[string][]string{"ARTICLE " + nid1: {}}}})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readernocem": "on", "readernocemfetch": "on"}})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)
	feedReader(t, s, st, "e2e.test", newArticle(id1, "e2e.test", "spam 1", "body"), newArticle(id2, "e2e.test", "spam 2", "body"))
	c := s.Reader(t)
	t.Cleanup(func() { c.Cmd("QUIT") })
	waitCount(t, c, "e2e.test", 2)

	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(250, "MODE HEADFEED")
	headFeedArticle(t, p, st, "news.lists.filters", true, notice1)
	testkit.WaitFor(t, testkit.Deadline(), "the spool server asked for "+nid1, func() bool {
		return spoolAsked(spool, nid1)
	})
	accepted, closed := spool.Accepted(), spool.Closed()
	start := time.Now()
	drop1 := "notice " + nid1 + " dropped: no spool server sent its body within 60 seconds"
	testkit.WaitFor(t, 150*time.Second, "the drop of "+nid1, func() bool {
		return strings.Contains(generalLog(s), drop1)
	})
	t.Logf("%s dropped %v after the request", nid1, time.Since(start).Round(time.Second))

	// the connection with the request is closed, and a new one opened
	if !testkit.Poll(45*time.Second, func() bool { return spool.Closed() > closed && spool.Accepted() > accepted }) {
		t.Errorf("45 s after the drop the spool server's connections are %d accepted, %d closed (%d, %d when %s was asked for): the connection with that request was not closed and opened again",
			spool.Accepted(), spool.Closed(), accepted, closed, nid1)
	}

	headFeedArticle(t, p, st, "news.lists.filters", true, notice2)
	drop2 := "notice " + nid2 + " dropped"
	start = time.Now()
	testkit.Poll(150*time.Second, func() bool {
		if strings.Contains(generalLog(s), drop2) {
			return true
		}
		got, _ := readerIds(t, c, "e2e.test")
		return !hasString(got, id2)
	})
	logNotice(t, s, nid1)
	logNotice(t, s, nid2)
	if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id2) {
		t.Fatalf("%s is still listed %v after the second notice %s was fed (dropped: %v)",
			id2, time.Since(start).Round(time.Second), nid2, strings.Contains(generalLog(s), drop2))
	}
	testkit.WaitFor(t, testkit.Deadline(), "the queue empty", func() bool {
		names, _ := queueFiles(t, s, "reader")
		return len(names) == 0 && strings.Contains(generalLog(s), ": run done, 1 notices, 0 left")
	})
	g := generalLog(s)
	if !strings.Contains(g, "notice "+nid2+": body fetched from") {
		t.Errorf("general log has no \"body fetched\" line for %s", nid2)
	}
	if want := "did not answer request " + nid1 + " within 60 seconds, closing it"; strings.Count(g, want) != 1 {
		t.Errorf("general log has %q %d times, want once", want, strings.Count(g, want))
	}
	if n := strings.Count(g, "notice "+nid1+" dropped"); n != 1 {
		t.Errorf("general log has %d drops of %s, want one", n, nid1)
	}
	asked := 0
	for _, l := range spool.Lines() {
		if strings.EqualFold(l, "article "+nid1) {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("the spool server was asked for %s %d times, want once", nid1, asked)
	}
	if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id1) {
		t.Errorf("%s is no longer listed: the dropped notice %s was acted on", id1, nid1)
	}
	p.ExpectCmd(205, "QUIT")
	noZombies(t, s)
}

// TestNocemReaderFromDiablo: the two setups of dreaderd(8) for notices on a header-only feed,
// with a real diablo feeder that is also the reader's spool server, and dnewslink feeding the
// reader as dspoolout would (-H for the header-only label).
//   - second label: the header-only label "reader" ends with "delgroupany news.lists.filters",
//     and a label "readernocem" without headfeed carries news.lists.filters: the notice is
//     queued only for readernocem, reaches the reader whole and is acted on (dnocem's run
//     cancels the listed article), with no drop logged; the listed article goes header-only.
//   - readernocemfetch: the header-only label alone carries both articles; with readernocemfetch
//     on, the reader fetches the notice's body from diablo ("body fetched from 127.0.0.1") and
//     acts on it.
//
// The second subtest fails on main (readernocemfetch is not known there).
func TestNocemReaderFromDiablo(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	for _, tc := range []struct {
		name   string
		second bool
	}{{"second label", true}, {"readernocemfetch", false}} {
		t.Run(tc.name, func(t *testing.T) {
			feeds := GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    addgroup *
    headfeed on
`
			conf := map[string]string{"readernocem": "on"}
			if tc.second {
				feeds += `    delgroupany news.lists.filters
end
label readernocem
    hostname 127.0.0.1
    alias dummy
    addgroup news.lists.filters
end
`
			} else {
				feeds += "end\n"
				conf["readernocemfetch"] = "on"
			}
			feeder := NewSite(t, SiteOptions{Newsfeeds: feeds})
			r := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Config: conf})
			if err := os.Symlink(r.Bin, filepath.Join(r.Dir, "dbin")); err != nil {
				t.Fatal(err)
			}
			k.install(t, r, nocemCtl)

			id := msgID(t)
			notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, ".dot line\n"+nocemText(nocemFields{}, id+" e2e.test"))))
			p := feeder.Peer(t)
			ihave(t, p, newArticle(id, "e2e.test", "spam", "body"))
			ihave(t, p, notice)
			p.ExpectCmd(205, "QUIT")

			_, rport, _ := net.SplitHostPort(r.Addr)
			if tc.second {
				feeder.waitQueue(t, "readernocem", 1)
				feeder.waitQueue(t, "reader", 1) // the notice is not in it
				feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", rport, "-H", "-B", PeerIP)
				feeder.Run(t, "dnewslink", "-b", "readernocem", "-h", "127.0.0.1", "-P", rport, "-B", PeerIP)
			} else {
				feeder.waitQueue(t, "reader", 2)
				feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", rport, "-H", "-B", PeerIP)
			}

			testkit.WaitFor(t, testkit.Deadline(), "the notice acted on", func() bool {
				g := generalLog(r)
				return strings.Contains(g, ": run done, 1 notices, 0 left") && strings.Contains(g, "reader: 1 cancelled")
			})
			c := r.Reader(t)
			defer c.Cmd("QUIT")
			if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
				t.Errorf("%s is still listed", id)
			}
			logNotice(t, r, nid)
			g := generalLog(r)
			if strings.Contains(g, "notice "+nid+" dropped") {
				t.Errorf("the notice was dropped")
			}
			if fetched := strings.Contains(g, "notice "+nid+": body fetched from 127.0.0.1"); fetched == tc.second {
				t.Errorf("\"body fetched from 127.0.0.1\" logged %v, want %v", fetched, !tc.second)
			}
		})
	}
}
