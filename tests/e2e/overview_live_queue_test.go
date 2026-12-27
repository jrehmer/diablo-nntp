package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// Observe the replies to a real dnewslink without changing its queue logic.
// The first pass has no writer. Closing the queue file or returning success
// from the link does not by itself prove that any article was delivered.
func TestSQLiteLiveRetry(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite and offline converter")
	}
	for _, tc := range []struct{ name, flag, code string }{
		{"check", "", "431"}, {"direct", "-I", "400"}, {"ihave", "-i", "436"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const label = "reader"
			feeds := GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    headfeed on
    addgroup *
end
`
			feeder := NewSite(t, SiteOptions{Newsfeeds: feeds})
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, NoStart: true, Config: map[string]string{"readerfeedforks": "2", "readergrouphash": "crc", "hash": "crc", "readerautoaddtoactive": "off"}})
			writer := filepath.Join(s.Bin, "doverwriter")
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			snap, db := filepath.Join(dir, "snapshot"), filepath.Join(dir, "live")
			active := filepath.Join(s.Dir, "dactive.kp")
			for _, act := range []string{"convert", "verify"} {
				out, err := exec.Command("python3", tool, act, "--layout", "crc", "--hash", "crc", "--active", active, "--group-root", filepath.Join(s.Dir, "spool", "group"), "--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"), "--exporter", filepath.Join(s.Bin, "doverstore-export"), snap).CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v %s", act, err, out)
				}
			}
			if out, err := exec.Command(writer, "init", snap, db).CombinedOutput(); err != nil {
				t.Fatalf("writer init %v %s", err, out)
			}
			conf, err := os.ReadFile(filepath.Join(s.Dir, "diablo.config"))
			if err != nil {
				t.Fatal(err)
			}
			s.WriteFile(t, "diablo.config", string(conf)+"\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n")
			stop := startOverviewWriter(t, writer, db)
			startReader(t, s, s.Addr)
			const n = 32
			ids := make([]string, n)
			p := feeder.Peer(t)
			for k := range ids {
				ids[k] = msgID(t)
				p.ExpectCmd(335, "IHAVE %s", ids[k])
				p.MustSend(client.Stuff(newArticle(ids[k], "e2e.test,e2e.other", fmt.Sprintf("crosspost %d", k), "body "+ids[k], ".dot")))
				p.ExpectStatus(235, "transfer")
			}
			p.ExpectCmd(205, "QUIT")
			feeder.waitQueue(t, label, n)
			stop()
			link := func(addr string) (string, error) {
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"-b", label, "-h", "127.0.0.1", "-P", port, "-H", "-B", PeerIP, "-w", "1", "-t", "6", "-M", "12", "-Aall"}
				if tc.flag != "" {
					args = append(args, tc.flag)
				}
				return feeder.TryRun("dnewslink", args...)
			}
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			events := make(chan []string, 1)
			go func() {
				var ev []string
				defer func() { events <- ev }()
				f, e := l.Accept()
				if e != nil {
					return
				}
				defer f.Close()
				l.Close()
				d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(PeerIP)}, Timeout: 4 * time.Second}
				r, e := d.Dial("tcp4", s.Addr)
				if e != nil {
					return
				}
				f.SetDeadline(time.Now().Add(20 * time.Second))
				r.SetDeadline(time.Now().Add(20 * time.Second))
				copied := make(chan struct{})
				go func() { defer close(copied); io.Copy(r, f); r.(*net.TCPConn).CloseWrite() }()
				defer func() { r.Close(); f.Close(); <-copied }()
				br := bufio.NewReader(r)
				for {
					line, e := br.ReadString('\n')
					if e != nil {
						return
					}
					if _, e = io.WriteString(f, line); e != nil {
						return
					}
					ev = append(ev, strings.TrimSpace(line))
				}
			}()
			out, err := link(l.Addr().String())
			l.Close()
			var replies []string
			select {
			case replies = <-events:
			case <-time.After(22 * time.Second):
				t.Fatal("no reply audit")
			}
			seen := false
			for _, rep := range replies {
				code, _, _ := strings.Cut(rep, " ")
				if code == "239" || code == "235" {
					t.Fatalf("acknowledged during outage: %q", rep)
				}
				if code == tc.code {
					seen = true
				}
			}
			if !seen {
				t.Fatalf("want %s, got %v link=%v %.360s", tc.code, replies, err, out)
			}
			kept := feeder.queue(t, label)
			if len(kept) != n {
				t.Fatalf("retained %d, want %d", len(kept), n)
			}
			for _, id := range ids {
				if strings.Count(strings.Join(kept, "\n"), id) != 1 {
					t.Fatalf("pending ID %s not unique", id)
				}
			}
			stop = startOverviewWriter(t, writer, db)
			if out, err = link(s.Addr); err != nil {
				t.Fatalf("replay %v %.520s", err, out)
			}
			if q := feeder.queue(t, label); len(q) != 0 {
				t.Fatalf("post-replay queue %v", q)
			}
			stop()
			startOverviewWriter(t, writer, db)
			c := s.Reader(t)
			for _, group := range []string{"e2e.test", "e2e.other"} {
				c.ExpectCmd(211, "GROUP %s", group)
				c.ExpectCmd(224, "OVER 1-200")
				rows := c.ReadDotLines()
				if len(rows) != n {
					t.Fatalf("group=%s got %d expected %d", group, len(rows), n)
				}
				for _, id := range ids {
					if strings.Count(strings.Join(rows, "\n"), "\t"+id+"\t") != 1 {
						t.Fatalf("bad occurrence count %s", id)
					}
				}
			}
			for _, id := range ids {
				c.ExpectCmd(222, "BODY %s", id)
				got := c.ReadDotLines()
				if len(got) != 2 || got[0] != "body "+id || got[1] != ".dot" {
					t.Fatalf("body mismatch %s", id)
				}
			}
			c.ExpectCmd(205, "QUIT")
			t.Logf("response=%s verified=%d memberships=%d queue=0", tc.code, n, n*2)
		})
	}
}
