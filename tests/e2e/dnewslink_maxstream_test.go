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
	now   bool // small buffers, and it sends each answer before it reads on
	text  int  // length of the text after the Message-ID in each answer

	mu     sync.Mutex
	conns  int
	most   int            // the most offers open at once
	offers map[string]int // CHECK and TAKETHIS lines
	sent   map[string]int // TAKETHIS lines
	taken  map[string]int // articles stored
	failed string
}

func (p *streamPeer) answer(cmd, id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offers[id]++
	if cmd == "TAKETHIS" {
		p.sent[id]++
	}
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

// send sends one answer. dnewslink has to take it, also while it sends an article.
func (p *streamPeer) send(c net.Conn, a string) bool {
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := fmt.Fprint(c, a)
	if err != nil {
		p.mu.Lock()
		p.failed = "deadlock: dnewslink sends and does not take the answers: " + err.Error()
		p.mu.Unlock()
	}
	return err == nil
}

func (p *streamPeer) serve(c net.Conn) {
	defer c.Close()
	p.mu.Lock()
	p.conns++
	first := p.conns == 1
	p.mu.Unlock()
	if p.stall || p.now {
		_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		_ = c.(*net.TCPConn).SetReadBuffer(65536)
	}
	r := bufio.NewReaderSize(c, 4096)
	fmt.Fprintf(c, "200 peer\r\n")
	var open []string // answers not sent yet
	hold, pauses := !p.now, 0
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
					for _, a := range open {
						if !p.send(c, a) {
							return
						}
					}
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
			a := p.answer(cmd, f[1])
			if p.text > 0 {
				a += " " + strings.Repeat("t", p.text)
			}
			if open = append(open, a+"\r\n"); !hold {
				if !p.send(c, open[0]) {
					return
				}
				open = nil
			}
		default:
			fmt.Fprintf(c, "500 what\r\n")
		}
	}
}

// smallBufferSource is an LD_PRELOAD shim: SO_RCVBUF is always 4096, and stderr gets what the system made of it.
const smallBufferSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <stdio.h>
#include <sys/socket.h>
int setsockopt(int fd, int level, int name, const void *val, socklen_t len)
{
	int (*real)(int, int, int, const void *, socklen_t) =
	    (int (*)(int, int, int, const void *, socklen_t))dlsym(RTLD_NEXT, "setsockopt");
	int n = 4096, r;
	socklen_t l = sizeof(n);
	if (level != SOL_SOCKET || name != SO_RCVBUF)
		return real(fd, level, name, val, len);
	r = real(fd, level, name, &n, sizeof(n));
	if (getsockopt(fd, level, name, &n, &l) == 0)
		fprintf(stderr, "shim: receive buffer %d\n", n);
	return r;
}
`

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
		open  int // offers open at once, 0: not known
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
		// answers of about 500 octets, the largest are 512 (RFC 3977 3.1): together more than the
		// buffers hold, as dnewslink gets a receive buffer of 4096
		{name: "answers with text", args: "-M 128 -R 1 -T 65536", peer: &streamPeer{stall: true, text: 480}, size: 200000, open: 128},
		{name: "answers with text, takethis only", args: "-M 128 -R 1 -T 65536 -I", peer: &streamPeer{now: true, text: 480}, size: 200000},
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
			p.offers, p.sent, p.taken = map[string]int{}, map[string]int{}, map[string]int{}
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
			if p.text > 0 {
				s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "smallbuffer", smallBufferSource)))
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
			if !p.lose && p.conns != 1 {
				t.Errorf("%d connections, want 1", p.conns)
			}
			if p.text > 0 {
				got := 0
				if _, a, ok := strings.Cut(log, "shim: receive buffer "); ok {
					_, _ = fmt.Sscan(a, &got)
				}
				if t.Logf("receive buffer of dnewslink: %d", got); got == 0 || got > 16384 {
					t.Errorf("no small receive buffer: the case shows nothing")
				}
			}
			if b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "general.log")); !strings.Contains(string(b), "final secs=") {
				t.Errorf("no summary of dnewslink in general.log")
			} else if strings.Contains(string(b), "timeout") {
				t.Error("dnewslink reports a timeout")
			}
			if tc.open > 0 && p.most != tc.open {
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
				// a retry is right only after a 431 to TAKETHIS or a lost connection
				if n := p.sent[id]; n != 1 && !p.lose && tc.name != "later, takethis only" {
					t.Errorf("article %.20s sent %d times, want 1", id, n)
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

// waitSignalSource is an LD_PRELOAD shim: the first read() that gives the single byte "2" raises SIGTERM
// before it returns. So the signal does not end a poll(): it comes while dnewslink reads what came in.
const waitSignalSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <signal.h>
#include <stdio.h>
#include <sys/types.h>
#include <unistd.h>

ssize_t
read(int fd, void *buf, size_t len)
{
    static ssize_t (*real)(int, void *, size_t);
    static int done;
    ssize_t n;

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    n = real(fd, buf, len);
    if (n == 1 && *(char *)buf == '2' && !done) {
	done = 1;
	fprintf(stderr, "shim: SIGTERM\n");
	raise(SIGTERM);
    }
    return n;
}

#ifdef __GLIBC__
ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}
#endif
`

// TestDnewslinkWriteTimeoutWithAnswers (D-691): dnewslink reads what the peer sends while it waits to
// write. A peer that takes nothing and sends a byte each second must not keep it waiting: -t 3 counts, and
// with -t 600 a SIGTERM that comes just when it reads such a byte ends it.
func TestDnewslinkWriteTimeoutWithAnswers(t *testing.T) {
	t.Run("timeout", func(t *testing.T) { testWriteWithAnswers(t, "3", "write timeout", 2*time.Second, 10*time.Second) })
	t.Run("SIGTERM", func(t *testing.T) { testWriteWithAnswers(t, "600", "Terminated with signal", 0, 5*time.Second) })
}

func testWriteWithAnswers(t *testing.T, wait, want string, least, most time.Duration) {
	s := NewSite(t, SiteOptions{NoStart: true})
	dir := filepath.Join(s.Dir, "spool", "news", "D.00000001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	art := "Path: e2e.test\nNewsgroups: e2e.test\n\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 20000)
	if err := os.WriteFile(filepath.Join(dir, "B.0001"), []byte(art+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	q := fmt.Sprintf("D.00000001/B.0001 <w1@e2e.test> 0,%d\nD.00000001/B.0001 <w2@e2e.test> 0,%d\n", len(art), len(art))
	if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", "out.S00000"), []byte(q), 0o644); err != nil {
		t.Fatal(err)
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
			_ = c.(*net.TCPConn).SetReadBuffer(65536)
			fmt.Fprintf(c, "200 peer\r\n")
			_, _ = c.Read(make([]byte, 100)) // MODE STREAM
			fmt.Fprintf(c, "203 streaming\r\n")
			for i := 0; i < 15 && err == nil; i++ {
				time.Sleep(time.Second)
				_, err = c.Write([]byte("2"))
			}
			c.Close()
		}
	}()
	if least == 0 {
		s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "waitsignal", waitSignalSource)))
	}
	start := time.Now()
	out, err := s.TryRun("dnewslink", "-N", "1", "-S", "0", "-b", "out.S%05d", "-h", "127.0.0.1", "-P",
		strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), "-t", wait, "-w", "1", "-I", "-T", "65536")
	took := time.Since(start)
	t.Logf("%v, err %v\n%s", took, err, out)
	if err != nil {
		t.Errorf("dnewslink: %v", err)
	}
	log, _ := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
	if least == 0 && !strings.Contains(out, "shim: SIGTERM") {
		t.Errorf("the scenario did not develop: no signal at a byte of the peer")
	}
	if !strings.Contains(string(log), want) || took < least || took > most {
		t.Errorf("want %q in general.log and an end after %v to %v:\n%s", want, least, most, log)
	}
	left := dnlQueue(t, s, "out.S00000")
	for _, id := range []string{"<w1@e2e.test>", "<w2@e2e.test>"} {
		if strings.Count(left, id) != 1 {
			t.Errorf("%s is %d times in the queue, want 1: %.300q", id, strings.Count(left, id), left)
		}
	}
}
