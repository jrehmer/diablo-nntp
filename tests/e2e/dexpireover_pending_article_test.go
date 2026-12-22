package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// TestOverviewExpiryKeepsLateArticle: an Xref slave reader. Of a group 1-100 are 40 days old (x30), 102 is new and 101
// has not arrived yet. "dexpireover -a" has scanned the group and is still busy with another one
// (the test holds that one's index) when 101 arrives. After the run 101 must be in OVER.
// Controls: 101 arrives before the run, or after it.
func TestOverviewExpiryKeepsLateArticle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("synchronization requires Linux /proc/locks")
	}
	for _, when := range []string{"before", "after", "during"} {
		name := "control 101 arrives " + when + " the run"
		if when == "during" {
			name = "101 arrives during the run"
		}
		t.Run(name, func(t *testing.T) {
			groups := []string{"aa.test", "bb.test", "cc.test"}
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
				Config: map[string]string{"readerxrefslavehost": PathHost, "readergrouphash": "hierarchy"},
				Files:  map[string]string{"dexpire.ctl": "*:x30\n"}})
			feed := func(g string, nums ...int) (id string) {
				p := s.dialFrom(t, PeerIP)
				for _, n := range nums {
					id = msgID(t)
					expiryIhave(t, p, id, expiryXref(id, g, n))
				}
				p.ExpectCmd(205, "QUIT")
				return id
			}
			for _, g := range groups {
				feed(g, 1)
			}
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			order := expiryDirs(t, home, groups)
			subject, held := order[0], order[len(order)-1]
			over := func(g string) string { return filepath.Join(home, strings.TrimSuffix(g, ".test"), "o.0."+g) }
			feed(subject, expiryRange(2, 100)...)
			feed(subject, 102)
			var id101 string
			if when == "before" {
				id101 = feed(subject, 101)
			}
			s.Proc.Stop()
			hfxAge(t, over(subject), expiryRange(1, 100), time.Now().Add(-40*24*time.Hour))
			restartReader(t, s)

			unlock := expiryLock(t, over(held), 4)
			wait := expiryStart(t, s, "dexpireover", "-a", "-v", "-l60")
			if !expiryEventually(20, func() bool { return expiryWaits(t, over(held)) }) {
				t.Fatalf("dexpireover does not wait for %s", held)
			}
			t.Logf("dexpireover is at %s; record of %s: %s", held, subject, expiryRecord(t, s, subject))
			if when == "during" {
				id101 = feed(subject, 101)
				_, o := expiryOver(t, s, subject, 1, 200)
				t.Logf("101 accepted; OVER during the run: %v; record: %s", o, expiryRecord(t, s, subject))
			}
			unlock()
			out, err := wait()
			t.Logf("dexpireover: %v\n%s", err, out)
			if when == "after" {
				id101 = feed(subject, 101)
			}
			line, o := expiryOver(t, s, subject, 1, 200)
			t.Logf("%s; OVER 1-200: %v; record: %s", line, o, expiryRecord(t, s, subject))
			if o[101] != id101 {
				t.Errorf("article 101 was accepted (235) and is not in OVER: %s", line)
			}
			if len(o) == 0 || o[102] == "" {
				t.Errorf("article 102 is not in OVER")
			}
			// the ways back: the first number set by hand, or the article offered again
			if when == "during" {
				s.Run(t, "dgrpctl", "adjust", subject, "NB", "=101")
				_, o = expiryOver(t, s, subject, 1, 200)
				t.Logf("dgrpctl adjust NB =101: 101 in OVER %v", o[101] == id101)
				s.Run(t, "dgrpctl", "adjust", subject, "NB", "=102")
				p := s.dialFrom(t, PeerIP)
				expiryIhave(t, p, id101, expiryXref(id101, subject, 101))
				_, o = expiryOver(t, s, subject, 1, 200)
				t.Logf("101 offered again: in OVER %v; record: %s", o[101] == id101, expiryRecord(t, s, subject))
			}
		})
	}
}

// TestOverviewExpiryKeepsPendingWriter: numbers given by the reader itself. All 100 articles are old. The feed
// process has given number 101 to an article (NE is 101) and waits for the data file (the test
// holds its lock, as another writer would) while a whole "dexpireover -a" runs. Then it goes on,
// the article is accepted, and 102 follows. Both must be in OVER. Control: the writer
// is not held.
func TestOverviewExpiryKeepsPendingWriter(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "control writer not held"
		if hold {
			name = "writer held between number and slot"
		}
		t.Run(name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool,
				Config: map[string]string{"readergrouphash": "hierarchy"},
				Files:  map[string]string{"dexpire.ctl": "*:x30:i512\n"}})
			expiryFeed(t, s, "e2e.test", 100)
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			s.Proc.Stop()
			hfxAge(t, filepath.Join(home, "e2e", "o.0.e2e.test"), expiryRange(1, 100), time.Now().Add(-40*24*time.Hour))
			restartReader(t, s)

			unlock := func() {}
			if hold {
				unlock = expiryLock(t, filepath.Join(home, "e2e", "d.0.e2e.test"), 0)
			}
			p := s.dialFrom(t, PeerIP)
			id101 := msgID(t)
			p.ExpectCmd(335, "IHAVE %s", id101)
			p.MustSend(client.Stuff(newArticle(id101, "e2e.test", "article 101", "body")))
			if !expiryEventually(10, func() bool { return strings.Contains(expiryRecord(t, s, "e2e.test"), "NE=0000000101") }) {
				t.Fatalf("no number 101: %s", expiryRecord(t, s, "e2e.test"))
			}
			if !hold {
				p.ExpectStatus(235, "IHAVE "+id101)
			}
			out := s.Run(t, "dexpireover", "-a", "-v")
			t.Logf("dexpireover:\n%s\nrecord: %s", out, expiryRecord(t, s, "e2e.test"))
			unlock()
			if hold {
				p.ExpectStatus(235, "IHAVE "+id101)
			}
			line, o := expiryOver(t, s, "e2e.test", 1, 200)
			t.Logf("101 accepted: %s; OVER 1-200: %v", line, o)
			id102 := msgID(t)
			expiryIhave(t, p, id102, newArticle(id102, "e2e.test", "article 102", "body"))
			line, o = expiryOver(t, s, "e2e.test", 1, 200)
			t.Logf("102 accepted: %s; OVER 1-200: %v; record: %s", line, o, expiryRecord(t, s, "e2e.test"))
			if o[101] != id101 {
				t.Errorf("article 101 was accepted (235) and is not in OVER: %s", line)
			}
			if o[102] != id102 {
				t.Errorf("article 102 is not in OVER: %s", line)
			}
			if hold {
				s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=101")
				_, o = expiryOver(t, s, "e2e.test", 1, 200)
				t.Logf("dgrpctl adjust NB =101: 101 in OVER %v", o[101] == id101)
			}
		})
	}
}
