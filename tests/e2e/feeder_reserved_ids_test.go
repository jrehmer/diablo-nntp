package e2e

// The Message-ID that CHECK and IHAVE reserve in the precommit cache, and what the feeder
// does with an article around its history record (util/diablo.c).

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestReservedIDFilteredOffer: an offer that the label's "offerfilter" refuses reserves
// nothing. Before, the next offer of the Message-ID met the reservation (CHECK 431, IHAVE 436)
// although no article was on its way.
func TestReservedIDFilteredOffer(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: strings.Replace(DefaultNewsfeeds, "addgroup *",
		"addgroup *\n    offerfilter <blocked.*", 1)})
	p1, p2 := s.Peer(t), s.Peer(t)

	id := "<blocked.check." + msgID(t)[1:]
	p1.ExpectCmd(438, "CHECK %s", id)
	p2.ExpectCmd(438, "CHECK %s", id)

	id = "<blocked.ihave." + msgID(t)[1:]
	p1.ExpectCmd(435, "IHAVE %s", id)
	p2.ExpectCmd(435, "IHAVE %s", id)

	p1.ExpectCmd(205, "QUIT")
	p2.ExpectCmd(205, "QUIT")
}

// halfArticle sends the head of an article and no end, closes the sending side and waits for
// the refusal, which diablo writes after it is done with the article.
func halfArticle(t *testing.T, p *client.Conn, want int, id string) {
	t.Helper()
	p.MustSend(strings.Join(newArticle(id, "e2e.test", "half", "body"), "\r\n") + "\r\n")
	if err := p.Conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	p.ExpectStatus(want, "article without its end: "+id)
}

// TestReservedIDArticleIncomplete: an article that ends in the middle gives the reservation of
// its CHECK or IHAVE free. Before, other connections got 431 or 436 for it.
func TestReservedIDArticleIncomplete(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	other := s.Peer(t)

	id := msgID(t)
	p := s.Peer(t)
	p.ExpectCmd(238, "CHECK %s", id)
	p.MustSend("TAKETHIS " + id + "\r\n")
	halfArticle(t, p, 439, id)
	other.ExpectCmd(238, "CHECK %s", id)

	id = msgID(t)
	p = s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	halfArticle(t, p, 437, id)
	other.ExpectCmd(238, "CHECK %s", id)

	other.ExpectCmd(205, "QUIT")
}

// TestReservedIDOfAnotherConnection: an incomplete TAKETHIS without a CHECK of its own leaves
// the reservation that another connection holds.
func TestReservedIDOfAnotherConnection(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	holder, p, third := s.Peer(t), s.Peer(t), s.Peer(t)

	id := msgID(t)
	holder.ExpectCmd(238, "CHECK %s", id)
	p.MustSend("TAKETHIS " + id + "\r\n")
	halfArticle(t, p, 439, id)
	third.ExpectCmd(431, "CHECK %s", id)

	holder.ExpectCmd(205, "QUIT")
	third.ExpectCmd(205, "QUIT")
}

// TestReservedIDSameSlot: with one slot in the cache the CHECK of a second Message-ID takes the place
// of the first one. An incomplete TAKETHIS of the first leaves the reservation of the second.
func TestReservedIDSameSlot(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"hiscachesize": "1"}})
	p, holder, third := s.Peer(t), s.Peer(t), s.Peer(t)

	first, second := msgID(t), msgID(t)
	p.ExpectCmd(238, "CHECK %s", first)
	holder.ExpectCmd(238, "CHECK %s", second)
	p.MustSend("TAKETHIS " + first + "\r\n")
	halfArticle(t, p, 439, first)
	third.ExpectCmd(431, "CHECK %s", second)

	holder.ExpectCmd(205, "QUIT")
	third.ExpectCmd(205, "QUIT")
}

// dontstoreSite is a site whose metaspool for e2e.test stores nothing.
func dontstoreSite(t *testing.T) *Site {
	t.Helper()
	return dontstoreConfig(t, nil)
}

func dontstoreConfig(t *testing.T, conf map[string]string) *Site {
	t.Helper()
	return NewSite(t, SiteOptions{Config: conf, SpoolCtl: `spool 00
    minfree 1m
end
metaspool trash
    dontstore yes
end
metaspool trad
    spool 00
end
expire e2e.* trash
expire * trad
`})
}

// TestDontstoreDuplicate: with a "dontstore" metaspool an article that another connection
// recorded meanwhile is a duplicate. Before, the history's answer was not looked at and it was
// answered 235.
func TestDontstoreDuplicate(t *testing.T) {
	s := dontstoreSite(t)
	a, b := s.Peer(t), s.Peer(t)
	id := msgID(t)
	art := client.Stuff(newArticle(id, "e2e.test", "dontstore twice", "body"))

	a.ExpectCmd(335, "IHAVE %s", id)
	b.MustSend("TAKETHIS " + id + "\r\n")
	b.MustSend(art)
	b.ExpectStatus(239, "TAKETHIS "+id)
	a.MustSend(art)
	a.ExpectStatus(437, "IHAVE of the article that is in the history: "+id)

	a.ExpectCmd(205, "QUIT")
	b.ExpectCmd(205, "QUIT")
}

// TestDontstoreHistoryFailed: with a "dontstore" metaspool an article that the history cannot
// take is to be offered again (436, then 335). Before, it was answered 235 and refused from the
// precommit cache after that. The history is full as in TestHistoryFullRefused. An article that comes
// without a CHECK of its own leaves the reservation that another connection holds.
func TestDontstoreHistoryFailed(t *testing.T) {
	s := dontstoreConfig(t, map[string]string{"historyindex": "32"})
	path := strings.TrimSpace(s.Run(t, "dpath", "dhistory"))

	p := s.Peer(t)
	first := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", first)
	p.MustSend(client.Stuff(newArticle(first, "e2e.test", "first article", "body")))
	p.ExpectStatus(235, "IHAVE of the first article")
	fillHistory(t, path, 1<<32-1)

	id := msgID(t)
	for range 2 {
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "past the last record number", "body")))
		p.ExpectStatus(436, "IHAVE with a full history: "+id)
	}

	holder, third := s.Peer(t), s.Peer(t)
	id = msgID(t)
	holder.ExpectCmd(238, "CHECK %s", id)
	p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "reserved by another", "body")))
	p.ExpectStatus(431, "TAKETHIS with a full history: "+id)
	third.ExpectCmd(431, "CHECK %s", id)
	for _, c := range []*client.Conn{p, holder, third} {
		c.ExpectCmd(205, "QUIT")
	}
}

// fillHistory grows the version 2 dhistory at path, sparse, to n records.
func fillHistory(t *testing.T, path string, n int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// HistHead: hmagic, hashSize (uint32), version, henSize, headSize (uint16), native order
	head := make([]byte, 14)
	_, err = f.ReadAt(head, 0)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ne := binary.NativeEndian
	if v, l := ne.Uint16(head[8:]), ne.Uint16(head[10:]); v != 2 || l != 28 {
		t.Fatalf("dhistory header: version %d henSize %d, want 2, 28", v, l)
	}
	size := int64(ne.Uint16(head[12:])) + int64(ne.Uint32(head[4:]))*4 + 28*n
	if err := os.Truncate(path, size); err != nil {
		t.Skipf("no sparse file of %d bytes here: %v", size, err)
	}
}

// TestLostMasterKeepsArticle: a session that loses its pipe to the master ends, and the
// article it has just recorded in the history stays in the spool. Before, after an article
// that was refused when already written, closing the spool file cut the new one off.
func TestLostMasterKeepsArticle(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	a, b := s.Peer(t), s.Peer(t)
	dup := msgID(t)
	art := client.Stuff(newArticle(dup, "e2e.test", "twice", strings.Repeat("x", 500)))
	a.ExpectCmd(335, "IHAVE %s", dup)
	b.MustSend("TAKETHIS " + dup + "\r\n")
	b.MustSend(art)
	b.ExpectStatus(239, "TAKETHIS "+dup)
	a.MustSend(art)
	a.ExpectStatus(437, "IHAVE of the article that is in the history: "+dup) // written, then refused
	b.ExpectCmd(205, "QUIT")

	id := msgID(t)
	a.ExpectCmd(335, "IHAVE %s", id)
	if err := syscall.Kill(s.Proc.Pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-s.Proc.Done()
	a.MustSend(client.Stuff(newArticle(id, "e2e.test", "after the master", "the body of "+id)))
	if line, err := a.ReadLine(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("after the article: %q, %v; want the end of the connection", line, err)
	}
	// from the history record to the article in the spool
	if out, err := s.TryRun("dreadart", id); err != nil || !strings.Contains(out, "the body of "+id) {
		t.Errorf("%s is in the history, but not whole in the spool: %v\n%s", id, err, out)
	}
}
