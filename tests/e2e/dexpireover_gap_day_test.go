package e2e

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func TestOverviewExpiryProvesWrappedReceipt(t *testing.T) {
	const first int64 = 1<<31 + 1
	const last = first + 1

	for _, tc := range []struct {
		name   string
		old    int64
		wantNB int64
	}{
		{"exact receipt", first, last},
		{"old receipt in the same slot", 1, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, index := overviewGapSite(t, "*:x30:a512:i512:j512")
			oldID, liveID := msgID(t), msgID(t)
			feedRaw(t, s, []string{oldID, liveID}, [][]string{
				xrefOverviewArticle(oldID, tc.old),
				xrefOverviewArticle(liveID, last),
			}, false)
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", fmt.Sprintf("=%d", first))
			checkOverviewGapRange(t, s, first, last, "")
			checkOverviewGapArticle(t, s, last, liveID)
			if tc.old == first {
				checkOverviewGapArticle(t, s, first, oldID)
			}
			s.Proc.Stop()

			// Both old numbers have stored number 1 and use physical slot 1.
			// Change the receipt time only, leaving the actual Xref in the data file.
			ageOverviewGapSlots(t, index, []int{1}, 40*24*time.Hour, false)

			out := s.Run(t, "dexpireover", "-y", "-NB", "-v")
			checkOverviewGapRange(t, s, tc.wantNB, last, out)
			restartReader(t, s)
			checkOverviewGapArticle(t, s, last, liveID)
			if tc.old != first {
				late := msgID(t)
				feedRaw(t, s, []string{late}, [][]string{xrefOverviewArticle(late, first)}, false)
				checkOverviewGapArticle(t, s, first, late)
				checkOverviewGapArticle(t, s, last, liveID)
			}
		})
	}
}

// All three possible older arrivals have low number 1 in slot 1.
// Only a receipt in the current turn can release the preceding gap.
func TestOverviewExpiryWrappedTrackonly(t *testing.T) {
	const first int64 = 1<<32 + 1
	const last = first + 1
	for _, tc := range []struct {
		name   string
		old    int64
		cancel bool
		retain bool
		wantNB int64
	}{
		{"current", first, false, false, last},
		{"canceled", first, true, false, last},
		{"previous turn", 1<<31 + 1, false, false, first - 1},
		{"untagged", 1, false, false, first - 1},
		{"retained earlier turn", 1<<31 + 1, false, true, last},
		{"retained untagged", 1, false, true, first},
		{"retained current", first, false, true, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			cfg := trackonlyConfig(t)
			cfg["readerxrefslavehost"] = PathHost
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Config: cfg,
				Files:  map[string]string{"dexpire.ctl": "*:x30:a512:i512:j512\n"},
			})
			oldID, liveID := msgID(t), msgID(t)
			feedRaw(t, s, []string{oldID, liveID}, [][]string{
				xrefOverviewArticle(oldID, tc.old),
				xrefOverviewArticle(liveID, last),
			}, false)
			s.Proc.Stop()
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", fmt.Sprintf("=%d", first-1))
			checkOverviewGapRange(t, s, first-1, last, "")
			if tc.cancel {
				dcancelRun(t, s, fmt.Sprintf("e2e.test:%d\n", first), "-r")
			}
			index := overFilePath(t, s)
			if tc.retain {
				// The last receipt proves the gap is old. Both rows are still live.
				ageOverviewGapSlots(t, index, []int{1, 2}, 48*time.Hour, false)
			} else {
				ageOverviewGapSlots(t, index, []int{1}, 40*24*time.Hour, tc.cancel)
			}
			out := s.Run(t, "dexpireover", "-y", "-NB", "-v")
			checkOverviewGapRange(t, s, tc.wantNB, last, out)
			if tc.old == first {
				if row := s.Run(t, "dreadover", "e2e.test:2"); !strings.Contains(row, "(Article not found)") {
					t.Fatalf("reported the live trackonly row for an earlier number: %s", row)
				}
				if row := s.Run(t, "dreadover", fmt.Sprintf("e2e.test:%d", last)); !strings.Contains(row, "(trackonly)") || strings.Contains(row, "bytes=") {
					t.Fatalf("live trackonly article missing or reported a byte count: %s", row)
				}
			}
		})
	}
}

func TestOverviewExpiryAdvancesQuietCanceledGroup(t *testing.T) {
	const last = 12
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "control.cancel"},
		Config: map[string]string{"readercanlock": "all"},
		Files: map[string]string{
			"dcontrol.ctl": "cancel:*:*:doit,break\n",
			"dexpire.ctl":  "*:x30:e4:a512:i512:j512\n",
		},
	})
	ids := expiryFeed(t, s, "e2e.test", last)
	if _, rows := expiryOver(t, s, "e2e.test", 1, last); len(rows) != len(ids) {
		t.Fatalf("setup: OVER returned %d articles, want %d", len(rows), len(ids))
	} else if missing, count := expiryMissing(rows, 1, ids); count != 0 {
		t.Fatalf("setup: OVER is missing articles %s", missing)
	}
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	for _, id := range ids {
		cancel := cancelArticle(t, id, "e2e.test")
		expiryIhave(t, p, headerValue(cancel, "Message-ID"), cancel)
	}
	p.ExpectCmd(205, "QUIT")
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	for no := 1; no <= last; no++ {
		c.ExpectCmd(423, "STAT %d", no)
	}
	c.ExpectCmd(205, "QUIT")
	checkOverviewGapRange(t, s, 1, last, "")
	s.Proc.Stop()

	// Simulate a quiet group whose canceled receipts are older than the
	// gap wait and younger than the retention period.
	ageOverviewGapSlots(t, overFilePath(t, s), expiryRange(1, last), 48*time.Hour, true)
	out := s.Run(t, "dexpireover", "-y", "-NB", "-v")
	checkOverviewGapRange(t, s, last+1, last, out)
}

// ageOverviewGapSlots changes only the receive times of reader-written slots.
func ageOverviewGapSlots(t *testing.T, index string, slots []int, age time.Duration, canceled bool) {
	t.Helper()
	b, err := os.ReadFile(index)
	if err != nil || len(b) < 16 {
		t.Fatalf("read overview index: %v (%d bytes)", err, len(b))
	}
	o := binary.NativeEndian
	head := int(o.Uint32(b[8:]))
	if head <= 0 || o.Uint32(b[12:]) != 512 || len(b)-head != 512*32 {
		t.Fatalf("setup needs 512 slots in the overview index: header %d, file %d bytes", head, len(b))
	}
	rcvd := uint32(time.Now().Add(-age).Unix())
	for _, slot := range slots {
		p := head + slot*32 // sizeof(OverArt) in dreaderd/defs.h
		number := int32(o.Uint32(b[p:]))
		if (!canceled && number != int32(slot)) || (canceled && number >= 0) || o.Uint32(b[p+24:]) == 0 {
			t.Fatalf("slot %d contains number %d, canceled fixture = %t", slot, number, canceled)
		}
		o.PutUint32(b[p+24:], rcvd) // oa_TimeRcvd
	}
	writeOver(t, index, b)
}

func checkOverviewGapRange(t *testing.T, s *Site, first, last int64, output string) {
	t.Helper()
	rec := expiryRecord(t, s, "e2e.test")
	fields := strings.Fields(rec)
	if !slices.Contains(fields, fmt.Sprintf("NB=%010d", first)) ||
		!slices.Contains(fields, fmt.Sprintf("NE=%010d", last)) {
		t.Fatalf("active record %q, want NB=%010d NE=%010d\n%s", rec, first, last, output)
	}
}

func checkOverviewGapArticle(t *testing.T, s *Site, number int64, id string) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(224, "OVER %d", number)
	rows := c.ReadDotLines()
	if len(rows) != 1 {
		t.Fatalf("OVER %d: %q, want one row for %s", number, rows, id)
	}
	fields := strings.Split(rows[0], "\t")
	if len(fields) < 5 || fields[0] != strconv.FormatInt(number, 10) || fields[4] != id {
		t.Fatalf("OVER %d: %q, want row for %s", number, rows[0], id)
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
