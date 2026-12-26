package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestCompressLevelZero (D-271): with `compresslvl 0` diablo stores an article as it is. It was gzip data
// without compression, which dreadart and dspoolrefeed took for a plain article. Both go by its spool header
// now: they also read one that was stored compressed before the level was set to 0.
func TestCompressLevelZero(t *testing.T) {
	level := func(n string) string { return strings.Replace(compressedSpoolCtl, "lvl 6", "lvl "+n, 1) }
	for _, stored := range []string{"0", "6"} {
		t.Run("stored with "+stored, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, SpoolCtl: level(stored)})
			ids := s.Inject(t, "e2e.test", 2)
			want := s.waitQueue(t, OutLabel, 2)
			s.WriteFile(t, "dspool.ctl", level("0"))
			for _, l := range want {
				f := strings.Fields(l) // file, Message-ID, place, and C<size> for a compressed article
				if gz := strings.Contains(l, " C"); gz != (stored == "6") {
					t.Errorf("stored compressed: %v, the queue line is %q", gz, l)
				}
				for _, arg := range []string{f[1], filepath.Join(s.Dir, "spool", "news", f[0]) + ":" + f[2]} {
					if out, err := s.TryRun("dreadart", arg); err != nil || !strings.Contains(out, "\nMessage-ID: "+f[1]+"\n") {
						t.Errorf("dreadart %s: %v\n%.200q", arg, err, out)
					}
				}
			}
			out := s.Run(t, "dspoolrefeed", "-o", "dqueue/refeed")
			if got := refeedLines(t, s, "dqueue/refeed"); !slices.Equal(sorted(got), sorted(want)) {
				t.Errorf("dspoolrefeed wrote %q, want diablo's queue lines %q\n%s", got, want, out)
			}
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			if out := s.dnewslink(t, peer, "refeed"); !slices.Equal(sorted(got.list()), sorted(ids)) {
				t.Errorf("the peer got %q, want %q\n%s", got.list(), ids, out)
			}
		})
	}
}
