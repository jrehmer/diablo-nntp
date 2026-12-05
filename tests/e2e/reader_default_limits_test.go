package e2e

// D-428: a reader client that sent no command kept its reader slot until it disconnected,
// and a readerdef without maxconnperhost had no per-address limit. dreaderd now has
// readerinitialtimeout (default 10 seconds, for the first command, as INN's nnrpd
// initialtimeout) and a default maxconnperhost of 20 for readers. The connections of the
// feed-only processes (the header feed) take no reader slot and are not counted in a
// reader's maxconnperhost.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// rawDialFrom dials addr from ip and reads the first line within wait; it returns the
// connection, its reader and the line without its CRLF (an error if none came, or if it
// did not end in CRLF).
func rawDialFrom(t *testing.T, addr, ip string, wait time.Duration) (net.Conn, *bufio.Reader, string, error) {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}, Timeout: testkit.Deadline()}
	nc, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s from %s: %v", addr, ip, err)
	}
	t.Cleanup(func() { nc.Close() })
	br := bufio.NewReader(nc)
	nc.SetReadDeadline(time.Now().Add(wait))
	line, err := br.ReadString('\n')
	if err == nil && !strings.HasSuffix(line, "\r\n") {
		err = fmt.Errorf("line without CRLF: %q", line)
	}
	return nc, br, strings.TrimSuffix(line, "\r\n"), err
}

// readToClose reads lines until the server closes the connection or wait is over; closed
// tells which. A line is returned without its CRLF; one without a CRLF end is returned as
// it came (and so matches no expected line).
func readToClose(nc net.Conn, br *bufio.Reader, wait time.Duration) (lines []string, closed bool) {
	nc.SetReadDeadline(time.Now().Add(wait))
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			lines = append(lines, strings.TrimSuffix(line, "\r\n"))
		}
		if err != nil {
			return lines, errors.Is(err, io.EOF)
		}
	}
}

// TestReaderInitialTimeoutNoCommand: with readerinitialtimeout 2, a client that needs no login
// and sends nothing after the greeting gets "400 <host>: No command within 2 seconds" and the
// close, 2 to 6 seconds after it connected. A client that sent a command (DATE) at once is
// still served after the same time, and so are the feeds that sent nothing: the header feed
// (a feed-only process) and a peer that may feed and read (served by a reader process).
// Fails on e58dade1: dreaderd does not know readerinitialtimeout.
func TestReaderInitialTimeoutNoCommand(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "access 127.0.0.1 rp\n",
		"readerdef feedread\n    feed yes\n    read yes\nend\naccess 127.0.0.1 rp\naccess 127.0.0.7 feedread\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
		Config: map[string]string{"readerinitialtimeout": "2"}})

	start := time.Now()
	idle, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.1", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "200 ") {
		t.Fatalf("greeting %q %v", g, err)
	}
	c := s.Reader(t)
	c.ExpectCmd(111, "DATE")
	feed := s.dialFrom(t, PeerIP)
	peer := s.dialFrom(t, "127.0.0.7")
	if !strings.Contains(peer.Greeting, "NNTP-FEED") {
		t.Fatalf("feed and read peer: greeting %q, want NNTP-FEED", peer.Greeting)
	}

	lines, closed := readToClose(idle, br, 10*time.Second)
	el := time.Since(start)
	want := "400 " + PathHost + ": No command within 2 seconds"
	if len(lines) != 1 || lines[0] != want || !closed {
		t.Fatalf("idle client after %v: lines %q, closed %v; want %q, then the close", el, lines, closed, want)
	}
	if el < 2*time.Second || el > 6*time.Second {
		t.Fatalf("idle client closed after %v, want 2 to 6 s", el)
	}
	// the others are idle as long as the closed one now, plus a check of the reader
	time.Sleep(1500 * time.Millisecond)
	c.ExpectCmd(111, "DATE")
	c.ExpectCmd(205, "QUIT")
	feed.ExpectCmd(203, "MODE STREAM")
	peer.ExpectCmd(111, "DATE")
	testkit.WaitFor(t, 5*time.Second, "the timeout in general.log", func() bool {
		return strings.Contains(generalLog(s), "timeout initial 127.0.0.1 (no command within 2 seconds)")
	})
}

// TestReaderInitialTimeoutLogin: readerinitialtimeout covers the first command only, also
// where dreader.access needs AUTHINFO (AuthReaderAccess). With readerinitialtimeout 3, a client
// that sends nothing gets "400 <host>: No command within 3 seconds" and the close. A client
// that sends DATE and MODE READER (480) at once and then waits past the time without logging
// in, as a newsreader does while its user types the password, is not closed, and its login
// afterwards is accepted (281, then GROUP 211). A wrong password still gets 481. Fails on
// e58dade1: dreaderd does not know readerinitialtimeout.
func TestReaderInitialTimeoutLogin(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: AuthReaderAccess,
		Config: map[string]string{"readerinitialtimeout": "3"}})

	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.1", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting %q %v", g, err)
	}
	slow := s.Reader(t)
	slow.ExpectCmd(111, "DATE")
	slow.ExpectCmd(480, "MODE READER")

	lines, closed := readToClose(nc, br, 10*time.Second)
	el := time.Since(start)
	want := "400 " + PathHost + ": No command within 3 seconds"
	if len(lines) != 1 || lines[0] != want || !closed {
		t.Fatalf("client without a command after %v: lines %q, closed %v; want %q, then the close", el, lines, closed, want)
	}
	if el < 3*time.Second || el > 7*time.Second {
		t.Fatalf("client without a command closed after %v, want 3 to 7 s", el)
	}

	// the client with commands has waited as long, plus a check of the reader, without a login
	time.Sleep(1500 * time.Millisecond)
	slow.ExpectCmd(381, "AUTHINFO USER fred")
	slow.ExpectCmd(281, "AUTHINFO PASS fredspass")
	slow.ExpectCmd(211, "GROUP e2e.test")
	slow.ExpectCmd(205, "QUIT")

	bad := s.Reader(t)
	bad.ExpectCmd(381, "AUTHINFO USER fred")
	bad.ExpectCmd(481, "AUTHINFO PASS wrong")
	testkit.WaitFor(t, 5*time.Second, "the timeout in general.log", func() bool {
		return strings.Contains(generalLog(s), "timeout initial 127.0.0.1 (no command within 3 seconds)")
	})
	if n := strings.Count(generalLog(s), "timeout initial "); n != 1 {
		t.Fatalf("%d timeout lines, want 1 (the client without a command):\n%s", n, generalLog(s))
	}
}

// TestReaderInitialTimeoutDefault: without readerinitialtimeout in diablo.config, a client
// that sends nothing after the greeting gets "400 <host>: No command within 10 seconds" and
// the close within 14 seconds. Fails on e58dade1: the client is still connected after 15 s.
func TestReaderInitialTimeoutDefault(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	start := time.Now()
	nc, br, g, err := rawDialFrom(t, s.Addr, "127.0.0.1", testkit.Deadline())
	if err != nil || !strings.HasPrefix(g, "200 ") {
		t.Fatalf("greeting %q %v", g, err)
	}
	lines, closed := readToClose(nc, br, 15*time.Second)
	el := time.Since(start)
	want := "400 " + PathHost + ": No command within 10 seconds"
	if len(lines) != 1 || lines[0] != want || !closed || el < 10*time.Second || el > 14*time.Second {
		t.Fatalf("idle client after %v: lines %q, closed %v; want %q and the close after 10 to 14 s", el, lines, closed, want)
	}
}

// noHostLimit returns the dreader.access text access with "maxconnperhost 0" (no limit) in
// each readerdef: for a test that opens more reader sessions from one address than the
// default maxconnperhost (20, D-428) lets in.
func noHostLimit(access string) string {
	var b strings.Builder
	for _, l := range strings.SplitAfter(access, "\n") {
		b.WriteString(l)
		if strings.HasPrefix(l, "readerdef ") {
			b.WriteString("    maxconnperhost 0\n")
		}
	}
	return b.String()
}

// limitsAccess: 127.0.0.3 and 127.0.0.4 read with the default maxconnperhost, 127.0.0.5 with
// maxconnperhost 3 and 127.0.0.6 with maxconnperhost 0 (no limit); PeerIP feeds.
const limitsAccess = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef rp
    read yes
end
readerdef rp3
    read yes
    maxconnperhost 3
end
readerdef rpall
    read yes
    maxconnperhost 0
end
readerdef feed
    feed yes
end
access 127.0.0.1 rp
access 127.0.0.3 rp
access 127.0.0.4 rp
access 127.0.0.5 rp3
access 127.0.0.6 rpall
access ` + PeerIP + ` feed
`

// openSessions opens n sessions from ip; each gets 200 and answers DATE.
func openSessions(t *testing.T, s *Site, ip string, n int) []*client.Conn {
	t.Helper()
	cs := make([]*client.Conn, n)
	for i := range cs {
		cs[i] = s.dialFrom(t, ip)
		if !strings.HasPrefix(cs[i].Greeting, "20") {
			t.Fatalf("session %d from %s: greeting %q", i+1, ip, cs[i].Greeting)
		}
		cs[i].ExpectCmd(111, "DATE")
	}
	return cs
}

// expectRefusal dials from ip and wants a first line that starts with want (the vserver's
// newsadmin follows) within 5 s, then the close.
func expectRefusal(t *testing.T, s *Site, ip, want string) {
	t.Helper()
	nc, br, line, err := rawDialFrom(t, s.Addr, ip, 5*time.Second)
	if err != nil || !strings.HasPrefix(line, want) {
		t.Fatalf("connection from %s: first line %q (%v), want %q ...", ip, line, err, want)
	}
	if rest, closed := readToClose(nc, br, 5*time.Second); len(rest) != 0 || !closed {
		t.Fatalf("connection from %s after %q: %q, closed %v; want the close", ip, line, rest, closed)
	}
}

// TestReaderMaxConnPerHostDefault: a readerdef without maxconnperhost lets 20 reader
// sessions in from one address; the 21st gets "400 <host>: Too many connections from your
// host (max 20)" at once and the close, while another address still gets in, and after one
// of the 20 has quit a new one from the first address does too. The header feed is not a
// reader: 21 feed connections from one address all get in. Fails on e58dade1: the 21st
// reader session gets 200.
func TestReaderMaxConnPerHostDefault(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess,
		Config: map[string]string{"readerthreads": "32"}})

	cs := openSessions(t, s, "127.0.0.3", 20)
	expectRefusal(t, s, "127.0.0.3", "400 "+PathHost+": Too many connections from your host (max 20)")
	other := s.dialFrom(t, "127.0.0.4")
	other.ExpectCmd(111, "DATE")
	cs[0].ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, 5*time.Second, "a session from 127.0.0.3 again", func() bool {
		c, err := client.TryDialFrom(s.Addr, "127.0.0.3", 5*time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		return strings.HasPrefix(c.Greeting, "20")
	})

	feeds := make([]*client.Conn, 21)
	for i := range feeds {
		feeds[i] = s.dialFrom(t, PeerIP)
		if !strings.HasPrefix(feeds[i].Greeting, "20") {
			t.Fatalf("feed connection %d: greeting %q", i+1, feeds[i].Greeting)
		}
		feeds[i].ExpectCmd(203, "MODE STREAM")
	}
	if l := generalLog(s); !strings.Contains(l, "rejected: TooManyFromHost") {
		t.Fatalf("no TooManyFromHost refusal in general.log:\n%s", l)
	}
}

// TestReaderMaxConnPerHostSet: maxconnperhost in a readerdef still decides: 3 lets three
// sessions from 127.0.0.5 in and refuses the fourth with "(max 3)"; 0 means no limit (25
// sessions from 127.0.0.6, more than the default 20). Passes on e58dade1 too.
func TestReaderMaxConnPerHostSet(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess,
		Config: map[string]string{"readerthreads": "32"}})

	openSessions(t, s, "127.0.0.5", 3)
	expectRefusal(t, s, "127.0.0.5", "400 "+PathHost+": Too many connections from your host (max 3)")
	openSessions(t, s, "127.0.0.6", 25)
}

// feedLoginAccess: from 127.0.0.3, fred logs in to read (maxconnperhost 2) and feeder logs in
// to feed (feed only: the session moves to the feed-only process).
const feedLoginAccess = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
authdef fred
    user fred
    pass fredspass
end
authdef feeder
    user feeder
    pass feederpass
end
readerdef userfred
    read yes
    auth fred
    maxconnperhost 2
end
readerdef feedin
    feed yes
    auth feeder
end
access 127.0.0.3 userfred
access 127.0.0.3 feedin
`

// TestReaderMaxConnPerHostFeedApart: the feed connections from an address are not counted in
// the maxconnperhost of its reader sessions. From 127.0.0.3, two sessions log in as feeder
// (feed only) and stay; then two sessions log in as fred (maxconnperhost 2) and the third
// gets "400 <host>: Too many connections from your host (max 2)". Fails on e58dade1: the
// first fred session is refused, the two feeds counted in its limit.
func TestReaderMaxConnPerHostFeedApart(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: feedLoginAccess})

	login := func(user, pass string) *client.Conn {
		t.Helper()
		c, err := client.TryDialFrom(s.Addr, "127.0.0.3", 5*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", user, err)
		}
		c = c.WithTB(t)
		if !strings.HasPrefix(c.Greeting, "20") {
			t.Fatalf("%s: greeting %q", user, c.Greeting)
		}
		c.ExpectCmd(381, "AUTHINFO USER %s", user)
		c.ExpectCmd(281, "AUTHINFO PASS %s", pass)
		return c
	}
	for i := 0; i < 2; i++ {
		f := login("feeder", "feederpass")
		f.ExpectCmd(203, "MODE STREAM")
	}
	for i := 0; i < 2; i++ {
		c := login("fred", "fredspass")
		c.ExpectCmd(211, "GROUP e2e.test")
	}
	expectRefusal(t, s, "127.0.0.3", "400 "+PathHost+": Too many connections from your host (max 2)")
}

// TestReaderFeedTakesNoReaderSlot: with readerforks 1 and readerthreads 3, the header feed's
// connection (PeerIP, feed only) does not take one of the three reader slots: three clients
// get their greeting while the feed is connected. A fourth client waits (the slots are full)
// and gets its greeting once one of the three has quit. Fails on e58dade1: the third client
// gets no greeting while the feed is connected (dreaderd stopped listening at three active
// connections, the feed among them).
func TestReaderFeedTakesNoReaderSlot(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: limitsAccess,
		Config: map[string]string{"readerforks": "1", "readerthreads": "3", "readerfeedforks": "1"}})

	feed := s.dialFrom(t, PeerIP)
	feed.ExpectCmd(203, "MODE STREAM")
	cs := make([]*client.Conn, 3)
	for i := range cs {
		c, err := client.TryDialFrom(s.Addr, "127.0.0.3", 5*time.Second)
		if err != nil {
			t.Fatalf("client %d of 3 with the feed connected: %v", i+1, err)
		}
		cs[i] = c.WithTB(t)
		cs[i].ExpectCmd(111, "DATE")
	}

	// the reader slots are full: the fourth waits with no greeting until one quits
	nc, br, line, err := rawDialFrom(t, s.Addr, "127.0.0.4", 1500*time.Millisecond)
	if err == nil || line != "" {
		t.Fatalf("fourth client with three reader slots taken: %q %v, want no greeting yet", line, err)
	}
	cs[0].ExpectCmd(205, "QUIT")
	nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "20") {
		t.Fatalf("fourth client after a slot was freed: %q %v", line, err)
	}
	feed.ExpectCmd(205, "QUIT")
}
