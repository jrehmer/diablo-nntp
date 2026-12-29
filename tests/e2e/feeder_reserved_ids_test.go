package e2e

// The Message-ID that CHECK and IHAVE reserve in the precommit cache: it has to be given free
// when no article comes of the offer (util/diablo.c).

import (
	"net"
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
