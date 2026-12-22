package e2e

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func overviewGapSite(t *testing.T, expire string) (*Site, string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool: spool,
		Config: map[string]string{
			"readerxrefslavehost": PathHost,
			"readergrouphash":     "hierarchy",
		},
		Files: map[string]string{"dexpire.ctl": expire + "\n"},
	})
	return s, filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "o.0.e2e.test")
}

func feedOverviewGap(t *testing.T, s *Site, numbers ...int) string {
	t.Helper()
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	last := ""
	for _, number := range numbers {
		last = msgID(t)
		expiryIhave(t, p, last, expiryXref(last, "e2e.test", number))
	}
	p.ExpectCmd(205, "QUIT")
	return last
}

func TestOverviewExpiryPassesOldNumberGap(t *testing.T) {
	for _, opt := range [][]string{{"-y", "-NB"}, {"-a", "-R"}} {
		t.Run(strings.Join(opt, " "), func(t *testing.T) {
			s, index := overviewGapSite(t, "*:x30:a2048:i2048:j2048")
			feedOverviewGap(t, s, 1)
			feedOverviewGap(t, s, expiryRange(3, 601)...)
			s.Proc.Stop()
			older := append([]int{1}, expiryRange(3, 600)...)
			hfxAge(t, index, older, time.Now().Add(-40*24*time.Hour))

			for run := 0; run < 2; run++ {
				out := s.Run(t, "dexpireover", opt...)
				if rec := expiryRecord(t, s, "e2e.test"); !strings.Contains(rec, "NB=0000000601") {
					t.Fatalf("old gap held NB on run %d: %s\n%s", run+1, rec, out)
				}
			}
		})
	}
}

func TestOverviewExpiryIgnoresMarkerFromPreviousRing(t *testing.T) {
	s, index := overviewGapSite(t, "*:x30:a512:i512:j512")
	feedOverviewGap(t, s, 1)
	s.Proc.Stop()
	hfxAge(t, index, []int{1}, time.Now().Add(-40*24*time.Hour))
	s.Run(t, "dexpireover", "-y")
	restartReader(t, s)
	higher := feedOverviewGap(t, s, 514)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=513")

	out := s.Run(t, "dexpireover", "-y", "-NB")
	if rec := expiryRecord(t, s, "e2e.test"); !strings.Contains(rec, "NB=0000000513") {
		t.Fatalf("previous ring's marker skipped a recent gap: %s\n%s", rec, out)
	}
	late := feedOverviewGap(t, s, 513)
	_, rows := expiryOver(t, s, "e2e.test", 513, 514)
	if rows[513] != late || rows[514] != higher {
		t.Fatalf("missing late or higher article: %v", rows)
	}
}

// Expiry by days is shorter than the wait for the missing number. The
// only higher article is physically expired, then rewritten, before it
// has been there for a day. Later expiry still knows when it was received.
func TestOverviewExpiryGapProofSurvivesShortRetention(t *testing.T) {
	so := preloadShim(t, "timeshift", withMark(timeShiftSource))
	s, index := overviewGapSite(t, "*:x0.25:a512:i512:j512")
	feedOverviewGap(t, s, 1, 3)
	s.Proc.Stop()
	hfxAge(t, index, []int{1, 3}, time.Now().Add(-8*time.Hour))
	s.Run(t, "dexpireover", "-a", "-R")
	if rec := expiryRecord(t, s, "e2e.test"); !strings.Contains(rec, "NB=0000000002") {
		t.Fatalf("before the day: %s", rec)
	}
	if data := filepath.Join(filepath.Dir(index), "d.0.e2e.test"); hfxExists(data) {
		t.Fatalf("rewrite left the original data file: %s", data)
	}

	dir := t.TempDir()
	shift, mark := filepath.Join(dir, "shift"), filepath.Join(dir, "mark")
	if err := os.WriteFile(shift, []byte("64800\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runWith(t, s, "", []string{lockFaultEnv(so),
		"TIMESHIFT_FILE=" + shift, "SHIM_MARK=" + mark}, "dexpireover", "-a", "-R")
	if err != nil || !strings.Contains(strings.Join(shimMarks(mark), "\n"), "time shifted by 64800") {
		t.Fatalf("expiry with the shifted clock: %v\n%s", err, out)
	}
	if rec := expiryRecord(t, s, "e2e.test"); !strings.Contains(rec, "NB=0000000004") {
		t.Fatalf("the rewritten expired receipt did not release the gap: %s\n%s", rec, out)
	}
}

// Simulate a daily expiry on a busy slave. Number 1050 never arrives.
// Age one more day's receipts on each pass, keeping five days live.
func TestOverviewExpiryBoundsMissingNumber(t *testing.T) {
	s, index := overviewGapSite(t, "*:x5:e64:a2048")
	const perDay, days, keep, missing = 200, 40, 5, 1050
	const last = days * perDay
	const first = last - keep*perDay + 1
	var live []string
	for day := 1; day <= days; day++ {
		p := s.dialFrom(t, PeerIP)
		for no := (day-1)*perDay + 1; no <= day*perDay; no++ {
			if no == missing {
				continue
			}
			id := msgID(t)
			expiryIhave(t, p, id, expiryXref(id, "e2e.test", no))
			if no >= first {
				live = append(live, id)
			}
		}
		p.ExpectCmd(205, "QUIT")
		p.Close()
		s.Proc.Stop()
		if end := (day - keep) * perDay; end > 0 {
			var old []int
			for n := end - perDay + 1; n <= end; n++ {
				if n != missing {
					old = append(old, n)
				}
			}
			hfxAge(t, index, old, time.Now().Add(-6*24*time.Hour))
		}
		s.Run(t, "dexpireover", "-a")
		restartReader(t, s)
	}
	b, err := os.ReadFile(index)
	if err != nil || len(b) < 16 {
		t.Fatalf("read index: %v (%d bytes)", err, len(b))
	}
	slots := (len(b) - int(binary.NativeEndian.Uint32(b[8:]))) / 32
	files, err := filepath.Glob(filepath.Join(filepath.Dir(index), "d.*.e2e.test"))
	if err != nil {
		t.Fatal(err)
	}
	line, rows := expiryOver(t, s, "e2e.test", first, last)
	t.Logf("day %d: %s, %d slots, %d data files", days, line, slots, len(files))
	if !strings.HasPrefix(line, "211 1000 7001 8000 ") || slots < len(live) || slots > 4096 || len(files) != last/64-first/64+1 {
		t.Errorf("expected only the last five days and their 17 data files")
	}
	if miss, n := expiryMissing(rows, first, live); n != 0 {
		t.Errorf("%d live articles lost: %s", n, miss)
	}
}
