package e2e

// D-425: a realtime label with nobatch (a realtime-only feed) runs no batch dnewslink, so only
// the realtime dnewslink sends. dspoolout started it only while two or fewer queue files were
// waiting, and kept every queue file when no maxqueue was set: once three or more had piled
// up (the peer down for a few dspoolout runs, or files dnewslink keeps since #570), the
// realtime dnewslink was never started again and the feed stopped for good. Now dspoolout
// starts it whatever the number of queue files, and without a maxqueue (none in the label or
// GLOBAL) keeps only the queue files of the last two sequence numbers, the last two
// rotations (never removing one a dnewslink has locked); a maxqueue that is set wins, and
// maxqueue 0 keeps every queue file. Only realtime and nobatch that are set on count (without
// GLOBAL an unset option stays -1), and the realtime dnewslink looks for the rotated file it
// sent at the end of the sequence too, so it is removed also behind kept older files. While the
// realtime dnewslink still sends the file rotated last, dspoolout leaves the active file alone
// and starts no second one, and each file the default limit removes is logged.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// d425Feeds is the GLOBAL label with the lines global, and the label OutLabel to
// 127.0.0.1:port with the extra lines opts.
func d425Feeds(port int, global, opts string) string {
	return "label GLOBAL\n" + global + "end\n" + `label ` + OutLabel + `
    hostname 127.0.0.1
    port ` + strconv.Itoa(port) + `
    alias e2e.fake
    addgroup *
` + opts + `end
`
}

// d425Entry is one queue line.
func d425Entry(i int) []byte {
	return []byte(fmt.Sprintf("D.00000000/B.0000 0,100 <d425-%d@e2e.test>\n", i))
}

// d425Site starts a site with the label OutLabel (options opts) that feeds peer, and kills
// what dspoolout started when the test ends (the peer never answers, so dnewslink stays).
// With legacy, dspoolout reads the legacy dnntpspool.ctl instead: the line OutLabel,
// 127.0.0.1, legacy and the peer's port.
func d425Site(t *testing.T, peer *fakeserver.Server, opts, legacy string) (*Site, string) {
	t.Helper()
	return d425SiteGlobal(t, peer, "", opts, legacy)
}

// d425SiteGlobal is d425Site with the lines global in the GLOBAL label.
func d425SiteGlobal(t *testing.T, peer *fakeserver.Server, global, opts, legacy string) (*Site, string) {
	t.Helper()
	return d425SiteFeeds(t, peer, d425Feeds(peer.Port(), global, opts), legacy)
}

// d425SiteFeeds is d425Site with the whole dnewsfeeds file feeds.
func d425SiteFeeds(t *testing.T, peer *fakeserver.Server, feeds, legacy string) (*Site, string) {
	t.Helper()
	o := SiteOptions{Newsfeeds: feeds, Setup: linkBin}
	if legacy != "" {
		o.Files = map[string]string{"dnntpspool.ctl": OutLabel + " 127.0.0.1 " + legacy + " p" + strconv.Itoa(peer.Port()) + "\n"}
	}
	s := NewSite(t, o)
	t.Cleanup(func() {
		for range 20 {
			var pids []int
			for _, name := range []string{"dnewslink", "dspoolout"} {
				p, err := trySitePids(s, name)
				if err != nil {
					t.Logf("cleanup: cannot list the %s processes of the site: %v", name, err)
					return
				}
				pids = append(pids, p...)
			}
			if len(pids) == 0 {
				return
			}
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			time.Sleep(250 * time.Millisecond)
		}
	})
	return s, filepath.Join(s.Dir, "dqueue")
}

// d425Backlog writes n old queue files OutLabel.S00000... with an entry each, the sequence
// file that names them (time 0: dspoolout rotates at once) and an entry in the active file.
func d425Backlog(t *testing.T, q string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d425Seq(t, q, 0, n)
	if err := os.WriteFile(filepath.Join(q, OutLabel), d425Entry(n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// d425Seq writes the label's sequence file as dspoolout does, with time 0.
func d425Seq(t *testing.T, q string, beg, end int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(q, "."+OutLabel+".seq"), []byte(fmt.Sprintf("%5d %5d %08x\n", beg, end, 0)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// d425Queue returns the sequence numbers of the queue files OutLabel.S* in q, in order.
func d425Queue(t *testing.T, q string) []int {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(q, OutLabel+".S*"))
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int
	for _, name := range names {
		n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(name), OutLabel+".S"))
		if err != nil {
			t.Fatalf("queue file %s: %v", name, err)
		}
		seqs = append(seqs, n)
	}
	slices.Sort(seqs)
	return seqs
}

// d425Span returns the sequence numbers from..to.
func d425Span(from, to int) []int {
	var seqs []int
	for i := from; i <= to; i++ {
		seqs = append(seqs, i)
	}
	return seqs
}

const d425RunRealtime = "dspoolout: run realtime " + OutLabel + "\n"

// d425RunBatch starts the line dspoolout prints when it starts a batch dnewslink on a
// numbered queue file of the label.
const d425RunBatch = "dspoolout: run " + OutLabel + ".S"

// d425SeqStart returns the first sequence number in the label's sequence file.
func d425SeqStart(t *testing.T, q string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(q, "."+OutLabel+".seq"))
	if err != nil {
		t.Fatal(err)
	}
	var beg, end int
	if _, err := fmt.Sscanf(string(b), "%d %d", &beg, &end); err != nil {
		t.Fatalf("sequence file %q: %v", b, err)
	}
	return beg
}

// TestDspooloutNobatchRealtimeRestart (D-425 fix a): a realtime label with nobatch, five old
// queue files and an entry in the active file. dspoolout rotates the active file (six queue
// files) and must start the realtime dnewslink ("run realtime", and it connects to the peer,
// the only dnewslink of a nobatch label), and no batch dnewslink: no "run fake.S..." line and
// one connection to the peer. "no maxqueue": the queue is trimmed to the last 2 sequence numbers
// (S00004 S00005). "maxqueue 10": the set maxqueue wins, all six stay, and the realtime dnewslink must
// start with six queue files waiting. The same in the legacy dnntpspool.ctl format, without
// and with maxfileq 10. Fails on 9545966c (all four): no realtime dnewslink once more than two
// queue files were waiting, and no queue file removed without a maxqueue.
func TestDspooloutNobatchRealtimeRestart(t *testing.T) {
	for _, c := range []struct {
		name   string
		opts   string
		legacy string
		want   []int
	}{
		{"no maxqueue", "    realtime on\n    nobatch on\n", "", []int{4, 5}},
		{"maxqueue 10", "    realtime on\n    nobatch on\n    maxqueue 10\n", "", d425Span(0, 5)},
		{"dnntpspool.ctl", "", "realtime nobatch", []int{4, 5}},
		{"dnntpspool.ctl maxfileq 10", "", "10 realtime nobatch", d425Span(0, 5)},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, q := d425Site(t, peer, c.opts, c.legacy)
			d425Backlog(t, q, 5)
			out := s.Run(t, "dspoolout")

			if !strings.Contains(out, d425RunRealtime) {
				t.Errorf("dspoolout did not start the realtime dnewslink with six queue files waiting; output:\n%s", out)
			}
			limit := time.Now().Add(15 * time.Second)
			for peer.Accepted() == 0 && time.Now().Before(limit) {
				time.Sleep(50 * time.Millisecond)
			}
			if peer.Accepted() == 0 {
				t.Errorf("no dnewslink connected to the peer within 15 s")
			}
			// s.Run returns 3 s after dspoolout ended (its dnewslinks hold the output
			// pipe): a batch dnewslink would have connected by now.
			if strings.Contains(out, d425RunBatch) || peer.Accepted() > 1 {
				t.Errorf("a batch dnewslink was started on a nobatch label (%d connections to the peer); output:\n%s", peer.Accepted(), out)
			}
			if got := d425Queue(t, q); !slices.Equal(got, c.want) {
				t.Errorf("queue files %v after dspoolout, want %v", got, c.want)
			}
		})
	}
}

// TestDspooloutNobatchMaxQueue (D-425 fix d): a realtime label with nobatch and no maxqueue
// keeps only the queue files of the last 2 sequence numbers, oldest removed first, and never
// one a dnewslink has locked.
//
// "backlog": five old queue files and an entry in the active file; after dspoolout S00004 and
// S00005 (the rotated active file) are left, and the active file is there.
//
// "locked by the realtime dnewslink": dspoolout rotates an entry to S00000 and starts the
// realtime dnewslink on the new active file (the peer never answers, so it keeps the file open
// and locked). An entry is added and dspoolout rotates that file, still locked by the realtime
// dnewslink, to S00001. Four later queue files S00002 to S00005 are written as further
// rotations would leave them. The next dspoolout must remove S00000, keep S00001 (locked) and
// the sequence start on it, remove S00002 and S00003 (past the limit behind the locked file)
// and keep S00004 and S00005; once the realtime dnewslink is gone (killed), the next run
// removes S00001 too. Fails on 9545966c (both): no queue file is removed without a maxqueue;
// "locked" fails on 649c82e7 too, which stopped at the locked file and kept S00002 and S00003.
func TestDspooloutNobatchMaxQueue(t *testing.T) {
	const opts = "    realtime on\n    nobatch on\n"

	t.Run("backlog", func(t *testing.T) {
		peer := newHoldPeer(t)
		s, q := d425Site(t, peer, opts, "")
		d425Backlog(t, q, 5)
		out := s.Run(t, "dspoolout")
		if got, want := d425Queue(t, q), []int{4, 5}; !slices.Equal(got, want) {
			t.Errorf("queue files %v after dspoolout, want %v (the last 2 sequence numbers); output:\n%s", got, want, out)
		}
		if _, err := os.Stat(filepath.Join(q, OutLabel)); err != nil {
			t.Errorf("the active queue file: %v", err)
		}
	})

	t.Run("locked by the realtime dnewslink", func(t *testing.T) {
		requireProcessInspection(t, false)
		peer := newHoldPeer(t)
		s, q := d425Site(t, peer, opts, "")
		active := filepath.Join(q, OutLabel)
		if err := os.WriteFile(active, d425Entry(0), 0o644); err != nil {
			t.Fatal(err)
		}
		out := s.Run(t, "dspoolout")
		if !strings.Contains(out, d425RunRealtime) {
			t.Fatalf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
		}
		// The realtime dnewslink locks the active file before it connects.
		testkit.WaitFor(t, 15*time.Second, "the realtime dnewslink to connect", func() bool { return peer.Accepted() > 0 })
		rt := realtimeWorker(t, s)
		if rt == 0 {
			t.Fatal("no realtime dnewslink found")
		}

		f, err := os.OpenFile(active, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(d425Entry(1)); err != nil {
			t.Fatal(err)
		}
		f.Close()
		out = s.Run(t, "dspoolout")
		if got, want := d425Queue(t, q), []int{0, 1}; !slices.Equal(got, want) {
			t.Fatalf("queue files %v after the second dspoolout, want %v; output:\n%s", got, want, out)
		}

		// Four more rotations, as dspoolout would have left them.
		for i := 2; i <= 5; i++ {
			if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		d425Seq(t, q, 0, 6)
		out = s.Run(t, "dspoolout")
		if got, want := d425Queue(t, q), []int{1, 4, 5}; !slices.Equal(got, want) {
			t.Errorf("queue files %v with S00001 locked by the realtime dnewslink, want %v (S00000, S00002 and S00003 removed, the locked file kept); output:\n%s", got, want, out)
		}
		if beg := d425SeqStart(t, q); beg != 1 {
			t.Errorf("sequence start %d with S00001 locked, want 1", beg)
		}

		if err := syscall.Kill(rt, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		testkit.WaitFor(t, 10*time.Second, "the realtime dnewslink to end", func() bool {
			return !slices.Contains(sitePids(t, s, "dnewslink"), rt)
		})
		out = s.Run(t, "dspoolout")
		if got, want := d425Queue(t, q), []int{4, 5}; !slices.Equal(got, want) {
			t.Errorf("queue files %v once the realtime dnewslink is gone, want %v; output:\n%s", got, want, out)
		}
	})
}

// TestDspooloutNobatchMaxQueueZero (D-425): maxqueue 0 keeps every queue file, also on a
// realtime label with nobatch; only a label without a maxqueue (none in the label or in
// GLOBAL) gets the default of two. Five old queue files and an entry in the active file, one
// dspoolout run: all six must stay, and the realtime dnewslink is started. "maxqueue 0": in
// the label. "label 0 over GLOBAL 3": GLOBAL has maxqueue 3, the label maxqueue 0.
// "GLOBAL 0": GLOBAL has maxqueue 0, the label none. "dnntpspool.ctl 0": the legacy line
// "fake 127.0.0.1 0 realtime nobatch", read without a "bad keyword" message. Fails on
// 649c82e7 (all four: maxqueue 0 counted as unset, S00004 S00005 left; the legacy 0 was a bad
// keyword).
func TestDspooloutNobatchMaxQueueZero(t *testing.T) {
	const rtonly = "    realtime on\n    nobatch on\n"
	for _, c := range []struct {
		name, global, opts, legacy string
	}{
		{"maxqueue 0", "", rtonly + "    maxqueue 0\n", ""},
		{"label 0 over GLOBAL 3", "    maxqueue 3\n", rtonly + "    maxqueue 0\n", ""},
		{"GLOBAL 0", "    maxqueue 0\n", rtonly, ""},
		{"dnntpspool.ctl 0", "", "", "0 realtime nobatch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, q := d425SiteGlobal(t, peer, c.global, c.opts, c.legacy)
			d425Backlog(t, q, 5)
			out := s.Run(t, "dspoolout")
			if got, want := d425Queue(t, q), d425Span(0, 5); !slices.Equal(got, want) {
				t.Errorf("queue files %v after dspoolout, want %v (maxqueue 0 keeps them all); output:\n%s", got, want, out)
			}
			if !strings.Contains(out, d425RunRealtime) {
				t.Errorf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
			}
			if strings.Contains(out, "bad keyword") {
				t.Errorf("dspoolout reports a bad keyword; output:\n%s", out)
			}
		})
	}
}

// TestDspooloutNobatchMaxQueueControls: what D-425 does not change. Five old queue files and
// an entry in the active file, one dspoolout run. "maxqueue 3" (realtime, nobatch), and
// "GLOBAL maxqueue 3" (realtime, nobatch, none in the label): the set maxqueue wins, the last 3
// sequence numbers are left. "batch feed" (realtime, no nobatch, no maxqueue) and "nobatch without
// realtime" (no maxqueue): all six queue files stay, and no realtime dnewslink is started.
// Passes on 9545966c too.
func TestDspooloutNobatchMaxQueueControls(t *testing.T) {
	for _, c := range []struct {
		name   string
		global string
		opts   string
		want   []int
	}{
		{"maxqueue 3", "", "    realtime on\n    nobatch on\n    maxqueue 3\n", []int{3, 4, 5}},
		{"GLOBAL maxqueue 3", "    maxqueue 3\n", "    realtime on\n    nobatch on\n", []int{3, 4, 5}},
		{"batch feed", "", "    realtime on\n", d425Span(0, 5)},
		{"nobatch without realtime", "", "    nobatch on\n", d425Span(0, 5)},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, q := d425SiteGlobal(t, peer, c.global, c.opts, "")
			d425Backlog(t, q, 5)
			out := s.Run(t, "dspoolout")
			if got := d425Queue(t, q); !slices.Equal(got, c.want) {
				t.Errorf("queue files %v after dspoolout, want %v; output:\n%s", got, c.want, out)
			}
			if !strings.Contains(c.name, "maxqueue 3") && strings.Contains(out, d425RunRealtime) {
				t.Errorf("dspoolout started the realtime dnewslink with six queue files waiting; output:\n%s", out)
			}
		})
	}
}

// TestDspooloutNobatchUnsetOptions (D-425 r3): without a GLOBAL label, an option a label does
// not set stays unset (-1), and only realtime and nobatch that are set on make a realtime-only
// feed. The dnewsfeeds has no GLOBAL, only the label (hostname, port, alias, addgroup); five
// old queue files and an entry in the active file, one dspoolout run. "hostname only" (none
// of realtime, nobatch, maxqueue): all six queue files stay, as before D-425 (an unset
// maxqueue removes nothing), and no realtime dnewslink is started with six queue files
// waiting. "realtime and nobatch on" (control): the realtime-only default applies, S00004
// and S00005 are left and the realtime dnewslink is started. "hostname only" fails on
// 2c7cce0a, which took the unset values for realtime and nobatch: S00004 S00005 left and a
// realtime dnewslink started.
func TestDspooloutNobatchUnsetOptions(t *testing.T) {
	for _, c := range []struct {
		name     string
		opts     string
		want     []int
		realtime bool
	}{
		{"hostname only", "", d425Span(0, 5), false},
		{"realtime and nobatch on", "    realtime on\n    nobatch on\n", []int{4, 5}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			feeds := `label ` + OutLabel + `
    hostname 127.0.0.1
    port ` + strconv.Itoa(peer.Port()) + `
    alias e2e.fake
    addgroup *
` + c.opts + `end
`
			s, q := d425SiteFeeds(t, peer, feeds, "")
			d425Backlog(t, q, 5)
			out := s.Run(t, "dspoolout")
			if got := d425Queue(t, q); !slices.Equal(got, c.want) {
				t.Errorf("queue files %v after dspoolout, want %v; output:\n%s", got, c.want, out)
			}
			if got := strings.Contains(out, d425RunRealtime); got != c.realtime {
				t.Errorf("realtime dnewslink started: %v, want %v; output:\n%s", got, c.realtime, out)
			}
		})
	}
}

// TestDspooloutNobatchMaxQueueZeroSent (D-425 r3): with realtime, nobatch and maxqueue 0, the
// realtime dnewslink removes each queue file it has sent, also when older queue files that
// nothing sends are kept before it. Four queue files S00000 to S00003 are left from a
// downtime (the sequence file names them; their entries are never sent: nobatch, and maxqueue
// 0 keeps them). dspoolout has nothing to rotate and starts the realtime dnewslink, which
// sends an injected article to the peer. The next dspoolout rotates the active file, still
// read by that dnewslink, to S00004; once diablo has made the new active file with the next
// article and the peer has taken that article, S00004 must be gone (the dnewslink removes a
// rotated file it sent before it moves on to the new one). The same once more for S00005
// (dspoolout a second later). At the end S00000 to S00003 are left, and the peer took each of
// the three articles once. Fails on 2c7cce0a: the dnewslink looked for its file only at the
// first four sequence numbers (S00000 to S00003), so S00004 and S00005 stayed.
func TestDspooloutNobatchMaxQueueZeroSent(t *testing.T) {
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	feeds := d425Feeds(peer.Port(), "", "    realtime on\n    rtflush\n    nobatch on\n    maxqueue 0\n") + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
`
	s, q := d425SiteFeeds(t, peer, feeds, "")
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d425Seq(t, q, 0, 4)
	accepted := func(id string) {
		t.Helper()
		testkit.WaitFor(t, 20*time.Second, "the peer to accept "+id, func() bool { return slices.Contains(got.list(), id) })
	}

	out := s.Run(t, "dspoolout")
	if !strings.Contains(out, d425RunRealtime) {
		t.Fatalf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
	}
	sent := s.Inject(t, "e2e.test", 1)
	accepted(sent[0])

	for _, seq := range []int{4, 5} {
		if seq > 4 {
			time.Sleep(1100 * time.Millisecond) // dspoolout rotates again a second after the last rotation
		}
		out = s.Run(t, "dspoolout")
		name := filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, seq))
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("dspoolout did not rotate the active file to %s: %v; output:\n%s", filepath.Base(name), err, out)
		}
		id := s.Inject(t, "e2e.test", 1)[0]
		accepted(id) // sent from the new active file: the dnewslink is done with the rotated one
		sent = append(sent, id)
		if _, err := os.Stat(name); err == nil {
			t.Errorf("%s is still there after the realtime dnewslink sent it and moved on; queue files %v", filepath.Base(name), d425Queue(t, q))
		}
	}

	if left, want := d425Queue(t, q), d425Span(0, 3); !slices.Equal(left, want) {
		t.Errorf("queue files %v at the end, want %v (the unsent ones, kept by maxqueue 0)", left, want)
	}
	if !slices.Equal(got.list(), sent) {
		t.Errorf("peer accepted %q, want %q (each once)", got.list(), sent)
	}
}

// TestDspooloutNobatchMaxQueueZeroSlowSend (D-425 r5): a slow realtime dnewslink removes the
// rotated file it has sent also when later rotations have moved the end of the sequence on, so
// the file is more than 3 numbers below the end and more than 3 above the start. realtime,
// rtflush, nobatch and maxqueue 0; four unsent queue files S00000-S00003 from a downtime keep
// the sequence start at 0. dspoolout starts the realtime dnewslink; the peer holds its reply to
// the first article (the dnewslink waits, as with a slow peer or delayfeed). The next dspoolout
// rotates the active file, still read by that dnewslink, to S00004. Four later rotations are
// written as dspoolout leaves them (S00005-S00008, the sequence file at 0 9), and the new active
// file is there. Then the peer takes the article, and once the next injected article has reached
// it from the new active file (the dnewslink is done with S00004), S00004 must be gone and
// S00000-S00003 and S00005-S00008 left. Fails on eccefdc5: the dnewslink looked only at S00009
// down to S00006 and at S00000-S00003, so S00004 stayed.
func TestDspooloutNobatchMaxQueueZeroSlowSend(t *testing.T) {
	var (
		mu       sync.Mutex
		holdNext bool
		once     sync.Once
		held     = make(chan struct{}) // closed when the held article came in
		release  = make(chan struct{})
		got      = &collector{}
	)
	peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, wire []string) {
			mu.Lock()
			hold := holdNext
			holdNext = false
			mu.Unlock()
			if hold {
				close(held)
				<-release // no reply until the test lets it go
			}
			got.add(id, wire)
		},
	})})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	feeds := d425Feeds(peer.Port(), "", "    realtime on\n    rtflush\n    nobatch on\n    maxqueue 0\n") + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
`
	s, q := d425SiteFeeds(t, peer, feeds, "")
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d425Seq(t, q, 0, 4)

	out := s.Run(t, "dspoolout")
	if !strings.Contains(out, d425RunRealtime) {
		t.Fatalf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
	}
	mu.Lock()
	holdNext = true
	mu.Unlock()
	slow := s.Inject(t, "e2e.test", 1)[0]
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		t.Fatalf("the realtime dnewslink did not send %s within 20 s", slow)
	}

	out = s.Run(t, "dspoolout") // rotates the active file, read by the waiting dnewslink
	s4 := filepath.Join(q, OutLabel+".S00004")
	if _, err := os.Stat(s4); err != nil {
		t.Fatalf("dspoolout did not rotate the active file to S00004: %v; output:\n%s", err, out)
	}
	for i := 5; i <= 8; i++ { // four later rotations, as dspoolout leaves them
		if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d425Seq(t, q, 0, 9)
	if err := os.WriteFile(filepath.Join(q, OutLabel), nil, 0o644); err != nil { // the new active file
		t.Fatal(err)
	}

	once.Do(func() { close(release) })
	next := s.Inject(t, "e2e.test", 1)[0]
	testkit.WaitFor(t, 20*time.Second, "the peer to accept "+next, func() bool { return slices.Contains(got.list(), next) })
	if _, err := os.Stat(s4); err == nil {
		t.Errorf("S00004 is still there after the slow realtime dnewslink sent it and moved on; queue files %v", d425Queue(t, q))
	}
	if left, want := d425Queue(t, q), []int{0, 1, 2, 3, 5, 6, 7, 8}; !slices.Equal(left, want) {
		t.Errorf("queue files %v at the end, want %v", left, want)
	}
	if want := []string{slow, next}; !slices.Equal(got.list(), want) {
		t.Errorf("peer accepted %q, want %q (each once)", got.list(), want)
	}
}

// TestDspooloutNobatchQueueDirReadError (D-425 r6): when the realtime dnewslink cannot read the
// queue directory, it still removes the rotated file it has sent, through the sequence file
// (the end down to 3 below it, then the first four from the start). The setup of
// TestDspooloutNobatchMaxQueueZeroSent with one rotation: realtime, rtflush, nobatch, maxqueue 0,
// S00000-S00003 unsent from a downtime; the dnewslink sends an article, dspoolout rotates its
// file to S00004 (sequence file 0 5), and once the next article has reached the peer from the
// new active file, S00004 must be gone and S00000-S00003 left. The dirFailSource shim, preloaded
// into dspoolout and the dnewslink it starts, makes the first readdir() of dqueue fail with EIO
// ("readdir fails") or opendir() of dqueue fail ("opendir fails"); its mark file shows the fault
// was hit. "readdir fails" fails on 08783571, which took the error for the end of the directory
// and returned, so S00004 stayed; "opendir fails" passes there too (it went to the fallback).
// Skipped where LD_PRELOAD shims do not run.
func TestDspooloutNobatchQueueDirReadError(t *testing.T) {
	so := preloadShim(t, "dirfail", dirFailSource)
	for _, c := range []struct{ name, mode string }{
		{"readdir fails", "read"},
		{"opendir fails", "open"},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			feeds := d425Feeds(peer.Port(), "", "    realtime on\n    rtflush\n    nobatch on\n    maxqueue 0\n") + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
`
			s, q := d425SiteFeeds(t, peer, feeds, "")
			for i := 0; i < 4; i++ {
				if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			d425Seq(t, q, 0, 4)
			mark := filepath.Join(t.TempDir(), "dirfail")
			s.Env = dirFailEnv(s.Env, so, mark, c.mode, "dqueue")
			accepted := func(id string) {
				t.Helper()
				testkit.WaitFor(t, 20*time.Second, "the peer to accept "+id, func() bool { return slices.Contains(got.list(), id) })
			}

			out := s.Run(t, "dspoolout")
			if !strings.Contains(out, d425RunRealtime) {
				t.Fatalf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
			}
			first := s.Inject(t, "e2e.test", 1)[0]
			accepted(first)

			out = s.Run(t, "dspoolout") // rotates the active file, read by the dnewslink
			s4 := filepath.Join(q, OutLabel+".S00004")
			if _, err := os.Stat(s4); err != nil {
				t.Fatalf("dspoolout did not rotate the active file to S00004: %v; output:\n%s", err, out)
			}
			next := s.Inject(t, "e2e.test", 1)[0]
			accepted(next) // sent from the new active file: the dnewslink is done with S00004

			if b, err := os.ReadFile(mark); err != nil || !strings.Contains(string(b), "/dqueue") {
				t.Fatalf("the fault was never hit (%v): mark %q", err, b)
			}
			if _, err := os.Stat(s4); err == nil {
				t.Errorf("S00004 is still there after the realtime dnewslink sent it and moved on; queue files %v", d425Queue(t, q))
			}
			if left, want := d425Queue(t, q), d425Span(0, 3); !slices.Equal(left, want) {
				t.Errorf("queue files %v at the end, want %v", left, want)
			}
			if want := []string{first, next}; !slices.Equal(got.list(), want) {
				t.Errorf("peer accepted %q, want %q (each once)", got.list(), want)
			}
		})
	}
}

// TestDspooloutNobatchSlowWorkerKeepsActive (D-425 r7): while the realtime dnewslink of a
// realtime-only feed still sends the queue file rotated away from it (delayfeed, a slow peer),
// dspoolout must neither rotate the active file again nor start a second realtime dnewslink:
// the busy one goes on with the active file once it is done, and nothing else would send a
// file rotated from it. realtime, rtflush, nobatch, no maxqueue, and an old queue file S00000
// (sequence file 0 1; dspoolout starts no dnewslink for a label with nothing queued). dspoolout
// starts the realtime dnewslink; the peer holds its reply to the first article. The next
// dspoolout rotates the active file, read by the waiting dnewslink, to S00001. A second article
// goes to the new active file, and a third dspoolout runs a second later.
//   - "busy": the active file must still hold that article, with no S00002, no "run realtime"
//     and one dnewslink of the site. Then the peer lets the first article go; both articles
//     must reach it, each once, and only S00000 is left (the dnewslink removes S00001 once
//     sent).
//   - "worker gone" (control): the realtime dnewslink is killed before the third run, so no
//     one holds S00001; the third run must rotate the active file to S00002 and start a new
//     realtime dnewslink, as before.
//
// "busy" fails on 4e798e20: the third run renamed the active file to S00002 and started a
// second realtime dnewslink on the new one; the first, done with S00001, found the active
// file locked and exited, so nothing sent the second article. "worker gone" passes there too.
func TestDspooloutNobatchSlowWorkerKeepsActive(t *testing.T) {
	for _, gone := range []bool{false, true} {
		name := "busy"
		if gone {
			name = "worker gone"
		}
		t.Run(name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				holdNext bool
				once     sync.Once
				held     = make(chan struct{}) // closed when the held article came in
				release  = make(chan struct{})
				got      = &collector{}
			)
			peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
				OnArticle: func(id string, wire []string) {
					mu.Lock()
					hold := holdNext
					holdNext = false
					mu.Unlock()
					if hold {
						close(held)
						<-release // no reply until the test lets it go
					}
					got.add(id, wire)
				},
			})})
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			feeds := d425Feeds(peer.Port(), "", "    realtime on\n    rtflush\n    nobatch on\n") + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
`
			s, q := d425SiteFeeds(t, peer, feeds, "")
			active := filepath.Join(q, OutLabel)
			if err := os.WriteFile(filepath.Join(q, OutLabel+".S00000"), d425Entry(0), 0o644); err != nil {
				t.Fatal(err)
			}
			d425Seq(t, q, 0, 1)

			out := s.Run(t, "dspoolout")
			if !strings.Contains(out, d425RunRealtime) {
				t.Fatalf("dspoolout did not start the realtime dnewslink; output:\n%s", out)
			}
			mu.Lock()
			holdNext = true
			mu.Unlock()
			first := s.Inject(t, "e2e.test", 1)[0]
			select {
			case <-held:
			case <-time.After(20 * time.Second):
				t.Fatalf("the realtime dnewslink did not send %s within 20 s", first)
			}

			out = s.Run(t, "dspoolout") // rotates the active file, read by the waiting dnewslink
			if _, err := os.Stat(filepath.Join(q, OutLabel+".S00001")); err != nil {
				t.Fatalf("dspoolout did not rotate the active file to S00001: %v; output:\n%s", err, out)
			}
			second := s.Inject(t, "e2e.test", 1)[0]
			testkit.WaitFor(t, 20*time.Second, "the second article in the active file", func() bool {
				st, err := os.Stat(active)
				return err == nil && st.Size() > 0
			})

			if gone {
				for _, pid := range sitePids(t, s, "dnewslink") {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
				testkit.WaitFor(t, 20*time.Second, "the realtime dnewslink to be gone", func() bool {
					return len(sitePids(t, s, "dnewslink")) == 0
				})
			}
			time.Sleep(1100 * time.Millisecond) // a later dspoolout run, as from cron
			out = s.Run(t, "dspoolout")
			_, s2err := os.Stat(filepath.Join(q, OutLabel+".S00002"))
			if gone {
				if s2err != nil {
					t.Errorf("dspoolout did not rotate the active file to S00002 with no dnewslink on S00001: %v; output:\n%s", s2err, out)
				}
				if !strings.Contains(out, d425RunRealtime) {
					t.Errorf("dspoolout did not start a new realtime dnewslink; output:\n%s", out)
				}
				return
			}
			if strings.Contains(out, d425RunRealtime) {
				t.Errorf("dspoolout started another realtime dnewslink while the first still sends S00001; output:\n%s", out)
			}
			if s2err == nil {
				t.Errorf("dspoolout renamed the active file to S00002 while the realtime dnewslink still sends S00001; output:\n%s", out)
			}
			if st, err := os.Stat(active); err != nil {
				t.Errorf("the active file: %v", err)
			} else if st.Size() == 0 {
				t.Errorf("the active file is empty: the second article was moved out of it")
			}
			if pids := sitePids(t, s, "dnewslink"); len(pids) != 1 {
				t.Errorf("dnewslink processes of the site: %v, want one", pids)
			}

			once.Do(func() { close(release) })
			testkit.WaitFor(t, 20*time.Second, "the peer to accept "+second, func() bool { return slices.Contains(got.list(), second) })
			if want := []string{first, second}; !slices.Equal(got.list(), want) {
				t.Errorf("peer accepted %q, want %q (each once)", got.list(), want)
			}
			if left, want := d425Queue(t, q), []int{0}; !slices.Equal(left, want) {
				t.Errorf("queue files %v at the end, want %v (S00001 sent and removed)", left, want)
			}
		})
	}
}

// TestDspooloutNobatchKeepsLastSlots (D-425 r4): the default of a realtime label with nobatch
// and no maxqueue keeps the queue files with the last two sequence numbers (the last two
// rotations), also when the realtime dnewslink has sent and removed one of them; an older file
// that no dnewslink has locked is never sent on a nobatch feed and is removed. One dspoolout run
// with nothing to rotate (no active file); queue files and sequence file -> files left and the
// sequence start written afterwards:
//   - "only S00000 left": S00000, 0 3 (S00001 and S00002 sent and removed) -> none, start 3
//   - "gaps": S00000 S00002 S00004, 0 5 -> S00004 (the S00003 slot is empty), start 4
//   - "gap 100000, one old file": S00000, 0 100000 -> none, start 100000
//   - "gap 100000, two new files": S00000 S99998 S99999, 0 100000 -> S99998 S99999, start 99998
//
// The sequence start moves up to the first file kept, so the next run starts there and does
// not go over the gap again. The first three fail on 4a8b2722, which kept the newest two files
// that were there (S00000; S00002 and S00004; S00000 with the start left at 0); the last one
// passes there too. Since r7 each file removed must be logged in the general log ("label fake:
// removed queue file fake.S00000, ..."), and no file kept; all four fail on 4e798e20 there,
// which removed them without a log line.
func TestDspooloutNobatchKeepsLastSlots(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []int
		end   int
		want  []int
		start int
	}{
		{"only S00000 left", []int{0}, 3, nil, 3},
		{"gaps", []int{0, 2, 4}, 5, []int{4}, 4},
		{"gap 100000, one old file", []int{0}, 100000, nil, 100000},
		{"gap 100000, two new files", []int{0, 99998, 99999}, 100000, []int{99998, 99999}, 99998},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, q := d425Site(t, peer, "    realtime on\n    nobatch on\n", "")
			for _, i := range c.files {
				if err := os.WriteFile(filepath.Join(q, fmt.Sprintf("%s.S%05d", OutLabel, i)), d425Entry(i), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			d425Seq(t, q, 0, c.end)
			out := s.Run(t, "dspoolout")
			if got := d425Queue(t, q); !slices.Equal(got, c.want) {
				t.Errorf("queue files %v after dspoolout, want %v (the last two sequence numbers); output:\n%s", got, c.want, out)
			}
			if beg := d425SeqStart(t, q); beg != c.start {
				t.Errorf("sequence start %d after dspoolout, want %d", beg, c.start)
			}
			g := generalLog(s)
			for _, i := range c.files {
				line := fmt.Sprintf("label %s: removed queue file %s.S%05d, ", OutLabel, OutLabel, i)
				if logged, kept := strings.Contains(g, line), slices.Contains(c.want, i); logged == kept {
					t.Errorf("S%05d kept %v, removal logged %v; general log:\n%s", i, kept, logged, g)
				}
			}
		})
	}
}
