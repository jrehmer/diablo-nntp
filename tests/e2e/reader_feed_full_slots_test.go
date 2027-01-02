package e2e

// D-587: while every reader slot (readerforks x readerthreads) was taken, dreaderd accepted
// nobody, so a header feed that had to connect again waited until a reader left, although its
// feed-only process (readerfeedforks) had room.

import (
	"bufio"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/proc"
)

// oneSlot is a reader site with one reader slot and a feed-only process. It has no limit for
// the first command (10 s by default): the tests are not about it, and a test program that is
// held up between the greeting and its command would get a 400.
func oneSlot(more map[string]string) map[string]string {
	m := map[string]string{"readerforks": "1", "readerthreads": "1", "readerfeedforks": "1", "readerinitialtimeout": "0"}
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
	fmt.Fprint(w.nc, "DATE\r\n")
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
	const taken, free = "all 1 reader slots are taken", "reader slots are free again: "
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

// TestReaderWaitingSlotChanges: both slots are taken and readers wait while the server changes.
// The first slot that is free goes to the first of them. One that a new
// dreader.access does not let in any more gets its 502 when it is its turn, and the next one is
// greeted. When the reader process dies, the one that takes its place serves the next. When
// dreaderd exits, the last one gets a 400 and is disconnected.
func TestReaderWaitingSlotChanges(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(map[string]string{"readerthreads": "2"})})

	open := openSessions(t, s, "127.0.0.1", 2)
	idle := open[0]
	w3 := noGreeting(t, s, "127.0.0.3", 300*time.Millisecond)
	w4 := noGreeting(t, s, "127.0.0.4", 300*time.Millisecond)
	w5 := noGreeting(t, s, "127.0.0.5", 300*time.Millisecond)
	w6 := noGreeting(t, s, "127.0.0.6", 300*time.Millisecond)

	open[1].ExpectCmd(205, "QUIT")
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

// TestReaderWaitingSentAndClosed: readers that wait for the only slot send commands too early
// and shut down their side of the connection. They keep their places, also when they only have
// done sending (nc -N), and get their answers, until another reader needs a place: then the
// oldest of them gives its own up. That holds for the limit of the queue (readerdnsqueue 3) and
// for that of an address (maxconnperhost 3). Where dreaderd cannot see the close behind unread
// data (neither Linux nor FreeBSD), it takes a minute.
func TestReaderWaitingSentAndClosed(t *testing.T) {
	for _, c := range []struct{ name, queue, closed, next string }{
		{"queue", "3", "127.0.0.3", "127.0.0.4"},
		{"address", "10", "127.0.0.5", "127.0.0.5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(map[string]string{"readerdnsqueue": c.queue})})

			idle := openSessions(t, s, "127.0.0.1", 1)[0]
			var ws []*waitingReader
			for range 3 {
				w := noGreeting(t, s, c.closed, 200*time.Millisecond)
				fmt.Fprint(w.nc, "DATE\r\nQUIT\r\n")
				if err := w.nc.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				w.stillWaiting(t, 400*time.Millisecond)
				ws = append(ws, w)
			}
			wait := 90 * time.Second
			if runtime.GOOS == "linux" || runtime.GOOS == "freebsd" {
				wait = 3 * time.Second
			}
			// The new reader has a place when the oldest one is let go. No answer within a short
			// time does not show it: a 400 can be late.
			end := time.Now().Add(wait)
			answered := func(w *waitingReader) bool {
				limit := time.Now().Add(100 * time.Millisecond)
				if limit.After(end) {
					limit = end
				}
				w.nc.SetReadDeadline(limit)
				line, err := w.br.ReadString('\n')
				if time.Now().After(end) {
					t.Fatalf("no place for a new reader within %v, after three that waited have closed", wait)
				}
				if line != "" && !strings.HasPrefix(line, "400 ") {
					t.Fatalf("reader from %s with all slots taken: %q, want a 400, the close or no answer yet", w.ip, line)
				}
				return line != "" || !isTimeout(err)
			}
			w := dialWaiting(t, s.Addr, c.next)
			for !answered(ws[0]) {
				if answered(w) { // refused: try again
					time.Sleep(50 * time.Millisecond)
					w = dialWaiting(t, s.Addr, c.next)
				}
			}
			ws[2].stillWaiting(t, 100*time.Millisecond)
			idle.ExpectCmd(205, "QUIT")
			for i, o := range ws[1:] {
				lines, closed := readToClose(o.nc, o.br, 10*time.Second)
				if len(lines) != 3 || !strings.HasPrefix(lines[0], "20") || !strings.HasPrefix(lines[1], "111 ") ||
					!strings.HasPrefix(lines[2], "205 ") || !closed {
					t.Errorf("reader %d, which has done sending: %q, closed %v; want a greeting, 111, 205 and the close", i+2, lines, closed)
				}
			}
			w.greeted(t)
		})
	}
}

// TestReaderWaitingPipedLog: the general log is a program (path_generallog |prog), which the
// main process starts anew after each fork. When a reader process dies while readers wait for a
// slot, the log program started then does not get their connections: each of them is closed
// after its QUIT.
func TestReaderWaitingPipedLog(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(map[string]string{"path_generallog": "|/bin/cat"})})

	openSessions(t, s, "127.0.0.1", 1)
	var ws []*waitingReader
	for range 3 {
		ws = append(ws, noGreeting(t, s, "127.0.0.3", 200*time.Millisecond))
	}
	signalReader(t, s, readerPids(t, s, 1)[0], syscall.SIGKILL)
	ws[0].nc.SetReadDeadline(time.Now().Add(30 * time.Second)) // as in TestReaderWaitingSlotChanges
	ws[0].br.Peek(1)
	for i, w := range ws {
		w.greeted(t)
		fmt.Fprint(w.nc, "QUIT\r\n")
		if lines, closed := readToClose(w.nc, w.br, 5*time.Second); len(lines) != 1 || !strings.HasPrefix(lines[0], "205 ") || !closed {
			t.Errorf("reader %d after QUIT: %q, closed %v; want 205 and the close", i+1, lines, closed)
		}
	}
}

// TestReaderWaitingPaused: drcmd pause gives the readers that wait for a slot the 400 a new
// client gets. After drcmd go a reader waits again, and gets the slot. The log line that there
// are free slots again counts both and the 400.
func TestReaderWaitingPaused(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(nil)})
	const paused = "400 " + PathHost + ": Server is temporarily unavailable"

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	w := noGreeting(t, s, "127.0.0.3", 300*time.Millisecond)
	s.Run(t, "drcmd", "pause")
	if lines, closed := readToClose(w.nc, w.br, 10*time.Second); len(lines) != 1 || !strings.HasPrefix(lines[0], paused) || !closed {
		t.Fatalf("waiting reader after drcmd pause: %q, closed %v; want %q and the close", lines, closed, paused)
	}
	expectRefusal(t, s, "127.0.0.3", paused)
	s.Run(t, "drcmd", "go")
	w = noGreeting(t, s, "127.0.0.3", 300*time.Millisecond)
	idle.ExpectCmd(205, "QUIT")
	w.greeted(t)
	w.nc.Close()
	// 3 when the first session had to wait too, for the end of the site's start-up check
	free := regexp.MustCompile(`reader slots are free again: [23] readers had to wait for one, 1 got a 400`)
	testkit.WaitFor(t, 40*time.Second, "log line "+free.String(), func() bool { return free.MatchString(generalLog(s)) })
}

// TestReaderFullSlotsRefusedLog: with readerdnsqueue 0 no reader waits. 50 readers that get a
// 400 while the only slot is taken do not add a log line each: one line says that the slots are
// taken, one, at most every ten seconds, that readers are refused, and the one that there are
// free slots again has their number.
func TestReaderFullSlotsRefusedLog(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(map[string]string{"readerdnsqueue": "0"})})

	var idle net.Conn
	testkit.WaitFor(t, 10*time.Second, "the only slot, after the site's start-up check", func() bool {
		nc, _, line, _ := rawDialFrom(t, s.Addr, "127.0.0.1", 5*time.Second)
		idle = nc
		return strings.HasPrefix(line, "20")
	})
	fmt.Fprint(idle, "DATE\r\n")
	// A try above can have been refused because of the start-up check, with a line of its own.
	before := logLines(s, "all 1 reader slots are taken")
	for range 50 {
		expectRefusal(t, s, "127.0.0.3", "400 "+PathHost+": Global connection limit reached")
	}
	wantFeeds(t, s, 1)
	idle.Close()
	free := regexp.MustCompile(`reader slots are free again: 0 readers had to wait for one, 5[0-9] got a 400`)
	testkit.WaitFor(t, 40*time.Second, "log line "+free.String(), func() bool { return free.MatchString(generalLog(s)) })
	if n := logLines(s, "all 1 reader slots are taken"); n < 1 || n > before+1 {
		t.Errorf("%d log lines that the slots are taken, %d of them before the 50 readers, want one more at most", n, before)
	}
	if n := logLines(s, "rejected: ServerMaxedOut") + logLines(s, "All reader slots are taken"); n < 1 || n > 5 {
		t.Errorf("%d log lines about refused readers, want 1 to 5", n)
	}
}

// TestReaderFullSlotsDelayedClose: dreaderd -c 30 closes a refused connection 30 seconds later.
// With a descriptor limit of 100 and the only reader slot taken, 90 clients that have no access
// leave descriptors for a reader: it waits for the slot and gets it.
func TestReaderFullSlotsDelayedClose(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(limitsAccess, "access 127.0.0.6 rpall\n", "", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, NoStart: true, Config: oneSlot(nil)})
	startFewDescriptors(t, s, "-c", "30")

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.6")}, Timeout: testkit.Deadline()}
	for range 90 {
		nc, err := d.Dial("tcp", s.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
	}
	testkit.WaitFor(t, 20*time.Second, "90 refused clients", func() bool { return logLines(s, "rejected: Unauthorized") >= 90 })
	w := noGreeting(t, s, "127.0.0.3", 500*time.Millisecond)
	wantFeeds(t, s, 1)
	idle.ExpectCmd(205, "QUIT")
	w.greeted(t)
}

// startFewDescriptors starts the site's dreaderd with a descriptor limit of 100, so that new
// connections may wait on descriptors below 75.
func startFewDescriptors(t *testing.T, s *Site, args ...string) {
	t.Helper()
	startWithDescriptors(t, s, 100, args...)
}

// startWithDescriptors starts the site's dreaderd with a limit of n open files.
func startWithDescriptors(t *testing.T, s *Site, n int, args ...string) {
	t.Helper()
	l := listenOn(t, s)
	_, port, _ := net.SplitHostPort(s.Addr)
	s.Proc = startOnListener(t, l, proc.Options{
		Path: "/bin/sh",
		Args: append([]string{"-c", fmt.Sprintf(`ulimit -n %d && exec "$0" "$@"`, n), filepath.Join(s.Bin, "dreaderd"),
			"-d", "-p", PathHost, "-h", PathHost, "-P", "[127.0.0.1]:" + port, "-b", listenFDArg}, args...),
		Env: s.Env,
		Dir: s.Dir,
	}, s)
}

// startTwoListeners starts the site's dreaderd on s.Addr and on a port of 127.0.0.2, whose
// address it returns.
func startTwoListeners(t *testing.T, s *Site) string {
	t.Helper()
	l := listenFreeOn(t, "127.0.0.2")
	second := l.Addr().String()
	l.Close()
	_, p1, _ := net.SplitHostPort(s.Addr)
	_, p2, _ := net.SplitHostPort(second)
	o := readerProc(s, "[127.0.0.1]:"+p1)
	o.Args = append(o.Args, "-P", "[127.0.0.2]:"+p2)
	s.Proc = startSiteTCP(t, o, s.Addr)
	return second
}

// sentAndClosed makes a reader that waits, has sent a command and shut down its sending side.
func sentAndClosed(t *testing.T, s *Site, ip string) *waitingReader {
	t.Helper()
	w := noGreeting(t, s, ip, 200*time.Millisecond)
	fmt.Fprint(w.nc, "DATE\r\n")
	if err := w.nc.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	w.stillWaiting(t, 200*time.Millisecond)
	return w
}

// TestReaderFullSlotsTwoListeners: the only reader slot is taken, readerdns is 2, and a client
// waits at each of two listeners when dreaderd looks (it is stopped meanwhile). Their lookups
// take four seconds. Only one of them starts, so a login of the reader finds a worker and is
// answered within 1.5 s.
func TestReaderFullSlotsTwoListeners(t *testing.T) {
	sh := buildDNSShim(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: floodAccess, NoStart: true, Config: oneSlot(map[string]string{"readerdns": "2"})})
	s.Env = append(s.Env, "LD_PRELOAD="+sh.so, "DSHIM_DELAY_MS=2000")
	second := startTwoListeners(t, s)

	c := s.Reader(t)
	c.ExpectCmd(381, "AUTHINFO USER fred")
	if err := syscall.Kill(s.Proc.Pid(), syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for i, addr := range []string{s.Addr, second} {
		nc, err := fromAddr(fmt.Sprintf("127.1.1.%d", i+1)).Dial("tcp", addr)
		if err != nil {
			syscall.Kill(s.Proc.Pid(), syscall.SIGCONT)
			t.Fatal(err)
		}
		defer nc.Close()
	}
	if err := syscall.Kill(s.Proc.Pid(), syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	c.ExpectCmd(281, "AUTHINFO PASS fredspass")
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Errorf("login answered after %v while new clients of two listeners are looked up, want 1.5 s at most", d)
	}
}

// fromAddr is a dialer from ip.
func fromAddr(ip string) *net.Dialer {
	return &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}, Timeout: testkit.Deadline()}
}

// TestReaderFullSlotsRefusedCostsNobody: descriptors are used up by readers that wait. A reader
// from an address whose three waiting ones have sent something and closed gets a 400, and none
// of the three loses its place for it.
func TestReaderFullSlotsRefusedCostsNobody(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, NoStart: true, Config: oneSlot(nil)})
	startFewDescriptors(t, s)
	const full = "400 " + PathHost + ": Global connection limit reached"

	openSessions(t, s, "127.0.0.1", 1)
	var ws []*waitingReader
	for range 3 {
		ws = append(ws, sentAndClosed(t, s, "127.0.0.5"))
	}
	n := 0
	for ; ; n++ {
		if n == 90 {
			t.Fatal("90 readers wait with a descriptor limit of 100")
		}
		if _, _, line, _ := rawDialFrom(t, s.Addr, "127.0.0.6", 100*time.Millisecond); line != "" {
			if !strings.HasPrefix(line, full) {
				t.Fatalf("reader %d: %q, want no answer or %q", n+1, line, full)
			}
			break
		}
	}
	t.Logf("%d more readers wait", n)
	expectRefusal(t, s, "127.0.0.5", full)
	for i, w := range ws {
		w.nc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if line, err := w.br.ReadString('\n'); line != "" || !isTimeout(err) {
			t.Errorf("waiting reader %d after another one was refused: %q (%v), want no answer yet", i+1, line, err)
		}
	}
}

// TestReaderFullSlotsLimitLowered: two readers wait, have sent something and closed. With
// readerdnsqueue 0, and with 1, which is less than what waits, a new reader gets a 400 and both
// keep their places. With 2 it takes the place of the first.
func TestReaderFullSlotsLimitLowered(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, Config: oneSlot(nil)})

	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	a := sentAndClosed(t, s, "127.0.0.3")
	b := sentAndClosed(t, s, "127.0.0.3")
	for _, n := range []string{"0", "1"} {
		s.Run(t, "drcmd", "config", "readerdnsqueue", n)
		expectRefusal(t, s, "127.0.0.4", "400 "+PathHost+": Global connection limit reached")
		a.stillWaiting(t, 100*time.Millisecond)
		b.stillWaiting(t, 100*time.Millisecond)
	}
	s.Run(t, "drcmd", "config", "readerdnsqueue", "2")
	if runtime.GOOS != "linux" && runtime.GOOS != "freebsd" {
		return // dreaderd takes them for closed after a minute only
	}
	w := noGreeting(t, s, "127.0.0.4", 300*time.Millisecond)
	if lines, _ := readToClose(a.nc, a.br, 5*time.Second); len(lines) != 0 && !strings.HasPrefix(lines[0], "400 ") {
		t.Errorf("the reader that lost its place: %q, want a 400 or the close", lines)
	}
	idle.ExpectCmd(205, "QUIT")
	if lines, closed := readToClose(b.nc, b.br, 10*time.Second); len(lines) != 2 || !strings.HasPrefix(lines[1], "111 ") || !closed {
		t.Errorf("the reader that kept its place: %q, closed %v; want a greeting, 111 and the close", lines, closed)
	}
	w.greeted(t)
}

// TestReaderFullSlotsVserverLimit: maxconnperhost counts for each virtual server. With
// maxconnperhost 1 one reader of an address waits at each of two virtual servers, and the
// second one at the same virtual server gets a 400.
func TestReaderFullSlotsVserverLimit(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true, Config: oneSlot(nil),
		Access: "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
			"vserverdef other\n    hostname other.example\n    interface 127.0.0.2\nend\n" +
			"readerdef rp\n    read yes\nend\nreaderdef one\n    read yes\n    maxconnperhost 1\nend\n" +
			"access 127.0.0.1 rp\naccess 127.0.0.3 one\n"})
	second := startTwoListeners(t, s)

	openSessions(t, s, "127.0.0.1", 1)
	for _, addr := range []string{s.Addr, second} {
		if _, _, line, err := rawDialFrom(t, addr, "127.0.0.3", 500*time.Millisecond); line != "" || !isTimeout(err) {
			t.Fatalf("first reader of 127.0.0.3 at %s: %q (%v), want no answer yet", addr, line, err)
		}
	}
	for _, addr := range []string{s.Addr, second} {
		if _, _, line, err := rawDialFrom(t, addr, "127.0.0.3", 5*time.Second); !strings.HasPrefix(line, "400 ") {
			t.Errorf("second reader of 127.0.0.3 at %s: %q (%v), want a 400", addr, line, err)
		}
	}
}

// TestReaderWaitingOrderOfArrival: the lookup of the first reader that comes takes two seconds,
// that of the next none, as its result is known. When both wait in the queue, the first one gets
// the slot. With readerdnsqueue 1 the next one is in the queue first, and the first gets a 400.
// A slot that becomes free during the lookup of the first goes to the next one.
func TestReaderWaitingOrderOfArrival(t *testing.T) {
	sh := buildDNSShim(t)
	for _, c := range []struct{ name, queue string }{
		{"both in the queue", "10"},
		{"queue of one", "1"},
		{"slot free during the lookup", "10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := strings.Replace(limitsAccess, "access 127.0.0.4 rp\n", "access 127.0.0.4 rp\naccess 127.1.0.0/16 rp\n", 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
				Config: oneSlot(map[string]string{"readerdns": "5", "readerdnsqueue": c.queue}),
				Env:    []string{"LD_PRELOAD=" + sh.so, "DSHIM_DELAY_MS=1000"}})

			openSessions(t, s, "127.0.0.4", 1)[0].ExpectCmd(205, "QUIT") // its lookup is kept
			idle := openSessions(t, s, "127.0.0.1", 1)[0]
			first := noGreeting(t, s, "127.1.1.1", 100*time.Millisecond)
			next := noGreeting(t, s, "127.0.0.4", 300*time.Millisecond)
			if c.name == "slot free during the lookup" {
				idle.ExpectCmd(205, "QUIT")
				next.greeted(t)
				first.stillWaiting(t, 3*time.Second)
				next.nc.Close()
				first.greeted(t)
				return
			}
			testkit.WaitFor(t, 20*time.Second, "the lookup of the first reader", func() bool {
				return strings.Contains(s.Run(t, "drcmd", "status"), "Dns=0/")
			})
			if c.queue == "1" {
				const full = "400 " + PathHost + ": Global connection limit reached"
				if lines, closed := readToClose(first.nc, first.br, 5*time.Second); len(lines) != 1 || !strings.HasPrefix(lines[0], full) || !closed {
					t.Fatalf("first reader with a queue of one: %q, closed %v; want %q and the close", lines, closed, full)
				}
				idle.ExpectCmd(205, "QUIT")
				next.greeted(t)
				return
			}
			idle.ExpectCmd(205, "QUIT")
			first.greeted(t)
			next.stillWaiting(t, 300*time.Millisecond)
			first.nc.Close()
			next.greeted(t)
		})
	}
}

// stopped runs f while the site's main process is stopped, so that it finds all that f has done
// in one pass.
func stopped(t *testing.T, s *Site, f func()) {
	t.Helper()
	if err := syscall.Kill(s.Proc.Pid(), syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(s.Proc.Pid(), syscall.SIGCONT)
	f()
}

// dialWaiting connects from ip to addr and reads nothing.
func dialWaiting(t *testing.T, addr, ip string) *waitingReader {
	t.Helper()
	nc, err := fromAddr(ip).Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	return &waitingReader{ip, nc, bufio.NewReader(nc)}
}

// TestReaderFullSlotsListenersTakeTurns: the only slot is taken, readerdns is 1, and 20 clients
// whose lookup takes 0.6 s each wait at one of two listeners. A feed at the other one is greeted
// within 5 s: it does not wait until the first listener has nobody left. The same with the
// listeners exchanged.
func TestReaderFullSlotsListenersTakeTurns(t *testing.T) {
	sh := buildDNSShim(t)
	for _, name := range []string{"crowd at the first", "crowd at the second"} {
		t.Run(name, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := strings.Replace(limitsAccess, "access 127.0.0.4 rp\n", "access 127.0.0.4 rp\naccess 127.1.0.0/16 rp\n", 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, NoStart: true, Config: oneSlot(nil)})
			s.Env = append(s.Env, "LD_PRELOAD="+sh.so, "DSHIM_DELAY_MS=300")
			crowd, feed := s.Addr, startTwoListeners(t, s)
			if name == "crowd at the second" {
				crowd, feed = feed, crowd
			}

			openSessions(t, s, "127.0.0.1", 1)
			stopped(t, s, func() {
				for i := range 20 {
					dialWaiting(t, crowd, fmt.Sprintf("127.1.1.%d", i+1))
				}
			})
			start := time.Now()
			if _, _, line, err := rawDialFrom(t, feed, PeerIP, 5*time.Second); !strings.HasPrefix(line, "20") {
				t.Errorf("feed at the other listener: %q (%v) after %v, want a greeting", line, err, time.Since(start).Round(time.Millisecond))
			}
		})
	}
}

// TestReaderNoFeedForksNoRefusal: with readerfeedforks 0, readerdns 1 and two slots, three
// readers wait at each of two listeners. Two are greeted; the others get no answer, and no 400,
// until a slot is free.
func TestReaderNoFeedForksNoRefusal(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess, NoStart: true,
		Config: oneSlot(map[string]string{"readerthreads": "2", "readerfeedforks": "0"})})
	second := startTwoListeners(t, s)
	testkit.WaitFor(t, 10*time.Second, "the end of the start-up check", func() bool {
		return strings.Contains(s.Run(t, "drcmd", "status"), "Act=0/")
	})

	var ws []*waitingReader
	stopped(t, s, func() {
		for range 3 {
			ws = append(ws, dialWaiting(t, s.Addr, "127.0.0.3"), dialWaiting(t, second, "127.0.0.4"))
		}
	})
	for left := len(ws); left > 0; {
		var greeted *waitingReader
		n := 0
		for i, w := range ws {
			if w == nil {
				continue
			}
			w.nc.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			line, err := w.br.ReadString('\n')
			switch {
			case strings.HasPrefix(line, "20"):
				n++
				left--
				ws[i] = nil
				greeted = w
				defer w.nc.Close()
			case line != "" || !isTimeout(err):
				t.Fatalf("reader %d while the slots are taken: %q (%v), want no answer yet", i+1, line, err)
			}
		}
		if n == 0 || n > 2 {
			t.Fatalf("%d readers greeted in a round, %d left; want 1 or 2", n, left)
		}
		greeted.nc.Close()
	}
}

// TestReaderFullSlotsLoginWaitsForWorker: the only slot is taken and the only DNS worker is busy
// with the lookup of a new client (4 s) when the reader of the slot logs in. While the login
// waits for the worker its slot is not free: another new client gets no "400 Server too busy",
// it waits. The login is answered 281.
func TestReaderFullSlotsLoginWaitsForWorker(t *testing.T) {
	sh := buildDNSShim(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: floodAccess, Config: oneSlot(nil),
		Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_DELAY_MS=2000"}})

	c := s.Reader(t)
	c.ExpectCmd(381, "AUTHINFO USER fred")
	dialWaiting(t, s.Addr, "127.1.1.1")
	time.Sleep(500 * time.Millisecond)
	c.MustSend("AUTHINFO PASS fredspass\r\n")
	time.Sleep(2500 * time.Millisecond) // a lookup that lasts so long counts for the expected wait
	w := dialWaiting(t, s.Addr, "127.1.1.2")
	w.stillWaiting(t, 700*time.Millisecond)
	c.ExpectStatus(281, "AUTHINFO PASS")
	w.stillWaiting(t, 300*time.Millisecond)
}

// TestReaderFullSlotsProxiedWaitsForWorker: as TestReaderFullSlotsLoginWaitsForWorker, with a
// proxied reader in the only slot. The only DNS worker is busy with a new client (2 s) when the
// proxy names the reader's address. While that lookup waits for the worker the slot is not free:
// another new client gets no "400 Server too busy", it waits. The reader is greeted.
func TestReaderFullSlotsProxiedWaitsForWorker(t *testing.T) {
	sh := buildDNSShim(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: proxyFloodAccess, Config: oneSlot(nil),
		Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_DELAY_MS=1000"}})

	p := dialWaiting(t, s.Addr, "127.0.0.1")
	greeting := func(within time.Duration) {
		t.Helper()
		p.nc.SetReadDeadline(time.Now().Add(within))
		if line, err := p.br.ReadString('\n'); !strings.HasPrefix(line, "201 ") {
			t.Fatalf("proxied reader: %q (%v), want 201", line, err)
		}
	}
	greeting(10 * time.Second)
	dialWaiting(t, s.Addr, "127.1.1.1")
	time.Sleep(300 * time.Millisecond)
	fmt.Fprint(p.nc, "proxied 127.1.1.3:5000\r\n")
	time.Sleep(1300 * time.Millisecond) // so long the lookup lasts already: it counts for the expected wait
	w := dialWaiting(t, s.Addr, "127.1.1.2")
	w.stillWaiting(t, 300*time.Millisecond)
	greeting(10 * time.Second)
	w.stillWaiting(t, 300*time.Millisecond)
}

// TestReaderWaitingBeforeNewer: a reader waits for the only slot, and the only DNS worker is busy
// with a newer client (2 s) when the slot becomes free. dreaderd is stopped until that lookup has
// ended and another new client is there, so it finds the worker's answer and the new client in
// one pass. The worker is for the reader that waits: it is greeted within 1 s, not after the
// lookup of the new client.
func TestReaderWaitingBeforeNewer(t *testing.T) {
	sh := buildDNSShim(t)
	_, spool := spoolStore(t)
	access := strings.Replace(limitsAccess, "access 127.0.0.4 rp\n", "access 127.0.0.4 rp\naccess 127.1.0.0/16 rp\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Config: oneSlot(nil),
		Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_DELAY_MS=1000"}})

	openSessions(t, s, "127.0.0.4", 1)[0].ExpectCmd(205, "QUIT") // its lookup is kept
	idle := openSessions(t, s, "127.0.0.1", 1)[0]
	w := noGreeting(t, s, "127.0.0.4", 300*time.Millisecond)
	dialWaiting(t, s.Addr, "127.1.1.1")
	time.Sleep(300 * time.Millisecond)
	idle.ExpectCmd(205, "QUIT")
	time.Sleep(200 * time.Millisecond)
	stopped(t, s, func() {
		time.Sleep(2 * time.Second)
		dialWaiting(t, s.Addr, "127.1.1.2")
	})
	start := time.Now()
	w.greeted(t)
	if d := time.Since(start); d > time.Second {
		t.Errorf("the reader that waited was greeted after %v, want 1 s at most", d)
	}
}

// TestReaderWaitingLoginExpires: readerdnswait is 1, and a login waits for the only DNS worker,
// which is busy for two seconds. dreaderd is stopped until that lookup has ended and a new client
// is there, so it finds the worker's answer and the new client in one pass. The login has waited
// longer than a second: it gets the 400, not the worker. The new client is greeted.
func TestReaderWaitingLoginExpires(t *testing.T) {
	sh := buildDNSShim(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: floodAccess,
		Config: oneSlot(map[string]string{"readerthreads": "4", "readerdnswait": "1"}),
		Env:    []string{"LD_PRELOAD=" + sh.so, "DSHIM_DELAY_MS=1000"}})

	c := s.Reader(t)
	c.ExpectCmd(381, "AUTHINFO USER fred")
	dialWaiting(t, s.Addr, "127.1.1.1")
	time.Sleep(300 * time.Millisecond)
	c.MustSend("AUTHINFO PASS fredspass\r\n")
	time.Sleep(200 * time.Millisecond)
	var w *waitingReader
	stopped(t, s, func() {
		time.Sleep(2 * time.Second)
		w = dialWaiting(t, s.Addr, "127.1.1.2")
	})
	c.ExpectStatus(400, "AUTHINFO PASS that has waited longer than readerdnswait")
	w.greeted(t)
}

// slowFeedLoginAccess: 127.8.1.1 is a feed that has to log in. The resolver shim lets its lookup
// fail for the moment, so the lookup is made again at the login, which takes DSHIM_DELAY_MS.
const slowFeedLoginAccess = limitsAccess + `authdef fd
    user fd
    pass fdpass
end
readerdef feedlogin
    feed yes
    auth fd
end
access 127.8.1.1 feedlogin
`

// startFeedLogin starts a site with these settings and two listeners, connects the feed that
// logs in, takes the reader slot if there is only one, and sends the password. It returns the
// second address and the connection.
func startFeedLogin(t *testing.T, sh *dnsShim, conf map[string]string, pass string) (*Site, string, *client.Conn) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: slowFeedLoginAccess, NoStart: true, Config: oneSlot(conf)})
	s.Env = append(s.Env, "LD_PRELOAD="+sh.so, "DSHIM_DELAY_MS=2000")
	second := startTwoListeners(t, s)
	s.dialFrom(t, PeerIP).ExpectCmd(205, "QUIT") // its lookup is kept
	a := s.dialFrom(t, "127.8.1.1")
	a.ExpectCmd(381, "AUTHINFO USER fd")
	if conf["readerforks"] == "" {
		openSessions(t, s, "127.0.0.1", 1)
	}
	a.MustSend("AUTHINFO PASS " + pass + "\r\n")
	time.Sleep(300 * time.Millisecond)
	return s, second, a
}

// TestReaderFeedLoginKeepsPlace: a feed logs in, which takes two seconds. Meanwhile other feeds
// come, whose lookups are known, at each of two listeners in one pass. They do not get the place
// of the first one: its login is answered 281. With one place they both wait. With two (two
// feed-only processes) one of them is greeted, and the other waits or gets a 400. The same while
// reader slots are free and with readerforks 0. When the first feed has left, all places are free.
func TestReaderFeedLoginKeepsPlace(t *testing.T) {
	sh := buildDNSShim(t)
	for _, c := range []struct {
		name    string
		conf    map[string]string
		greeted int
		refused bool // a 400 is allowed
	}{
		{"one place", map[string]string{"readerdns": "5"}, 0, false},
		{"two places", map[string]string{"readerdns": "5", "readerfeedforks": "2"}, 1, true},
		{"two places, reader slots free", map[string]string{"readerdns": "5", "readerfeedforks": "2", "readerforks": "4"}, 1, true},
		{"two places, readerforks 0", map[string]string{"readerdns": "5", "readerfeedforks": "2", "readerforks": "0"}, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, second, a := startFeedLogin(t, sh, c.conf, "fdpass")
			var ws []*waitingReader
			stopped(t, s, func() {
				ws = append(ws, dialWaiting(t, s.Addr, PeerIP), dialWaiting(t, second, PeerIP))
			})
			greeted := 0
			for i, w := range ws {
				w.nc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
				line, err := w.br.ReadString('\n')
				switch {
				case strings.HasPrefix(line, "20"):
					greeted++
				case c.refused && strings.HasPrefix(line, "400 "+PathHost+": Global connection limit reached"):
				case line != "" || !isTimeout(err):
					t.Errorf("feed %d during the login: %q (%v)", i+1, line, err)
				}
			}
			if greeted != c.greeted {
				t.Errorf("%d feeds greeted during the login, want %d", greeted, c.greeted)
			}
			a.ExpectStatus(281, "AUTHINFO PASS")
			a.ExpectCmd(203, "MODE STREAM")
			a.ExpectCmd(205, "QUIT")
			for _, w := range ws {
				w.nc.Close()
			}
			places := 1
			if c.conf["readerfeedforks"] == "2" {
				places = 2
			}
			testkit.WaitFor(t, 15*time.Second, "all places again", func() bool {
				for range places {
					nc, _, line, _ := rawDialFrom(t, s.Addr, PeerIP, time.Second)
					defer nc.Close()
					if !strings.HasPrefix(line, "20") {
						return false
					}
				}
				return true
			})
		})
	}
}

// TestReaderFeedLoginPlaceComesBack: the only place of the feed-only process is kept for a feed
// that logs in. It is free again when the login fails, when the feed closes its connection
// meanwhile, and when the DNS worker is killed that works on it.
func TestReaderFeedLoginPlaceComesBack(t *testing.T) {
	sh := buildDNSShim(t)
	for _, end := range []string{"wrong password", "client gone", "DNS worker killed"} {
		t.Run(end, func(t *testing.T) {
			pass := "fdpass"
			if end == "wrong password" {
				pass = "wrong"
			}
			s, _, a := startFeedLogin(t, sh, map[string]string{"readerdns": "3"}, pass)
			b := noGreeting(t, s, PeerIP, 300*time.Millisecond)
			switch end {
			case "wrong password":
				a.ExpectStatus(481, "AUTHINFO PASS")
			case "client gone":
				a.Close()
			default:
				workers := regexp.MustCompile(`forked reader-dns child process ([0-9]+)\r?\n`).FindAllStringSubmatch(s.Proc.Stderr(), -1)
				children, killed := procChildren(t, s.Proc.Pid()), 0
				for _, m := range workers {
					if pid, err := strconv.Atoi(m[1]); err == nil && slices.Contains(children, pid) {
						if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
							t.Fatalf("SIGKILL to the DNS worker %d: %v", pid, err)
						}
						killed++
					}
				}
				if killed == 0 {
					t.Fatalf("no DNS worker to kill: dreaderd names %d, its children are %v", len(workers), children)
				}
			}
			b.nc.SetReadDeadline(time.Now().Add(20 * time.Second))
			if line, err := b.br.ReadString('\n'); !strings.HasPrefix(line, "20") {
				t.Errorf("second feed after the end of the login: %q (%v), want its greeting", line, err)
			}
		})
	}
}
