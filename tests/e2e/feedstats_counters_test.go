package e2e

// The counters of the feedstats file (feederrtstats label|host) have 32 bits and go on counting
// until "dfeedinfo -z" (D-457).  They were signed: "dfeedinfo -I" and part of "-S" showed them as
// negative numbers past 2147483647, and the TOTAL line was added up in 32 bits.  They are unsigned
// now, in the same places of the file, and the TOTAL line is added up in 64 bits.

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// Where struct FeedStats (lib/defs.h) has its counters, with a 64-bit time_t and double at a
// multiple of 8: the same as in 7.0.2-REL, whose files must stay readable.
const (
	fsRecord   = 680 // sizeof(FeedStats)
	fsRecStats = 264 // TimeStart, ConnectCnt, Stats[40], three sums of bytes
	fsSlots    = fsRecStats + 12
	fsSpool    = 464 // TimeStart, ConnectCnt, Arts[20], one sum of bytes
	fsSent     = 568 // TimeStart, DeltaStart, 7 counters, 2 sums of bytes, and both again
)

// fsCheckLayout skips the test where the structure has another layout (32-bit systems).
func fsCheckLayout(t *testing.T, rec int) {
	t.Helper()
	if strconv.IntSize != 64 {
		t.Skip("the offsets in the feedstats file are those of a 64-bit system")
	}
	if rec != fsRecord {
		t.Fatalf("a record of the feedstats file has %d octets, want %d: the layout has changed", rec, fsRecord)
	}
}

// fsSetCounters gives every counter of the record the value v and every sum of bytes the value b,
// and a start time to all three parts.
func fsSetCounters(rec []byte, v uint32, b float64) {
	ne := binary.NativeEndian
	counters := func(off, n int) {
		for i := 0; i < n; i++ {
			ne.PutUint32(rec[off+4*i:], v)
		}
	}
	sums := func(offs ...int) {
		for _, off := range offs {
			ne.PutUint64(rec[off:], math.Float64bits(b))
		}
	}
	start := ne.Uint64(rec[fsRecStats:])
	ne.PutUint64(rec[fsSpool:], start)
	ne.PutUint64(rec[fsSent:], start)
	counters(fsRecStats+8, 1+40)
	sums(440, 448, 456)
	counters(fsSpool+8, 1+20)
	sums(560)
	counters(fsSent+16, 7)
	sums(616, 624)
	counters(632, 7)
	sums(664, 672)
}

// fsLine returns the fields of the line of label in the output of dfeedinfo.
func fsLine(t *testing.T, out, label string) map[string]string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || f[1] != label {
			continue
		}
		m := make(map[string]string)
		for _, kv := range f[2:] {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m
	}
	t.Fatalf("no line for %s:\n%s", label, out)
	return nil
}

// TestFeedStatsCountersShown: dfeedinfo shows counters from 2^31 to 2^32 - 1 as they are, in each
// of its lists, raw and formatted, from the stats file and from a snapshot of it; the TOTAL line
// has the sum of both labels, also past 2^32.
func TestFeedStatsCountersShown(t *testing.T) {
	s, path, stats, rec := feedStatsTwo(t)
	fsCheckLayout(t, rec)
	const sum = 5e12 // bytes: a double, so past 32 bits before as well
	for _, c := range []struct{ peer, zpeer uint32 }{
		{math.MaxInt32, 1},
		{math.MaxInt32, math.MaxInt32},
		{1 << 31, 1 << 31},
		{math.MaxUint32, math.MaxUint32},
	} {
		t.Run(fmt.Sprintf("%d+%d", c.peer, c.zpeer), func(t *testing.T) {
			fsSetCounters(stats[rec:2*rec], c.peer, sum)
			fsSetCounters(stats[2*rec:], c.zpeer, sum)
			if err := os.WriteFile(path, stats, 0o644); err != nil {
				t.Fatal(err)
			}
			s.Run(t, "dfeedinfo", "-f", path, "-Psnap")
			check := func(args []string, label string, want uint64, bytes string) {
				t.Helper()
				line := fsLine(t, s.Run(t, "dfeedinfo", args...), label)
				n := 0
				for k, v := range line {
					switch {
					case k == "secs":
					case strings.HasSuffix(k, "bytes") && k != "nobytes":
						if bytes != "" && v != bytes {
							t.Errorf("dfeedinfo %v, %s: %s=%s, want %s", args[2:], label, k, v, bytes)
						}
					default:
						n++
						if v != strconv.FormatUint(want, 10) {
							t.Errorf("dfeedinfo %v, %s: %s=%s, want %d", args[2:], label, k, v, want)
						}
					}
				}
				if n < 5 {
					t.Errorf("dfeedinfo %v, %s: only %d counters", args[2:], label, n)
				}
			}
			total := uint64(c.peer) + uint64(c.zpeer)
			for _, file := range []string{path, path + ".snap"} {
				for _, list := range []string{"-i", "-I", "-o", "-s", "-S"} {
					for _, raw := range []bool{true, false} {
						args, one, two := []string{"-f", file, list}, "", ""
						if raw {
							args, one, two = append(args, "-r"), "5000000000000", "10000000000000"
						}
						check(args, "peer", uint64(c.peer), one)
						check(args, "zpeer", uint64(c.zpeer), one)
						check(args, "TOTAL", total, two)
						check(append(args, "-t"), "TOTAL", total, two)
						check(append(args, "peer"), "TOTAL", uint64(c.peer), one)
					}
				}
			}
		})
	}
	s.Run(t, "dfeedinfo", "-f", path, "-z", "-a")
	for _, list := range []string{"-i", "-o", "-s"} {
		if l := fsLine(t, s.Run(t, "dfeedinfo", "-f", path, list, "-r"), "TOTAL"); l["con"] != "0" {
			t.Errorf("dfeedinfo %s after -z: con=%s, want 0", list, l["con"])
		}
	}
}

// fsPreset gives all counters of the label in the site's own stats file the value v.  No session or
// dnewslink may run.
func fsPreset(t *testing.T, s *Site, label string, v uint32) {
	t.Helper()
	path := filepath.Join(s.Dir, "feedstats")
	b := []byte(s.ReadFile(t, "feedstats"))
	for off := fsRecord; off+fsRecord <= len(b); off += fsRecord {
		rec := b[off : off+fsRecord]
		if !strings.HasPrefix(string(rec[4:259]), label+"\x00") {
			continue
		}
		start := binary.NativeEndian.Uint64(rec[fsRecStats:])
		if start == 0 { // only dnewslink has used it
			copy(rec[fsRecStats:], rec[fsSent:fsSent+8])
		}
		fsSetCounters(rec, v, 0)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteAt(rec, int64(off)); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("no record for %s in the feedstats file", label)
}

// TestFeedStatsCountersCounted: diablo and dnewslink count on from 2147483647 to 2147483648, and
// from 4294967295 to 0.  Slot 0 of the incoming counters (STATS_OTHER) stays 0: it was counted
// for each article, and nothing shows it.
func TestFeedStatsCountersCounted(t *testing.T) {
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"feederrtstats": "label"}})
	send := func(n int) {
		t.Helper()
		p := s.Peer(t)
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "ihave", "body")))
		p.ExpectStatus(235, "IHAVE "+id)
		id = msgID(t)
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "takethis", "body")))
		p.ExpectStatus(239, "TAKETHIS "+id)
		p.ExpectCmd(430, "STAT %s", msgID(t))
		p.ExpectCmd(205, "QUIT")
		s.waitQueue(t, OutLabel, 2)
		s.dnewslink(t, peer, OutLabel)
		if l := len(got.list()); l != n {
			t.Fatalf("the peer has %d articles, want %d", l, n)
		}
	}
	// both records are there after this
	send(2)
	b := []byte(s.ReadFile(t, "feedstats"))
	fsCheckLayout(t, len(b)/3)
	for off := fsRecord; off < len(b); off += fsRecord {
		if n := binary.NativeEndian.Uint32(b[off+fsSlots:]); n != 0 {
			t.Errorf("slot 0 of record %d has the count %d, want 0", off/fsRecord, n)
		}
	}

	for i, c := range []struct {
		from           uint32
		one, two, same string
	}{
		{math.MaxInt32, "2147483648", "2147483649", "2147483647"},
		{math.MaxUint32, "0", "1", "4294967295"},
	} {
		t.Run(strconv.FormatUint(uint64(c.from), 10), func(t *testing.T) {
			fsPreset(t, s, "peer", c.from)
			fsPreset(t, s, OutLabel, c.from)
			send(2 * (i + 2))
			for _, l := range []struct {
				list, label string
				want        map[string]string
			}{
				{"-i", "peer", map[string]string{"con": c.one, "off": c.one, "rec": c.two, "acc": c.two, "ref": c.same}},
				{"-I", "peer", map[string]string{"ihave": c.one, "takethis": c.one, "chk": c.same, "rec": c.two, "acc": c.two, "rej": c.same}},
				{"-S", "peer", map[string]string{"con": c.one, "statmiss": c.one, "staterr": c.same}},
				{"-o", OutLabel, map[string]string{"con": c.one, "off": c.two, "acc": c.two, "rej": c.same}},
			} {
				line := fsLine(t, s.Run(t, "dfeedinfo", l.list, "-r"), l.label)
				for k, want := range l.want {
					if line[k] != want {
						t.Errorf("dfeedinfo %s, %s: %s=%s, want %s", l.list, l.label, k, line[k], want)
					}
				}
			}
		})
	}
}
