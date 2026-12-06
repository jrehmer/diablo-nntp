package e2e

// D-425: a realtime label with nobatch (a realtime-only feed) runs no batch dnewslink, so only
// the realtime dnewslink sends. dspoolout started it only while two or fewer queue files were
// waiting, and kept every queue file when no maxqueue was set: once three or more had piled
// up (the peer down for a few dspoolout runs, or files dnewslink keeps since #570), the
// realtime dnewslink was never started again and the feed stopped for good. Now dspoolout
// starts it whatever the number of queue files, and without a maxqueue (none in the label or
// GLOBAL) keeps only the newest two queue files (never one a dnewslink has locked); a maxqueue
// that is set wins, and maxqueue 0 keeps every queue file.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	o := SiteOptions{Newsfeeds: d425Feeds(peer.Port(), global, opts), Setup: linkBin}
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
// one connection to the peer. "no maxqueue": the queue is trimmed to the newest two (S00004
// S00005). "maxqueue 10": the set maxqueue wins, all six stay, and the realtime dnewslink must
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
// keeps only the newest two queue files, oldest removed first, and never one a dnewslink has
// locked.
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
			t.Errorf("queue files %v after dspoolout, want %v (the newest two); output:\n%s", got, want, out)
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
// "GLOBAL maxqueue 3" (realtime, nobatch, none in the label): the set maxqueue wins, the newest
// three are left. "batch feed" (realtime, no nobatch, no maxqueue) and "nobatch without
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
