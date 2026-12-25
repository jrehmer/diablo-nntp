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
	"sync"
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
	from := len(generalLog(s))
	for _, c := range cs {
		c.nc, c.br, _ = dialSmall(t, s.Addr, c.ip)
		if _, err := io.WriteString(c.nc, "ARTICLE "+id+"\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	sent := time.Now()
	testkit.WaitFor(t, 120*time.Second, "dreaderd to close both clients that read nothing", func() bool {
		return letGo(s, from, "127.0.0.3") && letGo(s, from, "127.0.0.4")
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
// With 500 groups of long names (an answer of about 63 KB), "ratelimit 12000 list" and
// "sessiontimeout 2" for 127.0.0.3 (the timeout comes at the third second of the ratelimit at the
// latest, when at most 7 + 3 x 12 KB of the answer has been made), a client that sends LIST
// ACTIVE right after the greeting gets the whole answer (as a client with no limit gets it), its
// ".", then "400 <host>: Session timeout.", then the close, at least 3 s after the connect (the
// answer took longer than the session). Fails on 605304cf: the 400 went in after the part of the
// answer then queued (a line within the list of groups) and the rest of the answer was dropped.
func TestReaderSessionTimeoutListWhole(t *testing.T) {
	var groups []string
	for i := 0; i < 500; i++ {
		groups = append(groups, fmt.Sprintf("e2e.lw%03d.%s", i, strings.Repeat("w", 90)))
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Access: timeoutAccess([3]string{"rplist", "ratelimit 12000 list; sessiontimeout 2", "127.0.0.3"})})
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
	if len(ref) < len(groups) || size < 55000 {
		t.Fatalf("LIST ACTIVE with no limit: %d lines, %d bytes; want the %d groups, over 55000 bytes", len(ref), size, len(groups))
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
// (readerdef "feed yes", "ratelimit 4000 other", "sessiontimeout 4", "txbufsize 4096"), with a
// 16 KB receive buffer, sends 400 HELP lines at once and reads nothing. The ratelimit holds the
// writes to 4000 bytes a second, well below what the socket buffers take, so dreaderd answers
// all the lines while it waits to write, and most of the answers (about 80 KB) stay queued in
// dreaderd. (With a ratelimit above what the socket buffers take, how much stays queued
// depended on where in a second the connection came: dreaderd answers one line each time the
// socket can take more, and with the buffers full first, it had only part of one answer left
// to write when the timeout came, and the 400 went out at once.) 5 s after the connect the
// peer reads 8 KB of the answers, so that the connection can take output again and the feed
// process looks at it (one more command would not wake it: while lines of the peer's are
// still unread in dreaderd's buffer, the process does not watch the connection for more). The
// test then waits for the session timeout to be logged, checks that the connection is not
// closed a second later and (Linux) that dreaderd's side holds unsent bytes again, so the
// output stalls, and wants dreaderd to close the connection within 150 s ("closed from"
// logged), with "timeout output 127.0.0.5" logged. The feed process makes that pass about
// every 30 to 40 s; the first one after the stall can still write what fits in the socket's
// send buffer (the ratelimit left it not quite full), and that write starts the time again, so
// on the Debian test VM the close came at the second pass, 64 to 82 s after the session
// timeout. Fails on 605304cf: nothing woke the feed process for the connection again, and it
// stayed open.
func TestReaderSessionTimeoutFeedNotReadingClosed(t *testing.T) {
	const peer = "127.0.0.5"
	access := strings.Replace(DefaultReaderAccess, "access 127.0.0.1 rp\n",
		"readerdef rpfeed\n    feed yes\n    ratelimit 4000 other\n    sessiontimeout 4\n    txbufsize 4096\nend\n"+
			"access 127.0.0.1 rp\naccess "+peer+" rpfeed\n", 1)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	start, from := time.Now(), len(generalLog(s))
	nc, _, g := dialSmall(t, s.Addr, peer)
	if !strings.Contains(g, "FEED") {
		t.Fatalf("greeting from %s %q: not the feed-only service, the test has lost its trigger", peer, g)
	}
	nc.SetWriteDeadline(time.Now().Add(testkit.Deadline()))
	if _, err := io.WriteString(nc, strings.Repeat("HELP\r\n", 400)); err != nil {
		t.Fatalf("the HELP lines: %v", err)
	}
	time.Sleep(time.Until(start.Add(3500 * time.Millisecond)))
	if strings.Contains(generalLog(s), "closed from "+peer) {
		t.Fatalf("the feed connection was closed before its session timeout, the test has lost its trigger")
	}
	time.Sleep(time.Until(start.Add(5 * time.Second)))
	nc.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	if _, err := io.ReadFull(nc, make([]byte, 8192)); err != nil {
		t.Fatalf("reading 8 KB of the answers: %v", err)
	}
	testkit.WaitFor(t, 15*time.Second, "the session timeout of the feed connection", func() bool {
		return strings.Contains(generalLog(s), "timeout session "+peer)
	})
	found := time.Now()
	time.Sleep(time.Second)
	if letGo(s, from, peer) {
		t.Fatalf("the feed connection was closed at once after its session timeout: its output was not held back, the test has lost its trigger")
	}
	if runtime.GOOS == "linux" {
		testkit.WaitFor(t, 15*time.Second, "unsent bytes on dreaderd's side of the feed connection (its output stalled)", func() bool {
			tx, _ := tcpQueues(nc.RemoteAddr().(*net.TCPAddr).Port, nc.LocalAddr().(*net.TCPAddr).Port)
			return tx > 0
		})
	}
	testkit.WaitFor(t, 150*time.Second, "dreaderd to close the feed connection that reads nothing", func() bool {
		return letGo(s, from, peer)
	})
	t.Logf("closed %v after the session timeout", time.Since(found).Round(100*time.Millisecond))
	if !strings.Contains(generalLog(s), "timeout output "+peer) {
		t.Errorf("closed without \"timeout output %s\" logged", peer)
	}
}

// TestReaderIdleTimeoutMidArticle: a client in the middle of sending an article when its idle
// timeout comes gets the 400 at once and the close, and its article is not taken. Three
// clients with "idletimeout 2" (127.0.0.3 may post; 127.0.0.4 and 127.0.0.5 may feed and read,
// so a reader process serves them) send POST and get its 340, IHAVE and get its 335, and a
// TAKETHIS with no valid Message-ID (refused: its article is read and dropped), then the head
// and the first body line of an article. They send nothing for 3.5 s, then the first byte of
// the next body line, with no line end, so that the reader looks at the connection at once
// (else at its next pass over all connections, up to 30 s later). Each must get
// "400 <host>: Idle timeout." alone, then the close, within 5 s; general.log has "timeout idle"
// for each and no "timeout output". The rest of the article each then sends is not taken: the
// post server gets no article. Fails on 61a09890: none got the 400 at the timeout; when each
// then sent the rest of its article (5 s later), the IHAVE got 235 (its article taken) and the
// TAKETHIS 439, each then the 400, and the POST client was closed with no 400 ("timeout
// output": no output had gone out since the timeout).
func TestReaderIdleTimeoutMidArticle(t *testing.T) {
	_, spool := spoolStore(t)
	var mu sync.Mutex
	var posted []string
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, _ []string) {
			mu.Lock()
			defer mu.Unlock()
			posted = append(posted, id)
		},
	})})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: timeoutAccess(
		[3]string{"rpmidpost", "post yes; idletimeout 2", "127.0.0.3"},
		[3]string{"rpmidihave", "feed yes; idletimeout 2", "127.0.0.4"},
		[3]string{"rpmidtakethis", "feed yes; idletimeout 2", "127.0.0.5"})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})

	type client struct {
		ip, cmd, reply string // reply: how the answer to cmd starts ("" for none)
		art            []string
		nc             net.Conn
		br             *bufio.Reader
		at             time.Time // the article stalled
	}
	postID, ihaveID := msgID(t), msgID(t)
	body := []string{"first body line", "last body line"}
	cs := []*client{
		{ip: "127.0.0.3", cmd: "POST", reply: "340 ", art: append([]string{
			"From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test",
			"Subject: idle timeout mid-article", "Message-ID: " + postID, ""}, body...)},
		{ip: "127.0.0.4", cmd: "IHAVE " + ihaveID, reply: "335",
			art: newArticle(ihaveID, "e2e.test", "idle timeout mid-article", body...)},
		{ip: "127.0.0.5", cmd: "TAKETHIS not-a-message-id",
			art: newArticle(msgID(t), "e2e.test", "idle timeout mid-article", body...)},
	}
	for _, c := range cs {
		var g string
		var err error
		c.nc, c.br, g, err = rawDialFrom(t, s.Addr, c.ip, testkit.Deadline())
		if err != nil || !strings.HasPrefix(g, "20") {
			t.Fatalf("greeting from %s %q %v", c.ip, g, err)
		}
		if _, err := io.WriteString(c.nc, c.cmd+"\r\n"); err != nil {
			t.Fatal(err)
		}
		if c.reply != "" {
			if l, err := c.br.ReadString('\n'); err != nil || !strings.HasPrefix(l, c.reply) {
				t.Fatalf("%s from %s: %q %v, want %q...", c.cmd, c.ip, l, err, c.reply)
			}
		}
		// all of the article but its last body line and its "."
		if _, err := io.WriteString(c.nc, strings.Join(c.art[:len(c.art)-1], "\r\n")+"\r\n"); err != nil {
			t.Fatal(err)
		}
		c.at = time.Now()
	}
	time.Sleep(time.Until(cs[len(cs)-1].at.Add(3500 * time.Millisecond)))
	last := body[len(body)-1]
	for _, c := range cs {
		io.WriteString(c.nc, last[:1]) // the server may have closed already: an error is no failure
	}
	woke := time.Now()

	want := []string{"400 " + PathHost + ": Idle timeout."}
	for _, c := range cs {
		lines, closed := readToClose(c.nc, c.br, time.Until(woke.Add(5*time.Second)))
		// the rest of the article: it must not be taken
		_, werr := io.WriteString(c.nc, last[1:]+"\r\n.\r\n")
		if slices.Equal(lines, want) && closed {
			continue
		}
		var after []string
		var closedAfter bool
		if !closed && werr == nil {
			after, closedAfter = readToClose(c.nc, c.br, 10*time.Second)
		}
		t.Errorf("%s from %s, stalled mid-article past idletimeout: %q, closed %v, within 5 s; want %q, then the close. After the rest of the article: %q, closed %v",
			c.cmd, c.ip, lines, closed, want, after, closedAfter)
	}
	time.Sleep(2 * time.Second)
	mu.Lock()
	if len(posted) > 0 {
		t.Errorf("the post server got %q: the article of the POST cut off by the idle timeout was taken", posted)
	}
	mu.Unlock()
	log := generalLog(s)
	for _, c := range cs {
		if n := strings.Count(log, "timeout idle "+c.ip); n != 1 {
			t.Errorf("\"timeout idle %s\" logged %d times, want once", c.ip, n)
		}
		if strings.Contains(log, "timeout output "+c.ip) {
			t.Errorf("\"timeout output %s\" logged: closed without its 400", c.ip)
		}
	}
}

// TestReaderIdleTimeoutNocemFetch: a feed connection that waits while the body of a NoCeM
// notice is fetched for it (readernocem and readernocemfetch on, a header-only feed) reads no
// command and is sent nothing of the fetch, so its idle timeout ends it at once: the 400, then
// the close. The peer (readerdef feed with "idletimeout 2", a feed-only process) feeds a notice
// header-only and gets its 235; the spool server takes the request for the notice's body and
// never answers. At the feed process's next pass over all connections (every 30 s or so)
// "timeout idle" is logged; the peer must then read "400 <host>: Idle timeout." within 3 s,
// then the close. Fails on 61a09890: no 400 then (the timeout waited for the end of the fetch,
// which has a 60-second limit).
func TestReaderIdleTimeoutNocemFetch(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	notice, nid := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: "e2e-timeout"}, msgID(t)+" e2e.test"))))

	// ARTICLE for the notice gets no reply at all
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	spool := fakeserver.New(t, fakeserver.Options{Store: st,
		Faults: fakeserver.Faults{OverrideLine: map[string][]string{"ARTICLE " + nid: {}}}})
	access := strings.Replace(DefaultReaderAccess, "readerdef feed\n    feed yes\nend\n",
		"readerdef feed\n    feed yes\n    idletimeout 2\nend\n", 1)
	if access == DefaultReaderAccess {
		t.Fatal("no readerdef feed in DefaultReaderAccess to add idletimeout to")
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
		Config: map[string]string{"readernocem": "on", "readernocemfetch": "on"}})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)

	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(250, "MODE HEADFEED")
	headFeedArticle(t, p, st, "news.lists.filters", true, notice)
	testkit.WaitFor(t, testkit.Deadline(), "the spool server asked for "+nid, func() bool {
		return spoolAsked(spool, nid)
	})
	asked := time.Now()
	testkit.WaitFor(t, 100*time.Second, "the idle timeout of the feed connection", func() bool {
		return strings.Contains(generalLog(s), "timeout idle "+PeerIP)
	})
	t.Logf("the idle timeout came %v after the request for the body", time.Since(asked).Round(100*time.Millisecond))
	if drop := "notice " + nid + " dropped: no spool server sent its body within 60 seconds"; strings.Contains(generalLog(s), drop) {
		t.Fatalf("the fetch was given up (%q) before the idle timeout was found: the test has lost its trigger", drop)
	}
	p.Deadline = 3 * time.Second
	want := "400 " + PathHost + ": Idle timeout."
	line, err := p.ReadLine()
	if line != want || err != nil {
		t.Fatalf("the peer waiting for the fetch, after its idle timeout: %q (%v) within 3 s; want %q, then the close", line, err, want)
	}
	if more, err := p.ReadLine(); err == nil {
		t.Errorf("after the 400: %q, want the close", more)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Errorf("not closed within 3 s of the 400")
	}
}

// TestReaderIdleTimeoutSpoolStat: a STAT by message-id that dreaderd fetches from the spool
// server has its whole answer, the 223 line, sent as soon as the spool side passes it on; the
// rest of the article is read from the server only for dreaderd itself, and nothing more goes
// to the client. When the client's idle timeout comes while the spool server is still sending
// that article, the 400 must follow the 223 at once. The spool server (readercache off) sends
// the first 3000 bytes of its ARTICLE reply (status, headers, part of the body), then nothing
// for 150 s. The client (readerdef with "idletimeout 2") sends "STAT <id>" and must read the
// 223 at once; once "timeout idle" is logged (the reader's pass over all connections, every
// 30 s or so) it must read "400 <host>: Idle timeout." within 5 s, then the close. Fails on
// 40da330e: no 400 then (the 400 waited for the end of the article from the spool server).
func TestReaderIdleTimeoutSpoolStat(t *testing.T) {
	const ip = "127.0.0.3"
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	stall := map[string]fakeserver.Split{"ARTICLE": {Size: 3000, Gap: 150 * time.Second}}
	spool := fakeserver.New(t, fakeserver.Options{Store: st, Deadline: 200 * time.Second,
		Faults: fakeserver.Faults{Split: stall}})
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Access: timeoutAccess([3]string{"rpstat", "idletimeout 2", ip})})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s", generalLog(s))
		}
	})
	id := msgID(t)
	body := make([]string, 300)
	for i := range body {
		body[i] = fmt.Sprintf("%03d stalled spool line", i)
	}
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "stalled spool", body...))

	nc, br, g, err := rawDialFrom(t, s.Addr, ip, testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from %s %q %v", ip, g, err)
	}
	if _, err := io.WriteString(nc, "STAT "+id+"\r\n"); err != nil {
		t.Fatal(err)
	}
	nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, "223 0 "+id) {
		t.Fatalf("STAT %s: %q %v, want the 223 at once, the test has lost its trigger", id, first, err)
	}
	asked := time.Now()
	testkit.WaitFor(t, 100*time.Second, "the idle timeout of the STAT client", func() bool {
		return strings.Contains(generalLog(s), "timeout idle "+ip)
	})
	t.Logf("the idle timeout came %v after the 223", time.Since(asked).Round(100*time.Millisecond))
	if strings.Contains(generalLog(s), "Timeout elapsed waiting for") {
		t.Fatalf("dreaderd gave up on the spool server first, the test has lost its trigger")
	}
	want := []string{"400 " + PathHost + ": Idle timeout."}
	lines, closed := readToClose(nc, br, 5*time.Second)
	if !slices.Equal(lines, want) || !closed {
		more, closedLater := readToClose(nc, br, 90*time.Second)
		t.Errorf("STAT client after its idle timeout: %q, closed %v, within 5 s; want %q, then the close. Within 90 s more: %q, closed %v; \"timeout output %s\" logged: %v",
			lines, closed, want, more, closedLater, ip, strings.Contains(generalLog(s), "timeout output "+ip))
	}
}
