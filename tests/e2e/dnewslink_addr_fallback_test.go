package e2e

// D-341: dnewslink tries every address of its peer, IPv6 and IPv4, with a bounded connect(),
// looks the peer up again on every connect, and with a bindaddress (-B) skips an address of a
// family the bindaddress has no address of.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// gaiShimSource is an LD_PRELOAD getaddrinfo(): the name in SHIM_GAI_NAME resolves to the
// numeric addresses in SHIM_GAI_ADDRS (comma-separated, in that order), with the caller's
// service and socket type; every such lookup appends a line to SHIM_GAI_LOG. With
// SHIM_GAI_FAIL_AFTER=N every lookup of the name after the first N fails with EAI_AGAIN (the
// resolver is down). Other names go
// to the system's resolver, so no hosts file or DNS server is needed. The shim allocates the
// list itself and its freeaddrinfo() gives it back (the C libraries free their own lists in
// different ways: musl allocates one block per lookup). dnewslink is single-threaded, so the
// list of handed-out lists needs no lock. On illumos the programs call __xnet_getaddrinfo()
// (see the shim), so the shim replaces that one too.
const gaiShimSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <netdb.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <sys/socket.h>
#include <unistd.h>

typedef int (*gai_fn)(const char *, const char *, const struct addrinfo *, struct addrinfo **);
typedef void (*fai_fn)(struct addrinfo *);

struct node {
    struct addrinfo ai;
    struct sockaddr_storage ss;
};

/* The lists this shim handed out and that are not freed yet. */
#define MAXLISTS 256
static struct addrinfo *lists[MAXLISTS];

static int
ours(struct addrinfo *ai, int forget)
{
    int i;

    for (i = 0; ai != NULL && i < MAXLISTS; ++i) {
	if (lists[i] == ai) {
	    if (forget)
		lists[i] = NULL;
	    return 1;
	}
    }
    return 0;
}

static void
remember(struct addrinfo *ai)
{
    int i;

    for (i = 0; i < MAXLISTS; ++i) {
	if (lists[i] == NULL) {
	    lists[i] = ai;
	    return;
	}
    }
    abort();
}

/* The lookup behind both entry points below; real is the C library's own entry point. */
static int
lookup(gai_fn real, const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **res)
{
    static fai_fn realfree;
    const char *name = getenv("SHIM_GAI_NAME");
    const char *addrs = getenv("SHIM_GAI_ADDRS");
    const char *log = getenv("SHIM_GAI_LOG");
    char buf[1024], *p, *save = NULL;
    struct addrinfo h, *head = NULL, **tail = &head;
    int err;

    if (realfree == NULL)
	realfree = (fai_fn)dlsym(RTLD_NEXT, "freeaddrinfo");
    if (node == NULL || name == NULL || addrs == NULL || strcmp(node, name) != 0)
	return real(node, service, hints, res);
    if (log != NULL) {
	int fd = open(log, O_WRONLY|O_CREAT|O_APPEND, 0644);
	if (fd >= 0) {
	    char line[256];
	    int n = snprintf(line, sizeof(line), "lookup %s %s\n", node, service ? service : "-");
	    (void)write(fd, line, n);
	    close(fd);
	}
    }
    {
	static int lookups;
	const char *after = getenv("SHIM_GAI_FAIL_AFTER");

	if (after != NULL && ++lookups > atoi(after))
	    return EAI_AGAIN;
    }
    if (hints != NULL)
	h = *hints;
    else
	memset(&h, 0, sizeof(h));
    h.ai_flags |= AI_NUMERICHOST;
#ifdef AI_ADDRCONFIG	/* glibc refuses a numeric ::1 with it on a machine without another IPv6 address */
    h.ai_flags &= ~AI_ADDRCONFIG;
#endif
    snprintf(buf, sizeof(buf), "%s", addrs);
    for (p = strtok_r(buf, ",", &save); p != NULL; p = strtok_r(NULL, ",", &save)) {
	struct addrinfo *r = NULL, *a;
	if ((err = real(p, service, &h, &r)) != 0) {
	    remember(head);
	    freeaddrinfo(head);
	    return err;
	}
	for (a = r; a != NULL; a = a->ai_next) {
	    struct node *n = calloc(1, sizeof(*n));
	    if (n == NULL || a->ai_addrlen > sizeof(n->ss))
		abort();
	    n->ai = *a;
	    n->ai.ai_canonname = NULL;
	    n->ai.ai_next = NULL;
	    memcpy(&n->ss, a->ai_addr, a->ai_addrlen);
	    n->ai.ai_addr = (struct sockaddr *)&n->ss;
	    *tail = &n->ai;
	    tail = &n->ai.ai_next;
	}
	realfree(r);
    }
    if (head == NULL)
	return EAI_NONAME;
    remember(head);
    *res = head;
    return 0;
}

int
getaddrinfo(const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **res)
{
    static gai_fn real;

    if (real == NULL)
	real = (gai_fn)dlsym(RTLD_NEXT, "getaddrinfo");
    return lookup(real, node, service, hints, res);
}

#if defined(__sun)
/*
 * illumos: the Makefile builds with _XOPEN_SOURCE=600, and with it (_XPG6) <netdb.h> renames
 * getaddrinfo() to __xnet_getaddrinfo(), so that is the symbol the Diablo programs call; it
 * goes straight to libsocket's own lookup, past the getaddrinfo() above.
 */
int __xnet_getaddrinfo(const char *, const char *, const struct addrinfo *, struct addrinfo **);

int
__xnet_getaddrinfo(const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **res)
{
    static gai_fn real;

    if (real == NULL)
	real = (gai_fn)dlsym(RTLD_NEXT, "__xnet_getaddrinfo");
    return lookup(real, node, service, hints, res);
}
#endif

void
freeaddrinfo(struct addrinfo *ai)
{
    static fai_fn realfree;

    if (realfree == NULL)
	realfree = (fai_fn)dlsym(RTLD_NEXT, "freeaddrinfo");
    if (!ours(ai, 1)) {
	if (ai != NULL)
	    realfree(ai);
	return;
    }
    while (ai != NULL) {
	struct addrinfo *next = ai->ai_next;
	free(ai);
	ai = next;
    }
}
`

// dualName is the peer name the getaddrinfo shim resolves in these tests.
const dualName = "dual.e2e.test"

// gaiShimEnv builds the getaddrinfo shim and returns the environment that makes dualName
// resolve to addrs (in that order) in the programs of s, and the file the shim logs each
// lookup of dualName to.
func gaiShimEnv(t *testing.T, addrs ...string) ([]string, string) {
	t.Helper()
	return gaiShimEnvSource(t, "gaishim", gaiShimSource, addrs...)
}

// gaiShimEnvSource is gaiShimEnv with the shim built from src (gaiShimSource and more).
func gaiShimEnvSource(t *testing.T, name, src string, addrs ...string) ([]string, string) {
	t.Helper()
	so := preloadShim(t, name, src)
	log := filepath.Join(t.TempDir(), "lookups")
	return []string{lockFaultEnv(so), "SHIM_GAI_NAME=" + dualName,
		"SHIM_GAI_ADDRS=" + strings.Join(addrs, ","), "SHIM_GAI_LOG=" + log}, log
}

// refusingPeer is a streaming peer that refuses (438) every CHECK, so an offered entry leaves
// the queue; it records the Message-IDs it was offered.
func refusingPeer(t *testing.T, addr string) (*fakeserver.Server, func() []string) {
	t.Helper()
	o, offered := refusingPeerOptions(addr)
	return fakeserver.New(t, o), offered
}

// refusingPeerOptions returns the options of a refusingPeer on addr, for a caller that starts
// it itself, and the function that returns the Message-IDs it was offered.
func refusingPeerOptions(addr string) (fakeserver.Options, func() []string) {
	var (
		mu  sync.Mutex
		ids []string
	)
	o := fakeserver.Options{Addr: addr, Greeting: "200 fake",
		Handler: fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
			f := strings.Fields(line)
			if len(f) == 0 {
				return nil, false
			}
			switch strings.ToLower(f[0]) {
			case "mode":
				return []string{"203 stream ok"}, false
			case "quit":
				return []string{"205 bye"}, true
			case "check":
				if len(f) < 2 {
					return nil, false
				}
				mu.Lock()
				ids = append(ids, f[1])
				mu.Unlock()
				return []string{"438 " + f[1]}, false
			}
			return nil, false
		})}
	return o, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ids...)
	}
}

// addrQueue writes one queue entry, <id>, to dqueue/out.S00000 of s (spool file from dnlSpool).
func addrQueue(t *testing.T, s *Site, id string) {
	t.Helper()
	dnlSpool(t, s)
	if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", "out.S00000"),
		[]byte("D.00000001/B.0001 "+id+" 0,99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// startDnewslink starts dnewslink with args in s and returns its output (it logs to stderr
// with -d) and a channel closed when it has exited. The cleanup kills it.
func startDnewslink(t *testing.T, s *Site, env []string, args ...string) (*exec.Cmd, *outBuffer, chan struct{}) {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.Bin, "dnewslink"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), env...)
	out := &outBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd, out, done
}

// silentListener6 makes [::1]:port drop every new SYN: a socket listening there with a
// backlog of 0 whose accept queue a first connection has filled, and which never accepts.
// Linux drops a SYN to a listener whose accept queue is full, so connect() to it gets no
// answer, like a path that drops IPv6. It checks that a second connection does time out,
// and skips the test where it does not (no IPv6 loopback, or a kernel that answers anyway).
func silentListener6(t *testing.T, port int) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Skipf("no IPv6 socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	sa := &syscall.SockaddrInet6{Port: port, Addr: [16]byte{15: 1}}
	if err := syscall.Bind(fd, sa); err != nil {
		t.Skipf("cannot bind [::1]:%d: %v", port, err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("::1", strconv.Itoa(port))
	first, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Skipf("cannot fill the accept queue of %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = first.Close() })
	if c, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond); err == nil {
		c.Close()
		t.Skipf("%s still answers with its accept queue full: no silent address here", addr)
	}
}

// TestDnewslinkAddrFallbackSilentIPv6: the peer's name resolves to ::1, where nothing
// answers (the SYN is dropped, as on a path that drops IPv6), and then to 127.0.0.1, where
// the peer listens. Input: one queued entry, dnewslink -t 5 (so one connect() may take 5 s).
// Expected: the IPv6 connect() gives up after 5 s with "no answer within 5 s", dnewslink goes
// on to 127.0.0.1 ("connected after 1 failed address") and offers the entry there, all well
// within 30 s. Fails on main: connect() blocks for the kernel's SYN timeout (Linux: about
// 127 s with tcp_syn_retries 6) before the next address is tried.
func TestDnewslinkAddrFallbackSilentIPv6(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the silent address is a full listen queue: Linux drops the SYN, the BSD and illumos SYN caches answer it")
	}
	srv, offered := refusingPeer(t, "127.0.0.1:0")
	silentListener6(t, srv.Port())
	env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
	s := NewSite(t, SiteOptions{NoStart: true})
	id := "<fallback6@e2e.test>"
	addrQueue(t, s, id)

	start := time.Now()
	_, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
		"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "5")
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("dnewslink still running after 30 s: connect() to [::1] is not bounded (offered: %q)\n%s",
			offered(), out.String())
	}
	took := time.Since(start)
	log := out.String()
	t.Logf("dnewslink took %v\n%s", took.Round(time.Millisecond), log)
	if got := offered(); len(got) != 1 || got[0] != id {
		t.Fatalf("the IPv4 peer was offered %q, want [%s]", got, id)
	}
	v6 := fmt.Sprintf("[::1]:%d", srv.Port())
	if !strings.Contains(log, v6+" ") || !strings.Contains(log, "connect: no answer within 5 s") {
		t.Errorf("no log line for the silent address %s (\"no answer within 5 s\")", v6)
	}
	if !strings.Contains(log, fmt.Sprintf("127.0.0.1:%d ", srv.Port())) || !strings.Contains(log, "connected after 1 failed address") {
		t.Errorf("no log line for the connect to 127.0.0.1 after the failed address")
	}
	if took < 4*time.Second {
		t.Errorf("dnewslink finished after %v: the silent address did not cost the connect wait (scenario?)", took)
	}
}

// TestDnewslinkReconnectAfterAllAddressesFailed: a realtime dnewslink (-r) whose peer is
// down when it starts (connection refused), and comes up a moment later. Input: -w 2, one
// queued entry. Expected: after the failed pass dnewslink looks the peer up again, tries
// again 2 s later and offers the entry. Fails on main: getHostAddr() kept its place in the
// cached address list, and after the one address had failed it had no address left:
// connectTo() slept (-w) once, then dnewslink gave up and exited.
func TestDnewslinkReconnectAfterAllAddressesFailed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close() // nothing listens there now: connection refused
	s := NewSite(t, SiteOptions{NoStart: true})
	id := "<reconnect@e2e.test>"
	addrQueue(t, s, id)

	cmd, out, done := startDnewslink(t, s, nil, "-d", "-r1", "-S", "0", "-b", "out.S%05d",
		"-h", "127.0.0.1", "-P", strconv.Itoa(port), "-t", "5", "-w", "2")
	testkit.WaitFor(t, 10*time.Second, "the first connect to be refused", func() bool {
		return strings.Contains(out.String(), "Connection refused")
	})
	srv, offered := refusingPeer(t, fmt.Sprintf("127.0.0.1:%d", port))
	up := time.Now()
	deadline := time.After(15 * time.Second)
	for len(offered()) == 0 {
		select {
		case <-done:
			t.Fatalf("dnewslink exited without connecting to the peer that came up (%d connections)\n%s",
				srv.Accepted(), out.String())
		case <-deadline:
			t.Fatalf("no offer within 15 s after the peer came up (%d connections)\n%s",
				srv.Accepted(), out.String())
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Logf("offered %v after the peer came up", time.Since(up).Round(time.Millisecond))
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("dnewslink still running 10 s after SIGTERM\n%s", out.String())
	}
	log := out.String()
	t.Logf("%s", log)
	if got := offered(); len(got) != 1 || got[0] != id {
		t.Errorf("the peer was offered %q, want [%s]", got, id)
	}
	if !strings.Contains(log, "all 1 address of 127.0.0.1 failed, trying again") {
		t.Errorf("no log line for the failed pass")
	}
}

// lineWith is the first line of log that contains s, or "".
func lineWith(log, s string) string {
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, s) {
			return l
		}
	}
	return ""
}

// TestDnewslinkLookupFailsAfterConnect: a lookup that fails (the resolver is down) after a
// connection that worked falls back to that connection's addresses. Input: two batch files of
// one entry each (-N 2, a new connect for the second), and a name the shim resolves to
// 127.0.0.1 only once (SHIM_GAI_FAIL_AFTER=1: later lookups fail with EAI_AGAIN). "peer": the
// peer's name (-h) is that name; "bind": the peer is 127.0.0.1 and the bindaddress (-B) is
// that name. Expected: the second connect logs the failed lookup ("hostname lookup failure:
// <name>:<port>: ..., trying the address of the last connection", or "local bind address
// lookup failure: <name>: ..., using its addresses of the last connection") and both entries
// are offered. Fails on 96f53fe1: the second connect gave up after the failed lookup, and the
// second entry was not offered.
func TestDnewslinkLookupFailsAfterConnect(t *testing.T) {
	for _, tc := range []string{"peer", "bind"} {
		t.Run(tc, func(t *testing.T) {
			srv, offered := refusingPeer(t, "127.0.0.1:0")
			env, lookups := gaiShimEnv(t, "127.0.0.1")
			env = append(env, "SHIM_GAI_FAIL_AFTER=1")
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			ids := []string{"<lookup-" + tc + "-1@e2e.test>", "<lookup-" + tc + "-2@e2e.test>"}
			for i, id := range ids {
				s.WriteFile(t, fmt.Sprintf("dqueue/out.S%05d", i), "D.00000001/B.0001 "+id+" 0,99\n")
			}
			args := []string{"-d", "-N", "2", "-S", "0", "-b", "out.S%05d", "-P", strconv.Itoa(srv.Port()), "-t", "5"}
			want, tail := fmt.Sprintf("hostname lookup failure: %s:%d: ", dualName, srv.Port()),
				", trying the address of the last connection"
			if tc == "peer" {
				args = append(args, "-h", dualName)
			} else {
				args = append(args, "-h", "127.0.0.1", "-B", dualName)
				want, tail = "local bind address lookup failure: "+dualName+": ",
					", using its addresses of the last connection"
			}
			_, out, done := startDnewslink(t, s, env, args...)
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
			}
			log := out.String()
			b, _ := os.ReadFile(lookups)
			t.Logf("lookups:\n%s%s", b, log)
			if got := offered(); len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
				t.Errorf("the peer was offered %q, want %q", got, ids)
			}
			if n := strings.Count(string(b), "lookup "+dualName+" "); n != 2 {
				t.Errorf("%d lookups of %s, want 2 (the second one fails)", n, dualName)
			}
			if l := lineWith(log, want); l == "" || !strings.HasSuffix(strings.TrimRight(l, "\r"), tail) {
				t.Errorf("log line %q, want one with %q ... %q", l, want, tail)
			}
		})
	}
}

// TestDnewslinkPassesStopAfterGreetingWaits: a realtime dnewslink starts no further pass over
// the addresses once the greetings it waited for in vain add up to -t, so a peer that accepts
// connections and never greets costs one pass, not five. Input: -r, -t 2, -w 1, one queued
// entry. "one": the peer is 127.0.0.1, where a server accepts and sends no greeting; "two":
// the peer's name resolves to ::1, where such a server listens, and then to 127.0.0.1, where a
// socket is bound but does not listen: connection refused, or no answer (always on NetBSD, and
// on FreeBSD when it is over its limit of resets per second; D-464). Expected: one connection
// to the silent server, the rest of the pass still tried ("two": one failed connect to
// 127.0.0.1), "no more passes: the greeting waits took 2.", and dnewslink exits well within 10
// s. Fails on 96f53fe1: five passes, five connections to the silent server (about 14 s; "two" about 24 s where 127.0.0.1 gives no answer).
func TestDnewslinkPassesStopAfterGreetingWaits(t *testing.T) {
	for _, tc := range []string{"one", "two"} {
		t.Run(tc, func(t *testing.T) {
			var (
				env    []string
				host   string
				silent *fakeserver.Server
			)
			if tc == "one" {
				silent = fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", NoGreeting: true})
				host = "127.0.0.1"
			} else {
				l, err := net.Listen("tcp6", "[::1]:0")
				if err != nil {
					t.Skipf("no IPv6 loopback listener: %v", err)
				}
				port := l.Addr().(*net.TCPAddr).Port
				l.Close()
				silent = fakeserver.New(t, fakeserver.Options{Addr: net.JoinHostPort("::1", strconv.Itoa(port)), NoGreeting: true})
				// bound, not listening: no connection, and no other test gets the port
				fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
				if err != nil {
					t.Fatal(err)
				}
				syscall.CloseOnExec(fd)
				defer syscall.Close(fd)
				if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
					t.Skipf("127.0.0.1:%d is in use: %v", port, err)
				}
				env, _ = gaiShimEnv(t, "::1", "127.0.0.1")
				host = dualName
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			addrQueue(t, s, "<passes-"+tc+"@e2e.test>")

			start := time.Now()
			_, out, done := startDnewslink(t, s, env, "-d", "-r1", "-S", "0", "-b", "out.S%05d",
				"-h", host, "-P", strconv.Itoa(silent.Port()), "-t", "2", "-w", "1")
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s (%d connections)\n%s", silent.Accepted(), out.String())
			}
			took := time.Since(start)
			log := out.String()
			t.Logf("dnewslink took %v, %d connection(s) to the silent server\n%s", took.Round(time.Millisecond), silent.Accepted(), log)
			if n := silent.Accepted(); n != 1 {
				t.Errorf("%d connections to the server that sends no greeting, want 1 (one pass)", n)
			}
			if !strings.Contains(log, "connect: no more passes: the greeting waits took 2.") {
				t.Errorf("no log line \"no more passes: the greeting waits took 2.\"")
			}
			if tc == "two" {
				n := 0
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, fmt.Sprintf("127.0.0.1:%d ", silent.Port())) &&
						(strings.Contains(l, " connect: Connection refused (") || strings.Contains(l, " connect: no answer within 2 s (")) {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%d log lines \"127.0.0.1:%d ... connect: Connection refused\" or \"no answer within 2 s\", want 1: the rest of the pass is still tried", n, silent.Port())
				}
			}
			if took > 10*time.Second {
				t.Errorf("dnewslink took %v, want well within 10 s", took)
			}
		})
	}
}

// realtimeSilentPasses runs a realtime dnewslink (-r1, -w 1, -t tArg) against server (the peer
// on 127.0.0.1) with env, waits for it to exit (30 s at most) and returns its log.
func realtimeSilentPasses(t *testing.T, server *fakeserver.Server, env []string, tArg string) string {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true})
	addrQueue(t, s, "<passes-t"+tArg+"@e2e.test>")
	start := time.Now()
	_, out, done := startDnewslink(t, s, env, "-d", "-r1", "-S", "0", "-b", "out.S%05d",
		"-h", "127.0.0.1", "-P", strconv.Itoa(server.Port()), "-t", tArg, "-w", "1")
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("dnewslink still running after 30 s (%d connections)\n%s", server.Accepted(), out.String())
	}
	t.Logf("dnewslink took %v, %d connection(s)\n%s", time.Since(start).Round(time.Millisecond), server.Accepted(), out.String())
	return out.String()
}

// closingLater is a peer on 127.0.0.1 that accepts, sends no greeting and closes each
// connection after d.
func closingLater(t *testing.T, d time.Duration) *fakeserver.Server {
	t.Helper()
	return fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", NoGreeting: true,
		Handler: func(*fakeserver.Conn) { time.Sleep(d) }})
}

// TestDnewslinkPassesStopLaterPass: the failed greeting waits add up over the passes. Input:
// -r, -t 6, -w 1; the peer accepts, sends no greeting and closes each connection after 2.1 s.
// Expected: passes 1 and 2 (4.2 s, 1.7 s below the limit of 5.9 s) go on ("trying again"),
// pass 3 reaches 6.3 s: three connections and "no more passes". Passes on 18705cd1 as well (it
// guards the sum over passes); fails on 96f53fe1 (five connections).
func TestDnewslinkPassesStopLaterPass(t *testing.T) {
	srv := closingLater(t, 2100*time.Millisecond)
	log := realtimeSilentPasses(t, srv, nil, "6")
	if n := srv.Accepted(); n != 3 {
		t.Errorf("%d connections, want 3 (the waits reach -t in pass 3)", n)
	}
	if n := strings.Count(log, "failed, trying again"); n != 2 {
		t.Errorf("%d \"trying again\" lines, want 2", n)
	}
	if l := lineWith(log, "connect: no more passes: the greeting waits took "); !strings.Contains(l, " s (-t 6)") {
		t.Errorf("log line %q, want \"no more passes: the greeting waits took N s (-t 6)\"", l)
	}
}

// TestDnewslinkPassesNoTimeout: with -t 0 (no timeout) the greeting waits set no limit. Input:
// -r, -t 0, -w 1; the peer accepts, sends no greeting and closes after 0.3 s. Expected: all five
// passes (five connections), each logged "no greeting (closed) (", no "no more passes". Passes
// on 18705cd1 as well (a guard); the log text fails on 96f53fe1 ("none within 0 s").
func TestDnewslinkPassesNoTimeout(t *testing.T) {
	srv := closingLater(t, 300*time.Millisecond)
	log := realtimeSilentPasses(t, srv, nil, "0")
	if n := srv.Accepted(); n != 5 {
		t.Errorf("%d connections, want 5 (no limit without -t)", n)
	}
	if n := strings.Count(log, fmt.Sprintf("127.0.0.1:%d out.S00000 connect: no greeting (closed) (", srv.Port())); n != 5 {
		t.Errorf("%d \"no greeting (closed)\" lines, want 5", n)
	}
	if strings.Contains(log, "no more passes") {
		t.Errorf("a pass limit with -t 0")
	}
}

// earlyPollShimSource is an LD_PRELOAD poll() that ends every wait of 1 s or more 50 ms early,
// as a kernel timer that fires a little early would. When such a wait is for something to read, it
// creates the file SHIM_POLL_MARK (so the test knows the shim was in effect).
const earlyPollShimSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <poll.h>
#include <stddef.h>
#include <stdlib.h>
#include <unistd.h>

typedef int (*poll_fn)(struct pollfd *, nfds_t, int);

int
poll(struct pollfd *fds, nfds_t n, int timeout)
{
    static poll_fn real;

    if (real == NULL)
	real = (poll_fn)dlsym(RTLD_NEXT, "poll");
    if (timeout >= 1000) {
	const char *mark = getenv("SHIM_POLL_MARK");

	timeout -= 50;
	if (mark != NULL && (fds->events & POLLIN)) {
	    int fd = open(mark, O_WRONLY|O_CREAT, 0644);

	    if (fd >= 0)
		close(fd);
	}
    }
    return real(fds, n, timeout);
}

/* glibc with _FORTIFY_SOURCE calls this for a pollfd array of known size */
int __poll_chk(struct pollfd *fds, nfds_t n, int timeout, size_t fdslen);

int
__poll_chk(struct pollfd *fds, nfds_t n, int timeout, size_t fdslen)
{
    (void)fdslen;
    return poll(fds, n, timeout);
}
`

// TestDnewslinkPassesStopEarlyTimer: the pass limit holds when the greeting's timer ends the
// wait a little early. Input: -r, -t 2, -w 1, a peer on 127.0.0.1 that accepts and never
// greets, and an LD_PRELOAD poll() that ends the 2 s wait 50 ms early (1.95 s). Expected: one
// connection, "no more passes", and the shim's marker file (it shortened a wait). The time in
// the log line is not checked (a busy host may run the wait past 2 s). Fails on 18705cd1: 1.95 s
// did not reach -t, a second pass (two connections).
func TestDnewslinkPassesStopEarlyTimer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the poll() shim is checked on Linux only")
	}
	so := preloadShim(t, "earlypoll", earlyPollShimSource)
	mark := filepath.Join(t.TempDir(), "shortened")
	silent := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", NoGreeting: true})
	log := realtimeSilentPasses(t, silent, []string{lockFaultEnv(so), "SHIM_POLL_MARK=" + mark}, "2")
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("the poll() shim shortened no wait (not in effect?): %v", err)
	}
	if n := silent.Accepted(); n != 1 {
		t.Errorf("%d connections to the server that sends no greeting, want 1 (one pass)", n)
	}
	if !strings.Contains(log, "connect: no more passes: the greeting waits took ") {
		t.Errorf("no log line \"no more passes: the greeting waits took ...\"")
	}
}

// TestDnewslinkSkippedInFailedPass: a pass in which every address failed counts the skipped
// ones apart. Input: -B 127.0.0.1, the peer's name resolves to ::1 (no local address of its
// family: skipped) and 127.0.0.1, where nothing listens (refused); batch run. Expected: "all 2
// addresses of <name> failed (1 skipped)". Passes on 18705cd1 as well (a guard); fails on
// 96f53fe1 (no "(1 skipped)").
func TestDnewslinkSkippedInFailedPass(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close() // nothing listens there now: connection refused
	env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
	s := NewSite(t, SiteOptions{NoStart: true})
	addrQueue(t, s, "<skipped-pass@e2e.test>")
	_, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
		"-h", dualName, "-P", strconv.Itoa(port), "-t", "5", "-w", "0", "-B", "127.0.0.1")
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
	}
	log := out.String()
	t.Logf("%s", log)
	if want := "connect: all 2 addresses of " + dualName + " failed (1 skipped)"; !strings.Contains(log, want) {
		t.Errorf("no log line %q", want)
	}
}

// TestDnewslinkRealtimeReconnectLookupFails: a realtime dnewslink whose connection is lost
// (Remote EOF) reconnects through a failed lookup. Input: -r, the peer's name resolved by the
// shim once (later lookups fail, SHIM_GAI_FAIL_AFTER=1), two queued entries; the peer refuses
// the first (438) and closes the connection at the CHECK of the second. Expected: "Remote EOF,
// attempting to reconnect", the failed lookup logged with ", trying the address of the last
// connection", and the second entry offered on a second connection. Passes on 18705cd1 as
// well (a guard of the realtime path); fails on 96f53fe1 (the reconnect gave up).
func TestDnewslinkRealtimeReconnectLookupFails(t *testing.T) {
	const (
		first  = "<rt-lookup-1@e2e.test>"
		second = "<rt-lookup-2@e2e.test>"
	)
	var (
		mu      sync.Mutex
		offered []string // CHECKs of second on later connections
	)
	srv := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", Greeting: "200 fake",
		Handler: fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
			f := strings.Fields(line)
			if len(f) == 0 {
				return nil, false
			}
			switch strings.ToLower(f[0]) {
			case "mode":
				return []string{"203 stream ok"}, false
			case "quit":
				return []string{"205 bye"}, true
			case "check":
				if len(f) < 2 {
					return nil, false
				}
				if f[1] == second && c.ID() == 1 {
					return nil, true // go away with the entry pending
				}
				if f[1] == second {
					mu.Lock()
					offered = append(offered, f[1])
					mu.Unlock()
				}
				return []string{"438 " + f[1]}, false
			}
			return nil, false
		})})
	env, lookups := gaiShimEnv(t, "127.0.0.1")
	env = append(env, "SHIM_GAI_FAIL_AFTER=1")
	s := NewSite(t, SiteOptions{NoStart: true})
	dnlSpool(t, s)
	s.WriteFile(t, "dqueue/out.S00000", "D.00000001/B.0001 "+first+" 0,99\nD.00000001/B.0001 "+second+" 100,99\n")

	cmd, out, done := startDnewslink(t, s, env, "-d", "-r1", "-S", "0", "-b", "out.S%05d",
		"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "5", "-w", "1")
	testkit.WaitFor(t, 20*time.Second, "the second entry offered on a new connection (or dnewslink gone)", func() bool {
		select {
		case <-done:
			return true
		default:
		}
		mu.Lock()
		defer mu.Unlock()
		return len(offered) > 0
	})
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("dnewslink still running 10 s after SIGTERM\n%s", out.String())
	}
	log := out.String()
	b, _ := os.ReadFile(lookups)
	t.Logf("%d connections; lookups:\n%s%s", srv.Accepted(), b, log)
	mu.Lock()
	defer mu.Unlock()
	if len(offered) == 0 || srv.Accepted() < 2 {
		t.Errorf("second entry offered %q over %d connections, want it on a second connection", offered, srv.Accepted())
	}
	if !strings.Contains(log, "Remote EOF, attempting to reconnect") {
		t.Errorf("no \"Remote EOF, attempting to reconnect\" (scenario?)")
	}
	want := fmt.Sprintf("hostname lookup failure: %s:%d: ", dualName, srv.Port())
	if l := lineWith(log, want); l == "" || !strings.HasSuffix(strings.TrimRight(l, "\r"), ", trying the address of the last connection") {
		t.Errorf("log line %q, want one with %q ... \", trying the address of the last connection\"", l, want)
	}
}

// TestDnewslinkBindAddressPerFamily: with a bindaddress that has only an IPv4 address
// (-B 127.0.0.1), an IPv6 address of the peer cannot be connected from it. Input: the peer's
// name resolves to IPv6 addresses (::1) and then 127.0.0.1, where it listens. Expected: each
// IPv6 address is skipped with "[::1]:<port> ... connect: no local bind address of family
// inet6 (bindaddress 127.0.0.1), skipped", without a socket or a connect() for it, and the entry is
// offered over 127.0.0.1 in the same run. On main the bind failure ended the attempt for
// that address with "local bind address failed" and an errno of some earlier call, and it
// used up one of the five attempts of connectTo(): "one" passes there except for the log
// line; with five IPv6 addresses first ("five") the IPv4 one is never tried and nothing is
// offered. A skipped address is not a failed one: no "connected after N failed addresses"
// (fails on 96f53fe1, which counted the skipped addresses there).
func TestDnewslinkBindAddressPerFamily(t *testing.T) {
	for _, tc := range []struct {
		name string
		v6   int
	}{{"one", 1}, {"five", 5}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, offered := refusingPeer(t, "127.0.0.1:0")
			var addrs []string
			for i := 0; i < tc.v6; i++ {
				addrs = append(addrs, "::1")
			}
			env, _ := gaiShimEnv(t, append(addrs, "127.0.0.1")...)
			s := NewSite(t, SiteOptions{NoStart: true})
			id := "<bind4-" + tc.name + "@e2e.test>"
			addrQueue(t, s, id)

			_, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
				"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "5", "-B", "127.0.0.1")
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
			}
			log := out.String()
			t.Logf("%s", log)
			if got := offered(); len(got) != 1 || got[0] != id {
				t.Errorf("the IPv4 peer was offered %q, want [%s]", got, id)
			}
			skip := fmt.Sprintf("[::1]:%d out.S00000 connect: no local bind address of family inet6 (bindaddress 127.0.0.1), skipped", srv.Port())
			if n := strings.Count(log, skip); n != tc.v6 {
				t.Errorf("%d log lines %q, want %d", n, skip, tc.v6)
			}
			if strings.Contains(log, "local bind address failed") {
				t.Errorf("a skipped address is logged as a failed bind")
			}
			if l := lineWith(log, "connected after"); l != "" {
				t.Errorf("a skipped address is counted as failed: %q", l)
			}
		})
	}
}

// TestDnewslinkGreetingRefusedFallback: the peer's name resolves to ::1 and then 127.0.0.1.
// On ::1 a server accepts the connection but does not let us in: it greets with "502 Access
// denied" (a peer that lists only our IPv4 address), with "400 ...", closes the connection
// at once, or sends nothing. On 127.0.0.1 the peer greets with 200. Input: one queued entry,
// -t 3. Expected: the ::1 address fails ("refused by the greeting: 502 Access denied", or "no
// greeting" after the close or after the 3 s of -t) and the entry is offered over 127.0.0.1
// in the same run ("connected after 1 failed address"). Fails on main and on the first D-341
// fix: a greeting other than 200/201 ended the attempt, and nothing was offered.
func TestDnewslinkGreetingRefusedFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts fakeserver.Options
		want string
	}{
		{"502", fakeserver.Options{Greeting: "502 Access denied"}, "connect: refused by the greeting: 502 Access denied ("},
		{"400", fakeserver.Options{Greeting: "400 Too many connections, try later"}, "connect: refused by the greeting: 400 Too many connections, try later ("},
		{"closed", fakeserver.Options{NoGreeting: true, Handler: func(*fakeserver.Conn) {}}, "connect: no greeting (closed, or none within 3 s) ("},
		{"silent", fakeserver.Options{NoGreeting: true}, "connect: no greeting (closed, or none within 3 s) ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, offered := refusingPeer(t, "127.0.0.1:0")
			v6 := net.JoinHostPort("::1", strconv.Itoa(srv.Port()))
			if l, err := net.Listen("tcp6", v6); err != nil {
				t.Skipf("no IPv6 loopback listener on %s: %v", v6, err)
			} else {
				l.Close()
			}
			tc.opts.Addr = v6
			refuser := fakeserver.New(t, tc.opts)
			env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
			s := NewSite(t, SiteOptions{NoStart: true})
			id := "<greet-" + tc.name + "@e2e.test>"
			addrQueue(t, s, id)

			start := time.Now()
			_, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
				"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "3")
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
			}
			took := time.Since(start)
			log := out.String()
			t.Logf("dnewslink took %v, %d connection(s) to [::1]\n%s", took.Round(time.Millisecond), refuser.Accepted(), log)
			if refuser.Accepted() != 1 {
				t.Errorf("%d connections to the refusing [::1] server, want 1", refuser.Accepted())
			}
			if got := offered(); len(got) != 1 || got[0] != id {
				t.Errorf("the IPv4 peer was offered %q, want [%s]", got, id)
			}
			if !strings.Contains(log, "[::1]:"+strconv.Itoa(srv.Port())+" out.S00000 "+tc.want) {
				t.Errorf("no log line %q for [::1]", tc.want)
			}
			if !strings.Contains(log, fmt.Sprintf("127.0.0.1:%d out.S00000 connect: connected after 1 failed address", srv.Port())) {
				t.Errorf("no log line for the connect to 127.0.0.1 after the failed address")
			}
			if tc.name == "silent" && took < 2500*time.Millisecond {
				t.Errorf("finished after %v: the silent greeting did not cost the -t wait (scenario?)", took)
			}
		})
	}
}

// fcntlShimSource, added to gaiShimSource, makes one fcntl(F_SETFL) on a stream socket fail
// with EACCES: with SHIM_FCNTL_FAIL=nonblock the first one that sets O_NONBLOCK, with
// SHIM_FCNTL_FAIL=restore the first one that does not (dnewslink's restoring of the
// blocking mode after the connect()). Other descriptors and commands go to the C library.
const fcntlShimSource = `
#include <errno.h>
#include <stdarg.h>

typedef int (*fcntl_fn)(int, int, ...);

static int
setflFault(int fd, int cmd, long arg)
{
    static int done;
    const char *mode = getenv("SHIM_FCNTL_FAIL");
    int type = 0;
    socklen_t len = sizeof(type);

    if (done || mode == NULL || cmd != F_SETFL)
	return 0;
    if (getsockopt(fd, SOL_SOCKET, SO_TYPE, (void *)&type, &len) < 0 || type != SOCK_STREAM)
	return 0;
    if (strcmp(mode, (arg & O_NONBLOCK) ? "nonblock" : "restore") != 0)
	return 0;
    done = 1;
    return 1;
}

static int
fcntlCall(const char *name, int fd, int cmd, void *arg)
{
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);

    if (setflFault(fd, cmd, (long)arg)) {
	errno = EACCES;
	return -1;
    }
    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    return real(fd, cmd, arg);
}

int
fcntl(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    /* F_GETFD and F_GETFL have no third argument, F_SETFD and F_SETFL an int */
    if (cmd == F_GETFD || cmd == F_GETFL)
	arg = NULL;
    else if (cmd == F_SETFD || cmd == F_SETFL)
	arg = (void *)(long)va_arg(va, int);
    else
	arg = va_arg(va, void *);
    va_end(va);
    return fcntlCall("fcntl", fd, cmd, arg);
}

int
fcntl64(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    /* F_GETFD and F_GETFL have no third argument, F_SETFD and F_SETFL an int */
    if (cmd == F_GETFD || cmd == F_GETFL)
	arg = NULL;
    else if (cmd == F_SETFD || cmd == F_SETFL)
	arg = (void *)(long)va_arg(va, int);
    else
	arg = va_arg(va, void *);
    va_end(va);
    return fcntlCall("fcntl64", fd, cmd, arg);
}
`

// TestDnewslinkSocketModeFailure: the peer's name resolves to ::1 and then 127.0.0.1, where
// the peer listens; an LD_PRELOAD shim makes one fcntl(F_SETFL) on the socket fail (EACCES).
// "nonblock": the one that makes the first socket non-blocking for the bounded connect(),
// while ::1 drops the SYN (full accept queue, Linux only). "restore": the one that makes it
// blocking again after the connect() to ::1, where a second peer listens. Input: one queued
// entry, -t 5. Expected: the ::1 address fails with "[::1]:<port> out.S00000 connect:
// Permission denied (" and the entry is offered over 127.0.0.1 ("connected after 1 failed
// address"); for "nonblock" without waiting (well within the 5 s of -t). Fails on 1266964b:
// "nonblock" did a connect() without a time limit (the kernel's SYN timeout, about 127 s),
// "restore" ignored the error and used the ::1 connection, its socket still non-blocking.
func TestDnewslinkSocketModeFailure(t *testing.T) {
	for _, mode := range []string{"nonblock", "restore"} {
		t.Run(mode, func(t *testing.T) {
			srv, offered := refusingPeer(t, "127.0.0.1:0")
			v6 := net.JoinHostPort("::1", strconv.Itoa(srv.Port()))
			offered6 := func() []string { return nil }
			if mode == "nonblock" {
				if runtime.GOOS != "linux" {
					t.Skip("the silent address is a full listen queue: Linux drops the SYN, the BSD and illumos SYN caches answer it")
				}
				silentListener6(t, srv.Port())
			} else {
				if l, err := net.Listen("tcp6", v6); err != nil {
					t.Skipf("no IPv6 loopback listener on %s: %v", v6, err)
				} else {
					l.Close()
				}
				_, offered6 = refusingPeer(t, v6)
			}
			env, _ := gaiShimEnvSource(t, "gaifcntlshim", gaiShimSource+fcntlShimSource, "::1", "127.0.0.1")
			env = append(env, "SHIM_FCNTL_FAIL="+mode)
			s := NewSite(t, SiteOptions{NoStart: true})
			id := "<setfl-" + mode + "@e2e.test>"
			addrQueue(t, s, id)

			start := time.Now()
			_, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
				"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "5")
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s: connect() to %s without a time limit (offered: %q)\n%s",
					v6, offered(), out.String())
			}
			took := time.Since(start)
			log := out.String()
			t.Logf("dnewslink took %v\n%s", took.Round(time.Millisecond), log)
			if got := offered(); len(got) != 1 || got[0] != id {
				t.Errorf("the IPv4 peer was offered %q, want [%s]", got, id)
			}
			if got := offered6(); len(got) != 0 {
				t.Errorf("the IPv6 peer was offered %q over a socket whose mode could not be set", got)
			}
			want := fmt.Sprintf("[::1]:%d out.S00000 connect: Permission denied (", srv.Port())
			if !strings.Contains(log, want) {
				t.Errorf("no log line %q", want)
			}
			if !strings.Contains(log, fmt.Sprintf("127.0.0.1:%d out.S00000 connect: connected after 1 failed address", srv.Port())) {
				t.Errorf("no log line for the connect to 127.0.0.1 after the failed address")
			}
			if mode == "nonblock" && took >= 5*time.Second {
				t.Errorf("dnewslink took %v: the failed address cost a connect wait", took)
			}
		})
	}
}

// TestDnewslinkManyAddresses: every address the resolver returns is tried, however many.
// "peer": the peer's name resolves to ::1 64 times (nothing listens there: connection refused)
// and then 127.0.0.1, where the peer listens; the order of the families is kept, so 127.0.0.1
// is always tried last. "bind": the bindaddress (-B) resolves to ::1 16 times and then
// 127.0.0.1, the peer is 127.0.0.1. Input: one queued entry, -t 5. Expected: the entry is
// offered over 127.0.0.1 ("connected after 64 failed addresses"; with -B no "no local bind
// address of family inet" line). Fails on 1266964b: the lists were cut at 64 peer and 16 bind
// addresses, so 127.0.0.1 was never tried ("all 64 addresses of dual.e2e.test failed"), or
// had no local address of its family ("skipped").
func TestDnewslinkManyAddresses(t *testing.T) {
	for _, tc := range []string{"peer", "bind"} {
		t.Run(tc, func(t *testing.T) {
			srv, offered := refusingPeer(t, "127.0.0.1:0")
			var addrs []string
			args := []string{"-d", "-N", "1", "-S", "0", "-b", "out.S%05d", "-P", strconv.Itoa(srv.Port()), "-t", "5"}
			if tc == "peer" {
				for i := 0; i < 64; i++ {
					addrs = append(addrs, "::1")
				}
				args = append(args, "-h", dualName)
			} else {
				for i := 0; i < 16; i++ {
					addrs = append(addrs, "::1")
				}
				args = append(args, "-h", "127.0.0.1", "-B", dualName)
			}
			env, _ := gaiShimEnv(t, append(addrs, "127.0.0.1")...)
			s := NewSite(t, SiteOptions{NoStart: true})
			id := "<many-" + tc + "@e2e.test>"
			addrQueue(t, s, id)

			_, out, done := startDnewslink(t, s, env, args...)
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
			}
			log := out.String()
			t.Logf("%s", log)
			if got := offered(); len(got) != 1 || got[0] != id {
				t.Errorf("the peer at 127.0.0.1 was offered %q, want [%s]", got, id)
			}
			if tc == "peer" {
				want := fmt.Sprintf("127.0.0.1:%d out.S00000 connect: connected after 64 failed addresses", srv.Port())
				if !strings.Contains(log, want) {
					t.Errorf("no log line %q", want)
				}
			} else if strings.Contains(log, "no local bind address of family inet ") {
				t.Errorf("127.0.0.1 of the bindaddress was not used")
			}
		})
	}
}

// TestDnewslinkGreetingWaitTerminated: SIGTERM while dnewslink waits for a greeting still
// ends it; only the -t alarm of a build without poll() fails just that address. Input: the
// peer's name resolves to ::1, where a server sends no greeting, and then 127.0.0.1, where
// the peer listens; -t 4; SIGTERM when dnewslink waits for the greeting of ::1 (a preloaded poll() tells). Expected: dnewslink
// exits within 10 s without connecting to 127.0.0.1 (nothing offered), and logs "[::1]:<port>
// out.S00000 connect: greeting wait ended by a termination signal". Passes on 1266964b apart
// from that log line (TermFlag was set on every signal); it checks that the greeting-timeout
// change keeps termination working on poll() builds (every listed platform). A build with
// USE_POLL 0 is not covered: there the read goes on after the signal until the -t alarm
// (SA_RESTART), and the line reads "greeting wait ended by -t (4 s) after a termination
// signal". The log line fails on 96f53fe1: the signal was logged as the peer's failure, "no
// greeting (closed, or none within 4 s)".
func TestDnewslinkGreetingWaitTerminated(t *testing.T) {
	srv, offered := refusingPeer(t, "127.0.0.1:0")
	v6 := net.JoinHostPort("::1", strconv.Itoa(srv.Port()))
	if l, err := net.Listen("tcp6", v6); err != nil {
		t.Skipf("no IPv6 loopback listener on %s: %v", v6, err)
	} else {
		l.Close()
	}
	silent := fakeserver.New(t, fakeserver.Options{Addr: v6, NoGreeting: true})
	env, _ := gaiShimEnvSource(t, "gaipoll", gaiShimSource+earlyPollShimSource, "::1", "127.0.0.1")
	mark := filepath.Join(t.TempDir(), "mark")
	env = append(env, "SHIM_POLL_MARK="+mark)
	s := NewSite(t, SiteOptions{NoStart: true})
	addrQueue(t, s, "<greet-term@e2e.test>")

	cmd, out, done := startDnewslink(t, s, env, "-d", "-N", "1", "-S", "0", "-b", "out.S%05d",
		"-h", dualName, "-P", strconv.Itoa(srv.Port()), "-t", "4")
	// not when the server has the connection: dnewslink may not have seen it by then
	testkit.WaitFor(t, 10*time.Second, "dnewslink to wait for the greeting of [::1]", func() bool {
		_, err := os.Stat(mark)
		return err == nil && silent.Accepted() == 1
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v\n%s", err, out.String())
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("dnewslink still running 10 s after SIGTERM\n%s", out.String())
	}
	log := out.String()
	t.Logf("%s", log)
	if got := offered(); len(got) != 0 || srv.Accepted() != 0 {
		t.Errorf("after SIGTERM dnewslink went on to 127.0.0.1 (%d connections, offered %q)", srv.Accepted(), got)
	}
	if want := v6 + " out.S00000 connect: greeting wait ended by a termination signal ("; !strings.Contains(log, want) {
		t.Errorf("no log line %q (the signal is not the peer's failure)", want)
	}
}

// TestDnewslinkTermDuringConnectNoDelay: a signal that ends the connect of dnewslink also
// ends the process at once, whatever -w (dnewsfeeds reconnectdelay) is. Input: one queued
// entry, -w 600, and SIGTERM while dnewslink is in one of three waits: `connect`, the bounded
// connect() to ::1, where the SYN is dropped (-t 5; Linux only, as in
// TestDnewslinkAddrFallbackSilentIPv6); `greeting`, the greeting of 127.0.0.1, where a
// server accepts and sends none (-t 30); `pass`, the -w wait of a realtime dnewslink (-r)
// between two passes after 127.0.0.1 refused the connection. Expected: dnewslink exits within
// 5 s of the signal. Fails on 57c11db0: connectTo() returned no connection and dnewslink
// slept -w/3 (200 s) before it exited. `greeting` holds for poll() builds (every listed
// platform) only: with USE_POLL 0 the read goes on after the signal until the -t alarm.
func TestDnewslinkTermDuringConnectNoDelay(t *testing.T) {
	for _, tc := range []string{"connect", "greeting", "pass"} {
		t.Run(tc, func(t *testing.T) {
			var (
				env  []string
				host string
				port int
				args []string
				in   func(out *outBuffer) bool
			)
			switch tc {
			case "connect":
				if runtime.GOOS != "linux" {
					t.Skip("the silent address is a full listen queue: Linux drops the SYN, the BSD and illumos SYN caches answer it")
				}
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				port = l.Addr().(*net.TCPAddr).Port
				l.Close()
				silentListener6(t, port)
				var lookups string
				env, lookups = gaiShimEnv(t, "::1")
				host = dualName
				args = []string{"-N", "1", "-t", "5"}
				in = func(*outBuffer) bool {
					b, _ := os.ReadFile(lookups)
					return strings.Contains(string(b), "lookup "+dualName)
				}
			case "greeting":
				silent := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", NoGreeting: true})
				host, port = "127.0.0.1", silent.Port()
				args = []string{"-N", "1", "-t", "30"}
				in = func(*outBuffer) bool { return silent.Accepted() == 1 }
			case "pass":
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				port = l.Addr().(*net.TCPAddr).Port
				l.Close() // nothing listens there now: connection refused
				host = "127.0.0.1"
				args = []string{"-r1", "-t", "5"}
				in = func(out *outBuffer) bool {
					return strings.Contains(out.String(), "all 1 address of 127.0.0.1 failed, trying again")
				}
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			addrQueue(t, s, "<term-"+tc+"@e2e.test>")
			args = append([]string{"-d", "-S", "0", "-b", "out.S%05d", "-h", host,
				"-P", strconv.Itoa(port), "-w", "600"}, args...)
			cmd, out, done := startDnewslink(t, s, env, args...)
			testkit.WaitFor(t, 10*time.Second, "dnewslink in the "+tc+" wait", func() bool { return in(out) })
			// Well inside the wait: the connect wait is 5 s, the others 30 s and 600 s.
			time.Sleep(time.Second)
			select {
			case <-done:
				t.Fatalf("dnewslink exited before the signal\n%s", out.String())
			default:
			}
			sent := time.Now()
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("dnewslink still running 5 s after SIGTERM in the %s wait (-w 600)\n%s", tc, out.String())
			}
			t.Logf("exited %v after SIGTERM\n%s", time.Since(sent).Round(time.Millisecond), out.String())
		})
	}
}
