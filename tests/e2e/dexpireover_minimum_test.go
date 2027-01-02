package e2e

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// minimumSite is a reader with the dexpire.ctl ctl, and the path of the overview index of e2e.test.
func minimumSite(t *testing.T, ctl string) (*Site, string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readergrouphash": "hierarchy"},
		Files: map[string]string{"dexpire.ctl": ctl + "\n"}})
	return s, filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "o.0.e2e.test")
}

// indexSlots is the number of article slots in the overview index at path (oh_MaxArts, behind
// oh_Version, oh_ByteOrder and oh_HeadSize).
func indexSlots(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 16 {
		t.Fatalf("overview index: %d bytes, %v", len(b), err)
	}
	return int(binary.NativeEndian.Uint32(b[12:]))
}

// TestDexpireoverMinimumKeepsBurst (D-785): a group with 10 articles, five runs of dexpireover -a,
// then 40 more articles before the next run. With no `i` in dexpire.ctl the index keeps its 512
// slots, and OVER lists all 50 articles. The runs made it 32 slots, and the articles 1 to 18 were
// gone from OVER.
func TestDexpireoverMinimumKeepsBurst(t *testing.T) {
	s, index := minimumSite(t, "*:x30")
	ids := expiryFeed(t, s, "e2e.test", 10)
	s.Proc.Stop()
	for range 5 {
		s.Run(t, "dexpireover", "-a", "-v")
	}
	if n := indexSlots(t, index); n != 512 {
		t.Errorf("index after five runs of dexpireover -a: %d slots, want 512", n)
	}
	restartReader(t, s)
	ids = append(ids, expiryFeed(t, s, "e2e.test", 40)...)
	line, over := expiryOver(t, s, "e2e.test", 1, len(ids))
	if miss, n := expiryMissing(over, 1, ids); n != 0 {
		t.Errorf("%s: %d of %d articles are not in OVER: %s", line, n, len(ids), miss)
	}
}

// TestDexpireoverMinimumAndMaximum (D-785): the slots of the index of a group with 10 articles
// after dexpireover -a has run until nothing changes. The default minimum of 512 gives way to a
// smaller maximum (`j`) in dexpire.ctl, and a minimum in dexpire.ctl (`i`) wins over `j`, also
// when the two are in different lines. `j0` is no maximum. An index smaller than the minimum is
// made larger, but -a leaves a difference of 20 slots or less alone.
func TestDexpireoverMinimumAndMaximum(t *testing.T) {
	for _, tc := range []struct {
		name, ctl string
		want      int
	}{
		{"default", "*:x30:a2048", 512},
		{"small index grows", "*:x30:a32", 512},
		{"index of 491 grows", "*:x30:a491", 512},
		{"index of 492 stays", "*:x30:a492", 492},
		{"maximum below the default", "*:x30:j100", 100},
		{"maximum below 32", "*:x30:j16", 16},
		{"no maximum", "*:x30:a2048:j0", 512},
		{"maximum above the default", "*:x30:a2048:j1000", 512},
		{"maximum in another line", "*:x30\ne2e.*:j100", 100},
		{"minimum", "*:x30:i32", 32},
		{"minimum below 32", "*:x30:i16:j16", 16},
		{"minimum over maximum", "*:x30:i200:j100", 200},
		{"minimum over maximum, two lines", "*:x30:i200\ne2e.*:j100", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, index := minimumSite(t, tc.ctl)
			ids := expiryFeed(t, s, "e2e.test", 10)
			s.Proc.Stop()
			last := 0
			for range 12 {
				s.Run(t, "dexpireover", "-a", "-v")
				n := indexSlots(t, index)
				if n == last {
					break
				}
				last = n
			}
			if last != tc.want {
				t.Errorf("%q: index of %d slots, want %d", filepath.Base(index), last, tc.want)
			}
			restartReader(t, s)
			line, over := expiryOver(t, s, "e2e.test", 1, len(ids))
			if miss, n := expiryMissing(over, 1, ids); n != 0 {
				t.Errorf("%s: %d of %d articles are not in OVER: %s", line, n, len(ids), miss)
			}
		})
	}
}
