package e2e

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// A cache.hits entry keeps only the low 32 bits of the group's high mark.
// With signed overflow checking, adding the whole NE to a nonzero count at
// MaxInt64 fails both before decay and when reporting the decayed count.
func TestDexpirescoringHighMark(t *testing.T) {
	s, feed := scoringReaderSite(t, nil)
	feed("e2e.test", newArticle(msgID(t), "e2e.test", "scoring", "body"))
	if ok, detail := readArticleOnce(t, s, "e2e.test", 1); !ok {
		t.Fatal(detail)
	}
	path := filepath.Join(s.Dir, "cache.hits")
	var es []cacheHitsEntry
	testkit.WaitFor(t, 10*time.Second, "one scoreboard entry with one miss", func() bool {
		es = cacheHitsEntries(t, path)
		return len(es) == 1 && es[0].readArt == 1
	})
	off := es[0].off
	original := s.ReadFile(t, "cache.hits")
	le := binary.LittleEndian
	for _, tc := range []struct {
		name  string
		high  int64
		prior uint32
		decay bool
		want  uint32
	}{
		{"wrap", 1<<32 + 3, 7, false, 12},
		{"max", math.MaxInt64, 7, false, 12},
		{"decay", math.MaxInt64, 0, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(tc.high, 10))
			// Five new articles since the last expiry. Replace the file so
			// dreaderd keeps its original mapping (see TestDexpirescoringLastEntry).
			b := []byte(original)
			le.PutUint32(b[off+44:], uint32(tc.high-5)) // che_LastHi
			le.PutUint32(b[off+cheNewArt:], tc.prior)
			args := []string{"-v"}
			if tc.decay {
				// One half-life ago: 5/2 rounds down to 2 even a few seconds later.
				le.PutUint64(b[24:], uint64(time.Now().Unix()-36000))
				args = append(args, "-H", "36000")
			}
			s.WriteFile(t, "cache.hits.new", string(b))
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
			out := s.Run(t, "dexpirescoring", args...)
			if !strings.Contains(out, fmt.Sprintf("new:%6d ", tc.want)) || !strings.Contains(out, "e2e.test") {
				t.Errorf("want new count %d for e2e.test, got %q", tc.want, out)
			}
			es := cacheHitsEntries(t, path)
			if len(es) != 1 || es[0].off != off || es[0].lastHi != uint32(tc.high) {
				t.Fatalf("want one entry at %d with LastHi %d, got %+v", off, uint32(tc.high), es)
			}
			if got := le.Uint32([]byte(s.ReadFile(t, "cache.hits"))[off+cheNewArt:]); got != tc.want {
				t.Errorf("stored NewArt = %d, want %d", got, tc.want)
			}
		})
	}
}
