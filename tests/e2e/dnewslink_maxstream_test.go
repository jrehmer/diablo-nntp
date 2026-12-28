package e2e

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// streamPeer takes a streaming feed. On each connection it first answers nothing until dnewslink has
// sent nothing more for half a second: then as many offers are open as dnewslink allows.
type streamPeer struct {
	later bool // 431 to the first offer of each article
	lose  bool // the first connection ends with all offers open but ten
	stall bool // small buffers, and it stops reading for two seconds with nearly all answers unsent

	mu     sync.Mutex
	conns  int
	most   int            // the most offers open at once
	offers map[string]int // CHECK and TAKETHIS lines
	taken  map[string]int // articles stored
	failed string
}

func (p *streamPeer) answer(cmd, id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offers[id]++
	later, have := p.later && p.offers[id] == 1, p.taken[id] > 0
	switch {
	case later:
		return "431 " + id
	case cmd == "CHECK" && have:
		return "438 " + id
	case cmd == "CHECK":
		return "238 " + id
	case have:
		return "439 " + id
	}
	p.taken[id]++
	return "239 " + id
}

func (p *streamPeer) serve(c net.Conn) {
	defer c.Close()
	p.mu.Lock()
	p.conns++
	first := p.conns == 1
	p.mu.Unlock()
	if p.stall {
		_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		_ = c.(*net.TCPConn).SetReadBuffer(65536)
	}
	r := bufio.NewReaderSize(c, 4096)
	fmt.Fprintf(c, "200 peer\r\n")
	var open []string // answers not sent yet
	hold, pauses := true, 0
	for {
		if hold && len(open) > 0 {
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			_, err := r.Peek(1)
			_ = c.SetReadDeadline(time.Time{})
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				pauses++
				p.mu.Lock()
				p.most = max(p.most, len(open))
				p.mu.Unlock()
				if p.lose && first && pauses == 2 {
					return
				}
				n := len(open)
				if p.lose && first || p.stall {
					n = min(n, 10)
				}
				fmt.Fprint(c, strings.Join(open[:n], ""))
				open = open[n:]
				hold = p.lose && first
				if p.stall {
					time.Sleep(2 * time.Second) // dnewslink is in the middle of an article now
					_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
					for _, a := range open {
						if _, err := fmt.Fprint(c, a); err != nil {
							p.mu.Lock()
							p.failed = "deadlock: dnewslink sends and does not take the answers: " + err.Error()
							p.mu.Unlock()
							return
						}
					}
					_ = c.SetWriteDeadline(time.Time{})
					open = nil
				}
				continue
			} else if err != nil {
				return
			}
		}
		line, err := r.ReadString('\n')
		f := strings.Fields(line)
		if err != nil || len(f) == 0 {
			return
		}
		switch cmd := strings.ToUpper(f[0]); cmd {
		case "MODE":
			fmt.Fprintf(c, "%s\r\n", map[bool]string{true: "203 streaming", false: "250 ok"}[strings.EqualFold(f[1], "stream")])
		case "QUIT":
			fmt.Fprintf(c, "205 bye\r\n")
			return
		case "TAKETHIS":
			for l := ""; l != ".\r\n"; {
				if l, err = r.ReadString('\n'); err != nil {
					return
				}
			}
			fallthrough
		case "CHECK":
			if open = append(open, p.answer(cmd, f[1])+"\r\n"); !hold {
				fmt.Fprint(c, open[0])
				open = nil
			}
		default:
			fmt.Fprintf(c, "500 what\r\n")
		}
	}
}

// TestDnewslinkMaxstream (D-691): dnewslink has as many offers open as -M says, up to 128, and loses no
// article with a full window: the peer defers all, the connection ends, or the peer stops reading while
// dnewslink sends an article. Before D-691 the most was 16.
func TestDnewslinkMaxstream(t *testing.T) {
	const total = 300
	for _, tc := range []struct {
		name  string
		args  string
		peer  *streamPeer
		idLen int // length of the Message-IDs
		size  int // of the article body
		open  int // offers open at once
	}{
		{name: "default", open: 16},
		{name: "1", args: "-M 1", open: 1},
		{name: "5", args: "-M 5", open: 5},
		{name: "16", args: "-M 16", open: 16},
		{name: "128", args: "-M 128", open: 128},
		{name: "more than the maximum", args: "-M 1000", open: 128},
		{name: "128, takethis only", args: "-M 128 -I", open: 128},
		{name: "head feed", args: "-M 128 -H", open: 128},
		{name: "realtime", args: "-M 128 -r", open: 128},
		{name: "later", args: "-M 128", peer: &streamPeer{later: true}, open: 128},
		{name: "later, takethis only", args: "-M 128 -I", peer: &streamPeer{later: true}, open: 128},
		{name: "connection lost", args: "-M 128", peer: &streamPeer{lose: true}, open: 128},
		{name: "connection lost, takethis only", args: "-M 128 -I", peer: &streamPeer{lose: true}, open: 128},
		{name: "peer stops reading", args: "-M 128 -R 1 -T 65536", peer: &streamPeer{stall: true}, size: 200000, open: 128},
		{name: "peer stops reading, takethis only", args: "-M 128 -R 1 -T 65536 -I", peer: &streamPeer{stall: true}, size: 200000, open: 128},
		// the Message-IDs of all open offers together have a limit too, 56 bytes for each place
		{name: "long Message-IDs", args: "-M 128", idLen: 249, open: 29},
		{name: "long Message-IDs, peer stops reading", args: "-M 128 -R 1 -T 65536", peer: &streamPeer{stall: true}, idLen: 249, size: 200000, open: 29},
		{name: "long Message-IDs, 16", args: "-M 16", idLen: 249, open: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			dir := filepath.Join(s.Dir, "spool", "news", "D.00000001")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			art := "Path: e2e.test\nNewsgroups: e2e.test\n\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 1+tc.size/100)
			if err := os.WriteFile(filepath.Join(dir, "B.0001"), []byte(art+"\x00"), 0o644); err != nil {
				t.Fatal(err)
			}
			var ids []string
			var q strings.Builder
			for i := 0; i < total; i++ {
				id := fmt.Sprintf("m%03d", i)
				id = "<" + id + strings.Repeat("x", max(0, tc.idLen-len("<@e2e.test>")-len(id))) + "@e2e.test>"
				ids = append(ids, id)
				fmt.Fprintf(&q, "D.00000001/B.0001 %s 0,%d\n", id, len(art))
			}
			p := tc.peer
			if p == nil {
				p = &streamPeer{}
			}
			p.offers, p.taken = map[string]int{}, map[string]int{}
			if p.lose { // it has these: answered offers, so dnewslink connects again
				for _, id := range ids[:5] {
					p.taken[id] = 1
				}
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go p.serve(c)
				}
			}()
			args := append([]string{"-N", "1", "-h", "127.0.0.1", "-P", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port),
				"-t", "20", "-w", "1"}, strings.Fields(tc.args)...)
			all := func() bool {
				p.mu.Lock()
				defer p.mu.Unlock()
				return len(p.taken) == total
			}
			dq := func(name string) string { return filepath.Join(s.Dir, "dqueue", name) }
			write := func(name, text string) {
				if err := os.WriteFile(dq(name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			log := ""
			if tc.name == "realtime" {
				write("out", q.String())
				_, out, done := startDnewslink(t, s, nil, append(args, "-b", "out")...)
				testkit.WaitFor(t, 20*time.Second, "all articles", all)
				// a new queue file, as dspoolout makes it, ends the run
				if err := os.Rename(dq("out"), dq("out.S00000")); err != nil {
					t.Fatal(err)
				}
				write(".out.seq", fmt.Sprintf("%5d %5d %08x\n", 0, 1, time.Now().Unix()))
				write("out", "")
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("dnewslink has not ended after the rotation")
				}
				log = out.String()
			} else {
				write("out.S00000", q.String())
				log, err = s.TryRun("dnewslink", append(args, "-S", "0", "-b", "out.S%05d")...)
				if err != nil {
					t.Errorf("dnewslink: %v", err)
				}
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.failed != "" {
				t.Error(p.failed)
			}
			if p.most != tc.open {
				t.Errorf("%d offers open at once, want %d", p.most, tc.open)
			}
			// 431 to TAKETHIS while dnewslink sends the deferred articles again: it stays in the queue
			left := map[string]int{}
			for _, line := range strings.Split(dnlQueue(t, s, "out.S00000"), "\n") {
				if f := strings.Fields(line); len(f) > 1 {
					left[f[1]]++
				}
			}
			queued := 0
			for _, id := range ids {
				n := left[id]
				queued += n
				if p.taken[id]+n != 1 {
					t.Errorf("article %.20s taken %d times in %d offers, %d times in the queue: want 1 in all", id, p.taken[id], p.offers[id], n)
				}
			}
			if queued > 0 && tc.name != "later, takethis only" {
				t.Errorf("%d articles left in the queue", queued)
			}
			if t.Failed() {
				t.Logf("%d connections\n%.3000s", p.conns, log)
			}
		})
	}
}
