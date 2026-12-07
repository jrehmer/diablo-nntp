package e2e

// D-443: the idle and the session timeout of a readerdef (idletimeout, sessiontimeout) queued
// "400 <host>: Idle timeout." or "400 <host>: Session timeout." and freed the connection in the
// same pass, with the output still queued for it. A client whose output was held back (a
// ratelimit, a full socket buffer) got its reply cut and no 400; a client past both limits got
// two 400 lines. A timeout now ends the session with one 400, and the connection is closed once
// that output has gone out; a client that takes none of it for idletimeout seconds
// (sessiontimeout without an idletimeout) is closed without it.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// timeoutAccess returns DefaultReaderAccess with one readerdef per entry of defs: its name, its
// option lines (separated by ";"; "read yes" is added) and the client address it is for.
// 127.0.0.1, which the site's start-up check and keepBusy use, keeps the readerdef rp, with no
// limit.
func timeoutAccess(defs ...[3]string) string {
	var b strings.Builder
	for _, d := range defs {
		b.WriteString("readerdef " + d[0] + "\n    read yes\n")
		for _, o := range strings.Split(d[1], ";") {
			b.WriteString("    " + strings.TrimSpace(o) + "\n")
		}
		b.WriteString("end\n")
	}
	b.WriteString("access 127.0.0.1 rp\n")
	for _, d := range defs {
		b.WriteString("access " + d[2] + " " + d[0] + "\n")
	}
	return strings.Replace(DefaultReaderAccess, "access 127.0.0.1 rp\n", b.String(), 1)
}

// dialSmall dials addr from ip with a fixed socket receive buffer of 16 KB (set before the
// connect, so the kernel does not grow it; Linux doubles it), so that most of a long reply to a
// client that does not read stays queued in dreaderd. (With 1 KB the reader could still write
// a few bytes at its first pass over all connections, which counts as activity, and the idle
// timeout came at the second pass, 30 s later.) It returns the connection, a reader on it and
// the greeting (without its CRLF).
func dialSmall(t *testing.T, addr, ip string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	d := net.Dialer{Timeout: testkit.Deadline(), LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)},
		Control: func(_, _ string, rc syscall.RawConn) error {
			var err error
			if cerr := rc.Control(func(fd uintptr) {
				err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 16384)
			}); cerr != nil {
				return cerr
			}
			return err
		}}
	nc, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s from %s: %v", addr, ip, err)
	}
	t.Cleanup(func() { nc.Close() })
	br := bufio.NewReader(nc)
	nc.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	g, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from %s: %q %v", ip, g, err)
	}
	return nc, br, strings.TrimSuffix(g, "\r\n")
}

// checkArticleThen fails t unless lines (read up to the close, which closed tells) are an
// ARTICLE reply (220, the head, a blank line) with the whole body, its "." line, then the lines
// of tail, then the close.
func checkArticleThen(t *testing.T, what string, lines []string, closed bool, body []string, tail ...string) {
	t.Helper()
	i := slices.Index(lines, "")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "220 ") && i > 0 {
		want := append(append(append(slices.Clone(lines[:i+1]), body...), "."), tail...)
		if slices.Equal(lines, want) && closed {
			return
		}
	}
	// what came, in short
	n := 0
	if i >= 0 {
		for n < len(body) && i+1+n < len(lines) && lines[i+1+n] == body[n] {
			n++
		}
	}
	t.Fatalf("%s: %d lines, %d of the %d body lines in order, the last %q, closed %v; want the whole article, its \".\", then %q, then the close",
		what, len(lines), n, len(body), lines[max(0, len(lines)-3):], closed, tail)
}

// TestReaderSessionTimeoutQueuedReply: the 400 of sessiontimeout goes out after the output still
// queued. With "ratelimit 100 other" (100 bytes a second, the least) and "sessiontimeout 2" for
// 127.0.0.3, a client that sends HELP right after the greeting (a reply of about 700 bytes: some
// seven seconds of output, while the session timeout comes within about two seconds of the
// connect) gets the whole reply, then "400 <host>: Session timeout.", then the close, at least
// 4 s after the connect. Fails on c960b7a0: the timeout freed the connection with the rest of the
// reply queued, and the client got the first part of it, no "." line and no 400.
func TestReaderSessionTimeoutQueuedReply(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Access: timeoutAccess([3]string{"rpslow", "ratelimit 100 other; sessiontimeout 2", "127.0.0.3"})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	// the reply as a client with no ratelimit gets it (127.0.0.1); the 205 of its QUIT is cut off
	rc, rbr, g, err := rawDialFrom(t, s.Addr, "127.0.0.1", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "200 ") {
		t.Fatalf("greeting %q %v", g, err)
	}
	io.WriteString(rc, "HELP\r\nQUIT\r\n")
	ref, closed := readToClose(rc, rbr, testkit.Deadline())
	if len(ref) < 3 || !strings.HasPrefix(ref[0], "100 ") || ref[len(ref)-2] != "." ||
		!strings.HasPrefix(ref[len(ref)-1], "205 ") || !closed {
		t.Fatalf("HELP and QUIT with no ratelimit: %q, closed %v", ref, closed)
	}
	help := ref[:len(ref)-1]
	size := 0
	for _, l := range help {
		size += len(l) + 2
	}
	if size < 600 {
		t.Fatalf("the reply to HELP is %d bytes, under six seconds at 100 bytes a second: the test has lost its trigger", size)
	}

	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.3", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "201 ") {
		t.Fatalf("greeting from 127.0.0.3 %q %v", g, err)
	}
	if _, err := io.WriteString(nc, "HELP\r\n"); err != nil {
		t.Fatal(err)
	}
	lines, closed := readToClose(nc, br, 30*time.Second)
	took := time.Since(start)
	t.Logf("a reply of %d bytes; closed %v after the connect", size, took.Round(10*time.Millisecond))
	want := append(slices.Clone(help), "400 "+PathHost+": Session timeout.")
	if !slices.Equal(lines, want) || !closed {
		t.Fatalf("HELP from 127.0.0.3: %d lines, the last %q, closed %v; want the %d lines of the whole reply, then %q, then the close",
			len(lines), lines[max(0, len(lines)-3):], closed, len(help), want[len(want)-1])
	}
	if took < 4*time.Second {
		t.Fatalf("the reply was out %v after the connect: the ratelimit did not hold it past the session timeout, the test has lost its trigger", took)
	}
	if n := strings.Count(generalLog(s), "timeout session 127.0.0.3"); n != 1 {
		t.Errorf("\"timeout session 127.0.0.3\" logged %d times, want once", n)
	}
}

// TestReaderIdleTimeoutQueuedReply: the 400 of idletimeout goes out after the output still
// queued, for a client that read nothing for a while and then reads again. With readerforks 1,
// "idletimeout 2" and "txbufsize 4096" for 127.0.0.3, a client with a 16 KB receive buffer sends
// ARTICLE for an article of about 140 KB and reads nothing: the socket buffers fill and most of
// the reply stays queued in dreaderd, with no write that goes out (which would count as
// activity). A client keeps the reader's loop turning, so its pass over all connections (every
// 30 s) finds the idle timeout; once that is logged, the client reads: it gets the whole
// article, then "400 <host>: Idle timeout.", then the close. (Under a ratelimit alone the idle
// timeout does not come while output is queued: every second a part of it goes out.) Fails on
// c960b7a0: the timeout freed the connection with the rest of the article queued: the client got
// what the socket buffers held (about 40 KB), no "." line and no 400.
func TestReaderIdleTimeoutQueuedReply(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Access: timeoutAccess([3]string{"rpquiet", "idletimeout 2; txbufsize 4096", "127.0.0.3"}),
		Config: map[string]string{"readerforks": "1"}})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})
	id, body := feedBigArticle(t, s, st)
	defer keepBusy(t, s)()

	nc, br, _ := dialSmall(t, s.Addr, "127.0.0.3")
	if _, err := io.WriteString(nc, "ARTICLE "+id+"\r\n"); err != nil {
		t.Fatal(err)
	}
	sent := time.Now()
	// On Linux: dreaderd has bytes it could not send (its side of the connection shows unsent
	// bytes), so the idle time runs with the reply still queued.
	time.Sleep(time.Until(sent.Add(time.Second)))
	if runtime.GOOS == "linux" {
		if tx, _ := tcpQueues(nc.RemoteAddr().(*net.TCPAddr).Port, nc.LocalAddr().(*net.TCPAddr).Port); tx <= 0 {
			t.Fatalf("dreaderd's side of the connection has %d bytes unsent: the reply is not held back, the test has lost its trigger", tx)
		}
	}
	testkit.WaitFor(t, 75*time.Second, "the idle timeout in general.log", func() bool {
		return strings.Contains(generalLog(s), "timeout idle 127.0.0.3")
	})
	t.Logf("the idle timeout came %v after the ARTICLE", time.Since(sent).Round(100*time.Millisecond))
	lines, closed := readToClose(nc, br, 30*time.Second)
	checkArticleThen(t, "ARTICLE from 127.0.0.3", lines, closed, body, "400 "+PathHost+": Idle timeout.")
}

// TestReaderIdleSessionTimeoutOneReply: a client past the idle and the session timeout at once
// gets one 400. With "idletimeout 2" and "sessiontimeout 2" for 127.0.0.3, a client that reads
// the greeting, sends nothing for 3.5 s, then one byte of a command (no line end, so that the
// reader looks at the connection at once) gets "400 <host>: Idle timeout." alone, then the close;
// general.log has "timeout idle" for it once and no "timeout session". Fails on c960b7a0:
// "400 <host>: Session timeout." came after it, and both were logged.
func TestReaderIdleSessionTimeoutOneReply(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Access: timeoutAccess([3]string{"rpboth", "idletimeout 2; sessiontimeout 2", "127.0.0.3"})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.3", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "201 ") {
		t.Fatalf("greeting %q %v", g, err)
	}
	time.Sleep(time.Until(start.Add(3500 * time.Millisecond)))
	io.WriteString(nc, "D") // the server may have closed already: an error is no failure
	lines, closed := readToClose(nc, br, 10*time.Second)
	want := []string{"400 " + PathHost + ": Idle timeout."}
	if !slices.Equal(lines, want) || !closed {
		t.Fatalf("lines %q, closed %v; want %q, then the close", lines, closed, want)
	}
	log := generalLog(s)
	if i, ss := strings.Count(log, "timeout idle 127.0.0.3"), strings.Count(log, "timeout session 127.0.0.3"); i != 1 || ss != 0 {
		t.Errorf("general.log: \"timeout idle 127.0.0.3\" %d times, \"timeout session 127.0.0.3\" %d times; want once and none", i, ss)
	}
}

// TestReaderTimeoutClientNotReadingClosed: a client that reads nothing at all is still closed
// after a timeout has ended its session, as its output cannot go out. With readerforks 1, two
// clients with a 16 KB receive buffer, one from 127.0.0.3 ("idletimeout 2"), one from 127.0.0.4
// ("sessiontimeout 2", no idletimeout), both with "txbufsize 4096", send ARTICLE for an article
// of about 140 KB and read nothing. With a client keeping the reader's loop turning (its pass
// over all connections every 30 s), dreaderd closes both within 120 s of the ARTICLE ("closed
// from" logged), and each then reads what the socket buffers held, no 400 (it was queued behind
// the article), and the close. Passes on c960b7a0 too (the timeout closed the connection at
// once); it guards the fix, where the close waits for the output: when none of it has gone out
// for idletimeout seconds (sessiontimeout without an idletimeout) after the timeout, the next
// pass over all connections closes the connection.
func TestReaderTimeoutClientNotReadingClosed(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: timeoutAccess(
		[3]string{"rpidle", "idletimeout 2; txbufsize 4096", "127.0.0.3"},
		[3]string{"rpsession", "sessiontimeout 2; txbufsize 4096", "127.0.0.4"}),
		Config: map[string]string{"readerforks": "1"}})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})
	id, _ := feedBigArticle(t, s, st)
	defer keepBusy(t, s)()

	type client struct {
		ip string
		nc net.Conn
		br *bufio.Reader
	}
	cs := []*client{{ip: "127.0.0.3"}, {ip: "127.0.0.4"}}
	for _, c := range cs {
		c.nc, c.br, _ = dialSmall(t, s.Addr, c.ip)
		if _, err := io.WriteString(c.nc, "ARTICLE "+id+"\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	sent := time.Now()
	testkit.WaitFor(t, 120*time.Second, "dreaderd to close both clients that read nothing", func() bool {
		return letGo(s, "127.0.0.3") && letGo(s, "127.0.0.4")
	})
	t.Logf("both closed %v after the ARTICLE", time.Since(sent).Round(100*time.Millisecond))
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "timeout ") && (strings.Contains(l, "127.0.0.3") || strings.Contains(l, "127.0.0.4")) {
			t.Logf("%s", l)
		}
	}
	for _, c := range cs {
		lines, closed := readToClose(c.nc, c.br, 10*time.Second)
		if !closed || slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "400 ") }) {
			t.Errorf("%s after the close: %d lines, the last %q, closed %v; want a part of the article, no 400, then the close",
				c.ip, len(lines), lines[max(0, len(lines)-3):], closed)
		}
	}
}

// feedBigArticle feeds an article with a body of 2000 lines (about 140 KB: far more than the
// socket buffers of dialSmall and txbufsize 4096 hold) and waits until GROUP shows it; it
// returns the Message-ID and the body lines.
func feedBigArticle(t *testing.T, s *Site, st *fakeserver.Store) (string, []string) {
	t.Helper()
	id := msgID(t)
	body := make([]string, 2000)
	for i := range body {
		body[i] = fmt.Sprintf("%04d %s", i, strings.Repeat("q", 64))
	}
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "timeout reply", body...))
	testkit.WaitFor(t, testkit.Deadline(), "the article in GROUP e2e.test", func() bool {
		return byteLimitGroupReady(s.Addr)
	})
	return id, body
}
