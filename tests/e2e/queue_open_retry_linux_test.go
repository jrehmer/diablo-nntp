package e2e

// D-483: the first article for an outgoing label after a flush makes diablo open the label's
// queue file. When that open failed once (no free descriptors, a full disk), diablo dropped
// this line and every later one for the label until the next flush.

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	testkit "github.com/go-while/nntp-testkit"
)

// prlimitNofile sets the soft limit of open files of pid to soft (prlimit(2)) and returns a
// function that puts the old one back. The files pid has open stay open.
func prlimitNofile(t testing.TB, pid int, soft uint64) func() {
	t.Helper()
	call := func(set, get *syscall.Rlimit) {
		if _, _, e := syscall.Syscall6(syscall.SYS_PRLIMIT64, uintptr(pid), syscall.RLIMIT_NOFILE,
			uintptr(unsafe.Pointer(set)), uintptr(unsafe.Pointer(get)), 0, 0); e != 0 {
			t.Fatalf("prlimit(%d, RLIMIT_NOFILE): %v", pid, e)
		}
	}
	var old syscall.Rlimit
	call(nil, &old)
	call(&syscall.Rlimit{Cur: soft, Max: old.Max}, nil)
	return func() { call(&old, nil) }
}

// TestFeederQueueOpenFailsOnce: diablo gets no new descriptor when the first article comes,
// and does again right after that. 20 more articles and a flush later, the queue file names
// all 21 in order, without and with rtflush, and the general log says that the feed is
// written again and that no line was lost.
func TestFeederQueueOpenFailsOnce(t *testing.T) {
	for _, c := range []struct{ name, opts string }{
		{"no rtflush", ""},
		{"rtflush", "    rtflush\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", c.opts, "")})
			p := s.Peer(t)
			restore := prlimitNofile(t, s.Proc.Pid(), 3)
			ids := []string{feedQueueArticle(t, p)}
			testkit.WaitFor(t, 10*time.Second, "the failed open in the general log", func() bool {
				return strings.Contains(generalLog(s), "Unable to open/create dqueue entry for "+OutLabel+" (")
			})
			restore()
			for range 20 {
				ids = append(ids, feedQueueArticle(t, p))
			}
			testkit.WaitFor(t, 10*time.Second, "the master has every article", func() bool {
				return masterArticles(t, s) == len(ids)
			})
			flushQueues(t, s)
			q, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", OutLabel))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := queueHasArticles(string(q), ids); err != nil {
				t.Errorf("the open of the queue file failed for the first of %d articles only; dqueue/%s after the flush: %v\n%s", len(ids), OutLabel, err, q)
			}
			if !strings.Contains(generalLog(s), "feed "+OutLabel+" is written again, 0 queue lines lost") {
				t.Errorf("the general log does not say that the feed is written again")
			}
		})
	}
}
