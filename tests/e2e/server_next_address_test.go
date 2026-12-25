package e2e

// D-571: dreaderd (a server of dserver.hosts) and dsyncgroups (-h) try every address that the
// name of a server leads to, not only the first one. The getaddrinfo shim makes dualName lead
// to the addresses of a test, in their order.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// free6 skips the test when nothing can listen at [::1]:port.
func free6(t *testing.T, port int) {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err != nil {
		t.Skipf("[::1]:%d is taken, or there is no IPv6 here: %v", port, err)
	}
	l.Close()
}

// holdPort makes 127.0.0.1:port refuse connections, and keeps another test's server from getting
// that port: it is the local end of an established connection, and nothing listens there. (A
// socket that is bound and does not listen is not enough: NetBSD drops a SYN to it without an
// answer.) With port 0 it takes a free one. It returns the port and what gives it back.
func holdPort(t *testing.T, port int) (int, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if l.Addr().(*net.TCPAddr).Port == port { // the port that is to be held: take another one
		l2, err := net.Listen("tcp", "127.0.0.1:0")
		l.Close()
		if err != nil {
			t.Fatal(err)
		}
		l = l2
	}
	defer l.Close()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, Timeout: 10 * time.Second,
		// for a port with old connections in TIME_WAIT
		Control: func(_, _ string, rc syscall.RawConn) error {
			var err error
			if e := rc.Control(func(fd uintptr) {
				err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			}); e != nil {
				return e
			}
			return err
		}}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := d.Dial("tcp", l.Addr().String())
		if err != nil {
			if time.Now().After(end) {
				t.Fatalf("127.0.0.1:%d: %v", port, err)
			}
			continue
		}
		peer, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		free := func() {
			once.Do(func() {
				_ = c.(*net.TCPConn).SetLinger(0) // a reset: no TIME_WAIT keeps the port
				c.Close()
				peer.Close()
			})
		}
		t.Cleanup(free)
		return c.LocalAddr().(*net.TCPAddr).Port, free
	}
}

// serveAt is fakeserver.New for a port that was in use a moment ago. A program that another
// subtest starts at that moment can hold a copy of the closed socket until its exec(), so
// "address already in use" is tried again for a while.
func serveAt(t *testing.T, o fakeserver.Options) *fakeserver.Server {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		srv, err := fakeserver.Start(o)
		if err == nil {
			t.Cleanup(srv.Close)
			return srv
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
}

// nextAddrReader is a reader with one spool server, dualName, at the port of spool. dualName
// leads to addrs; options go after the flags in its dserver.hosts line. The article <id> is in
// the reader's overview and in st.
func nextAddrReader(t *testing.T, st *fakeserver.Store, port int, options string, addrs ...string) (*Site, string) {
	t.Helper()
	env, _ := gaiShimEnv(t, addrs...)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: dualName + ":" + strconv.Itoa(port), Env: env,
		Files: map[string]string{"dserver.hosts": fmt.Sprintf("%s\ts1p%d %s\n", dualName, port, options)}})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "next address", "body of "+id))
	return s, id
}

// articleWithin asks the reader for the article <id> and fails the test when it has not come
// after d. A client whose request finds no server gets no answer at all, so the usual deadline
// of the test client does not do. It returns how long it took.
func articleWithin(t *testing.T, s *Site, id string, d time.Duration) time.Duration {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	_ = c.SetDeadline(start.Add(d))
	if _, err := c.Write([]byte("ARTICLE " + id + "\r\n")); err != nil {
		t.Fatal(err)
	}
	got, buf := "", make([]byte, 65536)
	for !strings.HasSuffix(got, "\r\n.\r\n") {
		n, err := c.Read(buf)
		got += string(buf[:n])
		if err != nil {
			t.Fatalf("no article after %v (%v); the client got %q; the log about the server:\n%s",
				time.Since(start).Round(100*time.Millisecond), err, got, strings.Join(serverLog(s), "\n"))
		}
	}
	if !strings.Contains(got, "body of "+id) {
		t.Fatalf("ARTICLE %s: %q", id, got)
	}
	return time.Since(start)
}

// provenAddress waits until the connection to the server has been open for more than 10 seconds
// and then asks for an article, so dreaderd remembers the address.
func provenAddress(t *testing.T, s *Site, id string) {
	t.Helper()
	time.Sleep(13 * time.Second)
	articleWithin(t, s, id, 45*time.Second)
}

// serverLog is every line of the log about the connection to dualName.
func serverLog(s *Site) []string {
	var l []string
	for _, line := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(line, dualName) || strings.Contains(line, "failed to bind") {
			l = append(l, line)
		}
	}
	return l
}

func countLog(s *Site, text string) int {
	return strings.Count(strings.Join(serverLog(s), "\n")+"\n", text)
}

// spoolAgain closes the spool server, and with it dreaderd's connection, and starts it again at
// the same address. dreaderd is stopped meanwhile: it can connect again at once, and would find
// nothing at the address. It returns when dreaderd has connected again.
func spoolAgain(t *testing.T, s *Site, st *fakeserver.Store, spool *fakeserver.Server) *fakeserver.Server {
	t.Helper()
	addr := spool.Addr()
	if err := s.Proc.SignalGroup(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer s.Proc.SignalGroup(syscall.SIGCONT) // also when the test ends below
	spool.Close()
	spool = serveAt(t, fakeserver.Options{Addr: addr, Store: st})
	if err := s.Proc.SignalGroup(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 60*time.Second, "dreaderd to connect to the spool server again", func() bool {
		return spool.Accepted() > 0
	})
	return spool
}

// TestServerNextAddress: the name of the spool server leads to an address that does not work
// and then to 127.0.0.1, where the server listens. What the first address does: it refuses,
// closes the connection, closes it inside the greeting line, greets with 502, or fails connect() at once (a multicast address).
// Expected: the client gets its article over the second address, the log names the address that
// failed and the one that is used, and each time the connection is lost dreaderd begins with the
// address that worked: the bad one is not tried again. Fails on main: only the first address is
// ever tried, and the client waits without an answer.
func TestServerNextAddress(t *testing.T) {
	for _, c := range []struct {
		name  string
		first string
		srv   *fakeserver.Options // what listens at first, or nil
		log   string              // about the first address, up to the reason
	}{
		{"refused", "::1", nil, " for [::1]:%d: "}, // connect() can fail at once or later, by the system
		{"closed", "::1", &fakeserver.Options{NoGreeting: true, Handler: func(*fakeserver.Conn) {}},
			"connect(" + dualName + ") failed for [::1]:%d"},
		{"cut banner", "::1", &fakeserver.Options{NoGreeting: true, Handler: func(c *fakeserver.Conn) { _, _ = c.Raw().Write([]byte("200 ready")) }},
			"connect(" + dualName + ") incomplete banner for [::1]:%d: 200 ready"},
		{"banner", "::1", &fakeserver.Options{Greeting: "502 Access denied", Handler: func(*fakeserver.Conn) {}},
			"connect(" + dualName + ") unrecognized banner for [::1]:%d: 502 Access denied"},
		{"at once", "224.0.0.1", nil, "connect() call failed on host " + dualName + ":%[1]d for 224.0.0.1:%[1]d: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.first == "224.0.0.1" && runtime.GOOS != "linux" {
				t.Skip("only checked on Linux: connect() to a multicast address fails at once")
			}
			t.Parallel()
			st, spool := spoolStore(t)
			port := spool.Port()
			free6(t, port)
			var bad *fakeserver.Server
			if c.srv != nil {
				o := *c.srv
				o.Addr = net.JoinHostPort("::1", strconv.Itoa(port))
				bad = serveAt(t, o)
			}
			s, id := nextAddrReader(t, st, port, "", c.first, "127.0.0.1")
			t.Logf("article after %v", articleWithin(t, s, id, 45*time.Second))

			want := fmt.Sprintf(c.log, port)
			if n := countLog(s, want); n != 1 {
				t.Errorf("%q is %d times in the log, want once:\n%s", want, n, strings.Join(serverLog(s), "\n"))
			}
			used := fmt.Sprintf("connect(%s) connected to 127.0.0.1:%d after 1 failed address\n", dualName, port)
			if n := countLog(s, used); n != 1 {
				t.Errorf("%q is %d times in the log, want once:\n%s", used, n, strings.Join(serverLog(s), "\n"))
			}

			for range 2 {
				provenAddress(t, s, id)
				spool = spoolAgain(t, s, st, spool)
			}
			articleWithin(t, s, id, 45*time.Second)
			if n := countLog(s, want); n != 1 {
				t.Errorf("after a lost connection the first address was tried again: %q is %d times in the log:\n%s",
					want, n, strings.Join(serverLog(s), "\n"))
			}
			if bad != nil && bad.Accepted() != 1 {
				t.Errorf("the server at %s got %d connections, want 1", bad.Addr(), bad.Accepted())
			}
		})
	}
}

// TestServerNextAddressSilent: as TestServerNextAddress, with an address that does not answer
// at all. When the server has several, dreaderd gives it 10 seconds, as dnewslink does, then
// goes on; when the connection is lost later it begins with the address that worked, so the
// clients do not wait again ("first"). That holds for the last address too ("last"): after an
// outage of the server the first round ends with the silent one, and the client gets its
// article soon after the server is back ("outage"). With a second server of the same priority
// ("beside another") the articles of that one come at once meanwhile (on main too). An address
// that is the only one ("only"), or the only one that bind= leaves ("only one for bind"), has 60
// seconds, as before, and so has an address that is connected and sends its banner late ("late
// banner"): it is not given up after 10 seconds, although another one is left. Two servers that
// are connected at different times have 10 seconds each ("two servers"). Fails on main: the
// silent address is tried again and again.
func TestServerNextAddressSilent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a listener that drops SYNs (Linux, a full accept queue)")
	}
	t.Run("first", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		port := spool.Port()
		silentListener6(t, port)
		s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
		t.Logf("article after %v", articleWithin(t, s, id, 40*time.Second))
		want := fmt.Sprintf("connect(%s) timed out for [::1]:%d\n", dualName, port)
		if n := countLog(s, want); n != 1 {
			t.Errorf("%q is %d times in the log, want once:\n%s", want, n, strings.Join(serverLog(s), "\n"))
		}
		provenAddress(t, s, id)
		spoolAgain(t, s, st, spool)
		t.Logf("after the lost connection: article after %v", articleWithin(t, s, id, 45*time.Second))
		if n := countLog(s, "[::1]"); n != 1 {
			t.Errorf("the silent address was tried again after the lost connection:\n%s", strings.Join(serverLog(s), "\n"))
		}
	})
	t.Run("beside another", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		other, spool2 := spoolStore(t)
		silentListener6(t, spool.Port())
		// ::1 four times: the silent address is tried for 40 s, so the request below comes in between
		s, id := nextAddrReader(t, st, spool.Port(), fmt.Sprintf("\n127.0.0.1\ts1p%d", spool2.Port()),
			"::1", "::1", "::1", "::1", "127.0.0.1")
		id2 := msgID(t)
		feedReader(t, s, other, "e2e.test", newArticle(id2, "e2e.test", "at the other server", "body of "+id2))
		took := articleWithin(t, s, id2, 30*time.Second)
		if took > 5*time.Second || spool.Accepted() != 0 {
			t.Errorf("the article of the other server took %v, and the server with the silent address had %d connections then; want 0",
				took, spool.Accepted())
		}
		testkit.WaitFor(t, 80*time.Second, "the article of the server with the silent address", func() bool {
			c := s.Reader(t)
			defer c.Close()
			code, _ := c.Cmd("BODY %s", id)
			return code == 222
		})
	})
	for _, c := range []struct {
		name  string
		opts  string
		addrs []string
	}{
		{"only", "", []string{"::1"}},
		{"only one for bind", "bind=::1", []string{"::1", "127.0.0.1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, spool := spoolStore(t)
			port := spool.Port()
			spool.Close()
			holdPort(t, port) // 127.0.0.1 refuses
			silentListener6(t, port)
			s, _ := nextAddrReader(t, st, port, c.opts, c.addrs...)
			time.Sleep(30 * time.Second)
			if n := countLog(s, "timed out"); n != 0 {
				t.Errorf("the only address was given up within 30 s:\n%s", strings.Join(serverLog(s), "\n"))
			}
			testkit.WaitFor(t, 90*time.Second, "the end of the 60 s", func() bool { return countLog(s, "timed out") > 0 })
		})
	}
	t.Run("last", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		port := spool.Port()
		spool.Close()
		holdPort(t, port) // 127.0.0.1 refuses
		silentListener6(t, port)
		s, _ := nextAddrReader(t, st, port, "", "127.0.0.1", "::1")
		testkit.WaitFor(t, 30*time.Second, "the end of the 10 s of the last address", func() bool {
			return countLog(s, fmt.Sprintf("connect(%s) timed out for [::1]:%d\n", dualName, port)) > 0
		})
	})
	t.Run("outage", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		port, addr := spool.Port(), spool.Addr()
		silentListener6(t, port)
		s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
		articleWithin(t, s, id, 40*time.Second)
		provenAddress(t, s, id)
		spool.Close()
		_, free := holdPort(t, port)
		time.Sleep(30 * time.Second)
		free()
		serveAt(t, fakeserver.Options{Addr: addr, Store: st})
		// the rest of a round (10 s and a little), the pause (up to 20 s) and the next 10 s
		t.Logf("article %v after the server is back", articleWithin(t, s, id, 45*time.Second))
	})
	t.Run("two servers", func(t *testing.T) {
		t.Parallel()
		_, spool := spoolStore(t)
		_, post := spoolStore(t)
		silentListener6(t, spool.Port())
		silentListener6(t, post.Port())
		env, lookups := gaiShimEnv(t, "::1", "::1", "::1", "127.0.0.1")
		hosts := fmt.Sprintf("%s\ts1p%d\n", dualName, spool.Port())
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: dualName + ":" + strconv.Itoa(spool.Port()), Env: env,
			Files: map[string]string{"dserver.hosts": hosts}})
		// dreaderd reads a changed file that is not too new, about 5 s later
		s.WriteFile(t, "dserver.hosts", hosts+fmt.Sprintf("%s\to1p%d\n", dualName, post.Port()))
		old := time.Now().Add(-time.Minute)
		if err := os.Chtimes(filepath.Join(s.Dir, "dserver.hosts"), old, old); err != nil {
			t.Fatal(err)
		}
		c := s.Reader(t)
		until := func(what string, ok func() bool) time.Time {
			t.Helper()
			for end := time.Now().Add(60 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
				c.ExpectCmd(111, "DATE") // the loop of dreaderd counts its passes
				if time.Now().After(end) {
					t.Fatalf("no %s:\n%s", what, strings.Join(serverLog(s), "\n"))
				}
			}
			return time.Now()
		}
		start := until("connect() to the second server", func() bool {
			b, _ := os.ReadFile(lookups)
			return strings.Count(string(b), "\n") > 1
		})
		end := until("next address of the second server", func() bool {
			return countLog(s, fmt.Sprintf("timed out for [::1]:%d\n", post.Port())) > 0
		})
		if took := end.Sub(start); took > 15*time.Second {
			t.Errorf("the second server's silent address was given up after %v, want 10 s or little more:\n%s", took,
				strings.Join(serverLog(s), "\n"))
		}
	})
	t.Run("late banner", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		port := spool.Port()
		six := serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), NoGreeting: true,
			Handler: func(c *fakeserver.Conn) {
				c.Sleep(20 * time.Second)
				_ = c.WriteLines("200 late")
				for {
					if _, err := c.ReadLine(); err != nil {
						return
					}
					_ = c.WriteLines("500 what?")
				}
			}})
		s, _ := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
		testkit.WaitFor(t, 45*time.Second, "the late banner", func() bool {
			return countLog(s, "connect("+dualName+") 200 late") > 0
		})
		if n := countLog(s, "[::1]"); n != 0 || six.Accepted() != 1 || spool.Accepted() != 0 {
			t.Errorf("connections: [::1] %d, 127.0.0.1 %d; want 1 and 0:\n%s", six.Accepted(), spool.Accepted(),
				strings.Join(serverLog(s), "\n"))
		}
	})
}

// TestServerNextAddressAllDown: no address works at first. Every try goes over all addresses,
// in the resolver's order each time, and the client that waits gets its article once the
// server is up at the second one. With one address nothing changes: the log lines are those of
// before, without an address (this part passes on main too).
func TestServerNextAddressAllDown(t *testing.T) {
	for _, c := range []struct {
		name  string
		addrs []string
	}{
		{"two addresses", []string{"::1", "127.0.0.1"}},
		{"one address", []string{"127.0.0.1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, spool := spoolStore(t)
			port := spool.Port()
			free6(t, port)
			addr := spool.Addr()
			spool.Close()
			_, free := holdPort(t, port)
			s, id := nextAddrReader(t, st, port, "", c.addrs...)
			two := slices.Concat(c.addrs, c.addrs) // the addresses of two rounds
			testkit.WaitFor(t, 90*time.Second, "two rounds over the addresses", func() bool {
				return countLog(s, "failed") >= len(two)
			})
			// connect() can fail at once or later, by the system: two texts
			later := "connect(" + dualName + ") failed"
			once := "connect() call failed on host " + dualName + ":" + strconv.Itoa(port)
			for i, a := range two {
				line := serverLog(s)[i]
				ok := strings.HasSuffix(line, later) || strings.Contains(line, once+": ")
				if len(c.addrs) > 1 {
					at := " for " + net.JoinHostPort(a, strconv.Itoa(port)) + ": "
					ok = strings.Contains(line, later+at) || strings.Contains(line, once+at)
				}
				if !ok {
					t.Errorf("line %d about the server, at %s: %q", i+1, a, line)
				}
			}
			free()
			serveAt(t, fakeserver.Options{Addr: addr, Store: st})
			articleWithin(t, s, id, 60*time.Second)
			if n := countLog(s, "failed address"); (n == 1) != (len(c.addrs) == 2) {
				t.Errorf("%d lines with the address that is used:\n%s", n, strings.Join(serverLog(s), "\n"))
			}
		})
	}
}

// TestServerNextAddressGreetsAndCloses: the first address refuses; the second one greets with
// 200 and closes at the first command, without a line or after one line (400 or 502). So it is
// of no use, and dreaderd does not remember it. Expected: once a server is up at the first
// address, the next round finds it and the client that waits gets its article. Fails on main: the
// second address is never tried.
func TestServerNextAddressGreetsAndCloses(t *testing.T) {
	for _, line := range []string{"", "400 going down", "502 no access"} {
		t.Run("answer "+strconv.Quote(line), func(t *testing.T) {
			t.Parallel()
			bad := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
				if _, err := c.ReadLine(); err == nil && line != "" {
					_ = c.WriteLines(line)
				}
			}})
			port := bad.Port()
			free6(t, port)
			st := fakeserver.NewStore()
			st.AddGroup("e2e.test", "e2e test group")
			s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
			testkit.WaitFor(t, 60*time.Second, "a connection to the second address", func() bool { return bad.Accepted() > 0 })
			serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), Store: st})
			t.Logf("article after %v", articleWithin(t, s, id, 90*time.Second))
		})
	}
}

// TestServerNextAddressBadAnswer: the first address refuses; the server at the second one
// greets, answers the first command and then has no good answer to ARTICLE: 400 or 502 and a
// close, a close without an answer (also when it takes 12 seconds for the first command), or a part
// of the article, of which the client has got a line already, and a close. It gets its first request at once, or after a minute without one, when
// dreaderd has remembered its address. Expected: a server is up at the first address by then, and
// the connection after the one that failed goes there (after a close without an answer the same
// request is asked once more at the second one), so a client gets the article. Fails on main: the
// second address is never tried.
func TestServerNextAddressBadAnswer(t *testing.T) {
	for _, quiet := range []time.Duration{0, 60 * time.Second} {
		for _, c := range []struct {
			name, answer string
			conns        int           // connections to the bad server, at most
			slow         time.Duration // how long it takes for the first command
		}{
			{"400", "400 going down\r\n", 1, 0},
			{"502", "502 no access\r\n", 1, 0},
			{"nothing", "", 2, 0},
			{"slow", "", 2, 12 * time.Second},
			{"a part", "220 0 %[1]s article\r\nPath: x\r\nNewsgroups: e2e.test\r\nMessage-ID: %[1]s\r\nSubject: a part\r\n\r\nthe first line\r\n", 1, 0},
		} {
			name := c.name // short: it is part of the path of a socket
			if quiet > 0 {
				name += ", quiet"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				part := strings.Contains(c.answer, "%")
				seen := make(chan struct{}) // the client has a line of the part
				bad := fakeserver.New(t, fakeserver.Options{Handler: func(f *fakeserver.Conn) {
					for {
						line, err := f.ReadLine()
						if err != nil {
							return
						}
						if w := strings.Fields(line); len(w) > 1 && strings.EqualFold(w[0], "article") {
							answer := c.answer
							if part {
								answer = fmt.Sprintf(answer, w[1])
							}
							_, _ = f.Raw().Write([]byte(answer))
							if part {
								f.Wait(seen)
							}
							return
						}
						f.Sleep(c.slow)
						_ = f.WriteLines("500 what?")
					}
				}})
				port := bad.Port()
				free6(t, port)
				st := fakeserver.NewStore()
				st.AddGroup("e2e.test", "e2e test group")
				s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
				testkit.WaitFor(t, 60*time.Second, "a connection to the second address", func() bool { return bad.Accepted() > 0 })
				time.Sleep(quiet)
				serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), Store: st})
				start := time.Now()
				if part {
					var once sync.Once
					first := askArticle(t, s, id, 45*time.Second, func(answer string) {
						if strings.Contains(answer, "the first line\r\n") {
							once.Do(func() { close(seen) })
						}
					})
					if !strings.Contains(first, "the first line\r\n") || strings.Contains(first, "body of "+id) {
						t.Fatalf("the client did not get the part of the article first: %q", first)
					}
				}
				for n := 1; !strings.Contains(askArticle(t, s, id, 100*time.Second), "body of "+id); n++ {
					if time.Since(start) > 100*time.Second {
						t.Fatalf("no article after %d requests in %v, and %d connections to the bad server:\n%s", n,
							time.Since(start).Round(time.Second), bad.Accepted(), strings.Join(serverLog(s), "\n"))
					}
					time.Sleep(time.Second)
				}
				t.Logf("article after %v and %d connections to the bad server", time.Since(start).Round(time.Second), bad.Accepted())
				if n := bad.Accepted(); n > c.conns {
					t.Errorf("%d connections to the bad server, want %d at most:\n%s", n, c.conns, strings.Join(serverLog(s), "\n"))
				}
			})
		}
	}
}

// TestServerNextAddressBadNumber: ARTICLE by number, after a quiet minute as in
// TestServerNextAddressBadAnswer. The client gets the 220 and the headers from the overview as
// soon as the bad server has sent its 220; that server closes before the first line of the body.
// Expected: the request is asked again at the first address, where a server is up by then, so the
// client gets one 220 and the whole body. Fails on main: the second address is never tried.
func TestServerNextAddressBadNumber(t *testing.T) {
	seen := make(chan struct{}) // the client has the headers
	bad := fakeserver.New(t, fakeserver.Options{Handler: func(f *fakeserver.Conn) {
		for {
			line, err := f.ReadLine()
			if err != nil {
				return
			}
			if w := strings.Fields(line); len(w) > 1 && strings.EqualFold(w[0], "article") {
				_, _ = fmt.Fprintf(f.Raw(), "220 0 %[1]s article\r\nPath: x\r\nNewsgroups: e2e.test\r\nMessage-ID: %[1]s\r\nSubject: next address\r\n\r\n", w[1])
				f.Wait(seen)
				return
			}
			_ = f.WriteLines("500 what?")
		}
	}})
	port := bad.Port()
	free6(t, port)
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
	testkit.WaitFor(t, 60*time.Second, "a connection to the second address", func() bool { return bad.Accepted() > 0 })
	time.Sleep(60 * time.Second)
	serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), Store: st})

	c, err := net.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(100 * time.Second))
	_, _ = c.Write([]byte("GROUP e2e.test\r\nARTICLE 1\r\n"))
	got, buf, told := "", make([]byte, 65536), false
	for !strings.HasSuffix(got, "\r\n.\r\n") {
		n, err := c.Read(buf)
		got += string(buf[:n])
		if !told && strings.Contains(got, "\r\nSubject: next address\r\n") && strings.Contains(got, "\r\n\r\n") {
			told = true
			close(seen)
		}
		if err != nil {
			break
		}
	}
	if !told || strings.Count(got, "\r\n220 ") != 1 || !strings.Contains(got, "\r\n\r\nbody of "+id+"\r\n.\r\n") {
		t.Errorf("the client got %q, want one 220 and the body", got)
	}
	if n := bad.Accepted(); n != 1 {
		t.Errorf("%d connections to the bad server, want 1:\n%s", n, strings.Join(serverLog(s), "\n"))
	}
}

// TestServerNextAddressBadPost: as TestServerNextAddressBadAnswer after a quiet minute, for the
// outgoing ('o') server: the one at the second address answers IHAVE, or the article, with 400
// and closes. The client gets a 441, the post is not sent again, and the next post goes to the
// first address. Fails on main: the second address is never tried.
func TestServerNextAddressBadPost(t *testing.T) {
	for _, after := range []string{"IHAVE", "the article"} {
		t.Run("400 after "+after, func(t *testing.T) {
			t.Parallel()
			_, spool := spoolStore(t)
			bad := fakeserver.New(t, fakeserver.Options{Handler: func(f *fakeserver.Conn) {
				for {
					line, err := f.ReadLine()
					if err != nil {
						return
					}
					if !strings.HasPrefix(strings.ToLower(line), "ihave") {
						_ = f.WriteLines("500 what?")
						continue
					}
					if after != "IHAVE" {
						_ = f.WriteLines("335 send it")
						_, _ = f.ReadDotBlock()
					}
					_ = f.WriteLines("400 going down")
					return
				}
			}})
			port := bad.Port()
			free6(t, port)
			env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: env, Files: map[string]string{"dserver.hosts": fmt.Sprintf(
				"127.0.0.1\ts1p%d\n%s\to1p%d\n", spool.Port(), dualName, port)}})
			testkit.WaitFor(t, 60*time.Second, "a connection to the second address", func() bool { return bad.Accepted() > 0 })
			time.Sleep(60 * time.Second)
			good := serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)),
				Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{})})
			send := func(want int) {
				t.Helper()
				c := client.DialWith(t, s.Addr, 60*time.Second)
				defer c.Close()
				c.ExpectCmd(340, "POST")
				c.MustSend(client.Stuff([]string{"From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test",
					"Subject: a post", "Message-ID: " + msgID(t), "", "posted body"}))
				c.ExpectStatus(want, "POST article")
			}
			send(441)
			testkit.WaitFor(t, 60*time.Second, "the next connection at the first address", func() bool { return good.Accepted() > 0 })
			time.Sleep(3 * time.Second)
			if n := good.Count("IHAVE"); n != 0 {
				t.Errorf("the refused post was sent again: %d IHAVE", n)
			}
			send(240)
			if n, m := bad.Accepted(), good.Count("IHAVE"); n != 1 || m != 1 {
				t.Errorf("%d connections to the bad server, %d IHAVE at the good one; want 1 and 1:\n%s", n, m,
					strings.Join(serverLog(s), "\n"))
			}
		})
	}
}

// askArticle asks the reader for the article <id> and returns what comes, up to the end of the
// answer: the "." line, or a status line that is not 220. It ends after d. Each time
// something has come, it calls more with what there is so far.
func askArticle(t *testing.T, s *Site, id string, d time.Duration, more ...func(answer string)) string {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(d))
	_, _ = c.Write([]byte("ARTICLE " + id + "\r\n"))
	got, buf := "", make([]byte, 65536)
	for {
		n, err := c.Read(buf)
		got += string(buf[:n])
		_, answer, _ := strings.Cut(got, "\r\n") // after the greeting
		for _, f := range more {
			f(answer)
		}
		if err != nil || strings.HasSuffix(answer, "\r\n.\r\n") ||
			(strings.HasSuffix(answer, "\r\n") && !strings.HasPrefix(answer, "220")) {
			return answer
		}
	}
}

// TestServerNextAddressQuiet: the connection over the second address was open for a while when
// it is lost, and nobody had asked for an article, or only for one that the server does not have
// (430). So the address has worked: dreaderd begins with it again, and the one that refuses is
// not tried a second time. Fails on main: the second one is never tried.
func TestServerNextAddressQuiet(t *testing.T) {
	for _, name := range []string{"no request", "430"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, spool := spoolStore(t)
			port := spool.Port()
			free6(t, port)
			s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
			testkit.WaitFor(t, 45*time.Second, "the connection", func() bool { return spool.Accepted() > 0 })
			if name == "430" {
				time.Sleep(13 * time.Second)
				if a := askArticle(t, s, "<not.there@example.com>", 45*time.Second); !strings.HasPrefix(a, "430") {
					t.Errorf("ARTICLE of an unknown id: %q, want 430", a)
				}
			} else {
				time.Sleep(60 * time.Second) // 10 s, and dreaderd looks at a quiet connection every 30 s or so
			}
			spoolAgain(t, s, st, spool)
			articleWithin(t, s, id, 45*time.Second)
			if n := countLog(s, fmt.Sprintf(" for [::1]:%d: ", port)); n != 1 {
				t.Errorf("the first address was tried %d times, want once:\n%s", n, strings.Join(serverLog(s), "\n"))
			}
		})
	}
}

// TestServerNextAddressLogProgram: the first address refuses, so the connection of the reader
// process is one to the second address, whose socket has taken over the descriptor of the first
// one. After that the reader process starts the program of the post log (path_postlog "|..."),
// with the first post, here one without a Subject that is refused (441). The program has no
// socket open. Fails without the flag that is set after the dup2(), and on main, where the second
// address is never tried.
func TestServerNextAddressLogProgram(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("looks at the descriptors of a process in /proc")
	}
	_, spool := spoolStore(t)
	port := spool.Port()
	free6(t, port)
	env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+pidfile, "trap '' INT", "cat > /dev/null")
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: dualName + ":" + strconv.Itoa(port), Env: env,
		Config: map[string]string{"path_postlog": "|" + prog}})
	used := fmt.Sprintf("connected to 127.0.0.1:%d after 1 failed address", port)
	testkit.WaitFor(t, 60*time.Second, "the connection to the second address", func() bool { return countLog(s, used) > 0 })
	if _, err := os.Stat(pidfile); err == nil {
		t.Fatal("the program of the post log runs before the first post")
	}
	c := s.Reader(t)
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff([]string{"From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test", "", "no subject"}))
	c.ExpectStatus(441, "POST without a Subject")
	pid := 0
	testkit.WaitFor(t, 15*time.Second, "the program of the post log", func() bool {
		b, _ := os.ReadFile(pidfile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return pid > 0
	})
	if spool.Accepted() != 1 || spool.Open() != 1 {
		t.Fatalf("%d connections to the server, %d open; want the first one, still open", spool.Accepted(), spool.Open())
	}
	fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
	if len(fds) == 0 {
		t.Errorf("log program %d has no descriptors to look at", pid)
	}
	for _, fd := range fds {
		if to, _ := os.Readlink(fd); strings.HasPrefix(to, "socket:") {
			t.Errorf("log program %d has a socket open: %s is %s", pid, fd, to)
		}
	}
}

// TestServerNextAddressBind: with bind= a connection is made from a local address of the family
// of the server's address. bind=127.0.0.1: [::1] is left out, although a server listens there,
// and 127.0.0.1 is used. bind= with a name of both families: [::1] refuses, then 127.0.0.1 is
// tried from the name's 127.0.0.1. Fails on main: bind() to the wrong family, and only the first
// address of the bind= name is looked at. When bind= fits no address of the server ("none", a
// server with one address), the log says that bind() failed, as on main.
func TestServerNextAddressBind(t *testing.T) {
	for _, bind := range []string{"127.0.0.1", dualName} {
		t.Run(bind, func(t *testing.T) {
			t.Parallel()
			st, spool := spoolStore(t)
			port := spool.Port()
			free6(t, port)
			var six *fakeserver.Server
			want := fmt.Sprintf(" for [::1]:%d: ", port)
			if bind == "127.0.0.1" {
				six = serveAt(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), Store: st})
				want = fmt.Sprintf("connect(%s) leaves out [::1]:%d: bind=127.0.0.1 has no address of its family", dualName, port)
			}
			s, id := nextAddrReader(t, st, port, "bind="+bind, "::1", "127.0.0.1")
			articleWithin(t, s, id, 45*time.Second)
			if n := countLog(s, want); n != 1 {
				t.Errorf("%q is %d times in the log, want once:\n%s", want, n, strings.Join(serverLog(s), "\n"))
			}
			if six != nil && six.Accepted() != 0 {
				t.Errorf("the server at %s got %d connections from an IPv4 bind=", six.Addr(), six.Accepted())
			}
		})
	}
	// No address fits: each one is logged once as left out, and then that bind() fails.
	t.Run("none of two", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		s, _ := nextAddrReader(t, st, spool.Port(), "bind=127.0.0.1", "::1", "::1")
		testkit.WaitFor(t, 45*time.Second, "the failed bind", func() bool { return countLog(s, "failed to bind") > 0 })
		l := serverLog(s)
		if len(l) < 3 || !strings.Contains(l[0], "leaves out [::1]:") || !strings.Contains(l[1], "leaves out [::1]:") ||
			!strings.Contains(l[2], "failed to bind source address 127.0.0.1 (") {
			t.Errorf("the log says:\n%s", strings.Join(l, "\n"))
		}
	})
	// The address that worked is remembered; then bind= changes to the other family. The only
	// address that fits now does not answer, and has its 60 seconds.
	t.Run("changed", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("needs a listener that drops SYNs (Linux, a full accept queue)")
		}
		t.Parallel()
		st, spool := spoolStore(t)
		port := spool.Port()
		free6(t, port)
		s, id := nextAddrReader(t, st, port, "", "::1", "127.0.0.1")
		articleWithin(t, s, id, 45*time.Second)
		provenAddress(t, s, id)
		silentListener6(t, port)
		s.WriteFile(t, "dserver.hosts", fmt.Sprintf("%s\ts1p%d bind=::1\n", dualName, port))
		n := spool.Accepted()
		spool.Close()
		spool = serveAt(t, fakeserver.Options{Addr: spool.Addr(), Store: st})
		out := fmt.Sprintf("connect(%s) leaves out 127.0.0.1:%d: bind=::1 has no address of its family", dualName, port)
		testkit.WaitFor(t, 60*time.Second, "the next connect()", func() bool { return countLog(s, out) > 0 })
		time.Sleep(30 * time.Second)
		if n != 1 || spool.Accepted() != 0 || countLog(s, "failed to bind") != 0 || countLog(s, "timed out") != 0 {
			t.Errorf("127.0.0.1 got %d connections, then %d; want 1 and 0, and no failure within 30 s:\n%s",
				n, spool.Accepted(), strings.Join(serverLog(s), "\n"))
		}
	})
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		st, spool := spoolStore(t)
		s, _ := nextAddrReader(t, st, spool.Port(), "bind=127.0.0.1", "::1")
		testkit.WaitFor(t, 45*time.Second, "the failed bind", func() bool { return len(serverLog(s)) > 0 })
		if l := serverLog(s)[0]; !strings.Contains(l, "failed to bind source address 127.0.0.1 (") || !strings.HasSuffix(l, ")") {
			t.Errorf("the log says %q", l)
		}
	})
}

// TestServerNextAddressPost: the outgoing ('o') server of dserver.hosts, too: a post goes out
// over the second address. Fails on main: the client gets no answer to its post.
func TestServerNextAddressPost(t *testing.T) {
	_, spool := spoolStore(t)
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{})})
	free6(t, post.Port())
	env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: env, Files: map[string]string{"dserver.hosts": fmt.Sprintf(
		"127.0.0.1\ts1p%d\n%s\to1p%d\n", spool.Port(), dualName, post.Port())}})
	c := s.Reader(t)
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff([]string{"From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test",
		"Subject: over the second address", "Message-ID: " + msgID(t), "", "posted body"}))
	c.ExpectStatus(240, "POST article")
	if n := post.Count("IHAVE"); n != 1 {
		t.Errorf("the outgoing server got %d IHAVE, want 1", n)
	}
}

// TestDsyncgroupsNextAddress: dsyncgroups -h with a name that leads to an address that does not
// work, then to 127.0.0.1, where the server listens. The group list comes over 127.0.0.1: at
// once when the first address refuses or is not of the family of -B, after 10 seconds when it
// does not answer. When no address works, the last error is printed and the exit status is 1.
// An address that -B leaves out is not the next one: the error printed is that of the address
// that was tried, and one that does not answer is not given up after 10 seconds for it.
// One address: as before, without a line about a next one. Fails on main with ::1 first:
// "Unable to connect", or no end within 40 seconds.
func TestDsyncgroupsNextAddress(t *testing.T) {
	const next = ", trying the next address\n"
	for _, c := range []struct {
		name   string
		addrs  []string
		args   []string
		silent bool
		down   bool
		say    string // about the address that fails, %d is the port
		next   int    // lines about a next address
		waits  bool   // still in connect() after 15 s
	}{
		{name: "refused", addrs: []string{"::1", "127.0.0.1"}, say: "Unable to connect to " + dualName + ":%d at ::1 (Connection refused)" + next, next: 1},
		{name: "silent", addrs: []string{"::1", "127.0.0.1"}, silent: true, say: "Unable to connect to " + dualName + ":%d at ::1 (", next: 1},
		{name: "bind", addrs: []string{"::1", "127.0.0.1"}, args: []string{"-B", "127.0.0.1"}},
		{name: "bind, last left out", addrs: []string{"127.0.0.1", "::1"}, args: []string{"-B", "127.0.0.1"}, down: true, say: "Unable to connect to " + dualName + ":%d (Connection refused)\n"},
		{name: "bind, silent", addrs: []string{"::1", "127.0.0.1"}, args: []string{"-B", "[::1]:0"}, silent: true, waits: true}, // -B ::1 is read as host ":", port 1
		{name: "all down", addrs: []string{"::1", "127.0.0.1"}, down: true, say: "Unable to connect to " + dualName + ":%d (Connection refused)\n", next: 1},
		{name: "one address", addrs: []string{"127.0.0.1"}},
		{name: "one address down", addrs: []string{"127.0.0.1"}, down: true, say: "Unable to connect to " + dualName + ":%d (Connection refused)\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.silent && runtime.GOOS != "linux" {
				t.Skip("needs a listener that drops SYNs (Linux, a full accept queue)")
			}
			t.Parallel()
			s := NewSite(t, SiteOptions{NoStart: true})
			port := dsyncPeer{Active: []string{"e2e.real 10 1 y"}, Newsgroups: []string{"e2e.real\tReal."}}.listen(t)
			if c.down {
				port, _ = holdPort(t, 0)
			}
			if c.silent {
				silentListener6(t, port)
			} else {
				free6(t, port)
			}
			env, _ := gaiShimEnv(t, c.addrs...)
			db := filepath.Join(s.Dir, "new.kp")
			cmd := exec.Command(filepath.Join(s.Bin, "dsyncgroups"),
				slices.Concat([]string{"-h", dualName, "-p", strconv.Itoa(port), "-F", db, "-a"}, c.args)...)
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), env...)
			out := &outBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			start := time.Now()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			var err error
			limit := 40 * time.Second
			if c.waits {
				limit = 15 * time.Second
			}
			select {
			case err = <-done:
				if c.waits {
					t.Fatalf("dsyncgroups gave up after %v (%v):\n%s", time.Since(start), err, out.String())
				}
			case <-time.After(limit):
				_ = cmd.Process.Kill()
				<-done
				if c.waits {
					return
				}
				t.Fatalf("dsyncgroups still runs after %v:\n%s", limit, out.String())
			}
			took := time.Since(start)
			if c.down {
				if err == nil {
					t.Errorf("dsyncgroups exits 0 with no server:\n%s", out.String())
				}
			} else {
				if err != nil {
					t.Fatalf("dsyncgroups: %v after %v:\n%s", err, took, out.String())
				}
				if live, _, _ := kpRecords(t, db, "e2e.real"); len(live) != 1 {
					t.Errorf("e2e.real is not in the new active file:\n%s", out.String())
				}
			}
			if c.say != "" && !strings.Contains(out.String(), fmt.Sprintf(c.say, port)) {
				t.Errorf("dsyncgroups does not say %q:\n%s", fmt.Sprintf(c.say, port), out.String())
			}
			if n := strings.Count(out.String(), next); n != c.next {
				t.Errorf("%d lines about a next address, want %d:\n%s", n, c.next, out.String())
			}
			if c.silent && took < 9*time.Second {
				t.Errorf("the silent address was given up after %v, want 10 s", took)
			}
		})
	}
}

// highSocketSource goes with gaiShimSource: a TCP socket for IPv6 gets a descriptor number just
// below 200000, or below the hard limit when that is lower, and the number is written to the
// log of the shim. Only that socket: a FILE of FreeBSD cannot have a number above 32767, so the
// configuration and the connection that dsyncgroups reads from must stay below.
const highSocketSource = `
#include <sys/resource.h>

#if defined(__NetBSD__)
/* <sys/socket.h> renames socket() to this; the old socket() of libc calls it, so it would call us */
#define REAL_SOCKET "__socket30"
#else
#define REAL_SOCKET "socket"
#endif

static int
highSocket(int (*real)(int, int, int), int domain, int type, int protocol)
{
    struct rlimit rl;
    int max = 200000;
    int fd = real(domain, type, protocol);
    int high;
    const char *log = getenv("SHIM_GAI_LOG");

    if (fd < 0 || domain != AF_INET6 || type != SOCK_STREAM || log == NULL ||
	    getrlimit(RLIMIT_NOFILE, &rl) < 0)
	return fd;
    if (rl.rlim_max != RLIM_INFINITY && rl.rlim_max < max)
	max = rl.rlim_max;
    rl.rlim_cur = max;
    if (setrlimit(RLIMIT_NOFILE, &rl) < 0 || (high = fcntl(fd, F_DUPFD, max - 100)) < 0)
	return fd;
    close(fd);
    if ((fd = open(log, O_WRONLY|O_CREAT|O_APPEND, 0644)) >= 0) {
	char line[64];
	int n = snprintf(line, sizeof(line), "socket %d\n", high);
	(void)write(fd, line, n);
	close(fd);
    }
    return high;
}

int
socket(int domain, int type, int protocol)
{
    static int (*real)(int, int, int);

    if (real == NULL)
	real = (int (*)(int, int, int))dlsym(RTLD_NEXT, REAL_SOCKET);
    return highSocket(real, domain, type, protocol);
}

#if defined(__sun)
/* as __xnet_getaddrinfo() above */
int
__xnet_socket(int domain, int type, int protocol)
{
    static int (*real)(int, int, int);

    if (real == NULL)
	real = (int (*)(int, int, int))dlsym(RTLD_NEXT, "__xnet_socket");
    return highSocket(real, domain, type, protocol);
}
#endif
`

// TestDsyncgroupsNextAddressHighDescriptor: as "refused" of TestDsyncgroupsNextAddress, but the
// socket for the first address has a number far above FD_SETSIZE of select(), which lib/defs.h
// raises to 4096 where it can. The group list comes from the second address.
func TestDsyncgroupsNextAddressHighDescriptor(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	port := dsyncPeer{Active: []string{"e2e.real 10 1 y"}, Newsgroups: []string{"e2e.real\tReal."}}.listen(t)
	free6(t, port)
	env, log := gaiShimEnvSource(t, "gaishimhigh", gaiShimSource+highSocketSource, "::1", "127.0.0.1")
	db := filepath.Join(s.Dir, "new.kp")
	cmd := exec.Command(filepath.Join(s.Bin, "dsyncgroups"), "-h", dualName, "-p", strconv.Itoa(port), "-F", db, "-a")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), env...)
	out, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(log)
	_, number, _ := strings.Cut(string(b), "socket ")
	if n, _ := strconv.Atoi(strings.TrimSpace(number)); n <= 4096 && err == nil {
		t.Skipf("the socket has no number above 4096 here: %q", b)
	}
	if err != nil {
		t.Fatalf("dsyncgroups: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), ", trying the next address\n") {
		t.Errorf("the first address did not fail:\n%s", out)
	}
	if live, _, _ := kpRecords(t, db, "e2e.real"); len(live) != 1 {
		t.Errorf("e2e.real is not in the new active file:\n%s", out)
	}
}
