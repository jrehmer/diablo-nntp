package e2e

// NEWGROUPS with dates and group creation times after 2038-01-19, where a time
// no longer fits a 32-bit int (D-382).

import (
	"bytes"
	"os"
	"path/filepath"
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

// A group is listed when its creation time is after the date. "cached": one
// dreaderd builds the creation-time cache with the first query and answers the
// others from it. "file": the active file changes before each query, so each one
// reads the file again.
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
	}
	for _, mode := range []string{"cached", "file"} {
		t.Run(mode, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
				Groups: []string{y2000, last, first, y2100, end, bump}})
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
				if !slices.Equal(got, q.want) {
					t.Errorf("NEWGROUPS %s GMT: %q, want %q", q.date, got, q.want)
				}
			}
		})
	}
}
