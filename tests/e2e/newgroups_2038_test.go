package e2e

// NEWGROUPS with dates and group creation times after 2038-01-19, where a time
// no longer fits a 32-bit int (D-382).

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// setActiveCTS overwrites the creation time (CTS, 8 hex digits) of group in dactive.kp.
func setActiveCTS(t *testing.T, db, group, cts string) {
	t.Helper()
	off := activeRecordOffset(t, db, group)
	data, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(data[off:], []byte{'\n'})
	at := bytes.Index(line, []byte(" CTS="))
	if at < 0 || len(cts) != 8 || at+13 > len(line) {
		t.Fatalf("cannot set CTS of %s to %q in %q", group, cts, line)
	}
	f, err := os.OpenFile(db, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(cts), off+int64(at)+5); err != nil {
		t.Fatal(err)
	}
}

// dreaderdTime32 reports whether dreaderd has a 32-bit time_t: a 32-bit program that
// calls plain mktime() (where 32-bit programs have a 64-bit time_t, the C library has
// it under another name). OpenBSD, and FreeBSD except on i386, have 64 bits there.
func dreaderdTime32(t *testing.T) bool {
	t.Helper()
	f, err := elf.Open(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS32 || runtime.GOOS == "openbsd" ||
		runtime.GOOS == "freebsd" && f.Machine != elf.EM_386 {
		return false
	}
	syms, err := f.ImportedSymbols()
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(syms, func(s elf.ImportedSymbol) bool { return s.Name == "mktime" })
}

// A group is listed when its creation time is after the date. "cached": one
// dreaderd builds the creation-time cache with the first query and answers the
// others from it. "file": the active file changes before each query, so each one
// reads the file again. "east" and "west": as "cached", with the server in UTC+14 and
// UTC-6.
//
// With a 32-bit time_t a date after 2038-01-19 03:14:07 is taken as that time.
func TestNewgroupsAfter2038(t *testing.T) {
	const (
		y2000 = "e2e.y2000"  // 2000-01-01 00:00:00 UTC
		last  = "e2e.y2038a" // 2038-01-19 03:14:07, 2^31-1
		first = "e2e.y2038b" // one second later, 2^31
		y2100 = "e2e.y2100"  // 2100-01-01 00:00:00
		end   = "e2e.y2106"  // 2106-02-07 06:28:15, 2^32-1
		bump  = "e2e.bump"   // 1990; replaced to make the cache out of date
	)
	cts := map[string]string{y2000: "386d4380", last: "7fffffff", first: "80000000",
		y2100: "f4865700", end: "ffffffff", bump: "259e9d80"}
	all := []string{y2000, last, first, y2100, end}
	queries := []struct {
		date string
		want []string
	}{
		// the first one also builds the cache
		{"19990101 000000", all},
		// the creation second of y2000 (and below of last): that group is not listed
		{"20000101 000000", all[1:]},
		{"20371231 235959", all[1:]},
		{"20380119 031406", all[1:]},
		{"20380119 031407", all[2:]},
		{"20380119 031408", all[3:]},
		{"20380120 000000", all[3:]},
		{"20990101 000000", all[3:]},
		{"21000101 000000", all[4:]},
		{"21060207 062814", all[4:]},
		{"21060207 062815", nil},
		{"21060207 062816", nil},
		{"99991231 235959", nil},
		{"19990101 000000", all},
		// one second before the smallest 32-bit time: every group
		{"19011213 204551", append([]string{bump}, all...)},
	}
	time32 := dreaderdTime32(t)
	for _, mode := range []string{"cached", "file", "east", "west"} {
		t.Run(mode, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
				Groups: []string{y2000, last, first, y2100, end, bump}})
			tz := "TZ=UTC0"
			switch mode {
			case "east":
				tz = "TZ=XXX-14"
			case "west":
				tz = "TZ=XXX6"
			}
			s.Env = append(s.Env, tz)
			db := filepath.Join(s.Dir, "dactive.kp")
			for group, v := range cts {
				setActiveCTS(t, db, group, v)
			}
			startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])

			// control: the server reads the times as written
			c := s.Reader(t)
			c.ExpectCmd(215, "LIST ACTIVE.TIMES %s", end)
			if got := c.ReadDotLines(); !slices.Equal(got, []string{end + " 4294967295 unknown"}) {
				t.Fatalf("LIST ACTIVE.TIMES %s: %q", end, got)
			}
			c.ExpectCmd(205, "QUIT")

			for _, q := range queries {
				if mode == "file" {
					replaceActiveRecord(t, db, activeRecordOffset(t, db, bump))
				}
				var got []string
				for _, line := range newgroupsList(t, s, 231, q.date+" GMT") {
					name, _, _ := strings.Cut(line, " ")
					got = append(got, name)
				}
				slices.Sort(got)
				want := q.want
				if time32 && q.date > "20380119 031407" {
					want = all[2:]
				}
				if !slices.Equal(got, want) {
					t.Errorf("NEWGROUPS %s GMT: %q, want %q", q.date, got, want)
				}
			}
		})
	}
}

// NEWNEWS reads its date as NEWGROUPS does: a date after 2038 lists no article that
// arrived before the effective cutoff, which is the date, or with a 32-bit time_t
// at most 2038-01-19 03:14:07. An article that arrived in that second is listed
// (a group created in it is not: TestNewgroupsAfter2038).
func TestNewnewsAfter2038(t *testing.T) {
	st, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "after 2038", "body"))
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	for _, q := range []struct {
		date string
		want []string
	}{
		{"20000101 000000", []string{id}},
		{"20380119 031408", nil},
		{"21000101 000000", nil},
	} {
		c.ExpectCmd(230, "NEWNEWS e2e.test %s GMT", q.date)
		if got := c.ReadDotLines(); !slices.Equal(got, q.want) {
			t.Errorf("NEWNEWS %s GMT: %q, want %q", q.date, got, q.want)
		}
	}

	// set the arrival time of article 1 to 1700000000 (2023-11-14 22:13:20 UTC)
	index := overFilePath(t, s)
	b, err := os.ReadFile(index)
	if err != nil || len(b) < 16 {
		t.Fatalf("read overview index: %v (%d bytes)", err, len(b))
	}
	o := binary.NativeEndian
	head := int(o.Uint32(b[8:]))
	p := head + 32 // slot 1, sizeof(OverArt) in dreaderd/defs.h
	if p+32 > len(b) || o.Uint32(b[p:]) != 1 {
		t.Fatalf("no record of article 1 at %d of %d", p, len(b))
	}
	time32 := dreaderdTime32(t)
	for _, q := range []struct {
		rcvd uint32
		date string
		want []string
	}{
		{1700000000, "20231114 221320", []string{id}},
		{1700000000, "20231114 221321", nil},
		// arrival times from 2^31 on, which are negative in a signed 32-bit number (D-794)
		{1<<31 - 1, "20380119 031407", []string{id}},
		{1 << 31, "19691231 235959", []string{id}},
		{1 << 31, "20000101 000000", []string{id}},
		{1 << 31, "20380119 031408", []string{id}},
		{1 << 31, "20380119 031409", nil},
		{1<<32 - 1, "21060207 062815", []string{id}},
		{1<<32 - 1, "21060207 062816", nil},
	} {
		if time32 && q.date > "20380119 031407" {
			q.want = []string{id} // the date counts as 03:14:07
		}
		o.PutUint32(b[p+24:], q.rcvd) // oa_TimeRcvd
		writeOver(t, index, b)
		c.ExpectCmd(230, "NEWNEWS e2e.test %s GMT", q.date)
		if got := c.ReadDotLines(); !slices.Equal(got, q.want) {
			t.Errorf("arrival time %d, NEWNEWS %s GMT: %q, want %q", q.rcvd, q.date, got, q.want)
		}
	}
}
