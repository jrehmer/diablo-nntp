package e2e

// dreaderd: the header lines its feed drops. The feed does not store a Bytes: header (a header
// feed's size and line count) or an Xref: it does not keep (any Xref: unless the reader is an
// xref slave; a POST with one is refused). D-466: NNAcceptArticle() reads at most 999 lines per
// pass and asked to be called again only when the last line it had read still had a length,
// which a dropped line does not: when the last line of a pass was such a header, a feed-only
// process (without readernocemfetch) never read that connection again (no reply, no close, its
// slot taken until dreaderd restarts, and each new try of the sender took one more), and a
// reader process answered a POST only after its pass over all connections, about every 30
// seconds (D-389). D-467: only the first line of a folded one was dropped; its continuation
// lines were stored as a part of the header before it, so after Newsgroups: they added groups
// (of a fed article, and of a POST) and after Message-ID: the article was refused as a
// Message-ID mismatch.

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// dropHdrLines returns n copies of line.
func dropHdrLines(line string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = line
	}
	return out
}

// dropHdrInsert returns art with lines put after its first header line that starts with after.
func dropHdrInsert(t *testing.T, art []string, after string, lines ...string) []string {
	t.Helper()
	for i, l := range art {
		if l == "" {
			break
		}
		if strings.HasPrefix(l, after) {
			out := append(append([]string{}, art[:i+1]...), lines...)
			return append(out, art[i+1:]...)
		}
	}
	t.Fatalf("no header line %q in %q", after, art)
	return nil
}

// dropHdrPassCases: 3000 header lines of one kind after Date:, so that the last line of each
// 999-line read pass is one of them. X-Pad: is stored (the control); Bytes: and the Xref: (the
// test reader is no xref slave) are dropped.
var dropHdrPassCases = []struct{ name, line string }{
	{"control X-Pad", "X-Pad: 1"},
	{"Bytes", "Bytes: 1"},
	{"Xref", "Xref: x a:1"},
}

// dropHdrPadded is an article for e2e.test with 3000 copies of line after its Date:.
func dropHdrPadded(t *testing.T, id, line string) []string {
	t.Helper()
	return dropHdrInsert(t, newArticle(id, "e2e.test", "many header lines", "body"), "Date:", dropHdrLines(line, 3000)...)
}

// dropHdrSlots: a reader site with 4 feed slots, one feed-only process (readerfeedforks) of
// readerthreads 4.
var dropHdrSlots = map[string]string{"readerfeedforks": "1", "readerthreads": "4"}

// dropHdrFeedGreeting dials the reader site from PeerIP (a feed connection) until the greeting
// starts with 201, for up to 10 s, and returns the connection (nil if none came) and the last
// greeting or error seen.
func dropHdrFeedGreeting(t *testing.T, s *Site) (*client.Conn, string) {
	t.Helper()
	last := ""
	end := time.Now().Add(10 * time.Second)
	for {
		q, err := client.TryDialFrom(s.Addr, PeerIP, 5*time.Second)
		if err == nil {
			if strings.HasPrefix(q.Greeting, "201 ") {
				t.Cleanup(q.Close)
				return q, q.Greeting
			}
			last = q.Greeting
			q.Close()
		} else {
			last = err.Error()
		}
		if time.Now().After(end) {
			return nil, last
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestReaderFeedDroppedHeaderAtPassEnd (D-466): a feed peer sends TAKETHIS of an article with
// 3000 such header lines and a CHECK after it in one write: 239 and 238 come within 20 s, QUIT
// gets 205, and a reader sees the article in e2e.test.
func TestReaderFeedDroppedHeaderAtPassEnd(t *testing.T) {
	for _, tc := range dropHdrPassCases {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(203, "MODE STREAM")
			id, next := msgID(t), msgID(t)
			p.Deadline = 20 * time.Second
			start := time.Now()
			p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(dropHdrPadded(t, id, tc.line)) + "CHECK " + next + "\r\n")
			if code, line, err := p.ReadStatus(); code != 239 {
				t.Fatalf("TAKETHIS: %q %v after %v, want 239", line, err, time.Since(start).Round(time.Millisecond))
			}
			if code, line, err := p.ReadStatus(); code != 238 {
				t.Fatalf("the CHECK after it: %q %v, want 238", line, err)
			}
			p.ExpectCmd(205, "QUIT")
			waitCount(t, s.Reader(t), "e2e.test", 1)
		})
	}
}

// TestReaderFeedDroppedHeaderFreesSlot (D-466): four feed connections each send TAKETHIS of such
// an article, wait up to 3 s for the reply and close. The site has 4 feed slots; a feed
// connection after them is greeted with 201 and takes an article (239).
func TestReaderFeedDroppedHeaderFreesSlot(t *testing.T) {
	for _, tc := range dropHdrPassCases {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: dropHdrSlots})
			for i := 1; i <= 4; i++ {
				p := s.dialFrom(t, PeerIP)
				id := msgID(t)
				p.Deadline = 3 * time.Second
				p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(dropHdrPadded(t, id, tc.line)))
				_, line, err := p.ReadStatus()
				t.Logf("connection %d: %q %v", i, line, err)
				p.Close()
			}
			q, g := dropHdrFeedGreeting(t, s)
			if q == nil {
				t.Fatalf("a feed connection after the 4 closed ones gets %q, want 201", g)
			}
			id := msgID(t)
			q.Deadline = 20 * time.Second
			if err := q.Send("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "normal", "body"))); err != nil {
				t.Fatal(err)
			}
			if code, line, err := q.ReadStatus(); code != 239 {
				t.Errorf("a plain article on it: %q %v, want 239", line, err)
			}
		})
	}
}

// dropHdrChain starts a feeder (diablo) whose label "reader" (with extra lines) feeds a reader
// site with 4 feed slots, which takes its feed from PeerIP: with header, a header-only feed
// (headfeed on, dnewslink -H), the usual feed from a feeder to dreaderd.
func dropHdrChain(t *testing.T, header bool, extra string) (feeder, r *Site) {
	t.Helper()
	if header {
		extra = "    headfeed on\n" + extra
	}
	feeder = NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    addgroup *
` + extra + "end\n"})
	r = NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Config: dropHdrSlots})
	return feeder, r
}

// dropHdrLink runs dnewslink once for the queue of the label "reader", from PeerIP (the feed
// address of the reader's dreader.access), with an inactivity timeout of 6 s (-t; the default
// is 600 s), and returns its output and error.
func dropHdrLink(feeder, r *Site, header bool) (string, error) {
	_, rport, _ := net.SplitHostPort(r.Addr)
	args := []string{"-b", "reader", "-t", "6", "-h", "127.0.0.1", "-P", rport, "-B", PeerIP}
	if header {
		args = append(args, "-H")
	}
	return feeder.TryRun("dnewslink", args...)
}

// dropHdrFeeds: the full feed and the header-only feed from the feeder.
var dropHdrFeeds = []struct {
	name   string
	header bool
}{{"full feed", false}, {"header feed", true}}

// TestReaderFeedDroppedHeaderFromFeeder (D-466): a peer gives the feeder (diablo) an article
// with 3000 such header lines, which it takes (235) and stores whole, and a plain article.
// dnewslink is started for the reader's label up to 4 times (as cron's dspoolout starts it
// again), until the reader lists both in e2e.test. Then a feed connection to the reader is
// greeted with 201. Full and header-only feed; X-Pad: is the control. (An Xref: does not get
// this far: the feeder drops it.)
func TestReaderFeedDroppedHeaderFromFeeder(t *testing.T) {
	for _, f := range dropHdrFeeds {
		for _, tc := range dropHdrPassCases[:2] {
			t.Run(f.name+"/"+tc.name, func(t *testing.T) {
				feeder, r := dropHdrChain(t, f.header, "")
				padded, plain := msgID(t), msgID(t)
				p := feeder.Peer(t)
				ihave(t, p, dropHdrPadded(t, padded, tc.line))
				ihave(t, p, newArticle(plain, "e2e.test", "plain", "body"))
				p.ExpectCmd(220, "ARTICLE %s", padded)
				n := 0
				for _, l := range p.ReadDotLines() {
					if l == tc.line {
						n++
					}
				}
				if n != 3000 {
					t.Fatalf("the feeder stored %d of the 3000 %q lines; this test needs them passed on", n, tc.line)
				}
				p.ExpectCmd(205, "QUIT")
				feeder.waitQueue(t, "reader", 2)

				// lists: whether the reader lists each article in e2e.test, looked at for up
				// to 3 s over a new reader connection (one that sends no command for 10 s
				// is closed, readerinitialtimeout)
				lists := func() (bool, bool) {
					c := r.Reader(t)
					defer c.Close()
					for end := time.Now().Add(3 * time.Second); ; time.Sleep(200 * time.Millisecond) {
						got, _ := readerIds(t, c, "e2e.test")
						a, b := hasString(got, padded), hasString(got, plain)
						if (a && b) || time.Now().After(end) {
							return a, b
						}
					}
				}
				gotPadded, gotPlain := false, false
				for try := 1; try <= 4 && !(gotPadded && gotPlain); try++ {
					start := time.Now()
					out, err := dropHdrLink(feeder, r, f.header)
					t.Logf("dnewslink run %d: %v after %v: %s", try, err, time.Since(start).Round(time.Second), strings.TrimSpace(out))
					gotPadded, gotPlain = lists()
				}
				if !(gotPadded && gotPlain) {
					t.Errorf("after 4 runs of dnewslink the reader lists the padded article %v, the plain one %v; want both",
						gotPadded, gotPlain)
				}
				if q, g := dropHdrFeedGreeting(t, r); q == nil {
					t.Errorf("a new feed connection to the reader gets %q, want 201", g)
				}
			})
		}
	}
}

// TestReaderPostDroppedHeaderAtPassEnd (D-389, fixed with D-466): a POST with 3000 Xref: lines
// (each one is dropped, and the post refused) gets its 441 within 10 s. The control has one
// Xref: and 3000 X-Pad: lines.
func TestReaderPostDroppedHeaderAtPassEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"control X-Pad", append([]string{"Xref: a b:1"}, dropHdrLines("X-Pad: 1", 3000)...)},
		{"Xref", dropHdrLines("Xref: a b:1", 3000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			c.Deadline = 10 * time.Second
			art := append([]string{
				"From: E2E Poster <poster@example.invalid>",
				"Newsgroups: e2e.test",
				"Subject: many header lines",
				"Message-ID: " + msgID(t),
			}, tc.lines...)
			start := time.Now()
			c.MustSend(client.Stuff(append(art, "", "body")))
			code, line, err := c.ReadStatus()
			if code != 441 {
				t.Fatalf("POST: %q %v after %v, want 441", line, err, time.Since(start).Round(time.Millisecond))
			}
			t.Logf("POST: %q after %v", line, time.Since(start).Round(time.Millisecond))
		})
	}
}

// TestReaderFeedDroppedFoldedHeaderGroups (D-467): an article for e2e.test whose Newsgroups: line
// is followed by a header with the continuation line " ,e2e.other", fed by IHAVE, is numbered in
// e2e.test and not in e2e.other. Controls: a Bytes: that is not folded, and a folded X-Pad:,
// which is stored with its continuation line.
func TestReaderFeedDroppedFoldedHeaderGroups(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"control Bytes not folded", []string{"Bytes: 1"}},
		{"control X-Pad folded", []string{"X-Pad: 1", " ,e2e.other"}},
		{"Bytes folded", []string{"Bytes: 1", " ,e2e.other"}},
		{"Xref folded", []string{"Xref: other.example e2e.test:1", " ,e2e.other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			id := msgID(t)
			feedReader(t, s, st, "e2e.test", dropHdrInsert(t, newArticle(id, "e2e.test", "folded", "body"), "Newsgroups:", tc.lines...))
			c := s.Reader(t)
			waitCount(t, c, "e2e.test", 1)
			if got, _ := readerIds(t, c, "e2e.other"); hasString(got, id) {
				t.Errorf("the article (Newsgroups: e2e.test) is numbered in e2e.other too")
			}
		})
	}
}

// TestReaderPostDroppedFoldedHeaderGroups (D-467): a POST for e2e.test whose Newsgroups: line is
// followed by a folded Bytes: with the continuation line " ,e2e.other" is taken (240) and goes to
// the outgoing server with Newsgroups e2e.test only (unfolded). Controls: a Bytes: that is not
// folded, and a folded X-Pad:, which goes out with its continuation line after Newsgroups:.
func TestReaderPostDroppedFoldedHeaderGroups(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"control Bytes not folded", []string{"Bytes: 1"}},
		{"control X-Pad folded", []string{"X-Pad: 1", " ,e2e.other"}},
		{"Bytes folded", []string{"Bytes: 1", " ,e2e.other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var arts [][]string
			post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
				OnArticle: func(id string, wire []string) {
					mu.Lock()
					defer mu.Unlock()
					arts = append(arts, wire)
				},
			})})
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post})
			c := s.Reader(t)
			c.ExpectCmd(340, "POST")
			c.MustSend(client.Stuff(dropHdrInsert(t, []string{
				"From: E2E Poster <poster@example.invalid>",
				"Newsgroups: e2e.test",
				"Subject: folded",
				"Message-ID: " + msgID(t),
				"",
				"body",
			}, "Newsgroups:", tc.lines...)))
			c.ExpectStatus(240, "POST article")
			var got []string
			testkit.WaitFor(t, 15*time.Second, "the outgoing server to receive the post", func() bool {
				mu.Lock()
				defer mu.Unlock()
				if len(arts) == 0 {
					return false
				}
				got = arts[0]
				return true
			})
			head, _ := splitArticle(got)
			if ng := unfolded(head, "Newsgroups"); strings.Join(strings.Fields(ng), "") != "e2e.test" {
				t.Errorf("the post goes out with Newsgroups %q, want e2e.test", ng)
			}
		})
	}
}

// TestReaderFeedDroppedFoldedHeaderMessageID (D-467): TAKETHIS of an article with a folded Xref:
// or Bytes: right after its Message-ID: line gets 239: the continuation line goes with the
// dropped header and is not read as a part of the Message-ID. The control is an Xref: that is
// not folded.
func TestReaderFeedDroppedFoldedHeaderMessageID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"control Xref not folded", []string{"Xref: other.example e2e.test:1 e2e.other:2"}},
		{"Xref folded", []string{"Xref: other.example e2e.test:1", " e2e.other:2"}},
		{"Bytes folded", []string{"Bytes: 1", " 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			id := msgID(t)
			p := s.dialFrom(t, PeerIP)
			p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(dropHdrInsert(t, newArticle(id, "e2e.test", "folded", "body"), "Message-ID:", tc.lines...)))
			if code, line, err := p.ReadStatus(); code != 239 {
				t.Errorf("TAKETHIS: %q %v, want 239", line, err)
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}

// TestReaderFeedDroppedFoldedHeaderFromFeeder (D-467): through the feeder (diablo) and dnewslink,
// full and header-only feed, with "delgroupany e2e.other" in the feeder's label for the reader.
// An article for e2e.test with a folded Bytes: after its Newsgroups: line, whose continuation
// line is " ,e2e.other", is sent on (the feeder sees only e2e.test) and must not be numbered in
// e2e.other on the reader. Controls: a crosspost to e2e.test and e2e.other is not sent at all,
// and a folded X-Pad: is stored as it came.
func TestReaderFeedDroppedFoldedHeaderFromFeeder(t *testing.T) {
	for _, f := range dropHdrFeeds {
		for _, tc := range []struct {
			name, ng string
			lines    []string
			sent     bool
		}{
			{"control delgroupany", "e2e.test,e2e.other", nil, false},
			{"control X-Pad folded", "e2e.test", []string{"X-Pad: 1", " ,e2e.other"}, true},
			{"Bytes folded", "e2e.test", []string{"Bytes: 1", " ,e2e.other"}, true},
		} {
			t.Run(f.name+"/"+tc.name, func(t *testing.T) {
				feeder, r := dropHdrChain(t, f.header, "    delgroupany e2e.other\n")
				id, next := msgID(t), msgID(t)
				p := feeder.Peer(t)
				ihave(t, p, dropHdrInsert(t, newArticle(id, tc.ng, "folded", "body"), "Newsgroups:", tc.lines...))
				ihave(t, p, newArticle(next, "e2e.test", "plain", "body"))
				p.ExpectCmd(205, "QUIT")
				n := 1
				if tc.sent {
					n = 2
				}
				feeder.waitQueue(t, "reader", n)
				out, err := dropHdrLink(feeder, r, f.header)
				if err != nil {
					t.Fatalf("dnewslink: %v\n%s", err, out)
				}
				c := r.Reader(t)
				waitCount(t, c, "e2e.test", n)
				if got, _ := readerIds(t, c, "e2e.other"); hasString(got, id) {
					t.Errorf("the reader numbers the article in e2e.other, which the feeder's label does not send")
				}
			})
		}
	}
}
