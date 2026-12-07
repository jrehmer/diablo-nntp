package e2e

// dreaderd: a command line that arrives in many small reads is kept in about its own
// length of buffers (dreaderd/mbuf.c MBReadLine).

import (
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// treeRSS returns the resident size in KB of pid and all its descendants, summed, from
// "ps -A -o pid,ppid,rss". ok is false when ps fails or does not list pid with a size.
func treeRSS(pid int) (sum int, ok bool) {
	out, err := exec.Command("ps", "-A", "-o", "pid,ppid,rss").Output()
	if err != nil {
		return 0, false
	}
	kids := map[int][]int{}
	rss := map[int]int{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		pp, err2 := strconv.Atoi(f[1])
		r, err3 := strconv.Atoi(f[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue // the header line
		}
		rss[p] = r
		kids[pp] = append(kids[pp], p)
	}
	if rss[pid] <= 0 {
		return 0, false
	}
	todo := []int{pid}
	for len(todo) > 0 {
		p := todo[0]
		todo = append(todo[1:], kids[p]...)
		sum += rss[p]
	}
	return sum, true
}

// TestReaderPartialLineBuffers sends a 64 KiB command line one byte per write
// (TCP_NODELAY, paced at about 8 KB/s, so dreaderd gets it in thousands of small
// reads), holds it unfinished, and measures the resident size of the dreaderd processes
// while the line is pending. Then it ends the line, which gets a 5xx reply, and the
// session goes on (DATE, QUIT). The growth must stay far below one 4 KB buffer per
// read: under 4 MiB for the 64 KiB line (about 64 KB is needed).
func TestReaderPartialLineBuffers(t *testing.T) {
	const (
		lineLen = 64 * 1024
		limitKB = 4 * 1024
		sendFor = 8 * time.Second // pace: lineLen bytes over about this long
		hold    = 1500 * time.Millisecond
		minN    = 4 // samples needed while the line is pending (about 38 at 250 ms)
	)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	pid := s.Proc.Pid()
	if _, ok := treeRSS(pid); !ok {
		t.Skipf("ps -A -o pid,ppid,rss gives no resident size for dreaderd (pid %d) here", pid)
	}

	c := s.Reader(t)
	c.ExpectCmd(111, "DATE") // the session is set up before the first sample
	if tc, ok := c.Conn.(*net.TCPConn); ok {
		tc.SetNoDelay(true) // Go's default; each one-byte write is its own segment
	}
	time.Sleep(300 * time.Millisecond)
	before, ok := treeRSS(pid)
	if !ok {
		t.Fatalf("ps gave the resident size of dreaderd (pid %d) at the start, but not for the baseline sample", pid)
	}

	// sample the resident size while the line comes in and is held; keep the largest
	var (
		mu   sync.Mutex
		peak = before
		n    int
	)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			if v, ok := treeRSS(pid); ok {
				mu.Lock()
				peak = max(peak, v)
				n++
				mu.Unlock()
			}
		}
	}()

	start := time.Now()
	one := []byte{'A'}
	for i := 0; i < lineLen; i++ {
		c.Conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
		if _, err := c.Conn.Write(one); err != nil {
			close(stop)
			<-done
			t.Fatalf("write of byte %d of the line: %v", i+1, err)
		}
		// a token bucket: sleep (about 1 ms at least, on illumos too) when ahead of the pace
		if time.Duration(i+1)*sendFor/lineLen > time.Since(start) {
			time.Sleep(time.Millisecond)
		}
	}
	sent := time.Since(start)
	time.Sleep(hold)
	close(stop)
	<-done
	// the held-line sample, taken after the last byte was sent and while the line is
	// still pending: it must succeed, so the growth from the whole line is measured even
	// when the sampler's samples were all taken early in the send
	held, ok := treeRSS(pid)
	if !ok {
		t.Fatalf("ps gave no resident size of dreaderd (pid %d) after the whole %d-byte line was sent and held: the growth was not measured",
			pid, lineLen)
	}
	peak = max(peak, held)
	n++
	growth := peak - before
	t.Logf("%d bytes in one-byte writes in %v, held %v: dreaderd resident size %d KB before, peak %d KB (%d samples), growth %d KB (%.1f bytes per byte sent)",
		lineLen, sent.Round(time.Millisecond), hold, before, peak, n, growth, float64(growth)*1024/lineLen)
	if n < minN {
		t.Fatalf("only %d resident-size samples of dreaderd (pid %d) succeeded while the line was pending, want at least %d: the growth was not measured",
			n, pid, minN)
	}
	if growth > limitKB && !asanBuild() { // ASan quarantine: see asanBuild
		t.Errorf("a pending %d-byte line sent one byte per write grew dreaderd by %d KB, want under %d KB (about one 4 KB buffer per read)",
			lineLen, growth, limitKB)
	}

	// end the line: an unknown command, answered 5xx; the session goes on
	c.MustSend("\r\n")
	code, line, err := c.ReadStatus()
	if err != nil || (code != 500 && code != 501) {
		t.Fatalf("the %d-byte line: %d %q err=%v, want 500 or 501", lineLen, code, line, err)
	}
	c.ExpectCmd(111, "DATE")
	c.ExpectCmd(205, "QUIT")
	if after, ok := treeRSS(pid); ok {
		t.Logf("after the line ended and QUIT: %d KB", after)
	}
}
