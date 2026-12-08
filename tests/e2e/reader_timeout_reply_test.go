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
	"os"
	"path/filepath"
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
// client that does not read stays queued in dreaderd. (With 1 KB the idle timeout came only at
// the reader's second pass over all connections, 30 s later, in our runs; with 16 KB and 64 KB
// at the first.) It returns the connection, a reader on it and the greeting (without its CRLF).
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
// from" logged). Each must have gone through the wait for its output: general.log has its
// timeout ("timeout idle 127.0.0.3", "timeout session 127.0.0.4"), then, at least 2 s later
// (idletimeout or sessiontimeout), "timeout output" for it (closed with its output not taken).
// Each then reads the start of the article (the 220 line and more: what the socket buffers
// held), no 400 (it was queued behind the article), and the close. Fails on c960b7a0, where
// the timeout closed the connection at once: no "timeout output".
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
	log := generalLog(s)
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "timeout ") && (strings.Contains(l, "127.0.0.3") || strings.Contains(l, "127.0.0.4")) {
			t.Logf("%s", l)
		}
	}
	for _, c := range cs {
		timeout := map[string]string{"127.0.0.3": "timeout idle 127.0.0.3", "127.0.0.4": "timeout session 127.0.0.4"}[c.ip]
		tt, ok := logTime(log, timeout)
		to, okOut := logTime(log, "timeout output "+c.ip)
		if !ok || !okOut || to.Sub(tt) < 2*time.Second {
			t.Errorf("%s: %q at %v (logged %v), \"timeout output %s\" at %v (logged %v); want both, the second at least 2 s after the first (the wait for the output, then the close)",
				c.ip, timeout, tt.Format("15:04:05.000"), ok, c.ip, to.Format("15:04:05.000"), okOut)
		}
		lines, closed := readToClose(c.nc, c.br, 10*time.Second)
		if !closed || len(lines) < 10 || !strings.HasPrefix(lines[0], "220 ") ||
			slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "400 ") }) {
			t.Errorf("%s after the close: %d lines, the first %q, the last %q, closed %v; want the start of the article, no 400, then the close",
				c.ip, len(lines), lines[:min(1, len(lines))], lines[max(0, len(lines)-3):], closed)
		}
	}
}

// logTime returns the time stamp of the first line of log (general.log: "2006-01-02
// 15:04:05.000 ...") that contains what, and whether there is one.
func logTime(log, what string) (time.Time, bool) {
	for _, l := range strings.Split(log, "\n") {
		if !strings.Contains(l, what) || len(l) < 23 {
			continue
		}
		if ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", l[:23], time.Local); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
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

// TestReaderSessionTimeoutListWhole: a timeout that comes while an answer of more than one pass
// is going out waits for its end: the 400 must not go inside the answer. LIST ACTIVE is written
// as the client takes it (dreaderd fills its output buffer of about 7 KB, then waits for room).
// With 150 groups of long names (an answer of about 19 KB), "ratelimit 4000 list" and
// "sessiontimeout 2" for 127.0.0.3, a client that sends LIST ACTIVE right after the greeting gets
// the whole answer (as a client with no limit gets it), its ".", then "400 <host>: Session
// timeout.", then the close, at least 3 s after the connect (the answer took longer than the
// session). Fails on 605304cf: the 400 went in after the part of the answer then queued (a line
// within the list of groups) and the rest of the answer was dropped.
func TestReaderSessionTimeoutListWhole(t *testing.T) {
	var groups []string
	for i := 0; i < 150; i++ {
		groups = append(groups, fmt.Sprintf("e2e.lw%03d.%s", i, strings.Repeat("w", 90)))
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Access: timeoutAccess([3]string{"rplist", "ratelimit 4000 list; sessiontimeout 2", "127.0.0.3"})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	c := s.Reader(t)
	c.ExpectCmd(215, "LIST ACTIVE")
	ref := c.ReadDotLines()
	c.Close()
	size := 0
	for _, l := range ref {
		size += len(l) + 2
	}
	if len(ref) < len(groups) || size < 16000 {
		t.Fatalf("LIST ACTIVE with no limit: %d lines, %d bytes; want the %d groups, over 16000 bytes", len(ref), size, len(groups))
	}

	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.3", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from 127.0.0.3 %q %v", g, err)
	}
	if _, err := io.WriteString(nc, "LIST ACTIVE\r\n"); err != nil {
		t.Fatal(err)
	}
	lines, closed := readToClose(nc, br, 30*time.Second)
	took := time.Since(start)
	t.Logf("an answer of %d bytes; closed %v after the connect", size, took.Round(10*time.Millisecond))
	ok := len(lines) == len(ref)+3 && strings.HasPrefix(lines[0], "215 ") &&
		slices.Equal(lines[1:len(ref)+1], ref) && lines[len(ref)+1] == "." &&
		lines[len(ref)+2] == "400 "+PathHost+": Session timeout." && closed
	if !ok {
		in := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "400 ") })
		t.Fatalf("LIST ACTIVE from 127.0.0.3: %d lines (the 400 at line %d), the last %q, closed %v; want the 215 line, the %d lines of the answer, \".\", \"400 %s: Session timeout.\", then the close",
			len(lines), in+1, lines[max(0, len(lines)-3):], closed, len(ref), PathHost)
	}
	if took < 3*time.Second {
		t.Fatalf("the answer was out %v after the connect: the ratelimit did not hold it past the session timeout, the test has lost its trigger", took)
	}
	if n := strings.Count(generalLog(s), "timeout session 127.0.0.3"); n != 1 {
		t.Errorf("\"timeout session 127.0.0.3\" logged %d times, want once", n)
	}
}

// TestReaderSessionTimeoutSpoolArticleWhole: the same for an article that comes from the spool
// server while the client waits: dreaderd passes its lines on as they arrive. The spool server
// sends its reply to ARTICLE one line every 15 ms (an article of 300 body lines: about 4.7 s);
// with "sessiontimeout 2" for 127.0.0.3, a client that sends ARTICLE gets the whole article, its
// ".", then "400 <host>: Session timeout.", then the close. Fails on 605304cf: the 400 went in
// after the lines then passed on, the request was dropped, and the article was cut.
func TestReaderSessionTimeoutSpoolArticleWhole(t *testing.T) {
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	slow := map[string]time.Duration{"ARTICLE": 15 * time.Millisecond, "BODY": 15 * time.Millisecond}
	spool := fakeserver.New(t, fakeserver.Options{Store: st, Faults: fakeserver.Faults{LineDelay: slow}})
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Access: timeoutAccess([3]string{"rpart", "sessiontimeout 2", "127.0.0.3"})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})
	id := msgID(t)
	body := make([]string, 300)
	for i := range body {
		body[i] = fmt.Sprintf("%03d slow spool line", i)
	}
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "slow spool", body...))
	testkit.WaitFor(t, testkit.Deadline(), "the article in GROUP e2e.test", func() bool {
		return byteLimitGroupReady(s.Addr)
	})

	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.3", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from 127.0.0.3 %q %v", g, err)
	}
	if _, err := io.WriteString(nc, "ARTICLE "+id+"\r\n"); err != nil {
		t.Fatal(err)
	}
	lines, closed := readToClose(nc, br, 30*time.Second)
	took := time.Since(start)
	t.Logf("closed %v after the connect", took.Round(10*time.Millisecond))
	checkArticleThen(t, "ARTICLE from 127.0.0.3", lines, closed, body, "400 "+PathHost+": Session timeout.")
	if took < 3*time.Second {
		t.Fatalf("the article was out %v after the connect: the spool server did not hold it past the session timeout, the test has lost its trigger", took)
	}
}

// TestReaderSessionTimeoutFeedNotReadingClosed: a feed-only process (readerfeedforks) has no
// pass over all its connections every 30 s, as a reader process has; one that a timeout has
// ended and whose output does not move must still be closed. A feed connection from 127.0.0.5
// (readerdef "feed yes", "sessiontimeout 2", "txbufsize 4096"), with a 16 KB receive buffer,
// sends MODE STREAM and 4000 CHECK lines at once and reads nothing: the answers (about 110 KB)
// fill the socket buffers and the rest stays queued in dreaderd. 2.5 s after the connect it
// sends one more CHECK: the session timeout is found, and the 400 is queued behind the rest.
// dreaderd must close the connection within 90 s ("closed from" logged), with "timeout
// output 127.0.0.5" logged. Fails on 605304cf: nothing woke the feed process for the
// connection again, and it stayed open.
func TestReaderSessionTimeoutFeedNotReadingClosed(t *testing.T) {
	const peer = "127.0.0.5"
	access := strings.Replace(DefaultReaderAccess, "access 127.0.0.1 rp\n",
		"readerdef rpfeed\n    feed yes\n    sessiontimeout 2\n    txbufsize 4096\nend\naccess 127.0.0.1 rp\naccess "+peer+" rpfeed\n", 1)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	start := time.Now()
	nc, _, _ := dialSmall(t, s.Addr, peer)
	var b strings.Builder
	b.WriteString("MODE STREAM\r\n")
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&b, "CHECK <%04d.flood@e2e.test>\r\n", i)
	}
	nc.SetWriteDeadline(time.Now().Add(testkit.Deadline()))
	if _, err := io.WriteString(nc, b.String()); err != nil {
		t.Fatalf("the CHECK lines: %v", err)
	}
	time.Sleep(time.Until(start.Add(2500 * time.Millisecond)))
	if runtime.GOOS == "linux" {
		if tx, _ := tcpQueues(nc.RemoteAddr().(*net.TCPAddr).Port, nc.LocalAddr().(*net.TCPAddr).Port); tx <= 0 {
			t.Fatalf("dreaderd's side of the connection has %d bytes unsent: the answers are not held back, the test has lost its trigger", tx)
		}
	}
	if _, err := io.WriteString(nc, "CHECK <last.flood@e2e.test>\r\n"); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 15*time.Second, "the session timeout of the feed connection", func() bool {
		return strings.Contains(generalLog(s), "timeout session "+peer)
	})
	found := time.Now()
	testkit.WaitFor(t, 90*time.Second, "dreaderd to close the feed connection that reads nothing", func() bool {
		return letGo(s, peer)
	})
	t.Logf("closed %v after the session timeout", time.Since(found).Round(100*time.Millisecond))
	if !strings.Contains(generalLog(s), "timeout output "+peer) {
		t.Errorf("closed without \"timeout output %s\" logged", peer)
	}
}

// TestReaderInitialTimeoutOutputTimeFromEnd: after readerinitialtimeout has ended a session, the
// time the client has for its output (here sessiontimeout, with no idletimeout) counts from the
// end of the session, not from its last write. A preloaded gettimeofday() moves the reader's
// clock (that of the idle and session timeouts; readerinitialtimeout goes by another clock). With
// readerinitialtimeout 10, readerforks 1, and "sessiontimeout 600; txbufsize 4096" for 127.0.0.3
// and 127.0.0.4: a client from 127.0.0.4 sends DATE and then nothing (a marker: its session
// timeout shows when the reader has checked all connections); a client from 127.0.0.3 with a
// 16 KB receive buffer sends 6000 lines of one space at once and reads nothing: their "500
// What?" answers (66 KB) fill the socket buffers, and the last write that goes out is at once.
// It sends no command, and readerinitialtimeout ends it 10 s later, its 400 queued behind. The
// clock then jumps to 605 s after the last write (595 s after the end of the session): the
// marker gets its session timeout, and the client must still be open ("timeout output" not
// logged). The clock jumps 60 s further: the client must be closed, with "timeout output
// 127.0.0.3" logged, and read the start of its output and no 400. Fails on 605304cf: the
// check counted from the last write and closed the client at the first jump. Skipped where
// the preloaded library cannot be built or loaded.
func TestReaderInitialTimeoutOutputTimeFromEnd(t *testing.T) {
	so := preloadShim(t, "clockjump", withMark(clockJumpSource))
	dir := t.TempDir()
	jump := filepath.Join(dir, "jump")
	mark := filepath.Join(dir, "mark")
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
		Access: timeoutAccess([3]string{"rpinit", "sessiontimeout 600; txbufsize 4096", "127.0.0.3"},
			[3]string{"rpmark", "sessiontimeout 600", "127.0.0.4"}),
		Config: map[string]string{"readerforks": "1", "readerinitialtimeout": "10"}})
	s.Env = append(s.Env, lockFaultEnv(so), "CLOCKJUMP_FILE="+jump, "SHIM_MARK="+mark)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s\nmarks:\n%s", generalLog(s), strings.Join(shimMarks(mark), "\n"))
		}
	})
	startReader(t, s, "[127.0.0.1]:"+strings.TrimPrefix(s.Addr, "127.0.0.1:"))
	count := func(what string) int { return strings.Count(generalLog(s), what) }

	mc, mbr, g, err := rawDialFrom(t, s.Addr, "127.0.0.4", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from 127.0.0.4 %q %v", g, err)
	}
	io.WriteString(mc, "DATE\r\n")
	mc.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	if l, err := mbr.ReadString('\n'); err != nil || !strings.HasPrefix(l, "111 ") {
		t.Fatalf("DATE from 127.0.0.4: %q %v", l, err)
	}

	nc, br, _ := dialSmall(t, s.Addr, "127.0.0.3")
	nc.SetWriteDeadline(time.Now().Add(testkit.Deadline()))
	if _, err := io.WriteString(nc, strings.Repeat(" \r\n", 6000)); err != nil {
		t.Fatalf("the lines of one space: %v", err)
	}
	last := time.Now()
	time.Sleep(time.Second)
	if runtime.GOOS == "linux" {
		if tx, _ := tcpQueues(nc.RemoteAddr().(*net.TCPAddr).Port, nc.LocalAddr().(*net.TCPAddr).Port); tx <= 0 {
			t.Fatalf("dreaderd's side of the connection has %d bytes unsent: the answers are not held back, the test has lost its trigger", tx)
		}
	}
	testkit.WaitFor(t, 20*time.Second, "the initial timeout of 127.0.0.3", func() bool {
		return count("timeout initial 127.0.0.3") > 0
	})
	if d := time.Since(last); d < 8*time.Second {
		t.Fatalf("the initial timeout came %v after the last write: too soon, the test has lost its margin", d)
	}

	// the clock at 605 s after the last write
	shift := int(time.Until(last.Add(605 * time.Second)).Seconds())
	if err := os.WriteFile(jump, []byte(fmt.Sprint(shift)), 0o644); err != nil {
		t.Fatal(err)
	}
	busy := s.Reader(t)
	testkit.WaitFor(t, 30*time.Second, "the session timeout of the marker 127.0.0.4", func() bool {
		busy.TryCmd("DATE")
		return count("timeout session 127.0.0.4") > 0
	})
	time.Sleep(time.Second)
	if n := count("timeout output 127.0.0.3"); n != 0 {
		t.Fatalf("\"timeout output 127.0.0.3\" logged at the check 605 s after the last write, 595 s after the end of the session: the time for the output counted from the last write")
	}

	// 60 s further: past the time from the end of the session
	if err := os.WriteFile(jump, []byte(fmt.Sprint(shift+60)), 0o644); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 30*time.Second, "the close of 127.0.0.3", func() bool {
		busy.TryCmd("DATE")
		return count("timeout output 127.0.0.3") > 0 && letGo(s, "127.0.0.3")
	})
	busy.Close()
	lines, closed := readToClose(nc, br, 10*time.Second)
	if !closed || len(lines) == 0 || lines[0] != "500 What?" ||
		slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "400 ") }) {
		t.Errorf("127.0.0.3 after the close: %d lines, the first %q, the last %q, closed %v; want \"500 What?\" lines, no 400, then the close",
			len(lines), lines[:min(1, len(lines))], lines[max(0, len(lines)-3):], closed)
	}
	if len(shimMarked(mark, fmt.Sprintf("gettimeofday shifted by %d", shift+60))) == 0 {
		t.Errorf("no process saw the clock moved on through the injector")
	}
}
