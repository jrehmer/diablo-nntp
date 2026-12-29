package e2e

// The Message-ID that CHECK and IHAVE reserve in the precommit cache: it has to be given free
// when no article comes of the offer (util/diablo.c).

import (
	"encoding/binary"
	"net"
	"os"
	"strings"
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

// dontstoreSite is a site whose metaspool for e2e.test stores nothing.
func dontstoreSite(t *testing.T) *Site {
	t.Helper()
	return NewSite(t, SiteOptions{SpoolCtl: `spool 00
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
// precommit cache after that. The history is full as in TestHistoryFullRefused.
func TestDontstoreHistoryFailed(t *testing.T) {
	s := dontstoreSite(t)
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
	p.ExpectCmd(205, "QUIT")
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
