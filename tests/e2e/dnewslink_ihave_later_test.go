package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// 436 ("try again later", RFC 3977 6.3.2) to IHAVE is about one article, not about the
// connection: dnewslink defers the article once, as for a 431 when streaming, goes on with the
// articles behind it, and keeps an article that gets a second 436 in its queue.

// What laterPeer does with an offer.
const (
	laterTake  = iota // 335, the article, 235
	laterOffer        // 436 to the offer
	laterAfter        // 335, the article, 436
	laterBye          // 400 to the offer
	laterLost         // no reply, the connection is closed
)

// laterPeer is a peer that takes no MODE STREAM (unless stream is set, for its first
// connection only) and does with each IHAVE what answer says.
type laterPeer struct {
	*fakeserver.Server
	answer func(i, n int) int // what to do with the n-th offer (from 1) of article i
	stream func(f []string) ([]string, bool)

	mu     sync.Mutex
	offers map[string]int // IHAVE lines per article
	taken  map[string]int // 235 per article
}

func laterID(i int) string { return fmt.Sprintf("<later%03d@e2e.test>", i) }

func newLaterPeer(t *testing.T, answer func(i, n int) int, stream func(f []string) ([]string, bool)) *laterPeer {
	p := &laterPeer{answer: answer, stream: stream, offers: map[string]int{}, taken: map[string]int{}}
	p.Server = fakeserver.New(t, fakeserver.Options{Greeting: "200 fake", Handler: fakeserver.LineHandler(p.line)})
	return p
}

func (p *laterPeer) line(c *fakeserver.Conn, line string) ([]string, bool) {
	f := strings.Fields(strings.ToLower(line))
	if len(f) == 0 {
		return nil, false
	}
	if p.stream != nil && c.ID() == 1 {
		return p.stream(f)
	}
	switch {
	case f[0] == "mode":
		return []string{"501 no streaming"}, false
	case f[0] == "quit":
		return []string{"205 bye"}, true
	case f[0] != "ihave" || len(f) < 2:
		return []string{"500 what"}, false
	}
	id, i := f[1], 0
	fmt.Sscanf(id, "<later%d@", &i)
	p.mu.Lock()
	p.offers[id]++
	do := p.answer(i, p.offers[id])
	p.mu.Unlock()
	switch do {
	case laterOffer:
		return []string{"436 try again later"}, false
	case laterBye:
		return []string{"400 going away"}, true
	case laterLost:
		return nil, true
	}
	if c.WriteLines("335 send it") != nil {
		return nil, true
	}
	if _, err := c.ReadDotBlock(); err != nil {
		return nil, true
	}
	if do == laterAfter {
		return []string{"436 failed, try again later"}, false
	}
	p.mu.Lock()
	p.taken[id]++
	p.mu.Unlock()
	return []string{"235 ok"}, false
}

// takeAll makes the peer take every article from now on.
func (p *laterPeer) takeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = func(i, n int) int { return laterTake }
}

// check compares the offers and the taken copies of the articles 1 to total with what
// want(i) gives for them.
func (p *laterPeer) check(t *testing.T, when string, total int, want func(i int) (offers, taken int)) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var bad []string
	for i := 1; i <= total; i++ {
		o, n := want(i)
		if id := laterID(i); p.offers[id] != o || p.taken[id] != n {
			bad = append(bad, fmt.Sprintf("article %d offered %d times and taken %d times, want %d and %d", i, p.offers[id], p.taken[id], o, n))
		}
	}
	if len(bad) > 0 {
		t.Errorf("%s: %d of %d articles are wrong, the first ones:\n%s", when, len(bad), total, strings.Join(bad[:min(len(bad), 7)], "\n"))
	}
}

// laterSite is a site with an article file and the queue file name with the articles 1 to
// total. It returns the queue lines.
func laterSite(t *testing.T, name string, total int) (*Site, []string) {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true})
	dnlSpool(t, s)
	var q []string
	for i := 1; i <= total; i++ {
		q = append(q, fmt.Sprintf("D.00000001/B.0001 %s %d,100\n", laterID(i), i*100))
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", name), []byte(strings.Join(q, "")), 0o644); err != nil {
		t.Fatal(err)
	}
	return s, q
}

// laterRun runs dnewslink once for the batch file name.S00000.
func laterRun(t *testing.T, s *Site, p *laterPeer, name string) string {
	t.Helper()
	out, err := s.TryRun("dnewslink", "-d", "-Aall", "-N", "1", "-S", "0", "-b", name+".S%05d", "-h", "127.0.0.1",
		"-P", strconv.Itoa(p.Port()), "-t", "10", "-w", "1")
	t.Logf("dnewslink: err=%v, %d connections so far\n%s", err, p.Accepted(), out)
	return out
}

// laterFinal fails the test unless the final statistics in out are these.
func laterFinal(t *testing.T, out string, acc, tot, deferred int) {
	t.Helper()
	for _, re := range []string{
		fmt.Sprintf(`final secs=\d+\s+acc=%d\s+dup=0\s+rej=0\s+tot=%d\s`, acc, tot),
		fmt.Sprintf(`final secs=\d+\s+defer=%d\s+deferfail=0\s`, deferred),
	} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Errorf("no final line %q in the output of dnewslink", re)
		}
	}
}

// laterGone fails the test unless the queue file name is gone.
func laterGone(t *testing.T, s *Site, name string) {
	t.Helper()
	if q := dnlQueue(t, s, name); !strings.HasPrefix(q, "<missing") {
		t.Errorf("the queue file %s is still there, want none:\n%.500s", name, q)
	}
}

// TestDnewslinkIhaveTryAgainLater: a batch run over IHAVE with a peer that answers 436.
//
//   - "some articles": of seven articles the 2nd gets 436 to every offer, the 4th after every
//     transfer, the 5th and 6th the same only once. All articles are offered on one
//     connection, the four deferred ones once more at the end of the queue; the 5th and 6th
//     are taken then, the queue file has the lines of the 2nd and 4th, and the next run
//     sends those two.
//   - "every article": 100 articles, 436 to every offer or after every transfer. The run ends
//     after two offers of each one, on one connection, and the queue file is what it was. (80
//     deferred articles are offered again before the rest of the queue is read.)
//   - "then 400": the peer defers the 1st and 3rd article and answers 400 to the offer of the
//     4th. The run ends there, with the deferred and the unsent articles in the queue file.
//   - "then lost": the peer defers 20 articles and closes the connection at the offer of the
//     22nd: a new connection is made, and every article is taken once.
//   - "after 431": a peer with MODE STREAM answers two CHECKs with 431 and closes the
//     connection when it gets them again; the next connection has no streaming. An article
//     that gets 436 there was deferred already: it is kept in the queue, not deferred again.
//
// Fails before the fix: the 436 was taken for a lost connection. dnewslink closed it, connected
// again and offered the same article at once; the second 436 ended the run, and the articles
// behind it were not sent.
func TestDnewslinkIhaveTryAgainLater(t *testing.T) {
	t.Run("some articles", func(t *testing.T) {
		const total = 7
		s, lines := laterSite(t, "out.S00000", total)
		p := newLaterPeer(t, func(i, n int) int {
			switch {
			case i == 2, i == 5 && n == 1:
				return laterOffer
			case i == 4, i == 6 && n == 1:
				return laterAfter
			}
			return laterTake
		}, nil)
		out := laterRun(t, s, p, "out")
		if a, q := p.Accepted(), p.Count("QUIT"); a != 1 || q != 1 {
			t.Errorf("%d connections and %d QUIT, want 1 and 1: the connection was failed", a, q)
		}
		p.check(t, "first run", total, func(i int) (int, int) {
			return []int{1, 2, 1, 2, 2, 2, 1}[i-1], []int{1, 0, 1, 0, 1, 1, 1}[i-1]
		})
		if q := dnlQueue(t, s, "out.S00000"); q != lines[1]+lines[3] {
			t.Errorf("queue file after the first run:\n%swant the 2nd and 4th article, once each", q)
		}
		laterFinal(t, out, 5, total, 4)
		log := rcuFeedlog(s)
		for i := 1; i <= total; i++ {
			deferred, kept := 0, 0
			if i == 2 || i >= 4 && i <= 6 {
				deferred = 1
			}
			if i == 2 || i == 4 {
				kept = 1
			}
			if d, k := strings.Count(log, laterID(i)+" deferred"), strings.Count(log, laterID(i)+" kept"); d != deferred || k != kept {
				t.Errorf("article %d logged %d times as deferred and %d times as kept, want %d and %d", i, d, k, deferred, kept)
			}
		}
		if t.Failed() {
			t.Logf("feedlog:\n%s", log)
			return
		}
		p.takeAll()
		laterRun(t, s, p, "out")
		p.check(t, "second run", total, func(i int) (int, int) { return []int{1, 3, 1, 3, 2, 2, 1}[i-1], 1 })
		laterGone(t, s, "out.S00000")
	})

	t.Run("every article", func(t *testing.T) {
		const total = 100
		s, lines := laterSite(t, "out.S00000", total)
		p := newLaterPeer(t, func(i, n int) int { return laterOffer + i%2 }, nil)
		out := laterRun(t, s, p, "out")
		if a := p.Accepted(); a != 1 {
			t.Errorf("%d connections, want 1", a)
		}
		p.check(t, "the run", total, func(int) (int, int) { return 2, 0 })
		if q := dnlQueue(t, s, "out.S00000"); q != strings.Join(lines, "") {
			t.Errorf("the queue file has changed, it has %d lines now:\n%.500s", strings.Count(q, "\n"), q)
		}
		laterFinal(t, out, 0, total, total)
	})

	t.Run("then 400", func(t *testing.T) {
		const total = 5
		s, lines := laterSite(t, "out.S00000", total)
		p := newLaterPeer(t, func(i, n int) int { return []int{laterOffer, laterTake, laterAfter, laterBye, laterTake}[i-1] }, nil)
		laterRun(t, s, p, "out")
		if a := p.Accepted(); a != 1 {
			t.Errorf("%d connections, want 1", a)
		}
		p.check(t, "the run", total, func(i int) (int, int) {
			return []int{1, 1, 1, 1, 0}[i-1], []int{0, 1, 0, 0, 0}[i-1]
		})
		got := strings.SplitAfter(strings.TrimSuffix(dnlQueue(t, s, "out.S00000"), "\n")+"\n", "\n")
		got = got[:len(got)-1]
		slices.Sort(got)
		if want := []string{lines[0], lines[2], lines[3], lines[4]}; !slices.Equal(got, want) {
			t.Errorf("queue file, sorted: %q, want %q", got, want)
		}
	})

	t.Run("then lost", func(t *testing.T) {
		const total = 24
		s, _ := laterSite(t, "out.S00000", total)
		p := newLaterPeer(t, func(i, n int) int {
			switch {
			case n == 1 && i <= 20:
				return laterOffer + i%2
			case n == 1 && i == 22:
				return laterLost
			}
			return laterTake
		}, nil)
		laterRun(t, s, p, "out")
		if a := p.Accepted(); a != 2 {
			t.Errorf("%d connections, want 2", a)
		}
		p.check(t, "the run", total, func(i int) (int, int) {
			if i <= 20 || i == 22 {
				return 2, 1
			}
			return 1, 1
		})
		laterGone(t, s, "out.S00000")
	})

	t.Run("after 431", func(t *testing.T) {
		s, _ := laterSite(t, "out.S00000", 3)
		checks := map[string]int{} // used by the first connection only
		again := 0
		p := newLaterPeer(t, func(i, n int) int { return laterOffer + i%2 }, func(f []string) ([]string, bool) {
			switch {
			case f[0] == "mode":
				return []string{"203 stream ok"}, false
			case f[0] == "check" && len(f) > 1:
				checks[f[1]]++
				switch {
				case f[1] == laterID(1):
					return []string{"438 " + f[1]}, false
				case checks[f[1]] == 1:
					return []string{"431 " + f[1] + " later"}, false
				}
				again++
				return nil, again == 2 // both are pending again: the connection is lost
			}
			return nil, false
		})
		laterRun(t, s, p, "out")
		if a := p.Accepted(); a != 2 {
			t.Fatalf("the scenario did not develop: %d connections, want 2", a)
		}
		p.check(t, "the run", 3, func(i int) (int, int) { return min(i-1, 1), 0 })
		q := dnlQueue(t, s, "out.S00000")
		for i := 1; i <= 3; i++ {
			if n := strings.Count(q, laterID(i)); n != min(i-1, 1) {
				t.Errorf("article %d is on %d lines of the queue file, want %d:\n%s", i, n, min(i-1, 1), q)
			}
		}
	})
}

// TestDnewslinkIhaveTryAgainLaterRealtime: a realtime dnewslink (-r) over IHAVE with 40
// articles; the peer answers 436 to the first offer of the odd ones, or after the transfer. All
// 40 are offered on one connection. Then the queue file is rotated as dspoolout does it, and
// the 20 deferred articles are offered again: "taken then": the peer takes them, and the rotated
// file is removed; "436 again": it is kept, with "20 entries not sent" in the log, and a batch
// run of it, as dspoolout starts one, sends them.
//
// Fails before the fix: the 436 was taken for a lost connection, and as it answered the first
// article on the connection, the realtime dnewslink ended with every article unsent.
func TestDnewslinkIhaveTryAgainLaterRealtime(t *testing.T) {
	const total = 40
	for _, again := range []bool{false, true} {
		name := "taken then"
		if again {
			name = "436 again"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := laterSite(t, "rt", total)
			p := newLaterPeer(t, func(i, n int) int {
				switch {
				case i%2 == 0 || n > 1 && !again:
					return laterTake
				case i%4 == 1:
					return laterOffer
				}
				return laterAfter
			}, nil)
			_, out, done := startDnewslink(t, s, nil, "-d", "-Aall", "-r", "-N", "1", "-b", "rt", "-h", "127.0.0.1",
				"-P", strconv.Itoa(p.Port()), "-t", "10", "-w", "1")
			ended := false
			testkit.WaitFor(t, 20*time.Second, "the first offer of every article", func() bool {
				select {
				case <-done:
					ended = true
				default:
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				return ended || len(p.offers) == total && len(p.taken) == total/2
			})
			if ended {
				p.mu.Lock()
				defer p.mu.Unlock()
				t.Fatalf("the realtime dnewslink has ended before the rotation: %d of %d articles offered, %d taken, %d connections\n%s",
					len(p.offers), total, len(p.taken), p.Accepted(), out.String())
			}

			// The rotation, as dspoolout does it.
			dq := filepath.Join(s.Dir, "dqueue")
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
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("the realtime dnewslink has not ended after the rotation\n%s", out.String())
			}
			log := out.String()
			t.Logf("realtime dnewslink, %d connections:\n%s", p.Accepted(), log)

			if a := p.Accepted(); a != 1 {
				t.Errorf("%d connections, want 1", a)
			}
			p.check(t, "realtime run", total, func(i int) (int, int) {
				switch {
				case i%2 == 0:
					return 1, 1
				case again:
					return 2, 0
				}
				return 2, 1
			})
			if !again {
				laterFinal(t, log, total, total, total/2)
				if strings.Contains(log, "rotated queue file kept") {
					t.Errorf("the rotated queue file was kept, but every article was taken")
				}
				laterGone(t, s, "rt.S00000")
				return
			}
			laterFinal(t, log, total/2, total, total/2)
			if want := "rotated queue file kept: 20 entries not sent"; !strings.Contains(log, want) {
				t.Errorf("the log of the realtime dnewslink has no %q", want)
			}

			// The batch run: the peer takes the even articles again (a real one would refuse
			// them, 435), so only the odd ones are checked.
			p.takeAll()
			laterRun(t, s, p, "rt")
			p.mu.Lock()
			for i := 1; i <= total; i += 2 {
				if n := p.taken[laterID(i)]; n != 1 {
					t.Errorf("after the batch run article %d was taken %d times, want 1", i, n)
				}
			}
			p.mu.Unlock()
			laterGone(t, s, "rt.S00000")
		})
	}
}
