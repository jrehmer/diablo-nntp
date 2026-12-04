package e2e

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/proc"
)

// D-403: a client with a link-local IPv6 address reaches the daemons as "fe80::1%net0":
// getnameinfo() adds the zone, the interface the address belongs to (RFC 4007 11.2).
// CidrMatch() (lib/subs.c) gave that string to inet_pton(), which does not take a zone, so
// it logged "Invalid IPv6 address" and the address matched no CIDR entry, not even ::/0:
// such a client was refused by diablo (dnewsfeeds, diablo.hosts) and dreaderd
// (dreader.access), and a vserverdef interface entry did not match a link-local local
// address. The address is now matched without its zone.
//
// The tests use a link-local address the host already has (an interface that is up) and
// connect from the host to itself on it, which stays inside the host; they change no network
// setting and skip where there is no such address.

// linkLocalHost returns a link-local IPv6 address of this host with its zone, "fe80::...%if",
// that the test can listen on, or skips the test.
func linkLocalHost(t *testing.T) string {
	t.Helper()
	ifs, err := net.Interfaces()
	if err != nil {
		t.Skipf("no interface list: %v", err)
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() != nil || !n.IP.IsLinkLocalUnicast() {
				continue
			}
			host := n.IP.String() + "%" + ifc.Name
			l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
			if err != nil {
				continue
			}
			l.Close()
			return host
		}
	}
	t.Skip("no link-local IPv6 address on an interface that is up")
	return ""
}

// d403Reader starts dreaderd with access as dreader.access, listening on host (a link-local
// address with its zone), and returns the greeting a client from that address gets.
func d403Reader(t *testing.T, host, access string) (*Site, string) {
	t.Helper()
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: access, NoStart: true})
	_, port, _ := net.SplitHostPort(s.Addr)
	s.Addr = net.JoinHostPort(host, port)
	startReader(t, s, s.Addr)
	return s, strings.TrimSpace(readerGreeting(s.Addr))
}

// d403Feeder starts diablo with feeds as dnewsfeeds, listening on host (a link-local address
// with its zone), as NewSite does on 127.0.0.1, and returns the greeting a peer from that
// address gets.
func d403Feeder(t *testing.T, host, feeds string) (*Site, string) {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: feeds})
	_, port, _ := net.SplitHostPort(s.Addr)
	s.Addr = net.JoinHostPort(host, port)
	s.Proc = startOnListener(t, listenOn(t, s.Addr), proc.Options{
		Path: filepath.Join(s.Bin, "diablo"),
		Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "-b", listenFDArg, "server"},
		Env:  s.Env,
		Dir:  s.Dir,
	}, s.Addr)
	t.Cleanup(func() { s.shutdown(t) })
	testkit.WaitFor(t, testkit.Deadline(), "dhosts.cache", func() bool {
		_, err := os.Stat(filepath.Join(s.Dir, "dhosts.cache"))
		return err == nil
	})
	return s, strings.TrimSpace(readerGreeting(s.Addr))
}

func served(greeting string) bool {
	return strings.HasPrefix(greeting, "200") || strings.HasPrefix(greeting, "201")
}

// TestD403LinkLocalReaderCidr: dreader.access "access ::/0 rp" and "access fe80::/10 rp" serve
// a client from a link-local address, and nothing is logged as an invalid address; "access
// 2001:db8::/32 rp" still refuses it. The first two fail on main 1ba00238: 502, and "Invalid
// IPv6 address: fe80::...%<zone>" in the log.
func TestD403LinkLocalReaderCidr(t *testing.T) {
	host := linkLocalHost(t)
	for _, c := range []struct {
		pattern string
		serve   bool
	}{{"::/0", true}, {"fe80::/10", true}, {"2001:db8::/32", false}} {
		t.Run(strings.ReplaceAll(c.pattern, "/", "_"), func(t *testing.T) {
			s, g := d403Reader(t, host, `vserverdef DEFAULT
    hostname `+PathHost+`
end
readerdef rp
    read yes
    post yes
end
access `+c.pattern+` rp
`)
			if served(g) != c.serve {
				t.Errorf("access %s, client %s: greeting %q, served %v, want %v", c.pattern, host, g, served(g), c.serve)
			}
			if log := generalLog(s); strings.Contains(log, "Invalid IPv6 address") {
				t.Errorf("access %s: the client's address was logged as invalid:\n%s", c.pattern, log)
			}
		})
	}
}

// TestD403LinkLocalVserverInterface: a vserverdef with "interface fe80::/10" is the vserver of a
// connection to a link-local address of the host: its hostname is in the greeting. An interface
// entry without a prefix length is matched as a /128 by the same function, so the host's own
// link-local address, written without its zone, matches too, and another link-local address
// (the host's with its last bit flipped, so it cannot be the same one) does not: the DEFAULT
// vserver, e2e.test, greets. The first two fail on main 1ba00238: the local address did not
// match, so the DEFAULT vserver greeted.
func TestD403LinkLocalVserverInterface(t *testing.T) {
	host := linkLocalHost(t)
	ip := host[:strings.Index(host, "%")]
	other := slices.Clone(net.ParseIP(ip).To16())
	other[15] ^= 1
	for _, c := range []struct {
		name, iface, want string
	}{{"fe80::_10", "fe80::/10", "v6.example"}, {"own_address", ip, "v6.example"},
		{"other_address", other.String(), PathHost}} {
		t.Run(c.name, func(t *testing.T) {
			_, g := d403Reader(t, host, `vserverdef DEFAULT
    hostname `+PathHost+`
end
vserverdef linklocal
    hostname v6.example
    interface `+c.iface+`
end
readerdef rp
    read yes
    post yes
end
access * rp
`)
			if want := "200 " + c.want + " "; !strings.HasPrefix(g, want) {
				t.Errorf("interface %s, connection to %s: greeting %q, want it to start with %q", c.iface, host, g, want)
			}
		})
	}
}

// TestD403LinkLocalFeederCidr: a dnewsfeeds label with "inhost ::/0" or "inhost fe80::/10"
// lets a peer from a link-local address feed (200); "inhost 2001:db8::/32" refuses it (502,
// whose text shows the address with its zone, as diablo sees it). An entry with a zone,
// "inhost IP:fe80::%<zone>/10", matches nothing and is logged as such. The first two fail on
// main 1ba00238 (502); the last passes there too (502) but the log named the client's
// address as invalid instead of the pattern.
func TestD403LinkLocalFeederCidr(t *testing.T) {
	host := linkLocalHost(t)
	feeds := func(inhost string) string {
		return GlobalLabel + "label v6\n    inhost " + inhost + "\n    addgroup *\nend\n"
	}

	// First the refusal: diablo's 502 names the address it sees, which must carry the zone,
	// or this host does not show the problem.
	t.Run("2001:db8::_32", func(t *testing.T) {
		_, g := d403Feeder(t, host, feeds("2001:db8::/32"))
		if !strings.HasPrefix(g, "502 ") {
			t.Fatalf("inhost 2001:db8::/32, peer %s: greeting %q, want 502", host, g)
		}
		if !strings.Contains(g, "%") {
			t.Fatalf("greeting %q: diablo sees the address without a zone, so this host cannot show D-403", g)
		}
	})
	for _, pattern := range []string{"::/0", "fe80::/10"} {
		t.Run(strings.ReplaceAll(pattern, "/", "_"), func(t *testing.T) {
			s, g := d403Feeder(t, host, feeds(pattern))
			if !strings.HasPrefix(g, "200 ") {
				t.Errorf("inhost %s, peer %s: greeting %q, want 200", pattern, host, g)
			}
			if log := generalLog(s); strings.Contains(log, "Invalid IPv6 address") {
				t.Errorf("inhost %s: the peer's address was logged as invalid:\n%s", pattern, log)
			}
		})
	}
	t.Run("zone_in_pattern", func(t *testing.T) {
		zone := host[strings.Index(host, "%"):]
		pattern := "fe80::" + zone + "/10"
		s, g := d403Feeder(t, host, feeds("IP:"+pattern))
		if !strings.HasPrefix(g, "502 ") {
			t.Errorf("inhost IP:%s, peer %s: greeting %q, want 502", pattern, host, g)
		}
		want := "Invalid IPv6 address: " + pattern + " (a zone is not allowed in an address pattern)"
		testkit.WaitFor(t, 5*time.Second, "the log line for the pattern", func() bool {
			return strings.Contains(generalLog(s), want)
		})
	})
}
