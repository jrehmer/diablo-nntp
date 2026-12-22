package e2e

// D-484: dspoolout renames the active queue files, then "dicmd flush" makes diablo let go of
// them. When that failed, dspoolout still started batch dnewslinks on the renamed files, which
// removed them once they had sent what was in them, while diablo went on writing there: every
// line up to the next good flush was lost.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// failingDicmdBin makes path_home/dbin a directory with links to the programs, and a dicmd
// that fails while path_home/dicmd.fail exists.
func failingDicmdBin(tb testing.TB, s *Site) {
	tb.Helper()
	dir := filepath.Join(s.Dir, "dbin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	for _, name := range []string{"dspoolout", "dnewslink"} {
		if err := os.Symlink(filepath.Join(s.Bin, name), filepath.Join(dir, name)); err != nil {
			tb.Fatal(err)
		}
	}
	sh := fmt.Sprintf("#!/bin/sh\n[ -f '%s/dicmd.fail' ] && exit 1\nexec '%s/dicmd' \"$@\"\n", s.Dir, s.Bin)
	if err := os.WriteFile(filepath.Join(dir, "dicmd"), []byte(sh), 0o755); err != nil {
		tb.Fatal(err)
	}
}

// TestDspooloutFlushFails: articles, a dspoolout run whose dicmd flush fails (once, or in two
// runs in a row), more articles, and runs that work. The peer gets every article once. The run
// that fails starts no batch dnewslink on the file it has just renamed; a feed with "realtime"
// gets its realtime dnewslink then. "buffered": without rtflush, with more lines than diablo's
// buffer holds. "flush works" is the control.
func TestDspooloutFlushFails(t *testing.T) {
	requireProcessInspection(t, false)
	for _, c := range []struct {
		name  string
		opts  string
		n     int // articles per step
		fails int // runs with a failing flush
	}{
		{"flush works", "    rtflush\n", 3, 0},
		{"rtflush", "    rtflush\n", 3, 1},
		{"buffered", "", 120, 1},
		{"rtflush twice", "    rtflush\n", 3, 2},
		{"buffered twice", "", 120, 2},
		{"realtime", "    rtflush\n    realtime on\n    startdelay -1\n", 3, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			realtime := strings.Contains(c.opts, "realtime")
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(peer.Port(), "", c.opts, ""), Setup: failingDicmdBin})
			outqKillLinks(t, s)
			settle := func() {
				t.Helper()
				if !realtime {
					outqLinksDone(t, s)
					return
				}
				time.Sleep(3 * time.Second) // batch dnewslinks end, the realtime one stays
			}
			ids := s.Inject(t, "e2e.test", c.n)
			outqActive(t, s)

			for i := 1; i <= c.fails; i++ {
				s.WriteFile(t, "dicmd.fail", "")
				out := s.Run(t, "dspoolout")
				if !strings.Contains(out, "dicmd flush failed") {
					t.Fatalf("setup: the flush of run %d did not fail:\n%s", i, out)
				}
				if i == 1 && strings.Contains(out, d425RunBatch) {
					t.Errorf("dspoolout started a batch dnewslink on the file diablo still writes to:\n%s", out)
				}
				if realtime && !strings.Contains(out, d425RunRealtime) {
					t.Errorf("dspoolout did not start the realtime dnewslink:\n%s", out)
				}
				settle()
				ids = append(ids, s.Inject(t, "e2e.test", c.n)...)
				testkit.WaitFor(t, 10*time.Second, "the master has every article", func() bool {
					return masterArticles(t, s) == len(ids)
				})
				_ = os.Remove(filepath.Join(s.Dir, "dicmd.fail"))
			}
			for range 3 {
				s.Run(t, "dspoolout")
				settle()
				ids = append(ids, s.Inject(t, "e2e.test", 1)...)
				testkit.WaitFor(t, 10*time.Second, "the master has every article", func() bool {
					return masterArticles(t, s) == len(ids)
				})
			}
			for range 2 { // without rtflush the first of these flushes the last line
				s.Run(t, "dspoolout")
				settle()
			}
			outqWithin(10*time.Second, func() bool { return outqTaken(got, ids...) })
			outqCheck(t, s, got, "after the last run", ids)
			if n := len(sitePids(t, s, "dnewslink")); realtime && n != 1 {
				t.Errorf("%d dnewslinks at the end, want the realtime one", n)
			}
			if c.fails > 0 && !strings.Contains(generalLog(s), "dicmd flush failed: no batch dnewslink takes") {
				t.Error("the general log does not name the failed flush")
			}
		})
	}
}

// TestDspooloutFlushWithoutDiablo: the flush also fails when no diablo runs. Nobody writes to
// the renamed file then, so its batch dnewslink starts in the same run, and nothing is
// logged: without a diablo.pid, and with one a diablo that was killed has left behind.
func TestDspooloutFlushWithoutDiablo(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "no pid file", true: "stale pid file"}[stale], func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(peer.Port(), "", "", ""), NoStart: true, Setup: linkBin})
			outqKillLinks(t, s)
			dnlSpool(t, s)
			s.WriteFile(t, "dqueue/"+OutLabel, "D.00000001/B.0001 <stopped@e2e.test> 0,100\n")
			if stale {
				gone := exec.Command("true")
				if err := gone.Run(); err != nil {
					t.Fatal(err)
				}
				s.WriteFile(t, "log/diablo.pid", strconv.Itoa(gone.Process.Pid)+"\n")
			}
			out := s.Run(t, "dspoolout")
			if !strings.Contains(out, "dicmd flush failed") {
				t.Fatalf("setup: the flush did not fail:\n%s", out)
			}
			if !outqWithin(15*time.Second, func() bool { return outqTaken(got, "<stopped@e2e.test>") }) {
				t.Errorf("the queued article is not at the peer after one run of dspoolout; output:\n%s", out)
			}
			if strings.Contains(generalLog(s), "dicmd flush failed") {
				t.Errorf("the general log names the failed flush, though no diablo runs:\n%s", generalLog(s))
			}
		})
	}
}

// TestFeederQueueFileRemoved: diablo has the queue file of a label open, and the file is
// removed, as a dnewslink does that has sent a renamed file before the flush. The lines of the
// articles after that are in a new queue file, without and with rtflush.
func TestFeederQueueFileRemoved(t *testing.T) {
	for _, c := range []struct{ name, opts string }{
		{"no rtflush", ""},
		{"rtflush", "    rtflush\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", c.opts, "")})
			p := s.Peer(t)
			feedQueueArticle(t, p)
			q := filepath.Join(s.Dir, "dqueue", OutLabel)
			testkit.WaitFor(t, 10*time.Second, "the queue file", func() bool { return exists(q) && masterArticles(t, s) == 1 })
			if err := os.Remove(q); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for range 3 {
				ids = append(ids, feedQueueArticle(t, p))
			}
			testkit.WaitFor(t, 10*time.Second, "the master has every article", func() bool {
				return masterArticles(t, s) == 1+len(ids)
			})
			flushQueues(t, s)
			b, err := os.ReadFile(q)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if missing := deepRevMissing(strings.Split(string(b), "\n"), ids); len(missing) > 0 {
				t.Errorf("%d of %d articles accepted after the queue file was removed are in no queue file; dqueue/%s: %q", len(missing), len(ids), OutLabel, b)
			}
		})
	}
}
