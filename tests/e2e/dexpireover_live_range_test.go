package e2e

import (
	"strings"
	"testing"
)

// An automatic index reduction must preserve the live article range. dexpire.ctl a5000 with 2400 articles: 5000 is stepped down to
// 2270 slots. With the sample's 6000 slots ("*.jobs.*:j6000") and 610 articles the fourth run goes
// to 541. Controls: a4096 with 2000 articles (a step down to 2731, enough), a5000 with 2200, and
// 6000 slots with 540 articles.
func TestOverviewResizeKeepsLiveRange(t *testing.T) {
	// The last case is the way round: with i5000 the index is not made smaller.
	for _, c := range []struct {
		name, ctl  string
		arts, runs int
	}{
		{"control a4096 with 2000 articles", "a4096", 2000, 1},
		{"control a5000 with 2200 articles", "a5000", 2200, 1},
		{"a5000 with 2400 articles", "a5000", 2400, 1},
		{"control 6000 slots with 540 articles, four runs", "a6000:j6000", 540, 4},
		{"6000 slots with 610 articles, four runs", "a6000:j6000", 610, 4},
		{"control way round i5000 with 2400 articles", "a5000:i5000", 2400, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "*:x30:" + c.ctl + "\n"}})
			ids := expiryFeed(t, s, "e2e.test", c.arts)
			line, o := expiryOver(t, s, "e2e.test", 1, c.arts)
			if miss, n := expiryMissing(o, 1, ids); n != 0 {
				t.Fatalf("setup: %s, not in OVER after the feed: %s", line, miss)
			}
			s.Proc.Stop()
			for i := 1; i <= c.runs; i++ {
				out := s.Run(t, "dexpireover", "-a", "-v")
				for _, l := range strings.Split(out, "\n") {
					if strings.Contains(l, "e2e.test") {
						t.Logf("dexpireover run %d: %s", i, l)
					}
				}
				if i == 1 && !strings.Contains(c.ctl, ":i") && !strings.Contains(out, "resized maxArts from ") {
					t.Fatalf("setup: the index was not resized:\n%s", out)
				}
			}
			t.Logf("record: %s", expiryRecord(t, s, "e2e.test"))
			restartReader(t, s)
			// A ring shrunk to exactly the live span loses old articles
			// immediately when new ones arrive before the next expiry.
			ids = append(ids, expiryFeed(t, s, "e2e.test", 100)...)
			line, o = expiryOver(t, s, "e2e.test", 1, len(ids))
			t.Logf("after: %s", line)
			if miss, n := expiryMissing(o, 1, ids); n != 0 {
				t.Errorf("%d of %d articles, all minutes old with x30, are no longer in OVER: %s", n, len(ids), miss)
				// the way back outside slave mode: offered again, they get new numbers
				p := s.dialFrom(t, PeerIP)
				expiryIhave(t, p, ids[0], newArticle(ids[0], "e2e.test", "article 1", "body"))
				_, o = expiryOver(t, s, "e2e.test", len(ids)+1, len(ids)+1)
				t.Logf("article 1 offered again: now number %d: %v", len(ids)+1, o[len(ids)+1] == ids[0])
			}
		})
	}
}
