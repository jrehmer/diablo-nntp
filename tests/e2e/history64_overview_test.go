package e2e

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHistory64Overview (D-767): a feeder, dnewslink and a reader whose articles come from that
// feeder. While articles come in, dhisexpire -a changes the feeder's history from one width to the
// other and back. After each change every accepted article must be once in OVER and HDR, in the order
// it was sent, and ARTICLE by number and by Message-ID must give its body. Then, in both formats:
// dcancel -h takes the article away and leaves its overview line, dhisctl -u brings it back. At
// the end the spool directories are removed, dexpire -o writes its list, the history changes its format again, and
// dexpireover -o takes exactly the listed articles out of the overview: an article that the
// feeder never had stays.
func TestHistory64Overview(t *testing.T) {
	feeds := GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    addgroup *
    headfeed on
end
`
	for _, method := range []string{"hash", "siphash"} {
		t.Run(method, func(t *testing.T) {
			f := NewSite(t, SiteOptions{Newsfeeds: feeds, Config: map[string]string{"historyindex": "32", "msgidhash": method}})
			r := NewReaderSite(t, ReaderOptions{SpoolAddr: f.Addr, Config: map[string]string{"msgidhash": method}})
			hist := filepath.Join(f.Dir, "dhistory")
			wide := filepath.Join(f.Dir, "wide.config")
			f.WriteFile(t, "wide.config", f.ReadFile(t, "diablo.config")+"\nhistoryindex 64\n")
			convert := func(to int) error {
				args := []string{"-a", hist}
				if to == 64 {
					args = append([]string{"-C", wide}, args...)
				}
				out, err := f.TryRun("dhisexpire", args...)
				if err != nil {
					return fmt.Errorf("dhisexpire to %d: %v\n%s", to, err, out)
				}
				return nil
			}
			width := func(want int) {
				t.Helper()
				if got := histMagic(t, hist) == 0xa1b2c3d6; got != (want == 64) {
					t.Fatalf("the history is version 4: %v, want historyindex %d", got, want)
				}
			}
			_, rport, err := net.SplitHostPort(r.Addr)
			if err != nil {
				t.Fatal(err)
			}
			// expired records, so that a change takes a while
			var dump strings.Builder
			for i := 1; i <= 200000; i++ {
				fmt.Fprintf(&dump, "DUMP %08x.00000011.0003 gm=%d ex=16484 boff=0 bsize=0\n", i, time.Now().Unix()/60)
			}
			head := ""
			if method == "siphash" {
				head = "MSGIDHASH siphash\n"
			}
			if out, stderr, err := runWithStdin(f, head+dump.String(), "diload", hist); err != nil {
				t.Fatalf("diload: %v %s %s", err, out, stderr)
			}
			p := f.Peer(t)
			var ids []string
			queued := 0
			send := func() {
				t.Helper()
				id := msgID(t)
				n := len(ids) + 1
				if code := offer(t, p, id, newArticle(id, "e2e.test", fmt.Sprintf("subject %d", n), fmt.Sprintf("body %d", n))); code != 235 {
					t.Fatalf("IHAVE of article %d: %d", n, code)
				}
				ids = append(ids, id)
				queued++
			}
			c := r.Reader(t)
			check := func(what string) {
				t.Helper()
				f.waitQueue(t, "reader", queued)
				f.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", rport, "-H", "-B", PeerIP)
				queued = 0
				waitGroup(t, r, fmt.Sprintf("211 %d 1 %d", len(ids), len(ids)))
				c.ExpectCmd(211, "GROUP e2e.test")
				c.ExpectCmd(224, "OVER 1-%d", len(ids)+100)
				over := c.ReadDotLines()
				c.ExpectCmd(225, "HDR Subject 1-%d", len(ids)+100)
				hdr := c.ReadDotLines()
				if len(over) != len(ids) || len(hdr) != len(ids) {
					t.Fatalf("%s: %d lines of OVER and %d of HDR, want %d", what, len(over), len(hdr), len(ids))
				}
				for i, id := range ids {
					if !strings.HasPrefix(over[i], fmt.Sprintf("%d\tsubject %d\t", i+1, i+1)) || !strings.Contains(over[i], "\t"+id+"\t") {
						t.Fatalf("%s: line %d of OVER: %q, want %s", what, i+1, over[i], id)
					}
					if want := fmt.Sprintf("%d subject %d", i+1, i+1); hdr[i] != want {
						t.Fatalf("%s: HDR %q, want %q", what, hdr[i], want)
					}
					for _, arg := range []string{fmt.Sprint(i + 1), id} {
						c.ExpectCmd(220, "ARTICLE %s", arg)
						if art := c.ReadDotLines(); art[len(art)-1] != fmt.Sprintf("body %d", i+1) {
							t.Fatalf("%s: ARTICLE %s ends with %q, want body %d", what, arg, art[len(art)-1], i+1)
						}
					}
				}
			}
			for i := 0; i < 5; i++ {
				send()
			}
			check("before")
			for _, to := range []int{64, 32} {
				done, from := make(chan error, 1), len(ids)
				go func() { done <- convert(to) }()
				for run := true; run; {
					if len(ids) < from+150 { // the index of the group has 512 places
						send()
					}
					select {
					case err := <-done:
						if err != nil {
							t.Fatal(err)
						}
						run = false
					case <-time.After(5 * time.Millisecond):
					}
				}
				send()
				width(to)
				for _, id := range ids {
					p.ExpectCmd(435, "IHAVE %s", id)
				}
				check(fmt.Sprintf("after the change to %d", to))
				t.Logf("historyindex %d: %d articles, %d during the change", to, len(ids), len(ids)-from-1)

				dcancelRun(t, f, ids[2]+"\n", "-h", "-v")
				if code, line := c.Cmd("ARTICLE %s", ids[2]); code != 430 {
					t.Fatalf("ARTICLE after dcancel -h: %s", line)
				}
				c.ExpectCmd(224, "OVER 3")
				if got := c.ReadDotLines(); len(got) != 1 || !strings.Contains(got[0], ids[2]) {
					t.Fatalf("OVER 3 after dcancel -h: %q", got)
				}
				f.Run(t, "dhisctl", "-u", hist, ids[2])
				check(fmt.Sprintf("after dhisctl -u with %d", to))
			}
			p.ExpectCmd(205, "QUIT")

			// one that only the reader has
			own := msgID(t)
			feedRaw(t, r, []string{own}, [][]string{newArticle(own, "e2e.test", "own", "body")}, false)
			waitGroup(t, r, fmt.Sprintf("211 %d 1 %d", len(ids)+1, len(ids)+1))
			dirs, err := filepath.Glob(filepath.Join(f.Dir, "spool", "news", "D.*"))
			if err != nil || len(dirs) == 0 {
				t.Fatalf("no spool directories: %v", err)
			}
			newerSpoolDir(t, f) // without one dexpire takes the spool for a disk that is not mounted
			for _, d := range dirs {
				if err := os.RemoveAll(d); err != nil {
					t.Fatal(err)
				}
			}
			list := func(s *Site) string {
				return filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "db")), "dexpover.dat")
			}
			if err := convert(64); err != nil {
				t.Fatal(err)
			}
			width(64)
			out := f.Run(t, "dexpire", "-a", "-o", "-h1", "-v")
			b, err := os.ReadFile(list(f))
			if err != nil || len(b) != 8*len(ids) {
				t.Fatalf("dexpire -o wrote %d octets (%v), want 8 for each of %d articles\n%s", len(b), err, len(ids), out)
			}
			if err := convert(32); err != nil {
				t.Fatal(err)
			}
			width(32)
			if err := os.WriteFile(list(r), b, 0o644); err != nil {
				t.Fatal(err)
			}
			out = expireOver(t, r, "-o", "-v")
			c.ExpectCmd(224, "XOVER 1-%d", len(ids)+100)
			if got := c.ReadDotLines(); len(got) != 1 || !strings.Contains(got[0], own) {
				t.Fatalf("after dexpireover -o: %d lines %.300q, want only %s\n%s", len(got), got, own, out)
			}
			for _, id := range ids {
				if exp, ok := histExp(t, f, hist, id); !ok || exp&0x4000 == 0 {
					t.Fatalf("%s: exp %#x found %v, want it expired in the history", id, exp, ok)
				}
			}
		})
	}
}
