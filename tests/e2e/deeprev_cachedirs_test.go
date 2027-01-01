package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestDeepRevReaderCacheDirsRefused (L2-14): "drcmd config readercachedirs <value>" with a
// value that is refused (a level below 1, or not a number) answered with the error but had
// already changed the setting of the running dreaderd: SetCacheDirs() wrote each level into
// the live structure before it checked the next one. "512/0" left one level (512), "abc"
// left none, and the cache files written before were no longer found. A refused value must
// leave the setting as it was. Since D-412 drcmd config refuses a good value too. In
// diablo.config a bad value is still an error that names the reason.
func TestDeepRevReaderCacheDirsRefused(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercachedirs": "64/32"}})

	const good = "*readercachedirs: 64/32\n"
	if out := s.Run(t, "drcmd", "config", "readercachedirs"); !strings.Contains(out, good) {
		t.Fatalf("readercachedirs 64/32 in diablo.config: %q, want %q", out, good)
	}
	for _, v := range []string{"128/16", "512/0", "abc", "16/8/x"} {
		if out, _ := s.TryRun("drcmd", "config", "readercachedirs", v); out != notChanged("readercachedirs") {
			t.Errorf("drcmd config readercachedirs %s was not refused: %q", v, out)
		}
		if out := s.Run(t, "drcmd", "config", "readercachedirs"); !strings.Contains(out, good) {
			t.Errorf("after the refused readercachedirs %s the setting is %q, want it unchanged: %q", v, out, good)
		}
	}
	for _, bad := range []string{"512/0", "abc", "16/8/x"} {
		s.WriteFile(t, "bad.config", "version 2.0\npath_home\t"+s.Dir+"\nreadercachedirs\t"+bad+"\n")
		out, err := s.TryRun("drcmd", "-C", filepath.Join(s.Dir, "bad.config"), "status")
		if err == nil || !strings.Contains(out, "Illegal reader cache dir format") {
			t.Errorf("readercachedirs %s in diablo.config: %q (%v), want an error exit that names it", bad, out, err)
		}
	}
}
