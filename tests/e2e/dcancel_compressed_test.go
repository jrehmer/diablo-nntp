package e2e

import (
	"strings"
	"testing"
)

// TestDcancelCompressedSpool: safe tail removal copies retained gzip members unchanged.
// ARTICLE and dreadart must still return the retained articles under their own IDs.
func TestDcancelCompressedSpool(t *testing.T) {
	for _, mode := range []string{"-a", "-s"} {
		t.Run(mode, func(t *testing.T) {
			s := NewSite(t, SiteOptions{SpoolCtl: compressedSpoolCtl})
			ids := s.Inject(t, "e2e.test", 3)
			out := dcancelRun(t, s, ids[2]+"\n", mode)
			if strings.Contains(out, "not supported") || !strings.Contains(out, "Skipped article") {
				t.Fatalf("dcancel %s on a compressed spool:\n%s", mode, out)
			}
			p := s.Peer(t)
			defer p.ExpectCmd(205, "QUIT")
			if code, line := p.Cmd("STAT %s", ids[2]); code == 223 {
				t.Errorf("the cancelled article is still there: %d %s", code, line)
			}
			for _, i := range []int{0, 1} {
				id := ids[i]
				p.ExpectCmd(220, "ARTICLE %s", id)
				art := strings.Join(p.ReadDotLines(), "\n")
				if !strings.Contains(art, "Message-ID: "+id) || !strings.Contains(art, "body of "+id) {
					t.Errorf("ARTICLE %s after dcancel %s returned:\n%s", id, mode, art)
				}
				da := s.Run(t, "dreadart", id)
				if !strings.Contains(da, "Message-ID: "+id) || !strings.Contains(da, "body of "+id) {
					t.Errorf("dreadart %s after dcancel %s:\n%s", id, mode, da)
				}
			}
		})
	}
}
