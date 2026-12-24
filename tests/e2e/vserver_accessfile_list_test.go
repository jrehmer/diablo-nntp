package e2e

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// Lists of host patterns with commas in the accessfile of a vserverdef (D-276): only the first
// pattern of a list counted, without a word in the log. In dreader.access all of them count.

// TestVserverAccessFileList (D-276): each pattern of a list counts, whether the line refuses the
// client or lets it in, and the same lines in dreader.access give the same greeting. The client is
// 127.0.0.1; nothing answers its ident lookups, so a pattern with an ident user does not match.
func TestVserverAccessFileList(t *testing.T) {
	const ro, rp, refused = "201 own.example ", "200 own.example ", "502 own.example"
	s := vserverAccessFileSite(t, "access * ro\n")
	for _, c := range []struct{ name, lines, want string }{
		{"refusing, first", "access * rp\naccess 127.0.0.1,192.0.2.1,192.0.2.2 none\n", refused},
		{"refusing, middle", "access * rp\naccess 192.0.2.1,127.0.0.1,192.0.2.2 none\n", refused},
		{"refusing, last", "access * rp\naccess 192.0.2.1,192.0.2.2,127.0.0.1 none\n", refused},
		{"refusing, no match", "access * rp\naccess 192.0.2.1,192.0.2.2,192.0.2.3 none\n", rp},
		{"allowing, first", "access 127.0.0.1,192.0.2.1,192.0.2.2 ro\n", ro},
		{"allowing, middle", "access 192.0.2.1,127.0.0.1,192.0.2.2 ro\n", ro},
		{"allowing, last", "access 192.0.2.1,192.0.2.2,127.0.0.1 ro\n", ro},
		{"allowing, no match", "access 192.0.2.1,192.0.2.2,192.0.2.3 ro\n", refused},
		{"the next line counts", "access 192.0.2.1,127.0.0.1 none\naccess 192.0.2.2,127.0.0.1 ro\n", ro},
		{"network, IPv6 network", "access 192.0.2.0/24,2001:db8::/32,127.0.0.0/8 ro\n", ro},
		{"wildcard, host name", "access *.example.com,127.0.0.* ro\n", ro},
		{"ident user before another pattern", "access * rp\naccess joe@192.0.2.1,127.0.0.1 ro\n", ro},
		{"ident user before one of two that fit", "access * rp\naccess joe@127.0.0.1,127.0.0.1 ro\n", ro},
		{"ident user before the pattern", "access * rp\naccess 192.0.2.1,joe@127.0.0.1,192.0.2.2 none\n", rp},
		{"stop, middle", "access 192.0.2.1,127.0.0.1,192.0.2.2 |ro\naccess * none\n", ro},
		{"stop, last", "access 192.0.2.1,127.0.0.1 |none\naccess * rp\n", refused},
		{"stop, no match", "access 192.0.2.1,192.0.2.2 |none\naccess * ro\n", ro},
		{"empty patterns", "access 192.0.2.1,,127.0.0.1, ro\n", ro},
		{"comma first, allowing", "access * none\naccess ,127.0.0.1 ro\n", ro},
		{"commas first, refusing", "access * rp\naccess ,,127.0.0.1,192.0.2.1 none\n", refused},
		{"comma first, ident user", "access * rp\naccess ,joe@192.0.2.1,127.0.0.1 ro\n", ro},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.WriteFile(t, "access.own", c.lines)
			wantVserverGreeting(t, s, c.want, "accessfile, first client")
			wantVserverGreeting(t, s, c.want, "accessfile, second client")
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: vserverAccessDefs("") + c.lines})
			wantVserverGreeting(t, main, c.want, "the same lines in dreader.access")
			if n := logLines(s, "Bad length for") + logLines(main, "Bad length for"); n != 0 {
				t.Errorf("%d log lines about a bad pattern, want none", n)
			}
		})
	}
}

// TestVserverAccessFileListIPv6 (D-276): a list with addresses of both kinds, for a client from ::1.
func TestVserverAccessFileListIPv6(t *testing.T) {
	if !hasNonLoopbackIPv6() {
		t.Skip("no IPv6 address outside loopback (some resolvers then do not take ::1)")
	}
	defs := strings.Replace(vserverAccessDefs("    accessfile %s/access.own\n"), "interface 127.0.0.1", "interface ::1", 1)
	s, _ := d403Reader(t, "::1", defs+"access * rp\n")
	for _, lines := range []string{"access 192.0.2.1,::1 ro\n", "access 2001:db8::1,127.0.0.1,::A/124 ro\n"} {
		s.WriteFile(t, "access.own", lines)
		wantVserverGreeting(t, s, "201 own.example ", lines)
	}
}

// TestVserverAccessFileListBadPattern (D-276): a pattern of a list that cannot be used is logged
// and left out alone; the others count. With the same line in dreader.access dreaderd does not start.
// A blank ends the list: what comes after it is taken for the readerdef, as in dreader.access. A line
// with nothing but commas has no pattern.
func TestVserverAccessFileListBadPattern(t *testing.T) {
	const line3 = " in line 3"
	for _, c := range []struct{ name, line, log string }{
		{"long pattern", "access 192.0.2.1," + strings.Repeat("a", 100) + ",127.0.0.1 ro\n", "Bad length for access aaa"},
		{"long pattern first", "access " + strings.Repeat("a", 100) + ",127.0.0.1 ro\n", "Bad length for access aaa"},
		{"long ident user", "access 192.0.2.1,abcdefghijklmnop@127.0.0.1,127.0.0.1 ro\n", "Bad length for ident user abcdefghijklmnop"},
		{"ident user without a pattern", "access 192.0.2.1,joe@,127.0.0.1 ro\n", "Bad length for access "},
		{"nothing but commas", "access ,, none\n", "Bad length for access "},
		{"blank in the list", "access 192.0.2.1, 127.0.0.1 none\n", `readerdef "127.0.0.1" is not defined`},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := "access * none\n"
			if strings.HasSuffix(c.line, " none\n") {
				before = "access * ro\n" // the line is left out as a whole
			}
			s := vserverAccessFileSite(t, "access * rp\n")
			s.WriteFile(t, "access.own", "# list\n"+before+c.line)
			wantVserverGreeting(t, s, "201 own.example ", "accessfile")
			if t.Failed() {
				return // no use in waiting for the log
			}
			waitLogLines(t, s, 1, "access.own: ", c.log, line3)
			if n := logLines(s, "access.own: ", line3); n != 1 {
				t.Errorf("%d log lines for the accessfile, want 1:\n%s", n, generalLog(s))
			}
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: vserverAccessDefs("") + before + c.line})
			wantNoStart(t, main, nil, c.log)
		})
	}
}

// vserverListLeftover is a line that ends the search in the middle of its list: the rest of it, with
// the readerdef DEFAULT of vserverListDefault, would let the next client in.
const vserverListLeftover = "access 192.0.2.1,127.0.0.1,127.0.0.0/8 "

const vserverListDefault = "readerdef DEFAULT\n    read yes\nend\n"

// TestVserverAccessFileListNextClient (D-276): one DNS worker serves all clients. When the search of
// one ends in the middle of a list, by a "|", at the connection or at a login, or because the login
// is refused before it is checked (a user with a realm that is too long), the rest of the list does
// not count for the next client, whose accessfile has other lines.
func TestVserverAccessFileListNextClient(t *testing.T) {
	long := "authdef long\n    addrealm " + strings.Repeat("r", 254) + "\n    user joe\n    pass pw\nend\n" +
		"readerdef long\n    read yes\n    auth long\nend\n"
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: vserverListDefault + long + vserverAccessFileAccess,
		Files: map[string]string{"access.own": "access * ro\n"}})
	for _, c := range []struct {
		reader string
		login  int
	}{{"|ro", 0}, {"|joe", 281}, {"long", 481}} {
		t.Run(c.reader, func(t *testing.T) {
			s.WriteFile(t, "access.own", vserverListLeftover+c.reader+"\n")
			r := s.Reader(t)
			defer r.Close()
			if !served(r.Greeting) {
				t.Errorf("the first client: greeting %q, want 200 or 201", r.Greeting)
				return
			}
			if c.login != 0 {
				r.ExpectCmd(381, "AUTHINFO USER joe")
				r.ExpectCmd(c.login, "AUTHINFO PASS pw")
			}
			s.WriteFile(t, "access.own", "access 192.0.2.1,192.0.2.2 ro\n")
			wantVserverGreeting(t, s, "502 own.example", "the next client")
			s.WriteFile(t, "access.own", "access 192.0.2.1,192.0.2.2 none\naccess 127.0.0.1 rp\n")
			wantVserverGreeting(t, s, "200 own.example ", "the one after it")
		})
	}
}

// TestVserverAccessFileListTwoVservers (D-276): two vserverdefs, each with an interface and an
// accessfile of its own: a list that is not read to its end in one file does not count in the other.
func TestVserverAccessFileListTwoVservers(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
		Access: vserverListDefault + "vserverdef two\n    hostname two.example\n    interface 127.0.0.2\n    accessfile %s/access.two\nend\n" +
			vserverAccessFileAccess,
		Files: map[string]string{"access.own": vserverListLeftover + "|ro\n", "access.two": "access 192.0.2.1,192.0.2.2 rp\n"}})
	if l, err := net.Listen("tcp", "127.0.0.2:0"); err != nil {
		t.Skipf("127.0.0.2 is not an address of this host: %v", err)
	} else {
		l.Close()
	}
	l := listenFreeOn(t, "0.0.0.0") // for both interfaces
	port := l.Addr().(*net.TCPAddr).Port
	s.Addr = fmt.Sprintf("127.0.0.1:%d", port)
	startOnReader(t, s, l, fmt.Sprintf("0.0.0.0:%d", port))
	two := &Site{Dir: s.Dir, Addr: fmt.Sprintf("127.0.0.2:%d", port)}
	for i := range 3 {
		wantVserverGreeting(t, s, "201 own.example ", fmt.Sprintf("127.0.0.1, connection %d", i+1))
		wantVserverGreeting(t, two, "502 two.example", fmt.Sprintf("127.0.0.2, connection %d", i+1))
	}
	s.WriteFile(t, "access.two", "access 192.0.2.1,127.0.0.0/8 rp\n")
	wantVserverGreeting(t, s, "201 own.example ", "127.0.0.1")
	wantVserverGreeting(t, two, "200 two.example ", "127.0.0.2 with a line for it")
}

// TestVserverAccessFileListLogin (D-276): a list in the line of a readerdef with an auth. The user
// logs in and a wrong password is refused, as with the same lines in dreader.access.
func TestVserverAccessFileListLogin(t *testing.T) {
	s := vserverAccessFileSite(t, "access * ro\n")
	for _, c := range []struct {
		name, lines, pass string
		want              int
	}{
		{"right password", "access 192.0.2.1,127.0.0.1,192.0.2.2 joe\n", "pw", 281},
		{"wrong password", "access 192.0.2.1,127.0.0.1,192.0.2.2 joe\n", "no", 481},
		{"stop", "access 192.0.2.1,127.0.0.1,192.0.2.2 |joe\naccess * none\n", "pw", 281},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.WriteFile(t, "access.own", c.lines)
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: vserverAccessDefs("") + c.lines})
			for where, site := range map[string]*Site{"accessfile": s, "dreader.access": main} {
				if g := readerGreeting(site.Addr); !served(g) {
					t.Errorf("%s: greeting %q, want 200 or 201", where, strings.TrimSpace(g))
					continue
				}
				r := site.Reader(t)
				r.ExpectCmd(381, "AUTHINFO USER joe")
				if code, line := r.Cmd("AUTHINFO PASS %s", c.pass); code != c.want {
					t.Errorf("%s: AUTHINFO PASS: %q, want %d", where, line, c.want)
				}
				r.Close()
			}
		})
	}
}
