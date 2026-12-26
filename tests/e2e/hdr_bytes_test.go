package e2e

import (
	"slices"
	"strings"
	"testing"
)

// TestReaderHdrBytes (D-383): three articles of different sizes, on a full feed. HDR and XHDR
// :bytes by number, by range, for the current article and by message-id. Expected: the value of
// the Bytes field (the 7th) of OVER for each article, after the same first field as for a header.
func TestReaderHdrBytes(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	ids := []string{msgID(t), msgID(t), msgID(t)}
	for i, id := range ids {
		feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "bytes", strings.Repeat("x", 100*(i+1))))
	}
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	waitGroupCount(t, c, "3")
	var size []string
	c.ExpectCmd(224, "OVER 1-3")
	for _, l := range c.ReadDotLines() {
		f := strings.Split(l, "\t")
		if len(f) < 7 || !IsDigits(f[6]) || slices.Contains(size, f[6]) {
			t.Fatalf("OVER: %q, want a line with a number as Bytes field, other than %q", l, size)
		}
		size = append(size, f[6])
	}
	if len(size) != 3 {
		t.Fatalf("OVER 1-3: %d lines, want 3", len(size))
	}

	for _, tc := range []struct {
		arg  string
		hdr  []string
		xhdr []string // nil: as hdr
	}{
		{":bytes 1-3", []string{"1 " + size[0], "2 " + size[1], "3 " + size[2]}, nil},
		{":BYTES 2-", []string{"2 " + size[1], "3 " + size[2]}, nil},
		{":bytes 3", []string{"3 " + size[2]}, nil},
		{":bytes", []string{"1 " + size[0]}, nil}, // the current article
		{":bytes " + ids[1], []string{"0 " + size[1]}, []string{ids[1] + " " + size[1]}},
	} {
		if tc.xhdr == nil {
			tc.xhdr = tc.hdr
		}
		c.ExpectCmd(225, "HDR %s", tc.arg)
		if got := c.ReadDotLines(); !slices.Equal(got, tc.hdr) {
			t.Errorf("HDR %s: %q, want %q", tc.arg, got, tc.hdr)
		}
		c.ExpectCmd(221, "XHDR %s", tc.arg)
		if got := c.ReadDotLines(); !slices.Equal(got, tc.xhdr) {
			t.Errorf("XHDR %s: %q, want %q", tc.arg, got, tc.xhdr)
		}
	}
}
