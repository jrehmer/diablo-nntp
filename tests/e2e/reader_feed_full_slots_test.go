package e2e

// D-587: while every reader slot (readerforks x readerthreads) was taken, dreaderd accepted
// nobody, so a header feed that had to connect again waited until a reader left, although its
// feed-only process (readerfeedforks) had room.

import (
	"bufio"
	"fmt"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// oneSlot is a reader site with one reader slot and a feed-only process.
func oneSlot(more map[string]string) map[string]string {
	m := map[string]string{"readerforks": "1", "readerthreads": "1", "readerfeedforks": "1"}
	for k, v := range more {
		m[k] = v
	}
	return m
}

// waitingReader is a client from ip that is connected and has got no greeting.
type waitingReader struct {
	ip string
	nc net.Conn
	br *bufio.Reader
}

// noGreeting connects from ip and checks that nothing comes within wait: no greeting, no 400,
// no close.
func noGreeting(t *testing.T, s *Site, ip string, wait time.Duration) *waitingReader {
	t.Helper()
	nc, br, line, err := rawDialFrom(t, s.Addr, ip, wait)
	if ne, ok := err.(net.Error); line != "" || !ok || !ne.Timeout() {
		t.Fatalf("reader from %s with all slots taken: %q (%v), want no answer yet", ip, line, err)
	}
	return &waitingReader{ip, nc, br}
}

// greeted wants the greeting within 10 s.
func (w *waitingReader) greeted(t *testing.T) {
	t.Helper()
	w.nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	if line, err := w.br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "20") {
		t.Fatalf("waiting reader from %s after a slot was free: %q (%v), want its greeting", w.ip, line, err)
	}
	fmt.Fprint(w.nc, "DATE\r\n") // stops readerinitialtimeout
	if line, err := w.br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "111") {
		t.Fatalf("DATE from %s: %q (%v)", w.ip, line, err)
	}
}

// stillWaiting checks that nothing comes within wait.
func (w *waitingReader) stillWaiting(t *testing.T, wait time.Duration) {
	t.Helper()
	w.nc.SetReadDeadline(time.Now().Add(wait))
	line, err := w.br.ReadString('\n')
	if ne, ok := err.(net.Error); line != "" || !ok || !ne.Timeout() {
		t.Fatalf("waiting reader from %s: %q (%v), want no answer yet", w.ip, line, err)
	}
}

// wantFeeds makes n feed connections from PeerIP, one after the other: each is greeted.
func wantFeeds(t *testing.T, s *Site, n int) {
	t.Helper()
	for i := range n {
		start := time.Now()
		nc, br, line, err := rawDialFrom(t, s.Addr, PeerIP, 5*time.Second)
		if err != nil || !strings.HasPrefix(line, "20") {
			t.Fatalf("feed connection %d with all reader slots taken: %q (%v) after %v, want a greeting",
				i+1, line, err, time.Since(start).Round(time.Millisecond))
		}
		fmt.Fprint(nc, "MODE STREAM\r\nQUIT\r\n")
		if lines, closed := readToClose(nc, br, 5*time.Second); len(lines) != 2 || !strings.HasPrefix(lines[0], "203") || !closed {
			t.Fatalf("feed connection %d: MODE STREAM and QUIT: %q, closed %v", i+1, lines, closed)
		}
	}
}

// slotStatus wants Act=want in the answer of drcmd status.
func slotStatus(t *testing.T, s *Site, want string) {
	t.Helper()
	if out := s.Run(t, "drcmd", "status"); !slices.Contains(strings.Fields(out), "Act="+want) {
		t.Errorf("drcmd status: %q, want Act=%s", strings.TrimSpace(out), want)
	}
}

// TestReaderFeedBesideFullReaders: the only reader slot is taken. A feed is greeted, again and
// again, also while other readers wait for the slot. The readers that wait get no answer; when
// the slot is free they are greeted in the order in which they came, without the one that has
// gone away meanwhile, and one that has sent a command too early keeps its place. The status
// counts none of them as active. The log has one line when the first of them has to wait and one
// when slots have been free for 10 seconds.
func TestReaderFeedBesideFullReaders(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(limitsAccess, "access 127.0.0.6 rpall\n", "readerdef st\n    status yes\nend\naccess 127.0.0.6 st\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Config: oneSlot(nil)})

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	wantFeeds(t, s, 3)
	var ws []*waitingReader
	for _, ip := range []string{"127.0.0.3", "127.0.0.4", "127.0.0.5"} {
		ws = append(ws, noGreeting(t, s, ip, 500*time.Millisecond))
		wantFeeds(t, s, 1)
	}
	slotStatus(t, s, "1/1")
	if _, _, line, err := rawDialFrom(t, s.Addr, "127.0.0.6", 5*time.Second); err != nil ||
		!strings.HasPrefix(line, "180 ") || !strings.HasSuffix(line, " act=1/1") {
		t.Errorf("status reply with one session and three readers waiting: %q (%v), want 180 ... act=1/1", line, err)
	}
	ws[1].nc.Close()
	fmt.Fprint(ws[2].nc, "DATE\r\n")
	ws[2].stillWaiting(t, 300*time.Millisecond)
	idle.ExpectCmd(205, "QUIT")
	ws[0].greeted(t)
	ws[2].stillWaiting(t, 500*time.Millisecond)
	wantFeeds(t, s, 1)
	ws[0].nc.Close()
	ws[2].greeted(t)
	wantFeeds(t, s, 1)

	ws[2].nc.Close()
	const taken, free = "all 1 reader slots are taken", "reader slots are free again, "
	testkit.WaitFor(t, 40*time.Second, "log line "+free, func() bool { return logLines(s, free) > 0 })
	// 4 when the first session had to wait too, for the end of the site's start-up check
	three, four := logLines(s, free+"3 readers had to wait"), logLines(s, free+"4 readers had to wait")
	if n := logLines(s, taken); n != 1 || three+four != 1 {
		t.Errorf("%d log lines with %q, %d with 3 readers and %d with 4, want one and one", n, taken, three, four)
	}
}

// TestReaderFullSlotsWaitLimit: with readerdnsqueue 3 three readers wait for the only slot and
// the next one gets a 400; a reader that goes away makes room for another. One address may have
// as many readers waiting as its maxconnperhost allows sessions. The feed is greeted all the time.
func TestReaderFullSlotsWaitLimit(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(limitsAccess, "maxconnperhost 3", "maxconnperhost 2", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Config: oneSlot(map[string]string{"readerdnsqueue": "3"})})
	const full = "400 " + PathHost + ": Global connection limit reached"

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	w1 := noGreeting(t, s, "127.0.0.5", 300*time.Millisecond)
	w2 := noGreeting(t, s, "127.0.0.5", 300*time.Millisecond)
	expectRefusal(t, s, "127.0.0.5", full) // two of this address wait
	w3 := noGreeting(t, s, "127.0.0.3", 300*time.Millisecond)
	expectRefusal(t, s, "127.0.0.4", full) // three wait
	wantFeeds(t, s, 3)

	w1.nc.Close()
	var w4 *waitingReader
	testkit.WaitFor(t, 10*time.Second, "room for another reader to wait", func() bool {
		nc, br, line, err := rawDialFrom(t, s.Addr, "127.0.0.4", 500*time.Millisecond)
		w4 = &waitingReader{"127.0.0.4", nc, br}
		return err != nil && line == ""
	})
	idle.ExpectCmd(205, "QUIT")
	for _, w := range []*waitingReader{w2, w3, w4} {
		w.greeted(t)
		w.nc.Close()
	}
}

// TestReaderLoginBesideWaitingReaders: a login goes through the main process and gives the slot
// back for that time. A reader that waits for a slot does not get it: every login is answered 281.
func TestReaderLoginBesideWaitingReaders(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(floodAccess, "access 127.0.0.1 userfred\n", "readerdef feed\n    feed yes\nend\n"+
		"access 127.0.0.1 userfred\naccess 127.0.0.3 rp\naccess "+PeerIP+" feed\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Config: oneSlot(nil)})

	for range 10 {
		c := s.Reader(t)
		c.ExpectCmd(381, "AUTHINFO USER fred")
		w := noGreeting(t, s, "127.0.0.3", 200*time.Millisecond)
		c.ExpectCmd(281, "AUTHINFO PASS fredspass")
		w.stillWaiting(t, 100*time.Millisecond)
		c.ExpectCmd(205, "QUIT")
		w.greeted(t)
		w.nc.Close()
	}
}

// TestReaderFullSlotsNoFeedForks: without feed-only processes dreaderd accepts nobody while the
// reader slots are taken; the next reader waits and is greeted when a slot is free.
func TestReaderFullSlotsNoFeedForks(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(map[string]string{"readerfeedforks": "0"})})

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	accepted := func() string {
		f := strings.Fields(s.Run(t, "drcmd", "status"))
		if len(f) == 0 || !strings.HasPrefix(f[0], "Connect=") {
			t.Fatalf("drcmd status: %q", f)
		}
		return f[0]
	}
	before := accepted()
	w := noGreeting(t, s, "127.0.0.3", time.Second)
	if after := accepted(); after != before {
		t.Errorf("connections accepted with all reader slots taken: %s, before %s", after, before)
	}
	idle.ExpectCmd(205, "QUIT")
	w.greeted(t)
}

// TestReaderWaitingSlotChanges: readers wait for the only slot while the server changes. A
// second slot (drcmd config readerthreads 2) goes to the first of them. One that a new
// dreader.access does not let in any more gets its 502 when it is its turn, and the next one is
// greeted. When the reader process dies, the one that takes its place serves the next. When
// dreaderd exits, the last one gets a 400 and is disconnected.
func TestReaderWaitingSlotChanges(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(nil)})

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	w3 := noGreeting(t, s, "127.0.0.3", 300*time.Millisecond)
	w4 := noGreeting(t, s, "127.0.0.4", 300*time.Millisecond)
	w5 := noGreeting(t, s, "127.0.0.5", 300*time.Millisecond)
	w6 := noGreeting(t, s, "127.0.0.6", 300*time.Millisecond)

	s.Run(t, "drcmd", "config", "readerthreads", "2")
	w3.greeted(t)
	w4.stillWaiting(t, 300*time.Millisecond)
	slotStatus(t, s, "2/2")

	renameAccess(t, s, strings.Replace(limitsAccess, "access 127.0.0.4 rp\n", "", 1))
	testkit.WaitFor(t, 30*time.Second, "the new dreader.access", func() bool {
		nc, _, line, _ := rawDialFrom(t, s.Addr, "127.0.0.4", 300*time.Millisecond)
		nc.Close()
		return strings.HasPrefix(line, "502 ")
	})
	w4.stillWaiting(t, 100*time.Millisecond)
	idle.ExpectCmd(205, "QUIT")
	if lines, closed := readToClose(w4.nc, w4.br, 10*time.Second); len(lines) != 1 || !strings.HasPrefix(lines[0], "502 ") || !closed {
		t.Fatalf("waiting reader that may not connect any more: %q, closed %v; want a 502 and the close", lines, closed)
	}
	w5.greeted(t)
	wantFeeds(t, s, 1)

	w1 := noGreeting(t, s, "127.0.0.1", 300*time.Millisecond)
	w0 := noGreeting(t, s, "127.0.0.1", 300*time.Millisecond)
	signalReader(t, s, readerPids(t, s, 1)[0], syscall.SIGKILL)
	w6.nc.SetReadDeadline(time.Now().Add(30 * time.Second)) // an idle main process looks for lost ones every 10 s
	w6.br.Peek(1)
	w6.greeted(t)
	w1.greeted(t)
	slotStatus(t, s, "2/2")
	wantFeeds(t, s, 1)

	if out, err := s.TryRun("drcmd", "exit"); err != nil {
		t.Fatalf("drcmd exit: %v: %s", err, out)
	}
	if lines, closed := readToClose(w0.nc, w0.br, 10*time.Second); len(lines) != 1 || !strings.HasPrefix(lines[0], "400 ") || !closed {
		t.Fatalf("waiting reader when dreaderd exits: %q, closed %v; want a 400 and the close", lines, closed)
	}
}
