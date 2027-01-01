package e2e

// NEWGROUPS date and time arguments (RFC 3977 7.3.2): yymmdd or yyyymmdd, hhmmss, optional GMT.

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// newgroupsList sends NEWGROUPS with args and returns the listed groups; it fails unless the
// reply is want (231 or 501).
func newgroupsList(t *testing.T, s *Site, want int, args string) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	c.ExpectCmd(want, "NEWGROUPS %s", args)
	if want != 231 {
		return nil
	}
	return c.ReadDotLines()
}

// RFC 977 distribution lists are accepted for compatibility but do not filter
// results.  In particular, a list without GMT must not change local time to UTC.
func TestNewgroupsLegacyDistributions(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	s.Env = append(s.Env, "TZ=XXX-14")
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
	ahead := time.Now().UTC().Add(time.Hour).Format("20060102 150405")
	local := newgroupsList(t, s, 231, ahead)
	slices.Sort(local)
	if !strings.Contains(strings.Join(local, "\n"), "e2e.test") {
		t.Fatalf("local control did not include e2e.test: %q", local)
	}
	for _, suffix := range []string{" <other>", " <world,local>"} {
		got := newgroupsList(t, s, 231, ahead+suffix)
		slices.Sort(got)
		if !slices.Equal(got, local) {
			t.Errorf("NEWGROUPS %s%s: %q, want %q", ahead, suffix, got, local)
		}
	}
	for _, suffix := range []string{" GMT", " gMt <other>"} {
		if got := newgroupsList(t, s, 231, ahead+suffix); len(got) != 0 {
			t.Errorf("NEWGROUPS %s%s: %q, want no groups", ahead, suffix, got)
		}
	}
	for _, suffix := range []string{" bogus", " <world> extra", " GMT <world> extra", " GMT bogus"} {
		c := s.Reader(t)
		code, _ := c.Cmd("NEWGROUPS %s%s", ahead, suffix)
		if code == 231 {
			c.ReadDotLines()
		}
		if code != 501 {
			t.Errorf("NEWGROUPS %s%s: got %d, want 501", ahead, suffix, code)
		}
		c.ExpectCmd(205, "QUIT")
	}
}

func TestNewnewsLegacyDistributions(t *testing.T) {
	st, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, NoStart: true})
	s.Env = append(s.Env, "TZ=XXX-14")
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "distribution", "body"))
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	ahead := time.Now().UTC().Add(time.Hour).Format("20060102 150405")
	get := func(args string) []string {
		c.ExpectCmd(230, "NEWNEWS e2e.test %s", args)
		return c.ReadDotLines()
	}
	local := get(ahead)
	if !slices.Contains(local, id) {
		t.Fatalf("local control did not include %s: %q", id, local)
	}
	for _, suffix := range []string{" <other>", " <world,local>"} {
		if got := get(ahead + suffix); !slices.Equal(got, local) {
			t.Errorf("NEWNEWS %s%s: %q, want %q", ahead, suffix, got, local)
		}
	}
	for _, suffix := range []string{" GMT", " gMt <other>"} {
		if got := get(ahead + suffix); len(got) != 0 {
			t.Errorf("NEWNEWS %s%s: %q, want no articles", ahead, suffix, got)
		}
	}
	for _, suffix := range []string{" bogus", " <world> extra", " GMT <world> extra", " GMT bogus"} {
		if code, _ := c.Cmd("NEWNEWS e2e.test %s%s", ahead, suffix); code != 501 {
			if code == 230 {
				c.ReadDotLines()
			}
			t.Errorf("NEWNEWS %s%s: got %d, want 501", ahead, suffix, code)
		}
	}
}

// TestNewgroupsDates: invalid months, days and times are 501 (they were rolled over into the
// next month or year), and so is second 61 (60 is a leap second and valid); yyyymmdd works for any year (19990101 was 501); the groups made just
// now show for an old date and not for a future one (after 2038: TestNewgroupsAfter2038).
func TestNewgroupsDates(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})

	for _, a := range []string{
		"991301 000000", "20001301 000000", "20000001 000000", "20000132 000000",
		"20000140 000000", "20000431 000000", "20010229 000000", "19000229 000000",
		"20000101 240000", "20000101 006000", "20000101 000061", "20000101 000099",
		"20000101 0000", "20000101 00000000", "20000101 00:00:00", "2000010 000000",
		"20000101x 000000", "0 000000", "200001011 000000", "20000101",
		"00000101 000000", "18991231 000000",
	} {
		t.Run("bad "+a, func(t *testing.T) { newgroupsList(t, s, 501, a) })
	}

	for _, a := range []string{
		"000101 000000", "20000101 000000", "20000101 000000 GMT", "20000229 235959 GMT",
		"19990101 000000", "19991231 235959 GMT", "20240229 120000", "1000101 000000",
		"20000101 000000 gmt", "20000101 000000 Gmt",
		"20161231 235960 GMT", "20161231 235960", "20000101 000060", // leap second (7.3.2: 00-60)
	} {
		t.Run("old "+a, func(t *testing.T) {
			got := newgroupsList(t, s, 231, a)
			if !strings.Contains(strings.Join(got, "\n"), "e2e.test") {
				t.Errorf("NEWGROUPS %s: %q, want the group e2e.test (made just now)", a, got)
			}
		})
	}
	for _, a := range []string{"20371231 000000", "20371231 235959 GMT"} {
		t.Run("future "+a, func(t *testing.T) {
			if got := newgroupsList(t, s, 231, a); len(got) != 0 {
				t.Errorf("NEWGROUPS %s: %q, want no group (the date is in the future)", a, got)
			}
		})
	}
}

// TestNewgroupsGMTAnyCase: GMT is a keyword of the ABNF (case-blind). The server runs in
// UTC+14; a time one hour ahead of now, given as GMT in any case, is in the future and lists
// no group. Read as local time it would be 13 hours in the past and list them.
func TestNewgroupsGMTAnyCase(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	s.Env = append(s.Env, "TZ=XXX-14")
	startReader(t, s, "[127.0.0.1]:"+s.Addr[strings.LastIndex(s.Addr, ":")+1:])

	ahead := time.Now().UTC().Add(time.Hour).Format("20060102 150405")
	for _, g := range []string{"GMT", "gmt", "Gmt"} {
		if got := newgroupsList(t, s, 231, ahead+" "+g); len(got) != 0 {
			t.Errorf("NEWGROUPS %s %s: %q, want no group (one hour ahead, UTC)", ahead, g, got)
		}
	}
	// without GMT the same wall clock is local time (UTC+14): 13 hours back, the groups show
	if got := newgroupsList(t, s, 231, ahead); !strings.Contains(strings.Join(got, "\n"), "e2e.test") {
		t.Errorf("NEWGROUPS %s: %q, want the group e2e.test (local time)", ahead, got)
	}
}

// newnewsReply sends NEWNEWS with args and returns the reply code; a 230 is followed by the
// dot-terminated list, which is read to the end.
func newnewsReply(t *testing.T, s *Site, args string) int {
	t.Helper()
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	code, _ := c.Cmd("NEWNEWS %s", args)
	if code == 230 {
		c.ReadDotLines()
	}
	return code
}

// TestNewnewsDates: NEWNEWS shares the date parser with NEWGROUPS. With allownewnews yes in the readerdef a
// valid date (also second 60, a leap second) is 230 and an invalid one is 501; with the
// default (off) the command is 500 whatever the date, so the 230 cases cannot pass by accident.
func TestNewnewsDates(t *testing.T) {
	_, spool := spoolStore(t)
	on := NewReaderSite(t, ReaderOptions{Spool: spool, Access: strings.Replace(DefaultReaderAccess,
		"    post yes\n", "    post yes\n    allownewnews yes\n", 1)})
	for _, a := range []string{
		"20000101 000000", "20000101 000000 GMT", "20161231 235960 GMT", "20161231 235960",
	} {
		t.Run("ok "+a, func(t *testing.T) {
			if got := newnewsReply(t, on, "e2e.test "+a); got != 230 {
				t.Errorf("NEWNEWS e2e.test %s: %d, want 230", a, got)
			}
		})
	}
	for _, a := range []string{
		"20000101 000061 GMT", "20001301 000000", "20010229 000000", "20000101 240000",
		"20000101 0000", "20000101",
	} {
		t.Run("bad "+a, func(t *testing.T) {
			if got := newnewsReply(t, on, "e2e.test "+a); got != 501 {
				t.Errorf("NEWNEWS e2e.test %s: %d, want 501", a, got)
			}
		})
	}

	off := NewReaderSite(t, ReaderOptions{Spool: spool})
	if got := newnewsReply(t, off, "e2e.test 20000101 000000"); got != 500 {
		t.Errorf("NEWNEWS with allownewnews off: %d, want 500 (control)", got)
	}
}
