package e2e

import (
	"errors"
	"fmt"
	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newHoldPeer is a peer that accepts connections and never answers (no greeting, no reply), so
// every dnewslink that connects stays connected. Its Open, MaxOpen and Accepted count the
// connections open now, the most seen at once and all accepted.
func newHoldPeer(tb testing.TB) *fakeserver.Server {
	tb.Helper()
	return fakeserver.New(tb, fakeserver.Options{NoGreeting: true})
}

// TestMaxParallelCountsRealtime: maxparallel is the number of connections to the host, and a
// realtime label's realtime dnewslink is one of them. With maxparallel 2, a running realtime
// worker and a backlog of five queue files, dspoolout starts one batch worker, not two. Before,
// the realtime worker came on top of maxparallel: four hashfeed labels with maxparallel 2 opened
// up to 12 connections to a peer that allows 10.
func TestMaxParallelCountsRealtime(t *testing.T) {
	requireProcessInspection(t, true)
	peer := newHoldPeer(t)
	feeds := GlobalLabel + `label ` + OutLabel + `
    hostname 127.0.0.1
    port ` + strconv.Itoa(peer.Port()) + `
    alias e2e.fake
    addgroup *
    realtime on
    maxparallel 2
end
`
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, Setup: linkBin})
	t.Cleanup(func() {
		for range 20 {
			pids := append(sitePids(t, s, "dnewslink"), sitePids(t, s, "dspoolout")...)
			if len(pids) == 0 {
				return
			}
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			time.Sleep(250 * time.Millisecond)
		}
	})
	logWorkerInspectionOnFailure(t, s)

	// One queued entry: dspoolout moves it to fake.S00000 for a batch worker and starts the
	// realtime worker on a new dqueue/fake. Both connect and stay (the peer never answers).
	q := filepath.Join(s.Dir, "dqueue")
	entry := func(i int) []byte {
		return []byte(fmt.Sprintf("D.00000000/B.0000 0,100 <backlog%d@e2e.test>\n", i))
	}
	if err := os.WriteFile(filepath.Join(q, OutLabel), entry(0), 0o644); err != nil {
		t.Fatal(err)
	}
	s.Run(t, "dspoolout")
	testkit.WaitFor(t, 10*time.Second, "the realtime and the first batch worker connected", func() bool {
		open := peer.Open()
		return open == 2 && realtimeWorker(t, s) > 0
	})

	// Five more queue files behind it; the sequence file's time is old, so dspoolout runs
	// the backlog now.
	for i := 1; i <= 5; i++ {
		if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), entry(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(q, "."+OutLabel+".seq"), []byte(fmt.Sprintf("%5d %5d %08x\n", 0, 6, 0)), 0o644); err != nil {
		t.Fatal(err)
	}
	s.Run(t, "dspoolout")
	time.Sleep(4 * time.Second) // time for another batch worker to connect, if one starts
	open, most, accepted := peer.Open(), peer.MaxOpen(), peer.Accepted()
	if most > 2 {
		t.Errorf("up to %d connections to the peer with maxparallel 2 (open now %d, accepted %d); want at most 2, the realtime worker included", most, open, accepted)
	}
}

// TestMaxParallelCountsBusy (D-595): each queue file that a dnewslink sends counts for maxparallel,
// wherever it is. Some of the queue files are locked, as by a dnewslink that sends them, and
// dspoolout -n says what it would start. The last file is the active one, which this run renames,
// or in a quiet feed one that an earlier run has renamed. The realtime dnewslink counts too: with
// maxparallel 1 a realtime feed has one for the backlog beside it, as samples/dnewsfeeds says, but
// never more. While it still sends the file that an earlier run has renamed, no second one is
// started: the backlog gets that connection. When it has ended, a new one is started, and nothing
// else with -J; but not while the others have all connections. If it ends between the two passes of
// a run, its place stays free for that one. A batch dnewslink is not taken for it because of the
// pid. A lock that cannot be asked for (the shim fails F_GETLK) counts as held.
// **Fails** on main but for the controls: only the busy files among the first ones counted, and none
// for the start of the realtime dnewslink.
func TestMaxParallelCountsBusy(t *testing.T) {
	const rt1, rt2, rt = "realtime on\n    maxparallel 1", "realtime on\n    maxparallel 2", " realtime " + OutLabel
	pid := fmt.Sprint(os.Getpid(), " 0") // the test has the locks of the batch ones
	for _, c := range []struct {
		name, opts string
		files      int    // queue files with a number once this run has renamed the active one
		quiet      bool   // nothing new: the active file is empty and stays
		busy       []int  // the queue files that are locked
		seen       string // the pid of the realtime dnewslink before, and the number of its file
		fail       bool   // F_GETLK fails
		j          string // "-J": the realtime one has retired, dspoolout is to start the next one
		again      string // a second run: the realtime one "runs", still busy with the file, or has "ended"
		want       string // what is started: the numbers of the queue files, and the realtime one
	}{
		{name: "maxparallel 2, two run", opts: "maxparallel 2", files: 6, busy: []int{1, 3}},
		{name: "maxparallel 2, one runs", opts: "maxparallel 2", files: 6, busy: []int{5}, want: " 0"},
		{name: "control: maxparallel 3, one runs", opts: "maxparallel 3", files: 6, busy: []int{1}, want: " 0 2"},
		{name: "control: maxparallel 1, no answer", opts: "maxparallel 1", files: 6, busy: []int{0}, fail: true},
		{name: "realtime, maxparallel 2", opts: rt2, files: 6, busy: []int{5}, want: " 0"},
		{name: "realtime, maxparallel 2, ends during the run", opts: rt2, files: 3, busy: []int{0, 2}, again: "ends"},
		{name: "realtime, maxparallel 1, two run", opts: rt1, files: 6, busy: []int{1, 5}},
		{name: "control: realtime, maxparallel 1", opts: rt1, files: 6, busy: []int{5}, want: " 0"},
		{name: "realtime, maxparallel 1, still at an older file", opts: rt1, files: 1, busy: []int{0}, again: "runs", want: " 1"},
		{name: "realtime, maxparallel 2, still at an older file", opts: rt2, files: 1, busy: []int{0}, again: "runs", want: " 1"},
		{name: "control: realtime, maxparallel 1, ended", opts: rt1, files: 1, busy: []int{0}, again: "ended", want: " 0" + rt},
		{name: "control: realtime, maxparallel 2, ended", opts: rt2, files: 1, busy: []int{0}, again: "ended", want: " 0" + rt},
		{name: "quiet, maxparallel 1, the last one is no realtime one", opts: rt1, files: 6, quiet: true, busy: []int{5}},
		{name: "quiet, maxparallel 2, two run", opts: rt2, files: 2, quiet: true, busy: []int{0, 1}},
		{name: "control: quiet, maxparallel 2, one runs", opts: rt2, files: 2, quiet: true, busy: []int{0}, want: rt},
		{name: "control: quiet, maxparallel 1, one runs", opts: rt1, files: 1, quiet: true, busy: []int{0}, want: rt},
		{name: "-J, maxparallel 2, two run", opts: rt2, files: 2, quiet: true, busy: []int{0, 1}, j: "-J"},
		{name: "control: -J, maxparallel 2, one runs", opts: rt2, files: 6, quiet: true, busy: []int{5}, j: "-J", want: rt},
		{name: "control: no answer now nor for the realtime one before", opts: rt1, files: 1, quiet: true, busy: []int{0}, seen: "-1 0", fail: true, want: rt},
		{name: "a batch one has the pid of the realtime one before", opts: rt1, files: 2, quiet: true, busy: []int{1}, seen: pid, want: rt},
		{name: "control: a batch one has its pid and later its file", opts: rt1, files: 1, quiet: true, seen: pid, again: "file", want: rt},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, dir := d425Site(t, peer, "    "+c.opts+"\n")
			hold := func(n int) { queueGapHold(t, filepath.Join(dir, fmt.Sprintf("%s.S%05d", OutLabel, n))) }
			args := []string{c.j + OutLabel, "-n"}
			if c.quiet {
				d425Backlog(t, dir, c.files)
				s.WriteFile(t, "dqueue/"+OutLabel, "")
				s.WriteFile(t, "dqueue/."+OutLabel+".seq", fmt.Sprintf("0 %d 0 %s\n", c.files, c.seen))
			} else {
				d425Backlog(t, dir, c.files-1)
			}
			var stop func()
			for _, n := range c.busy {
				if c.quiet || n != c.files-1 {
					hold(n)
					continue
				}
				// the realtime dnewslink, which keeps the file: the peer never answers
				cmd, _, done := startDnewslink(t, s, nil, "-r", "-b"+OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(peer.Port()))
				testkit.WaitFor(t, 10*time.Second, "the realtime dnewslink", func() bool { return peer.Open() > 0 })
				stop = func() { _ = cmd.Process.Kill(); <-done }
				if c.again == "ends" { // instead of the flush between the two passes
					kill := fmt.Sprintf("kill -9 %d\nwhile kill -0 %[1]d 2>/dev/null; do :; done\n", cmd.Process.Pid)
					dbin := filepath.Join(s.Dir, "dbin")
					if err := errors.Join(os.Remove(dbin), os.Symlink(fakeBin(t, s, map[string]string{"dicmd": kill}), dbin)); err != nil {
						t.Fatal(err)
					}
					args = args[:1]
				}
			}
			if c.fail {
				s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "getlkfail", getlkSleepSource)), "GETLKSLEEP=fail")
			}
			out := s.Run(t, "dspoolout", args...)
			if c.again == "ended" {
				stop()
			} else if c.again == "file" {
				hold(0)
			}
			if c.again != "" && c.again != "ends" {
				s.WriteFile(t, "dqueue/"+OutLabel, string(d425Entry(c.files)))
				out = s.Run(t, "dspoolout", args...)
			}
			got := ""
			for _, l := range strings.Split(out, "\n") {
				if l, ok := strings.CutPrefix(l, "dspoolout: run"); ok {
					got += strings.Replace(l, OutLabel+".S0000", "", 1)
				}
			}
			if got != c.want {
				t.Errorf("dspoolout starts%s, want%s:\n%s", got, c.want, out)
			}
		})
	}
}
