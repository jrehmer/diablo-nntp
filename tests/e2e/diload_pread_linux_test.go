package e2e

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestDiloadfromspoolNotMapped: diloadfromspool may run beside the feeder, so it does not map the
// spool file either (openzfs/zfs #14548). It reads the header lines and the end of each article,
// not the whole article, and finds a Message-ID behind the first 4093 bytes, where the shim of
// TestSpoolReadNotMapped cuts each pread().
func TestDiloadfromspoolNotMapped(t *testing.T) {
	so := preloadShim(t, "spoolpread", withMark(spoolPreadSource))
	for _, wire := range []string{"off", "on"} {
		t.Run("wireformat-"+wire, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": wire}})
			p := s.Peer(t)
			long := strings.Repeat("X-Long: "+strings.Repeat("h", 80)+"\n", 70)
			var ids []string
			for i := range 3 {
				id := msgID(t)
				ids = append(ids, id)
				art := newArticle(id, "e2e.test", fmt.Sprint("diload ", i), strings.Repeat(strings.Repeat("b", 70)+"\n", 3000*i)+"end")
				if i > 0 { // the first article is small
					art = append(strings.Split(strings.TrimSuffix(long, "\n"), "\n"), art...)
				}
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(client.Stuff(strings.Split(strings.Join(art, "\n"), "\n")))
				p.ExpectStatus(235, "IHAVE "+id)
			}
			p.ExpectCmd(205, "QUIT")

			mark := filepath.Join(t.TempDir(), "mark")
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark)
			out, err := s.TryRun("diloadfromspool", "-Q", "-a")
			if err != nil {
				t.Fatalf("diloadfromspool -Q -a: %v\n%s", err, out)
			}
			for _, id := range ids {
				if strings.Count(out, id) != 1 {
					t.Errorf("%s is listed %d times, want once\n%s", id, strings.Count(out, id), out)
				}
			}
			mapped, short, read := 0, 0, 0
			for _, l := range shimMarks(mark) {
				if strings.HasSuffix(l, " mapped") {
					mapped++
				} else if strings.HasSuffix(l, " short") {
					short++
				} else if _, v, ok := strings.Cut(l, " read "); ok {
					n, err := strconv.Atoi(v)
					if err != nil {
						t.Fatal(err)
					}
					read += n
				}
			}
			// the header lines of the two long articles are about 6 KB each, the bodies 210 and 420 KB
			if mapped != 0 || short != 2 || read < 12000 || read > 20000 {
				t.Errorf("%d mappings of the spool file, %d reads of more than 4093 bytes and %d bytes read, want 0, 2 and 12000 to 20000", mapped, short, read)
			}
		})
	}
}
