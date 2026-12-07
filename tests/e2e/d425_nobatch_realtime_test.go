package e2e

// D-425: a realtime label with nobatch (a realtime-only feed) runs no batch dnewslink, so only
// the realtime dnewslink sends. dspoolout started it only while two or fewer queue files were
// waiting: once three or more had piled up (the peer down for a few dspoolout runs, or files
// dnewslink keeps since #570), the realtime dnewslink was never started again and the feed
// stopped for good. Now dspoolout starts it whatever the number of queue files. Queue files
// that no dnewslink sends are kept unless a maxqueue is set, as before (an automatic limit in
// rounds 3 to 7 of #576 was dropped: each review found a timing path where it removed a file
// with articles not sent). Only realtime and nobatch that are set on count (without GLOBAL an
// unset option stays -1). The realtime dnewslink looks for the rotated file it sent wherever it
// is in the sequence, so it is removed also behind kept older files. While the realtime
// dnewslink still sends the file rotated last, dspoolout leaves the active file alone and starts
// no second one.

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

// TestDspooloutNobatchRealtimeRestart (D-425 fix a): a realtime label with nobatch, five old
// queue files and an entry in the active file. dspoolout rotates the active file (six queue
// files) and must start the realtime dnewslink ("run realtime", and it connects to the peer,
// the only dnewslink of a nobatch label), and no batch dnewslink: no "run fake.S..." line and
// one connection to the peer. All six queue files stay, "no maxqueue" and "maxqueue 10" alike.
// The same in the legacy dnntpspool.ctl format, without and with maxfileq 10. Fails on 9545966c
// (all four): no realtime dnewslink once more than two queue files were waiting.
func TestDspooloutNobatchRealtimeRestart(t *testing.T) {
	for _, c := range []struct {
		name   string
		opts   string
		legacy string
		want   []int
	}{
		{"no maxqueue", "    realtime on\n    nobatch on\n", "", d425Span(0, 5)},
		{"maxqueue 10", "    realtime on\n    nobatch on\n    maxqueue 10\n", "", d425Span(0, 5)},
		{"dnntpspool.ctl", "", "realtime nobatch", d425Span(0, 5)},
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

// TestDspooloutNobatchKeepsAllFiles (D-425 r8): a realtime label with nobatch keeps every
// queue file unless a positive maxqueue is set, and dspoolout still starts its realtime dnewslink with
// all of them waiting. Five old queue files and an entry in the active file, one dspoolout run:
// all six must stay (S00000 to S00005), and the realtime dnewslink is started. "no maxqueue":
// none in the label or GLOBAL. "dnntpspool.ctl": the legacy line "fake 127.0.0.1 realtime
// nobatch", without a maxqueue field. "maxqueue 0": in the label. "label 0 over GLOBAL 3":
// GLOBAL has maxqueue 3, the label maxqueue 0, which wins as on main. "GLOBAL 0": GLOBAL has
// maxqueue 0, the label none. "no maxqueue" and "dnntpspool.ctl" fail on f1f514b5, whose
// automatic limit kept only S00004 and S00005.
func TestDspooloutNobatchKeepsAllFiles(t *testing.T) {
	const rtonly = "    realtime on\n    nobatch on\n"
	for _, c := range []struct {
		name, global, opts, legacy string
	}{
		{"no maxqueue", "", rtonly, ""},
		{"dnntpspool.ctl", "", "", "realtime nobatch"},
		{"maxqueue 0", "", rtonly + "    maxqueue 0\n", ""},
		{"label 0 over GLOBAL 3", "    maxqueue 3\n", rtonly + "    maxqueue 0\n", ""},
		{"GLOBAL 0", "    maxqueue 0\n", rtonly, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer := newHoldPeer(t)
			s, q := d425SiteGlobal(t, peer, c.global, c.opts, c.legacy)
			d425Backlog(t, q, 5)
			out := s.Run(t, "dspoolout")
			if got, want := d425Queue(t, q), d425Span(0, 5); !slices.Equal(got, want) {
				t.Errorf("queue files %v after dspoolout, want %v (all kept); output:\n%s", got, want, out)
			}
			if !strings.Contains(out, d425RunRealtime) {
				t.Errorf("dspoolout did not start the realtime dnewslink with six queue files waiting; output:\n%s", out)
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
// of realtime, nobatch, maxqueue): all six queue files stay, and no realtime dnewslink is
// started with six queue files waiting. "realtime and nobatch on" (control): all six stay too,
// and the realtime dnewslink is started. "hostname only" fails on 2c7cce0a, which took the unset values for realtime and
// nobatch and started a realtime dnewslink.
func TestDspooloutNobatchUnsetOptions(t *testing.T) {
	for _, c := range []struct {
		name     string
		opts     string
		want     []int
		realtime bool
	}{
		{"hostname only", "", d425Span(0, 5), false},
		{"realtime and nobatch on", "    realtime on\n    nobatch on\n", d425Span(0, 5), true},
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
//   - "quiet": no second article arrives before the next dspoolout. The held worker must
//     get an empty active file and retire S00001 without waiting for more articles.
//   - "worker gone" (control): the realtime dnewslink is killed before the third run, so no
//     one holds S00001; the third run must rotate the active file to S00002 and start a new
//     realtime dnewslink, as before.
//
// "busy" fails on 4e798e20: the third run renamed the active file to S00002 and started a
// second realtime dnewslink on the new one; the first, done with S00001, found the active
// file locked and exited, so nothing sent the second article. "worker gone" passes there too.
func TestDspooloutNobatchSlowWorkerKeepsActive(t *testing.T) {
	for _, name := range []string{"busy", "worker gone", "quiet"} {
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
			if name == "quiet" {
				// No later article recreates the active path during this run.
				if _, err := os.Stat(active); !os.IsNotExist(err) {
					t.Fatalf("active file after the first rotation: want ENOENT, got %v", err)
				}
				worker := sitePids(t, s, "dnewslink")
				if len(worker) != 1 {
					t.Fatalf("dnewslink processes while the peer holds its reply: %v, want one", worker)
				}
				out = s.Run(t, "dspoolout")
				if strings.Contains(out, d425RunRealtime) || strings.Contains(out, d425RunBatch) {
					t.Fatalf("dspoolout started another dnewslink:\n%s", out)
				}
				if pids := sitePids(t, s, "dnewslink"); !slices.Equal(pids, worker) {
					t.Fatalf("dnewslink processes after dspoolout: %v, want %v", pids, worker)
				}
				if left := d425Queue(t, q); !slices.Equal(left, []int{0, 1}) {
					t.Fatalf("queue files while the reply is held: %v, want S00000 and S00001", left)
				}
				if st, err := os.Stat(active); err != nil {
					t.Fatalf("missing replacement active file while the feed is quiet: %v", err)
				} else if !st.Mode().IsRegular() || st.Size() != 0 {
					t.Fatalf("replacement active file: mode %v, size %d, want an empty regular file", st.Mode(), st.Size())
				}

				once.Do(func() { close(release) })
				testkit.WaitFor(t, 20*time.Second, "S00001 removed before another article arrives", func() bool {
					_, err := os.Stat(filepath.Join(q, OutLabel+".S00001"))
					return os.IsNotExist(err)
				})
				if left := d425Queue(t, q); !slices.Equal(left, []int{0}) {
					t.Fatalf("queue files after the reply: %v, want only S00000", left)
				}
				later := s.Inject(t, "e2e.test", 1)[0]
				testkit.WaitFor(t, 20*time.Second, "the peer to accept "+later, func() bool { return slices.Contains(got.list(), later) })
				if ids := got.list(); !slices.Equal(ids, []string{first, later}) {
					t.Errorf("peer accepted %q, want %q then %q exactly once", ids, first, later)
				}
				if pids := sitePids(t, s, "dnewslink"); !slices.Equal(pids, worker) {
					t.Errorf("dnewslink processes after sending the later article: %v, want %v", pids, worker)
				}
				return
			}
			second := s.Inject(t, "e2e.test", 1)[0]
			testkit.WaitFor(t, 20*time.Second, "the second article in the active file", func() bool {
				st, err := os.Stat(active)
				return err == nil && st.Size() > 0
			})

			if name == "worker gone" {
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
			if name == "worker gone" {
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

// A quiet realtime-only feed gets its replacement active file only after dicmd
// flush succeeds. Hold the same write lock a realtime dnewslink holds on its
// rotated file, with no articles arriving to create the active file.
func TestDspooloutNobatchFlushBeforeCreate(t *testing.T) {
	for _, cfg := range []struct{ name, legacy string }{
		{"dnewsfeeds", ""},
		{"dnntpspool.ctl", "realtime nobatch"},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			peer, _ := newPeer(t, &fakeserver.PeerOptions{})
			s, q := d425Site(t, peer, "    realtime on\n    nobatch on\n", cfg.legacy)
			numbered := OutLabel + ".S00000"
			path := filepath.Join(q, numbered)
			if err := os.WriteFile(path, d425Entry(0), 0o644); err != nil {
				t.Fatal(err)
			}
			d425Seq(t, q, 0, 1)
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
			if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
				t.Fatalf("lock %s: %v", numbered, err)
			}

			active := filepath.Join(q, OutLabel)
			checkHold := func(out string) {
				t.Helper()
				if !strings.Contains(out, "dspoolout: wait "+OutLabel+" ("+numbered+" locked)") {
					t.Fatalf("dspoolout did not wait on %s:\n%s", numbered, out)
				}
				if strings.Contains(out, d425RunRealtime) || strings.Contains(out, d425RunBatch) {
					t.Fatalf("dspoolout started a dnewslink while %s was locked:\n%s", numbered, out)
				}
				if left := d425Queue(t, q); !slices.Equal(left, []int{0}) {
					t.Fatalf("queue files while %s was locked: %v, want only S00000", numbered, left)
				}
			}

			// Hide the site's link to dbin for one run so the flush command fails.
			// Site.Run still invokes dspoolout from the real build directory.
			dbin := filepath.Join(s.Dir, "dbin")
			hidden := dbin + ".hidden"
			if err := os.Rename(dbin, hidden); err != nil {
				t.Fatal(err)
			}
			out := s.Run(t, "dspoolout", "-v")
			if err := os.Rename(hidden, dbin); err != nil {
				t.Fatal(err)
			}
			checkHold(out)
			if !strings.Contains(out, "dicmd flush failed") {
				t.Fatalf("expected dicmd flush to fail:\n%s", out)
			}
			if _, err := os.Stat(active); !os.IsNotExist(err) {
				t.Fatalf("active file after failed flush: want ENOENT, got %v", err)
			}

			out = s.Run(t, "dspoolout", "-v")
			checkHold(out)
			if !strings.Contains(out, "211 Flushing feeds") || strings.Contains(out, "dicmd flush failed") {
				t.Fatalf("expected dicmd flush to succeed:\n%s", out)
			}
			st, err := os.Stat(active)
			if err != nil {
				t.Fatalf("replacement active file after successful flush: %v", err)
			}
			if !st.Mode().IsRegular() || st.Size() != 0 {
				t.Fatalf("replacement active file: mode %v, size %d, want an empty regular file", st.Mode(), st.Size())
			}
		})
	}
}

// An open error other than ENOENT leaves the active queue and its entries for the next run.
func TestDspooloutNobatchQueueLockOpenError(t *testing.T) {
	so := preloadShim(t, "queueopenfail", d425QueueOpenFail)
	peer, _ := newPeer(t, &fakeserver.PeerOptions{})
	s, q := d425Site(t, peer, "    realtime on\n    nobatch on\n", "")
	d425Backlog(t, q, 1)
	active := filepath.Join(q, OutLabel)
	before, err := os.Stat(active)
	if err != nil {
		t.Fatal(err)
	}
	numbered := OutLabel + ".S00000"
	s.Env = append(s.Env, lockFaultEnv(so), "QUEUE_OPEN_FAIL="+numbered)
	out := s.Run(t, "dspoolout")
	if log := generalLog(s); !strings.Contains(log, "cannot open queue file "+numbered+" to test its lock:") {
		t.Errorf("missing open-error diagnostic for %s in general log:\n%s", numbered, log)
	}
	if strings.Contains(out, d425RunRealtime) || strings.Contains(out, d425RunBatch) {
		t.Errorf("dspoolout started a dnewslink after the lock check failed:\n%s", out)
	}
	if pids := sitePids(t, s, "dnewslink"); len(pids) != 0 {
		t.Errorf("dnewslink processes after failed lock check: %v, want none", pids)
	}
	if after, err := os.Stat(active); err != nil || !os.SameFile(before, after) {
		t.Errorf("active file changed after the failed lock check: %v", err)
	}
	if b, err := os.ReadFile(active); err != nil || string(b) != string(d425Entry(1)) {
		t.Errorf("active file after failed lock check: %q, %v", b, err)
	}
	if left := d425Queue(t, q); !slices.Equal(left, []int{0}) {
		t.Errorf("queue files after failed lock check: %v, want only S00000", left)
	}
}

// dspoolout works in dqueue and passes the label-relative queue pathname to open().
const d425QueueOpenFail = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>

static int
queue_open(const char *name, const char *path, int flags, va_list ap)
{
    const char *target = getenv("QUEUE_OPEN_FAIL");
    int (*real)(const char *, int, ...);
    mode_t mode = 0;

    if (target && strcmp(path, target) == 0 && (flags & O_ACCMODE) == O_RDWR) {
	errno = EIO;
	return -1;
    }
    if (flags & O_CREAT)
	mode = (mode_t)va_arg(ap, int);
    real = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, name);
    return real(path, flags, mode);
}

int
open(const char *path, int flags, ...)
{
    va_list ap;
    int fd;

    va_start(ap, flags);
    fd = queue_open("open", path, flags, ap);
    va_end(ap);
    return fd;
}

#ifdef __GLIBC__	/* glibc with _FILE_OFFSET_BITS=64 */
int
open64(const char *path, int flags, ...)
{
    va_list ap;
    int fd;

    va_start(ap, flags);
    fd = queue_open("open64", path, flags, ap);
    va_end(ap);
    return fd;
}
#endif
`
