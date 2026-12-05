package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDnewslinkRealtimeDeferRotation (D-257): a realtime dnewslink (-r) keeps the articles the
// peer deferred with 431 only in memory and sends them again after dspoolout has rotated the
// queue file. The rotated file must not be removed while some of its articles are not sent:
// it is kept for a batch run (man dnewslink, -r), so every article reaches the peer, once.
//
// Input: the realtime queue "rt" with 10 articles; the peer answers the first CHECK of the odd
// ones 431 and takes the even ones. Then the queue is rotated as dspoolout does it (rt renamed
// to rt.S00000, .rt.seq names sequence 0, a new empty rt), and
//   - "stopped": the peer does not answer the CHECKs that offer the deferred articles again,
//     and dnewslink is stopped (SIGTERM) while it waits;
//   - "connection lost": the peer closes the connection before they are offered again and
//     refuses the reconnect (greeting 400);
//   - "431 again": the peer answers 238 to those CHECKs and 431 again to their TAKETHIS;
//   - "stop between retries": the peer closes the connection at the first of those CHECKs
//     (all five are pending, so they become retries), answers MODE STREAM on the reconnect
//     with 500 (the retries go with IHAVE, one at a time, and it takes the first two), and
//     after those two offers (-c 2) dnewslink closes and reopens the connection, which the
//     peer refuses: three retries are left, none pending;
//   - "sent again": the peer takes them (238, 239).
//
// Expected, all but "sent again": when the realtime dnewslink has ended, rt.S00000 is still
// there with the deferred articles, its log says "rotated queue file kept: N entries not sent"
// (N = 5, 3 for "stop between retries") and still "defer=5 deferfail=0" (and "rej=0" for "431
// again", whose articles are logged "kept", not "rejected"). A batch run of rt.S00000 as
// dspoolout starts it (-S 0 -b rt.S%05d) then sends the rest: each of the ten articles is
// taken exactly once, and rt.S00000 is gone. "sent again": the realtime dnewslink removes
// rt.S00000 itself and logs no "kept" line; each article is taken once without a batch run.
// Fails on 8a90d420 (all but "sent again"): the rotated file was removed when dnewslink saw
// the rotation, before the deferred articles were sent again, so they were lost (and a second
// 431 was a reject). "stop between retries" also fails on 1ec0a81f, which did not count retries
// that were not pending.
func TestDnewslinkRealtimeDeferRotation(t *testing.T) {
	for _, mode := range []string{"stopped", "connection lost", "431 again", "stop between retries", "sent again"} {
		t.Run(mode, func(t *testing.T) { testDnewslinkRealtimeDeferRotation(t, mode) })
	}
}

func d257ID(i int) string { return "<d257-" + strconv.Itoa(i) + "@e2e.test>" }

// d257Deferred reports whether the peer defers the article id at its first CHECK (the odd ones).
func d257Deferred(id string) bool {
	var n int
	fmt.Sscanf(id, "<d257-%d@e2e.test>", &n)
	return n%2 == 1
}

func testDnewslinkRealtimeDeferRotation(t *testing.T, mode string) {
	const total = 10
	between := mode == "stop between retries"
	s := NewSite(t, SiteOptions{NoStart: true})
	dnlSpool(t, s)
	dq := filepath.Join(s.Dir, "dqueue")

	var (
		mu     sync.Mutex
		batch  bool               // the batch run of the kept file: take what is not taken
		refuse bool               // greet new connections with 400
		first  *fakeserver.Conn   // the realtime dnewslink's first connection
		checks = map[string]int{} // CHECK lines per article
		taken  = map[string]int{} // TAKETHIS answered 239 or IHAVE 235, per article
		again  int                // TAKETHIS answered 431 ("431 again")
	)
	lines := fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
		f := strings.Fields(line)
		if len(f) == 0 {
			return nil, false
		}
		if strings.EqualFold(f[0], "ihave") && len(f) > 1 {
			if c.WriteLines("335 send it") != nil {
				return nil, true
			}
			if _, err := c.ReadDotBlock(); err != nil {
				return nil, true
			}
			mu.Lock()
			taken[f[1]]++
			mu.Unlock()
			return []string{"235 " + f[1]}, false
		}
		mu.Lock()
		defer mu.Unlock()
		switch strings.ToLower(f[0]) {
		case "mode":
			if between && !batch && c.ID() == 2 {
				return []string{"500 no streaming here"}, false
			}
			return []string{"203 stream ok"}, false
		case "quit":
			return []string{"205 bye"}, true
		case "check":
			if len(f) < 2 {
				return nil, false
			}
			id := f[1]
			checks[id]++
			if taken[id] > 0 {
				return []string{"438 " + id}, false
			}
			if !batch && d257Deferred(id) {
				if checks[id] == 1 {
					return []string{"431 " + id + " later"}, false
				}
				switch mode {
				case "stopped":
					return nil, false // offered again: no answer
				case "stop between retries":
					return nil, true // offered again: the connection is lost
				}
			}
			return []string{"238 " + id}, false
		case "takethis":
			if len(f) < 2 {
				return nil, false
			}
			id := f[1]
			if !batch && mode == "431 again" && d257Deferred(id) {
				again++
				return []string{"431 " + id + " later"}, false
			}
			taken[id]++
			return []string{"239 " + id}, false
		}
		return nil, false // article lines
	})
	srv := fakeserver.New(t, fakeserver.Options{NoGreeting: true, Handler: func(c *fakeserver.Conn) {
		mu.Lock()
		no := refuse || (between && !batch && c.ID() >= 3)
		if first == nil {
			first = c
		}
		mu.Unlock()
		if no {
			_ = c.WriteLines("400 not now")
			return
		}
		if c.WriteLines("200 fake") != nil {
			return
		}
		lines(c)
	}})
	port := strconv.Itoa(srv.Port())

	var q strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&q, "D.00000001/B.0001 %s %d,100\n", d257ID(i), i*100)
	}
	if err := os.WriteFile(filepath.Join(dq, "rt"), []byte(q.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// A window of two: in "stopped" dnewslink waits for the reply to the second CHECK of the
	// deferred articles with that article pending, which must be counted once. "stop between
	// retries" keeps the default window, so that all five are pending when the connection is
	// lost (none is left in the defer list), and reopens the connection after two offers.
	args := []string{"-d", "-Aall", "-r", "-N", "1", "-b", "rt", "-h", "127.0.0.1", "-P", port,
		"-t", "30", "-w", "1"}
	if between {
		args = append(args, "-c", "2")
	} else {
		args = append(args, "-M", "2")
	}
	cmd, out, done := startDnewslink(t, s, nil, args...)
	testkit.WaitFor(t, 20*time.Second, "the first offer of all articles", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(checks) == total && len(taken) == total/2
	})
	if mode == "connection lost" {
		mu.Lock()
		refuse = true
		c := first
		mu.Unlock()
		_ = c.Raw().Close()
	}

	// The rotation, as dspoolout does it.
	if err := os.Rename(filepath.Join(dq, "rt"), filepath.Join(dq, "rt.S00000")); err != nil {
		t.Fatal(err)
	}
	seq := fmt.Sprintf("%5d %5d %08x\n", 0, 1, time.Now().Unix())
	if err := os.WriteFile(filepath.Join(dq, ".rt.seq"), []byte(seq), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dq, "rt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if mode == "stopped" {
		testkit.WaitFor(t, 30*time.Second, "the deferred articles offered again", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return checks[d257ID(1)] >= 2 && checks[d257ID(3)] >= 2
		})
		time.Sleep(500 * time.Millisecond) // dnewslink waits for the reply now
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(45 * time.Second):
		t.Fatalf("the realtime dnewslink has not ended\n%s", out.String())
	}
	log := out.String()
	t.Logf("realtime dnewslink:\n%s", log)

	mu.Lock()
	nAgain := again
	mu.Unlock()
	switch {
	case mode == "connection lost" && srv.Accepted() < 2:
		t.Fatalf("the scenario did not develop: no reconnect after the lost connection (%d connections)", srv.Accepted())
	case mode == "431 again" && nAgain != total/2:
		t.Fatalf("the scenario did not develop: TAKETHIS of the deferred articles answered 431 %d times after the rotation, want %d", nAgain, total/2)
	case between && (srv.Count("IHAVE") != 2 || srv.Accepted() < 3):
		t.Fatalf("the scenario did not develop: %d IHAVE retries (want 2) and %d connections (want 3 or more)", srv.Count("IHAVE"), srv.Accepted())
	}
	if !regexp.MustCompile(`final secs=\d+\s+defer=5\s+deferfail=0\s`).MatchString(log) {
		t.Errorf("realtime dnewslink log has no defer=5 deferfail=0 in its final lines")
	}

	if mode == "sent again" {
		if strings.Contains(log, "rotated queue file kept") {
			t.Errorf("realtime dnewslink kept the rotated queue file although every article was sent")
		}
		if left := dnlQueue(t, s, "rt.S00000"); !strings.HasPrefix(left, "<missing") {
			t.Errorf("rt.S00000 is still there after every article was sent: %.200q", left)
		}
		if !regexp.MustCompile(`final secs=\d+\s+acc=10\s+dup=0\s+rej=0\s`).MatchString(log) {
			t.Errorf("realtime dnewslink log: want acc=10 dup=0 rej=0 in the final line")
		}
		mu.Lock()
		defer mu.Unlock()
		for i := 1; i <= total; i++ {
			if n := taken[d257ID(i)]; n != 1 {
				t.Errorf("article %s taken %d times, want 1", d257ID(i), n)
			}
		}
		return
	}

	kept := dnlQueue(t, s, "rt.S00000")
	for i := 1; i <= total; i += 2 {
		if !strings.Contains(kept, d257ID(i)+" ") {
			t.Errorf("deferred article %s is not in the rotated queue file after the realtime run (lost); rt.S00000: %.200q", d257ID(i), kept)
		}
	}
	wantKept := 5
	if between {
		wantKept = 3
	}
	if want := fmt.Sprintf("rotated queue file kept: %d entries not sent", wantKept); !strings.Contains(log, want) {
		t.Errorf("realtime dnewslink log has no %q", want)
	}
	if mode == "431 again" {
		if !regexp.MustCompile(`final secs=\d+\s+acc=5\s+dup=0\s+rej=0\s`).MatchString(log) {
			t.Errorf("realtime dnewslink log: want acc=5 dup=0 rej=0 in the final line (a second 431 is no reject)")
		}
		feed := rcuFeedlog(s)
		for i := 1; i <= total; i += 2 {
			if strings.Contains(feed, d257ID(i)+" rejected") || !strings.Contains(feed, d257ID(i)+" kept") {
				t.Errorf("feedlog: want %s kept, not rejected:\n%s", d257ID(i), feed)
			}
		}
	}

	// dspoolout runs the kept file as a batch (when batch runs are on for the label).
	mu.Lock()
	batch, refuse = true, false
	mu.Unlock()
	bout, err := s.TryRun("dnewslink", "-Aall", "-D", "-S", "0", "-N", "1", "-b", "rt.S%05d",
		"-h", "127.0.0.1", "-P", port, "-t", "5", "-w", "1")
	t.Logf("batch dnewslink: err=%v\n%s", err, bout)
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i <= total; i++ {
		if n := taken[d257ID(i)]; n != 1 {
			t.Errorf("article %s taken %d times, want 1", d257ID(i), n)
		}
	}
	if left := dnlQueue(t, s, "rt.S00000"); !strings.HasPrefix(left, "<missing") {
		t.Errorf("rt.S00000 is still there after the batch run: %.200q", left)
	}
}
