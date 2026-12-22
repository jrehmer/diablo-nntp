package e2e

// D-490: dspoolout keeps the numbers of a label's queue files in .<label>.seq. When it could
// not open that file it went on with the number 0, without a word.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDspooloutSequenceFileOpenFails: a batch feed after five runs of dspoolout with an
// article each. In the next run the open of .fake.seq fails (EIO): dspoolout says so on
// standard error and in the general log, and leaves the active queue file alone. After the
// runs that follow, the peer has every article.
//
// Before, that run renamed the active file to fake.S00000 and started nothing for it, and the
// later runs never looked at a number that low.
func TestDspooloutSequenceFileOpenFails(t *testing.T) {
	requireProcessInspection(t, false)
	so := preloadShim(t, "seqopenfail", d425QueueOpenFail)
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(peer.Port(), "", "    rtflush\n", ""), Setup: linkBin})
	outqKillLinks(t, s)
	var ids []string
	run := func(env ...string) string {
		t.Helper()
		ids = append(ids, s.Inject(t, "e2e.test", 1)...)
		outqActive(t, s)
		old := s.Env
		s.Env = append(append([]string{}, old...), env...)
		out := s.Run(t, "dspoolout")
		s.Env = old
		outqLinksDone(t, s)
		return out
	}
	for range 5 {
		run()
	}
	outqCheck(t, s, got, "setup: after five runs", ids)

	seq := "." + OutLabel + ".seq"
	out := run(lockFaultEnv(so), "QUEUE_OPEN_FAIL="+seq)
	if !strings.Contains(out, "dspoolout: unable to open "+seq+": ") ||
		!strings.Contains(generalLog(s), "label "+OutLabel+": cannot open "+seq+": ") {
		t.Errorf("dspoolout does not say that it cannot open %s; output:\n%s", seq, out)
	}
	if q := d425Queue(t, filepath.Join(s.Dir, "dqueue")); len(q) != 0 {
		t.Errorf("dspoolout made the queue files %v without the sequence file; output:\n%s", q, out)
	}
	for range 3 {
		run()
	}
	outqCheck(t, s, got, "after the runs that follow", ids)
}
