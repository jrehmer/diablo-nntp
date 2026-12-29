package e2e

// The Message-ID that CHECK and IHAVE reserve in the precommit cache: it has to be given free
// when no article comes of the offer (util/diablo.c).

import (
	"strings"
	"testing"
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
