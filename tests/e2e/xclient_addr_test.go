package e2e

import (
	"os"
	"regexp"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// EnvBinNoInet6 names the environment variable that holds the dbin directory of a Diablo build
// with INET6 turned off (the "#define INET6" line removed from lib/vendor.h).
// TestXclientAddrWithoutInet6 runs only when it is set: the default build has INET6.
const EnvBinNoInet6 = "DIABLO_BIN_NOINET6"

// The client addresses a front-end names in its xclient lines (documentation ranges, RFC 5737
// and RFC 3849).
const (
	xclientIPv4 = "192.0.2.10"
	xclientIPv6 = "2001:db8::10"
)

// xclientNewsfeeds makes PeerIP a front-end (the label %XCLIENT) and lets both client
// addresses feed under the label "peer".
const xclientNewsfeeds = GlobalLabel + `label %XCLIENT
    inhost ` + PeerIP + `
end
label peer
    inhost ` + xclientIPv4 + `
    inhost ` + xclientIPv6 + `
    addgroup *
end
`

// xclientFrontEnd dials diablo from PeerIP and checks the greeting of an XCLIENT session.
func xclientFrontEnd(t *testing.T, s *Site) *client.Conn {
	t.Helper()
	c := s.dialFrom(t, PeerIP)
	if !strings.HasPrefix(c.Greeting, "200 ") || !strings.Contains(c.Greeting, "XCLIENT session ready") {
		t.Fatalf("greeting for the %%XCLIENT label: %q; want \"200 ... XCLIENT session ready\"", c.Greeting)
	}
	return c
}

// xclient sends "XCLIENT addr" and returns the reply. A connection closed instead of a reply
// fails the test: the session process ended on the xclient line.
func xclient(t *testing.T, c *client.Conn, addr string) (int, string) {
	t.Helper()
	if err := c.Send("XCLIENT " + addr + "\r\n"); err != nil {
		t.Fatalf("XCLIENT %s: %v", addr, err)
	}
	code, line, err := c.ReadStatus()
	if err != nil {
		t.Fatalf("XCLIENT %s: no reply (%v): the session process ended", addr, err)
	}
	return code, line
}

// expectXclientSession sends "XCLIENT addr" and checks that the session took the address:
// diablo greets the client's feed (200), logs the connection under addr and the label "peer",
// and answers MODE STREAM (203), CHECK of a new article (238) and QUIT (205).
func expectXclientSession(t *testing.T, s *Site, c *client.Conn, addr string) {
	t.Helper()
	code, line := xclient(t, c, addr)
	expectXclientTaken(t, s, c, addr, code, line)
}

// expectXclientTaken is expectXclientSession for a reply already read.
func expectXclientTaken(t *testing.T, s *Site, c *client.Conn, addr string, code int, line string) {
	t.Helper()
	if code != 200 || !strings.Contains(line, "NNTP Service Ready") {
		t.Fatalf("XCLIENT %s: %q; want the feed greeting \"200 ... NNTP Service Ready\"", addr, line)
	}
	c.ExpectCmd(203, "MODE STREAM")
	c.ExpectCmd(238, "CHECK %s", msgID(t))
	logged := regexp.MustCompile(`Connection [0-9]+ from \S+ ` + regexp.QuoteMeta(addr) + ` \[peer\]`)
	testkit.WaitFor(t, testkit.Deadline(), "\"Connection ... "+addr+" [peer]\" in general.log", func() bool {
		return logged.MatchString(generalLog(s))
	})
	c.ExpectCmd(205, "QUIT")
}

// TestXclientAddrFamilies: a front-end listed under %XCLIENT names its client by a numeric IPv4
// or IPv6 address. The default build (INET6) takes both, each on a connection of its own: the
// session greets the client's feed (200), logs it under the client's address and label, and
// answers MODE STREAM, CHECK and QUIT. If DIABLO_BIN is a build without INET6, the IPv6
// subtest gets "501 address family not supported" and is skipped (TestXclientAddrWithoutInet6
// covers that build).
func TestXclientAddrFamilies(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: xclientNewsfeeds})
	for _, tc := range []struct{ name, addr string }{{"IPv4", xclientIPv4}, {"IPv6", xclientIPv6}} {
		t.Run(tc.name, func(t *testing.T) {
			c := xclientFrontEnd(t, s)
			code, line := xclient(t, c, tc.addr)
			if tc.addr == xclientIPv6 && code == 501 && strings.Contains(line, "address family not supported") {
				t.Skipf("DIABLO_BIN is a build without INET6: %q", line)
			}
			expectXclientTaken(t, s, c, tc.addr, code, line)
		})
	}
}

// TestXclientAddrWithoutInet6: a build without INET6 keeps the client's address in a struct
// sockaddr_in, which cannot hold an IPv6 address. An xclient line with an IPv6 address gets
// "501 address family not supported" and the session waits for the next line, as after the
// other 501 replies; an IPv4 address on the same connection is then taken as on the default
// build. Runs only with DIABLO_BIN_NOINET6 set to the dbin directory of such a build (skipped
// otherwise). Fails on main, which has no such reply: the IPv6 address (28 bytes) was copied
// whole into the 16-byte sockaddr_in on the stack. A plain build shows no crash there: the
// overflow is silent and the address is then refused as "502 ... Transfer permission denied"; a
// build with -fsanitize=address stops the session process at that copy (stack-buffer-overflow),
// so the connection is closed, which xclient() reports.
func TestXclientAddrWithoutInet6(t *testing.T) {
	dir := os.Getenv(EnvBinNoInet6)
	if dir == "" {
		t.Skipf("%s is not set: point it at the dbin directory of a build without INET6", EnvBinNoInet6)
	}
	t.Setenv(EnvBin, dir) // NewSite and the site's programs use DIABLO_BIN
	s := NewSite(t, SiteOptions{Newsfeeds: xclientNewsfeeds})
	c := xclientFrontEnd(t, s)
	code, line := xclient(t, c, xclientIPv6)
	if code != 501 || !strings.Contains(line, "address family not supported") {
		t.Fatalf("XCLIENT %s: %q; want \"501 address family not supported\"", xclientIPv6, line)
	}
	expectXclientSession(t, s, c, xclientIPv4)
}
