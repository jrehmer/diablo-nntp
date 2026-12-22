package e2e

// D-484: dspoolout renames the active queue file, then "dicmd flush" makes diablo write out its
// lines and close it. A batch dnewslink that is still busy with an older queue file goes on to
// the renamed one, and can send and remove it before that flush.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDnewslinkLookAheadBeforeFlush: a batch feed with rtflush. The dnewslink of the first
// queue file waits for its peer when dspoolout renames the second one. The peer answers, and
// dnewslink sends and removes the second file too, before diablo gets the flush (dicmd waits
// here until then, as it does while diablo is busy). The article that comes in between is not
// lost: after the next dspoolout runs the peer has all three once.
//
// Before, diablo wrote the line of that article into the removed file.
func TestDnewslinkLookAheadBeforeFlush(t *testing.T) {
	requireProcessInspection(t, false)
	hold := make(chan struct{})
	p := newIdlePeer(t, &idlePeer{stream: true, hold: hold})
	s := NewSite(t, SiteOptions{
		Newsfeeds: outqFeeds(p.port, "", "    rtflush\n    maxparallel 1\n", ""),
		Setup: func(tb testing.TB, s *Site) {
			dir := filepath.Join(s.Dir, "dbin")
			if err := os.Mkdir(dir, 0o755); err != nil {
				tb.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(s.Bin, "dnewslink"), filepath.Join(dir, "dnewslink")); err != nil {
				tb.Fatal(err)
			}
			sh := fmt.Sprintf("#!/bin/sh\nwhile [ -f '%s/dicmd.wait' ]; do sleep 1; done\nexec '%s/dicmd' \"$@\"\n", s.Dir, s.Bin)
			if err := os.WriteFile(filepath.Join(dir, "dicmd"), []byte(sh), 0o755); err != nil {
				tb.Fatal(err)
			}
		}})
	outqKillLinks(t, s)
	ids := s.Inject(t, "e2e.test", 1)
	outqActive(t, s)
	s.Run(t, "dspoolout")
	testkit.WaitFor(t, 10*time.Second, "dnewslink to connect", func() bool { n, _, _ := p.count(); return n == 1 })
	ids = append(ids, s.Inject(t, "e2e.test", 1)...)
	outqActive(t, s)

	s.WriteFile(t, "dicmd.wait", "")
	second := filepath.Join(s.Dir, "dqueue", OutLabel+".S00001")
	done := make(chan string, 1)
	go func() { out, err := s.TryRun("dspoolout"); done <- fmt.Sprintf("%v\n%s", err, out) }()
	testkit.WaitFor(t, 10*time.Second, "the second queue file", func() bool { return exists(second) })
	close(hold)
	testkit.WaitFor(t, 20*time.Second, "dnewslink to send and remove the second queue file", func() bool { return !exists(second) })
	ids = append(ids, s.Inject(t, "e2e.test", 1)...)
	testkit.WaitFor(t, 10*time.Second, "the master has every article", func() bool { return masterArticles(t, s) == len(ids) })
	if err := os.Remove(filepath.Join(s.Dir, "dicmd.wait")); err != nil {
		t.Fatal(err)
	}
	t.Logf("the dspoolout run with the late flush: %s", <-done)

	for range 2 {
		s.Run(t, "dspoolout")
	}
	outqWithin(10*time.Second, func() bool { return p.has(ids[2])() })
	_, _, taken := p.count()
	for i, id := range ids {
		n := 0
		for _, x := range taken {
			if x == id {
				n++
			}
		}
		if n != 1 {
			t.Errorf("article %d %s: the peer has it %d times, want once; it is in the queue files %q", i+1, id, n, outqFilesWith(t, s, id))
		}
	}
}
