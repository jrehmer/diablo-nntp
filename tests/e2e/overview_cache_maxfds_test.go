package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// On illumos fd_set can hold more descriptors than the reader's own tables.
// A large configured overview cache must leave space below the table limit.
func TestReaderOverviewCacheUsesConnectionLimit(t *testing.T) {
	if runtime.GOOS != "solaris" {
		t.Skip("the fd_set/connection-table mismatch is specific to illumos")
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{
		"readerovcache": "10000",
	}})
	var limit int
	testkit.WaitFor(t, 10*time.Second, "overview cache descriptor limit", func() bool {
		b, err := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "readerovcache 10000 lowered to ") &&
				strings.Contains(line, "descriptor limit ") {
				if _, err := fmt.Sscanf(line[strings.Index(line, "descriptor limit ")+len("descriptor limit "):], "%d", &limit); err == nil {
					return true
				}
			}
		}
		return false
	})
	if limit <= 0 || limit > 3960 {
		t.Errorf("overview cache used descriptor limit %d, want 1..3960", limit)
	}
}
