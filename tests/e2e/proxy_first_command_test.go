package e2e

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// proxyFirstCommandAccess: the proxies 127.0.0.3 (haproxy, readerdef hp) and 127.0.0.4
// (useproxied, readerdef up) may read all groups. Of the clients behind them 10.9.8.7 has no
// access line, 10.9.8.8 may read e2e.other only, 10.9.8.9 must log in, and 10.9.8.10 may read
// and post in all groups (the control).
const proxyFirstCommandAccess = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef other
    group e2e.other
end
authdef login
    user u
    pass p
end
readerdef rp
    read yes
    post yes
end
readerdef feed
    feed yes
end
readerdef hp
    read yes
    haproxy yes
    proxyfrom 127.0.0.3
end
readerdef up
    read yes
    useproxied yes
    proxyfrom 127.0.0.4
end
readerdef lim
    read yes
    groups other
end
readerdef member
    read yes
    auth login
end
access 127.0.0.1 rp
access ` + PeerIP + ` feed
access 127.0.0.3 hp
access 127.0.0.4 up
access 10.9.8.8 lim
access 10.9.8.9 member
access 10.9.8.10 rp
`

// proxyConn is a raw connection to the reader. Each read waits at most testkit.Deadline();
// lines keeps every line read, without its CR LF, for the checks and the log; err is the
// error that ended the last read that failed (EOF, a reset, the deadline).
type proxyConn struct {
	t     *testing.T
	c     net.Conn
	r     *bufio.Reader
	lines []string
	err   error
}

// dialProxyConn connects to addr, from the local address from ("" for any).
func dialProxyConn(t *testing.T, addr, from string) *proxyConn {
	t.Helper()
	d := net.Dialer{Timeout: testkit.Deadline()}
	if from != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(from)}
	}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("connect %s from %q: %v", addr, from, err)
	}
	t.Cleanup(func() { c.Close() })
	return &proxyConn{t: t, c: c, r: bufio.NewReader(c)}
}

// send writes s in one write; an error is logged only (the server may have closed).
func (p *proxyConn) send(s string) {
	if _, err := p.c.Write([]byte(s)); err != nil {
		p.t.Logf("write %q: %v", s, err)
	}
}

// line reads the next line; ok is false at EOF, on an error or when the deadline passes.
func (p *proxyConn) line() (string, bool) {
	p.c.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	l, err := p.r.ReadString('\n')
	if err != nil {
		p.err = err
		if l != "" {
			p.lines = append(p.lines, l+" (no newline)")
		}
		return "", false
	}
	l = strings.TrimRight(l, "\r\n")
	p.lines = append(p.lines, l)
	return l, true
}

// until reads lines up to the first one for which match is true and returns it; ok is false
// if the connection ended or a read hit the deadline first.
func (p *proxyConn) until(match func(string) bool) (string, bool) {
	for {
		l, ok := p.line()
		if !ok {
			return "", false
		}
		if match(l) {
			return l, true
		}
	}
}

// rest reads to the end of the connection and tells whether the server closed it: the read
// ended by EOF, or by a connection reset, which the close can cause when a line the client
// sent was not read. false: a read hit the deadline (or another error) first, the connection
// was still open.
func (p *proxyConn) rest() bool {
	for {
		if _, ok := p.line(); !ok {
			return errors.Is(p.err, io.EOF) || errors.Is(p.err, syscall.ECONNRESET)
		}
	}
}

// has tells whether a line read so far starts with prefix.
func (p *proxyConn) has(prefix string) bool {
	for _, l := range p.lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

func isGreeting(l string) bool { return strings.HasPrefix(l, "200 ") || strings.HasPrefix(l, "201 ") }

// own reads up to the client's own greeting or refusal (200, 201 or 502) and returns it, ""
// if none came. On the useproxied path the first line must be the greeting of the proxy's
// readerdef, which does not count: the client's own line comes after it.
func (p *proxyConn) own(useproxied bool) string {
	if useproxied {
		if l, ok := p.line(); !ok || !isGreeting(l) {
			return ""
		}
	}
	l, _ := p.until(func(l string) bool { return isGreeting(l) || strings.HasPrefix(l, "502 ") })
	return l
}

// quit sends QUIT and reads up to its 205; it tells whether the 205 came.
func (p *proxyConn) quit() bool {
	p.send("QUIT\r\n")
	_, ok := p.until(func(l string) bool { return strings.HasPrefix(l, "205 ") })
	return ok
}

// proxyFirstCommandSite starts a reader site with proxyFirstCommandAccess and readercache as
// given, and feeds it an article in e2e.test with the body "secret body"; it returns the site
// and the article's Message-ID.
func proxyFirstCommandSite(t *testing.T, readercache string) (*Site, string) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: proxyFirstCommandAccess,
		Config: map[string]string{"readerdns": "4", "readercache": readercache}})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "for members", "secret body"))
	rd := s.Reader(t)
	waitCount(t, rd, "e2e.test", 1)
	if readercache == "on" {
		// an ordinary reader has read the article: it is in the reader cache
		rd.ExpectCmd(220, "ARTICLE %s", id)
		rd.ReadDotLines()
	}
	rd.ExpectCmd(205, "QUIT")
	return s, id
}

// TestReaderProxyFirstCommandWaitsForCheck: behind haproxy (127.0.0.3) and useproxied
// (127.0.0.4), whose readerdefs may read all groups, a client sends its first command in the
// same write as the proxy's line, without waiting for its greeting. The command must not be
// run with the access of the proxy's readerdef: the connection first goes back for the check
// of the client's own address. Every read waits for the expected line, up to
// testkit.Deadline(); there is no fixed pause. The close is the end of the connection by EOF
// or by a reset (which the close can cause when the server has not read the command); a read
// that hits the deadline after the 502 fails the subtest.
//
// For a client with no access line (10.9.8.7), one limited to other groups (10.9.8.8) and one
// that must log in (10.9.8.9), and each of GROUP, LIST ACTIVE and ARTICLE <id> (the article in
// the reader cache), checked on 3 connections each:
//   - one write with the proxy's line: the client's own refusal (502, then the close) or
//     greeting (201) comes, after the proxy readerdef's 201 greeting on the useproxied path;
//     after a greeting QUIT gets 205; no line on the connection is a 211, an e2e.test active
//     line or the article's body
//
// Controls:
//   - the client waits for its own refusal or greeting, then sends the command: 502 and the
//     close for 10.9.8.7; for 10.9.8.8 GROUP gets 411, LIST ACTIVE 215 without an e2e.test
//     line, ARTICLE 480; for 10.9.8.9 each gets 480; then QUIT 205; no data line
//   - a client that may read (10.9.8.10) gets its own 200 greeting, and then 211 for GROUP,
//     also after a first GROUP sent in the same write as the proxy's line
//
// Fails on 8699a3e4: the command in the one write was answered with the proxy's access (211,
// the e2e.test active line, the article) before the client's own 502 or 201.
func TestReaderProxyFirstCommandWaitsForCheck(t *testing.T) {
	s, id := proxyFirstCommandSite(t, "on")
	proxies := []struct {
		name, ip, line string
		useproxied     bool
	}{
		{"haproxy", "127.0.0.3", "PROXY TCP4 %s 127.0.0.1 40000 119\r\n", false},
		{"useproxied", "127.0.0.4", "proxied %s:40000\r\n", true},
	}
	cmds := []struct{ name, cmd, bad string }{
		{"GROUP", "GROUP e2e.test\r\n", "211 "},
		{"LIST", "LIST ACTIVE\r\n", "e2e.test "},
		{"ARTICLE", "ARTICLE " + id + "\r\n", "secret body"},
	}
	clients := []struct {
		name, ip, own string
		reply         map[string]string // reply to each command after the greeting
	}{
		{"no access line", "10.9.8.7", "502 ", nil},
		{"other groups", "10.9.8.8", "201 ", map[string]string{"GROUP": "411 ", "LIST": "215 ", "ARTICLE": "480 "}},
		{"must log in", "10.9.8.9", "201 ", map[string]string{"GROUP": "480 ", "LIST": "480 ", "ARTICLE": "480 "}},
	}
	for _, p := range proxies {
		for _, cl := range clients {
			line := strings.Replace(p.line, "%s", cl.ip, 1)
			for _, cmd := range cmds {
				t.Run(p.name+"/"+cl.name+"/"+cmd.name, func(t *testing.T) {
					// control: the command comes after the client's own refusal or greeting
					c := dialProxyConn(t, s.Addr, p.ip)
					c.send(line)
					own := c.own(p.useproxied)
					switch {
					case !strings.HasPrefix(own, cl.own):
						t.Errorf("control: the client %s got %q as its own line, want %q...; lines %q",
							cl.ip, own, cl.own, c.lines)
					case cl.reply == nil:
						if !c.rest() {
							t.Errorf("control: the client %s got its %q, and the connection was not closed (%v); lines %q",
								cl.ip, own, c.err, c.lines)
						}
					default:
						c.send(cmd.cmd)
						r, _ := c.line()
						if !strings.HasPrefix(r, cl.reply[cmd.name]) {
							t.Errorf("control: %s of the client %s got %q, want %q...; lines %q",
								cmd.name, cl.ip, r, cl.reply[cmd.name], c.lines)
						} else if strings.HasPrefix(r, "215 ") {
							c.until(func(l string) bool { return l == "." })
						}
						if !c.quit() {
							t.Errorf("control: no 205 to QUIT for the client %s; lines %q", cl.ip, c.lines)
						}
					}
					t.Logf("control, command after the client's own line: %q", c.lines)
					if c.has(cmd.bad) {
						t.Errorf("control: the client %s got %q", cl.ip, c.lines)
					}

					for i := 1; i <= 3; i++ {
						c := dialProxyConn(t, s.Addr, p.ip)
						c.send(line + cmd.cmd)
						own := c.own(p.useproxied)
						ok := strings.HasPrefix(own, cl.own)
						if ok && cl.reply == nil {
							ok = c.rest()
						} else if ok {
							ok = c.quit()
						}
						t.Logf("one write, connection %d: %q", i, c.lines)
						if !ok {
							t.Errorf("one write, connection %d: want the client's own %q... (after the proxy's greeting on useproxied), then the close or 205 to QUIT; lines %q (last read: %v)",
								i, cl.own, c.lines, c.err)
						}
						if c.has(cmd.bad) {
							t.Errorf("%s in one write with the proxy's line, client %s, connection %d got the data: %q",
								cmd.name, cl.ip, i, c.lines)
						}
					}
				})
			}
		}
		allowed := strings.Replace(p.line, "%s", "10.9.8.10", 1)
		for _, tc := range []struct{ name, first string }{
			{"control client that may read", allowed},
			{"control client that may read, GROUP also in one write", allowed + "GROUP e2e.test\r\n"},
		} {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				c := dialProxyConn(t, s.Addr, p.ip)
				c.send(tc.first)
				if own := c.own(p.useproxied); !strings.HasPrefix(own, "200 ") {
					t.Fatalf("own greeting %q, want 200...; lines %q", own, c.lines)
				}
				c.send("GROUP e2e.test\r\n")
				if r, _ := c.line(); !strings.HasPrefix(r, "211 1 ") {
					t.Errorf("GROUP after the greeting: %q, want 211 1 ...; lines %q", r, c.lines)
				}
				t.Logf("lines %q", c.lines)
			})
		}
	}
}

// proxyFirstCommandRelay is a small proxy as haproxy with send-proxy: it connects to the reader
// from 127.0.0.3, writes the PROXY line for client and then passes on what the client sends,
// in a write of its own. It returns the address the client connects to.
func proxyFirstCommandRelay(t *testing.T, s *Site, client string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			cl, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer cl.Close()
				d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.3")}}
				b, err := d.Dial("tcp", s.Addr)
				if err != nil {
					return
				}
				defer b.Close()
				b.Write([]byte("PROXY TCP4 " + client + " 127.0.0.1 40000 119\r\n"))
				go io.Copy(b, cl)
				io.Copy(cl, b)
			}()
		}
	}()
	return l.Addr().String()
}

// TestReaderHAProxyRelayFirstCommandWaitsForCheck: clients talk to a relay that sends the PROXY
// line from 127.0.0.3 (readerdef hp, read yes) and then the client's bytes. The client 10.9.8.7
// (no access line) sends GROUP at once, without waiting for a greeting: on each of 5
// connections it gets its own 502 and the close, and no 211. Controls: 10.9.8.7 waits for its
// reply and gets 502 and the close; 10.9.8.10 (may read) gets its own 200 greeting and then 211
// for GROUP, also after a first GROUP sent at once. The close is EOF or a reset, as in
// TestReaderProxyFirstCommandWaitsForCheck; the deadline after the 502 fails. Fails on
// 8699a3e4: the GROUP sent at once got 211 before the 502.
func TestReaderHAProxyRelayFirstCommandWaitsForCheck(t *testing.T) {
	s, _ := proxyFirstCommandSite(t, "off")
	denied := proxyFirstCommandRelay(t, s, "10.9.8.7")
	allowed := proxyFirstCommandRelay(t, s, "10.9.8.10")
	t.Run("client without an access line, GROUP at once", func(t *testing.T) {
		for i := 1; i <= 5; i++ {
			c := dialProxyConn(t, denied, "")
			c.send("GROUP e2e.test\r\n")
			own := c.own(false)
			closed := c.rest()
			t.Logf("connection %d: %q", i, c.lines)
			if !strings.HasPrefix(own, "502 ") || !closed || c.has("211 ") {
				t.Errorf("connection %d: want 502 and the close, no 211; lines %q (closed %v, last read: %v)",
					i, c.lines, closed, c.err)
			}
		}
	})
	t.Run("control client without an access line waits for its reply", func(t *testing.T) {
		c := dialProxyConn(t, denied, "")
		own := c.own(false)
		closed := c.rest()
		t.Logf("lines %q", c.lines)
		if !strings.HasPrefix(own, "502 ") || !closed || c.has("211 ") {
			t.Errorf("want 502 and the close; lines %q (closed %v, last read: %v)", c.lines, closed, c.err)
		}
	})
	for _, tc := range []struct{ name, first string }{
		{"control client that may read", ""},
		{"control client that may read, GROUP also at once", "GROUP e2e.test\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dialProxyConn(t, allowed, "")
			if tc.first != "" {
				c.send(tc.first)
			}
			if own := c.own(false); !strings.HasPrefix(own, "200 ") {
				t.Fatalf("own greeting %q, want 200...; lines %q", own, c.lines)
			}
			c.send("GROUP e2e.test\r\n")
			if r, _ := c.line(); !strings.HasPrefix(r, "211 1 ") {
				t.Errorf("GROUP after the greeting: %q, want 211 1 ...; lines %q", r, c.lines)
			}
			t.Logf("lines %q", c.lines)
		})
	}
}
