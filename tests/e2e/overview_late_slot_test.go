package e2e

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// Helpers for feeding and checking overview records.

// overviewLateXref is an article of group with the number n in the Xref: of the site's Xref master.
func overviewLateXref(id, group string, n int) []string {
	return append([]string{fmt.Sprintf("Xref: %s %s:%d", PathHost, group, n)},
		newArticle(id, group, "article "+strconv.Itoa(n), "body")...)
}

// overviewLateIhave offers art on p; it must be accepted with 235.
func overviewLateIhave(t *testing.T, p *client.Conn, id string, art []string) {
	t.Helper()
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(235, "IHAVE "+id)
}

// overviewLateFeed feeds n articles to group, numbered by the reader, and returns their Message-IDs.
func overviewLateFeed(t *testing.T, s *Site, group string, n int) []string {
	t.Helper()
	p := s.dialFrom(t, PeerIP)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = msgID(t)
		overviewLateIhave(t, p, ids[i], newArticle(ids[i], group, "article "+strconv.Itoa(i+1), "body"))
	}
	p.ExpectCmd(205, "QUIT")
	return ids
}

// overviewLateOver is the reply to GROUP and the articles (number -> Message-ID) of OVER first-last.
func overviewLateOver(t *testing.T, s *Site, group string, first, last int) (string, map[int]string) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	line := c.ExpectCmd(211, "GROUP %s", group)
	m := map[int]string{}
	if code, _ := c.Cmd("OVER %d-%d", first, last); code != 224 {
		return line, m
	}
	for _, l := range c.ReadDotLines() {
		f := strings.Split(l, "\t")
		n, err := strconv.Atoi(f[0])
		if err != nil || len(f) < 5 {
			t.Fatalf("OVER line %q", l)
		}
		m[n] = f[4]
	}
	return line, m
}

// overviewLateMissing are the numbers of first..first+len(ids)-1 that over does not give with their
// Message-ID, as ranges ("1-130 200"), and their count.
func overviewLateMissing(over map[int]string, first int, ids []string) (string, int) {
	var out []string
	count := 0
	for i := 0; i < len(ids); i++ {
		if over[first+i] == ids[i] {
			continue
		}
		j := i
		for j+1 < len(ids) && over[first+j+1] != ids[j+1] {
			j++
		}
		count += j - i + 1
		if i == j {
			out = append(out, strconv.Itoa(first+i))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", first+i, first+j))
		}
		i = j
	}
	return strings.Join(out, " "), count
}

// overviewLateRecord is the group's record in dactive.kp.
func overviewLateRecord(t *testing.T, s *Site, group string) string {
	t.Helper()
	return strings.TrimSpace(s.Run(t, "dkp", "-r", s.Dir+"/dactive.kp", group))
}

// TestOverviewLateSlotKeepsNewest: Xref slave mode, a group with the default 512 slots. Article 10000 is fed, then
// a late one, 9488 (512 below, the same slot). 10000 must stay. Control: the late one is 9489.
func TestOverviewLateSlotKeepsNewest(t *testing.T) {
	cases := []struct {
		name        string
		fresh, late int
	}{{"control another slot", 10000, 9489}, {"late article in the same slot", 10000, 9488},
		{"below the window with an empty slot", 10000, 9487}}
	if strconv.IntSize > 32 {
		wrap := int64(2147483649)
		cases = append(cases, struct {
			name        string
			fresh, late int
		}{
			"late article across number wrap", int(wrap), int(wrap - 512)})
		fullTurn := int64(1<<31) + 10000
		cases = append(cases, struct {
			name        string
			fresh, late int
		}{
			"late article a full number turn behind", int(fullTurn), 10000})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{
				"readerxrefslavehost": PathHost,
				"path_drincominglog":  "%s/drincoming.log",
			}})
			p := s.dialFrom(t, PeerIP)
			idN, idO := msgID(t), msgID(t)
			overviewLateIhave(t, p, idN, overviewLateXref(idN, "e2e.test", c.fresh))
			if _, o := overviewLateOver(t, s, "e2e.test", c.fresh, c.fresh); o[c.fresh] != idN {
				t.Fatalf("setup: OVER %d after the feed: %v", c.fresh, o)
			}
			overviewLateIhave(t, p, idO, overviewLateXref(idO, "e2e.test", c.late))
			line, o := overviewLateOver(t, s, "e2e.test", c.fresh-1000, c.fresh)
			t.Logf("%s; OVER through %d: %v", line, c.fresh, o)
			if o[c.fresh] != idN {
				t.Errorf("article %d is no longer in OVER after the late article %d came in", c.fresh, c.late)
			}
			r := s.Reader(t)
			r.ExpectCmd(211, "GROUP e2e.test")
			if code, l := r.Cmd("STAT %d", c.fresh); code != 223 {
				t.Errorf("STAT %d: %q", c.fresh, l)
			}
			code, l := r.Cmd("STAT %d", c.late)
			t.Logf("STAT %d (the late article): %d %q", c.late, code, l)

			// the way back: the same article offered again
			overviewLateIhave(t, p, idN, overviewLateXref(idN, "e2e.test", c.fresh))
			_, o = overviewLateOver(t, s, "e2e.test", c.fresh, c.fresh)
			t.Logf("article %d offered again: in OVER %v", c.fresh, o[c.fresh] == idN)
			log, err := os.ReadFile(s.Dir + "/log/drincoming.log")
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf(" s %s e2e.test:%d Xref number too old for overview", idO, c.late)
			if strings.Contains(string(log), want) != (c.fresh-c.late >= 512) ||
				!strings.Contains(string(log), " d "+idN+" ") {
				t.Errorf("wrong classification of late article or duplicate:\n%s", log)
			}
		})
	}
}

// TestOverviewLateBacklogKeepsNewest: the reader has 1-600 and was down for 601-1700. Then the articles from 1701
// come in on one connection while the backlog comes in on another, one new article after every
// five old ones. All of the last 512 numbers must be in OVER at the end. Control: the same
// articles in order (the backlog first).
func TestOverviewLateBacklogKeepsNewest(t *testing.T) {
	const back0, back1, fresh = 601, 1700, 200
	for _, inOrder := range []bool{true, false} {
		name := "backlog and new articles in parallel"
		if inOrder {
			name = "control in order"
		}
		t.Run(name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerxrefslavehost": PathHost}})
			old, now := s.dialFrom(t, PeerIP), s.dialFrom(t, PeerIP)
			ids := make([]string, back1+fresh+1)
			feed := func(p *client.Conn, n int) {
				ids[n] = msgID(t)
				overviewLateIhave(t, p, ids[n], overviewLateXref(ids[n], "e2e.test", n))
			}
			for n := 1; n < back0; n++ {
				feed(old, n)
			}
			next := back1 + 1
			for n := back0; n <= back1; n++ {
				feed(old, n)
				if !inOrder && (n-back0)%5 == 4 && next < len(ids) {
					feed(now, next)
					next++
				}
			}
			for ; next < len(ids); next++ {
				feed(now, next)
			}
			last := len(ids) - 1
			first := last - 511
			line, o := overviewLateOver(t, s, "e2e.test", 1, last)
			miss, n := overviewLateMissing(o, first, ids[first:])
			t.Logf("%s; %d lines in OVER 1-%d", line, len(o), last)
			if n > 0 {
				t.Errorf("%d of the last 512 articles are not in OVER: %s; all were accepted with 235", n, miss)
			}
		})
	}
}

// A canceled newer record does not reserve its slot against a late article.
func TestOverviewLateSlotAfterCancel(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxrefslavehost": PathHost}})
	p := s.dialFrom(t, PeerIP)
	idNew, idOld := msgID(t), msgID(t)
	overviewLateIhave(t, p, idNew, overviewLateXref(idNew, "e2e.test", 10000))
	if _, over := overviewLateOver(t, s, "e2e.test", 10000, 10000); over[10000] != idNew {
		t.Fatalf("setup: newer article missing before cancel: %v", over)
	}
	// This is a local administrator's overview-slot operation, not a wire cancel.
	out, err := runWith(t, s, "e2e.test:10000\n", nil, "dcancel", "-r")
	t.Logf("dcancel -r: %v\n%s", err, out)
	if err != nil || !strings.Contains(out, "10000 in e2e.test cancelled") {
		t.Fatalf("setup: local slot cancellation failed: %v\n%s", err, out)
	}
	if _, over := overviewLateOver(t, s, "e2e.test", 10000, 10000); over[10000] == idNew {
		t.Fatal("setup: newer overview row was not canceled")
	}
	overviewLateIhave(t, p, idOld, overviewLateXref(idOld, "e2e.test", 9488))
	if _, over := overviewLateOver(t, s, "e2e.test", 9488, 9488); over[9488] != idOld {
		t.Errorf("canceled slot was not reused by article 9488: %v", over)
	}
}

// A forward jump larger than half the stored-number range is still newer.
func TestOverviewLargeForwardJumpStored(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxrefslavehost": PathHost}})
	p := s.dialFrom(t, PeerIP)
	oldID, newID := msgID(t), msgID(t)
	const first, jumped = 10000, 10000 + (1 << 30) + 512
	overviewLateIhave(t, p, oldID, overviewLateXref(oldID, "e2e.test", first))
	overviewLateIhave(t, p, newID, overviewLateXref(newID, "e2e.test", jumped))
	if _, over := overviewLateOver(t, s, "e2e.test", jumped, jumped); over[jumped] != newID {
		t.Fatalf("accepted forward-jump article missing from OVER: %v", over)
	}
}

// A 31-bit turn changes the physical slot in a non-power-of-two index.
func TestOverviewNonPowerSlotEpoch(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("article-number fixture requires a 64-bit int")
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxrefslavehost": PathHost},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a5000:i5000\n"}})
	p := s.dialFrom(t, PeerIP)
	numbers := []int64{10000, 2147494000, 2147490000}
	var lastID string
	for _, n := range numbers {
		lastID = msgID(t)
		overviewLateIhave(t, p, lastID, overviewLateXref(lastID, "e2e.test", int(n)))
	}
	last := int(numbers[len(numbers)-1])
	if _, over := overviewLateOver(t, s, "e2e.test", last, last); over[last] != lastID {
		t.Fatalf("accepted article missing from non-power-of-two ring: %v", over)
	}
}
