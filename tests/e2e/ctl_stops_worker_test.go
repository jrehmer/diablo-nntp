package e2e

// D-521: diablo-ctl knows the dnewslinks of its site by their working directory, the queue
// directory. dnewslink left it for the spool with the first article it sent.

import (
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDiabloCtlStopsBusyWorker: dspoolout has started the realtime dnewslink of a label, and
// it has sent an article (or none, the control). "diablo-ctl stop" stops it with diablo.
func TestDiabloCtlStopsBusyWorker(t *testing.T) {
	switch runtime.GOOS {
	case "linux", "freebsd", "illumos", "solaris":
	default:
		t.Skip("diablo-ctl cannot see the working directory of a process here")
	}
	requireProcessInspection(t, false)
	for _, c := range []struct {
		name     string
		articles int
	}{{"no article sent", 0}, {"one article sent", 1}} {
		t.Run(c.name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{Setup: linkBin, Newsfeeds: outqFeeds(peer.Port(), "",
				"    realtime on\n    rtflush\n    nobatch on\n", "")})
			ctlp := ctlPath(t, s)
			outqKillLinks(t, s)
			s.Inject(t, "e2e.test", 1) // dspoolout starts nothing for a label without a queue file
			outqActive(t, s)
			s.Run(t, "dspoolout")
			testkit.WaitFor(t, 20*time.Second, "the realtime dnewslink to connect", func() bool { return peer.Accepted() > 0 })
			for range c.articles {
				id := s.Inject(t, "e2e.test", 1)[0]
				testkit.WaitFor(t, 20*time.Second, "the peer to take "+id, func() bool { return slices.Contains(got.list(), id) })
			}
			if pids := sitePids(t, s, "dnewslink"); len(pids) != 1 {
				t.Fatalf("setup: dnewslinks %v, want 1", pids)
			}

			s.WriteFile(t, "diablo-ctl.test.conf", "DIABLO_BIN='"+s.Bin+"'\nDIABLO_DAEMONS='diablo'\n"+
				"DIABLO_OPTS='-p "+PathHost+" -h "+PathHost+" -P "+s.Addr+"'\nDIABLO_STOP_WAIT=10\n")
			out, code := ctl(t, s, ctlp, filepath.Join(s.Dir, "diablo-ctl.test.conf"), "stop")
			wantCtl(t, out, code, 0, "stop")
			if !outqWithin(5*time.Second, func() bool { return len(sitePids(t, s, "dnewslink")) == 0 }) {
				t.Errorf("diablo-ctl stop has ended and the site's dnewslink still runs: %v\n%s", sitePids(t, s, "dnewslink"), out)
			}
		})
	}
}
