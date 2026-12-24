package e2e

import (
	"fmt"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// proxyOnceLine is the line the proxy sends first for the client ip: a PROXY v1 header
// (haproxy) or "proxied ip:port" (useproxied), with the client port 40000.
func proxyOnceLine(mode, ip string) string {
	return proxyOnceLinePort(mode, ip, 40000)
}

// proxyOnceLinePort is proxyOnceLine with the client port port.
func proxyOnceLinePort(mode, ip string, port int) string {
	if mode == "haproxy" {
		return fmt.Sprintf("PROXY TCP4 %s 127.0.0.1 %d 119\r\n", ip, port)
	}
	return fmt.Sprintf("proxied %s:%d\r\n", ip, port)
}

// proxyOnceAccess is a dreader.access whose readerdef px (read yes, mode yes, then the lines
// in extra) is the readerdef of every address ("access * px"): of the proxy 127.0.0.3 and of
// the clients behind it. The access lines in access follow that line; 127.0.0.1 keeps
// readerdef rp (rpopts) for the start-up check. Readerdef own may read, groupdef test is
// e2e.test, authdef login is user u, password p.
func proxyOnceAccess(mode, extra, access, rpopts string) string {
	return `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef test
    group e2e.test
end
authdef login
    user u
    pass p
end
readerdef rp
` + rpopts + `end
readerdef own
    read yes
end
readerdef px
    read yes
    ` + mode + ` yes
` + extra + `end
access * px
` + access + `access 127.0.0.1 rp
`
}

const proxyOnceRP = "    read yes\n    post yes\n"

// proxyOnceSite starts a reader site with proxyOnceAccess.
func proxyOnceSite(t *testing.T, mode, extra, access string) *Site {
	t.Helper()
	_, spool := spoolStore(t)
	return NewReaderSite(t, ReaderOptions{Spool: spool, Access: proxyOnceAccess(mode, extra, access, proxyOnceRP)})
}

// steps sends each command (steps[i][0]) and checks that its reply starts with steps[i][1]. It
// stops at the first other reply and describes it; "" means all replies were as wanted.
func (p *proxyConn) steps(steps ...[2]string) string {
	for _, st := range steps {
		p.send(st[0] + "\r\n")
		r, _ := p.line()
		if !strings.HasPrefix(r, st[1]) {
			return fmt.Sprintf("%s got %q, want %q...", st[0], r, st[1])
		}
	}
	return ""
}

// TestReaderProxiedClientSameReaderdef: one readerdef px, with useproxied (haproxy) and
// proxyfrom 127.0.0.3, is the readerdef of every address: of the proxy 127.0.0.3 and of the
// client 10.9.8.7 behind it. The proxy sends its line for 10.9.8.7 (on useproxied after the
// proxy's own 201 greeting, which does not count). Expected:
//   - the client's own 201 greeting, behind haproxy too; then 111 to DATE, 211 to GROUP
//     e2e.test and 205 to QUIT: the line after the proxy's is a command, not another proxy
//     line
//   - login, with "auth login" in px: 480 to GROUP e2e.test, 381 to AUTHINFO USER u, 281 to
//     AUTHINFO PASS p, then 111 to DATE and 211 to GROUP e2e.test: the login does not make
//     the next line a proxy line again
//   - reload: after 111 to DATE, dreader.access is rewritten (rp may no longer post) and
//     installed, which a new connection from 127.0.0.1 shows (its greeting turns 201); then
//     111 to DATE, 211 to GROUP e2e.test and 205 to QUIT on the first connection
//   - maxconnperhost 1 in px: while the first session of 10.9.8.7 is open (111 to DATE), a
//     second one from the same proxy gets "400 e2e.test: Too many connections from your host
//     (max 1)" and the close; after the first session's QUIT a third one gets its 201 greeting
//
// The session is in the main process's table of connections, which the connection limits
// count: after its QUIT the general log has one more "closed from" line for 10.9.8.7 than
// before (none before; one on the login case, written when the login handed the connection
// back to the main process).
//
// Control: the clients have a readerdef of their own (access 10.0.0.0/8 own): the same
// replies as in the first case.
//
// Every read waits for the expected line, up to testkit.Deadline(); there is no fixed pause.
// Fails on ad406000: the client's own check set useproxied (haproxy) again from px, and the
// client's first command was read as another proxy line from 10.9.8.7, which proxyfrom does
// not hold: "400 e2e.test: Proxy authentication failure."; behind haproxy the client also
// got no greeting.
func TestReaderProxiedClientSameReaderdef(t *testing.T) {
	for _, mode := range []string{"useproxied", "haproxy"} {
		for _, tc := range []struct {
			name, extra, access string
		}{
			{"one readerdef for all", "", ""},
			{"login", "    auth login\n", ""},
			{"reload", "", ""},
			{"maxconnperhost", "    maxconnperhost 1\n", ""},
			{"control clients have a readerdef of their own", "", "access 10.0.0.0/8 own\n"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				s := proxyOnceSite(t, mode, "    proxyfrom 127.0.0.3\n"+tc.extra, tc.access)
				// session connects from the proxy for 10.9.8.7 and reads up to the client's own
				// line (on useproxied after the proxy's own greeting, which must come). Each
				// session has a client port of its own, as from a real proxy.
				port := 40000
				session := func() (*proxyConn, string) {
					port++
					c := dialProxyConn(t, s.Addr, "127.0.0.3")
					c.send(proxyOnceLinePort(mode, "10.9.8.7", port))
					if mode == "useproxied" {
						if l, ok := c.line(); !ok || !isGreeting(l) {
							return c, ""
						}
					}
					l, _ := c.line()
					return c, l
				}
				c, own := session()
				defer func() { t.Logf("lines %q", c.lines) }()
				if !strings.HasPrefix(own, "201 ") {
					t.Fatalf("the client 10.9.8.7 got %q as its own line, want its 201 greeting; lines %q", own, c.lines)
				}
				var bad string
				switch tc.name {
				case "login":
					bad = c.steps([2]string{"GROUP e2e.test", "480 "}, [2]string{"AUTHINFO USER u", "381 "},
						[2]string{"AUTHINFO PASS p", "281 "}, [2]string{"DATE", "111 "},
						[2]string{"GROUP e2e.test", "211 "})
				case "reload":
					if bad = c.steps([2]string{"DATE", "111 "}); bad != "" {
						break
					}
					s.WriteFile(t, "dreader.access", proxyOnceAccess(mode, "    proxyfrom 127.0.0.3\n", "", "    read yes\n"))
					// every connection is a pass of dreaderd's main loop, which installs the
					// changed file; the reader process loads it when it takes a connection
					testkit.WaitFor(t, testkit.Deadline(), "the 201 greeting for 127.0.0.1 after the reload", func() bool {
						rc := dialProxyConn(t, s.Addr, "127.0.0.1")
						l, _ := rc.line()
						rc.c.Close()
						return strings.HasPrefix(l, "201 ")
					})
					bad = c.steps([2]string{"DATE", "111 "}, [2]string{"GROUP e2e.test", "211 "})
				case "maxconnperhost":
					if bad = c.steps([2]string{"DATE", "111 "}); bad != "" {
						break
					}
					c2, own2 := session()
					closed := c2.rest()
					t.Logf("second session: lines %q", c2.lines)
					if !strings.HasPrefix(own2, "400 ") || !strings.Contains(own2, "Too many connections from your host (max 1)") || !closed {
						t.Errorf("second session of 10.9.8.7 with maxconnperhost 1: got %q (closed %v, last read: %v), want 400 ... Too many connections from your host (max 1) and the close; lines %q",
							own2, closed, c2.err, c2.lines)
					}
					bad = c.steps([2]string{"GROUP e2e.test", "211 "})
				default:
					bad = c.steps([2]string{"DATE", "111 "}, [2]string{"GROUP e2e.test", "211 "})
				}
				if bad != "" {
					t.Fatalf("the client 10.9.8.7 behind the proxy: %s; lines %q", bad, c.lines)
				}
				// the session is in the main process's table of connections, which the
				// connection limits count: its QUIT logs one more "closed from" line
				before, want := proxyOnceClosed(generalLog(s), "10.9.8.7"), 0
				if tc.name == "login" {
					want = 1 // the login's hand-back to the main process
				}
				if before != want {
					t.Errorf("%d \"closed from ...10.9.8.7 (\" lines in the general log before QUIT, want %d", before, want)
				}
				if !c.quit() {
					t.Errorf("no 205 to QUIT; lines %q", c.lines)
				}
				if !testkit.Poll(testkit.Deadline(), func() bool { return proxyOnceClosed(generalLog(s), "10.9.8.7") > before }) {
					t.Errorf("no further \"closed from ...10.9.8.7 (\" line in the general log after QUIT (%d before)", before)
				}
				if tc.name == "maxconnperhost" {
					c3, own3 := session()
					t.Logf("third session, after the first one's QUIT: lines %q", c3.lines)
					if !strings.HasPrefix(own3, "201 ") || !c3.quit() {
						t.Errorf("third session of 10.9.8.7 after the first one's QUIT: got %q, want its 201 greeting and 205 to QUIT; lines %q",
							own3, c3.lines)
					}
				}
			})
		}
	}
}

// proxyOnceClosed counts the lines in log for the end of a session of the client ip (with or
// without a login name before the address).
func proxyOnceClosed(log, ip string) int {
	n := 0
	for _, l := range strings.Split(log, "\n") {
		if i := strings.Index(l, "closed from "); i >= 0 && strings.Contains(l[i:], ip+" (") {
			n++
		}
	}
	return n
}

// proxyOnceConnect starts the general log's line for a connection of the client 10.9.8.7.
const proxyOnceConnect = "connect to DEFAULT from 10.9.8.7 ("

// TestReaderProxiedClientSecondProxyLine: readerdef px (useproxied or haproxy; read only, the
// groups of groupdef test, e2e.test) is the readerdef of every address, readerdef rp (read and
// post, all groups) that of 192.0.2.5. Behind the proxy 127.0.0.3, the client 10.9.8.7 sends a
// second proxy line, for 192.0.2.5: after its own 201 greeting, and once without waiting for
// it (as soon as the general log has the client's connect line). Expected, with proxyfrom
// 0.0.0.0/0 (anybody) and with proxyfrom 127.0.0.3 and 10.0.0.0/8 (the clients' network):
//   - the client's own 201 greeting (on useproxied after the proxy's own 201), then
//     "500 What?" to the second line
//   - the client keeps its own access: 411 to GROUP e2e.other, 211 to GROUP e2e.test, 440 to
//     POST, then 205 to QUIT; no 200 greeting, no 211 for e2e.other
//   - the general log keeps the first address: a connect line for 10.9.8.7 with proxied=1,
//     the client's GROUP e2e.other logged under 10.9.8.7, and no line "from 192.0.2.5 (" or
//     "192.0.2.5 [" (connect, close or command lines of that address)
//
// Control, only 127.0.0.3 in proxyfrom: the second line gets 500 or 400 (or, behind haproxy,
// the client has no greeting of its own to wait for), never the 200 greeting of 192.0.2.5,
// GROUP e2e.other no 211, and the log has no line for 192.0.2.5.
//
// Every read waits for the expected line, up to testkit.Deadline(); there is no fixed pause.
// Fails on ad406000: the second line was taken as a proxy line: the client got the 200
// greeting of 192.0.2.5 and its access (211 to GROUP e2e.other), and the log named 192.0.2.5
// for the client's commands; behind haproxy the client got no greeting of its own first.
func TestReaderProxiedClientSecondProxyLine(t *testing.T) {
	for _, mode := range []string{"useproxied", "haproxy"} {
		for _, tc := range []struct {
			name, from string
			control    bool
		}{
			{"anybody in proxyfrom", "    proxyfrom 0.0.0.0/0\n", false},
			{"the clients' network in proxyfrom", "    proxyfrom 127.0.0.3\n    proxyfrom 10.0.0.0/8\n", false},
			{"control only the proxy in proxyfrom", "    proxyfrom 127.0.0.3\n", true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				s := proxyOnceSite(t, mode, tc.from+"    groups test\n", "access 192.0.2.5 rp\n")
				for _, wait := range []bool{true, false} {
					how := "after the greeting"
					if !wait {
						how = "without waiting for the greeting"
					}
					c := dialProxyConn(t, s.Addr, "127.0.0.3")
					before := strings.Count(generalLog(s), proxyOnceConnect)
					c.send(proxyOnceLine(mode, "10.9.8.7"))
					var own string
					if wait {
						own = c.own(mode == "useproxied")
					} else {
						testkit.WaitFor(t, testkit.Deadline(), "the connect line of 10.9.8.7", func() bool {
							return strings.Count(generalLog(s), proxyOnceConnect) > before
						})
					}
					c.send(proxyOnceLine(mode, "192.0.2.5"))
					if !wait {
						own = c.own(mode == "useproxied")
					}
					func() {
						if !strings.HasPrefix(own, "201 ") {
							// the control checks the access of 192.0.2.5 only: the
							// missing greeting behind haproxy is the subject of
							// TestReaderProxiedClientSameReaderdef
							if !tc.control {
								t.Errorf("%s: the client 10.9.8.7 got %q as its own line, want its 201 greeting; lines %q",
									how, own, c.lines)
							}
							c.rest()
							return
						}
						r, _ := c.line()
						switch {
						case strings.HasPrefix(r, "500 "):
						case tc.control && strings.HasPrefix(r, "400 "):
							c.rest()
							return
						default:
							t.Errorf("%s: the second proxy line, for 192.0.2.5, got %q, want 500 What?; lines %q",
								how, r, c.lines)
							c.rest()
							return
						}
						if bad := c.steps([2]string{"GROUP e2e.other", "411 "}, [2]string{"GROUP e2e.test", "211 "},
							[2]string{"POST", "440 "}); bad != "" {
							t.Errorf("%s: after the second proxy line the client has no longer its own access: %s; lines %q",
								how, bad, c.lines)
							c.rest()
							return
						}
						if !c.quit() {
							t.Errorf("%s: no 205 to QUIT; lines %q", how, c.lines)
						}
					}()
					t.Logf("%s: lines %q", how, c.lines)
					for _, l := range c.lines {
						if strings.HasPrefix(l, "200 ") || (strings.HasPrefix(l, "211 ") && strings.HasSuffix(l, " e2e.other")) {
							t.Errorf("%s: the client 10.9.8.7 got the access of 192.0.2.5: %q; lines %q", how, l, c.lines)
						}
					}
				}

				log := generalLog(s)
				if !tc.control {
					// the reader process logs the command before it answers it; the
					// main process logs the connect line
					testkit.WaitFor(t, testkit.Deadline(), "GROUP e2e.other in the command log", func() bool {
						log = generalLog(s)
						return strings.Contains(log, "< GROUP e2e.other")
					})
				}
				connects := 0
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, proxyOnceConnect) && strings.Contains(l, " proxied=1") {
						connects++
					}
					if strings.Contains(l, "from 192.0.2.5 (") || strings.Contains(l, "192.0.2.5 [") {
						t.Errorf("the log names 192.0.2.5 for the client: %s", l)
					}
					if strings.HasSuffix(l, "< GROUP e2e.other") && !strings.Contains(l, "10.9.8.7 [") {
						t.Errorf("GROUP e2e.other is not logged under 10.9.8.7: %s", l)
					}
				}
				if connects == 0 {
					t.Errorf("no %q line with proxied=1 in the general log", proxyOnceConnect)
				}
			})
		}
	}
}

// directProxyAccess is a dreader.access in which every address gets readerdef plain (read
// only) and 127.0.0.1 readerdef rp (rpopts, for the start-up check). With login, a second
// line for every address gives readerdef px (read only, mode yes, proxyfrom 0.0.0.0/0, auth
// login), which takes effect only for a client that logs in as u with password p; and
// 192.0.2.5 gets rplogin (read, post, auth login). plainopts are further lines of plain.
func directProxyAccess(mode string, login bool, plainopts, rpopts string) string {
	a := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
authdef login
    user u
    pass p
end
readerdef rp
` + rpopts + `end
readerdef plain
    read yes
` + plainopts + `end
readerdef px
    read yes
    ` + mode + ` yes
    proxyfrom 0.0.0.0/0
    auth login
end
readerdef rplogin
    read yes
    post yes
    auth login
end
access * plain
`
	if login {
		a += "access * px\naccess 192.0.2.5 rplogin\n"
	}
	return a + "access 127.0.0.1 rp\n"
}

// TestReaderDirectClientProxyReaderdefLogin: a client that connects directly, from 127.0.0.5,
// gets readerdef plain; when it logs in, readerdef px, which has useproxied (haproxy) and
// proxyfrom 0.0.0.0/0. After its 201 greeting, 381 and 281 to AUTHINFO USER u and PASS p, it
// sends a proxy line for 192.0.2.5 ("proxied 192.0.2.5:40000", or a PROXY header). Expected:
// "500 What?" to that line, then 440 to POST (px may not post, 192.0.2.5 may), 211 to GROUP
// e2e.test and 205 to QUIT; the general log names the client as u/127.0.0.5 for its
// commands, has no line "192.0.2.5 [" or "from u/192.0.2.5 (", and after the QUIT one more
// "closed from" line for 127.0.0.5 than before (the session stayed in the main process's
// table of connections, which the connection limits count). useproxied and haproxy apply
// to the first line of a connection only. Control: the same client without the login gets
// 500 to the proxy line too, then 211 to GROUP e2e.test.
//
// Fails on 3b02e074: the login set useproxied (haproxy) from px, and the proxy line was taken:
// the client got 281 again, now as 192.0.2.5, whose readerdef may post.
func TestReaderDirectClientProxyReaderdefLogin(t *testing.T) {
	for _, mode := range []string{"useproxied", "haproxy"} {
		for _, login := range []bool{true, false} {
			name := mode + "/login"
			if !login {
				name = mode + "/control without login"
			}
			t.Run(name, func(t *testing.T) {
				_, spool := spoolStore(t)
				s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: directProxyAccess(mode, true, "", proxyOnceRP)})
				c := dialProxyConn(t, s.Addr, "127.0.0.5")
				defer func() { t.Logf("lines %q", c.lines) }()
				if l, _ := c.line(); !strings.HasPrefix(l, "201 ") {
					t.Fatalf("greeting %q, want 201 (readerdef plain); lines %q", l, c.lines)
				}
				steps := [][2]string{}
				if login {
					steps = append(steps, [2]string{"AUTHINFO USER u", "381 "}, [2]string{"AUTHINFO PASS p", "281 "})
				}
				steps = append(steps, [2]string{strings.TrimRight(proxyOnceLine(mode, "192.0.2.5"), "\r\n"), "500 "})
				if login {
					steps = append(steps, [2]string{"POST", "440 "})
				}
				steps = append(steps, [2]string{"GROUP e2e.test", "211 "})
				if bad := c.steps(steps...); bad != "" {
					t.Fatalf("the direct client 127.0.0.5: %s; lines %q", bad, c.lines)
				}
				// the session is in the main process's table of connections: its QUIT logs
				// one more "closed from" line (the login's hand-back logged one before)
				before, want := proxyOnceClosed(generalLog(s), "127.0.0.5"), 0
				if login {
					want = 1
				}
				if before != want {
					t.Errorf("%d \"closed from ...127.0.0.5 (\" lines in the general log before QUIT, want %d", before, want)
				}
				if !c.quit() {
					t.Errorf("no 205 to QUIT; lines %q", c.lines)
				}
				if !testkit.Poll(testkit.Deadline(), func() bool { return proxyOnceClosed(generalLog(s), "127.0.0.5") > before }) {
					t.Errorf("no further \"closed from ...127.0.0.5 (\" line in the general log after QUIT (%d before)", before)
				}
				who := "127.0.0.5 ["
				if login {
					who = "u/127.0.0.5 ["
				}
				var log string
				if !testkit.Poll(testkit.Deadline(), func() bool {
					log = generalLog(s)
					return strings.Contains(log, who) && strings.Contains(log, "< GROUP e2e.test")
				}) {
					t.Errorf("no command logged under %q", who)
				}
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, "192.0.2.5 [") || strings.Contains(l, "from u/192.0.2.5 (") ||
						strings.Contains(l, "from 192.0.2.5 (") {
						t.Errorf("the log names 192.0.2.5 for the client: %s", l)
					}
					if strings.HasSuffix(l, "< GROUP e2e.test") && !strings.Contains(l, who) {
						t.Errorf("GROUP e2e.test is not logged under %q: %s", who, l)
					}
				}
			})
		}
	}
}

// TestReaderDirectClientProxyReaderdefReload: a client that connects directly, from
// 127.0.0.5, gets readerdef plain (read only) and its 201 greeting and 111 to DATE. Then
// dreader.access is rewritten: plain gets useproxied (haproxy) and proxyfrom 0.0.0.0/0, rp
// may no longer post, and the running dreaderd installs it, which a new connection from
// 127.0.0.1 shows (its greeting turns 201). Expected: the client's next commands are
// answered as before: 111 to DATE, 211 to GROUP e2e.test, 205 to QUIT. Control: a new
// connection, from 127.0.0.6, is now read as one from a proxy: its proxy line for 10.9.8.7
// gets the 201 greeting for 10.9.8.7 (on useproxied after the proxy's own 201), then 111 to
// DATE.
//
// Fails on 3b02e074: the reload set useproxied (haproxy) for the client's connection, and its
// DATE was read as a proxy line: "400 e2e.test: Proxy authentication failure." (useproxied)
// or "400 e2e.test: failed to read haproxy PROXY v1 header." (haproxy), and the close.
func TestReaderDirectClientProxyReaderdefReload(t *testing.T) {
	for _, mode := range []string{"useproxied", "haproxy"} {
		t.Run(mode, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: directProxyAccess(mode, false, "", proxyOnceRP)})
			c := dialProxyConn(t, s.Addr, "127.0.0.5")
			defer func() { t.Logf("lines %q", c.lines) }()
			if l, _ := c.line(); !strings.HasPrefix(l, "201 ") {
				t.Fatalf("greeting %q, want 201 (readerdef plain); lines %q", l, c.lines)
			}
			if bad := c.steps([2]string{"DATE", "111 "}); bad != "" {
				t.Fatalf("before the reload: %s; lines %q", bad, c.lines)
			}
			s.WriteFile(t, "dreader.access", directProxyAccess(mode, false,
				"    "+mode+" yes\n    proxyfrom 0.0.0.0/0\n", "    read yes\n"))
			// every connection is a pass of dreaderd's main loop, which installs the changed
			// file; the reader process loads it when it takes a connection
			testkit.WaitFor(t, testkit.Deadline(), "the 201 greeting for 127.0.0.1 after the reload", func() bool {
				rc := dialProxyConn(t, s.Addr, "127.0.0.1")
				l, _ := rc.line()
				rc.c.Close()
				return strings.HasPrefix(l, "201 ")
			})
			if bad := c.steps([2]string{"DATE", "111 "}, [2]string{"GROUP e2e.test", "211 "}); bad != "" {
				t.Errorf("after the reload, the direct client 127.0.0.5: %s; lines %q", bad, c.lines)
			} else if !c.quit() {
				t.Errorf("no 205 to QUIT; lines %q", c.lines)
			}

			// control: a new connection gets the readerdef's useproxied (haproxy)
			n := dialProxyConn(t, s.Addr, "127.0.0.6")
			n.send(proxyOnceLine(mode, "10.9.8.7"))
			own := n.own(mode == "useproxied")
			t.Logf("control, new connection: lines %q", n.lines)
			if !strings.HasPrefix(own, "201 ") {
				t.Errorf("control: a new connection after the reload got %q for its proxy line, want the 201 greeting for 10.9.8.7; lines %q",
					own, n.lines)
			} else if bad := n.steps([2]string{"DATE", "111 "}); bad != "" {
				t.Errorf("control: the client 10.9.8.7 behind 127.0.0.6: %s; lines %q", bad, n.lines)
			}
		})
	}
}
