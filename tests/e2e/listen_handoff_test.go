package e2e

// A daemon of a site gets its listening socket from the test instead of binding a port
// itself. testkit.FreePort finds a free port by listening on port 0 and closing that
// listener; the daemon bound the port only later, after the site's files were written and
// dgrpctl had run. In that gap the kernel could hand the same port to another site (of a
// parallel test, or of another process of ci/run-shards), and the daemon that bound it
// second exited with "bind: Address already in use" while proc.StartTCP took the greeting
// of the other site's daemon for its own: the test then ran against the other site
// ("430 No such article" for its own article, or no dhosts.cache).
//
// listenFree opens the listening socket at once and keeps it open; startOnListener hands
// it to the daemon (diablo -b and dreaderd -b serve an inherited listening descriptor) and
// closes the test's copy. The port is never free between the choice and the daemon, so
// nothing else can take it, and nothing but the site's daemon can answer on it.
//
// proc starts a program without extra descriptors, so a copy of the test binary
// (TestMain, runListenHandoff) is started in the daemon's place: it fetches the socket
// over a unix-domain socket (SCM_RIGHTS), puts its descriptor number in the daemon's
// arguments where they say listenFDArg, and execs the daemon, which keeps the pid, the
// process group and the output pipes that proc set up.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/proc"
)

// listenHandoffEnv holds the unix-domain socket a handoff process fetches the listening
// socket from; with it set the test binary is that process (TestMain).
const listenHandoffEnv = "E2E_LISTEN_HANDOFF"

// handoffKeepPrefix hides an LD_PRELOAD variable (LD_PRELOAD, LD_PRELOAD_32, LD_PRELOAD_64)
// of the daemon's environment from the handoff process; execOnListener puts it back for the
// daemon. A shim is meant for the daemon only: on illumos a Go program calls libc, so the
// handoff process would load it too, and a fcntl or recvmsg fault would hit the handoff
// itself (on Linux and the BSDs Go makes its system calls directly).
const handoffKeepPrefix = "E2E_HANDOFF_KEEP_"

// listenFDArg in a daemon's arguments is replaced with the number of the descriptor of
// the listening socket, e.g. "-b", listenFDArg.
const listenFDArg = "@listenfd@"

// listenFree opens a listening socket on a free port of 127.0.0.1 for a site's daemon. The
// caller hands it to the daemon with startOnListener, or closes it.
func listenFree(tb testing.TB) *net.TCPListener {
	tb.Helper()
	return listenFreeOn(tb, "127.0.0.1")
}

func listenFreeOn(tb testing.TB, host string) *net.TCPListener {
	tb.Helper()
	for range 100 {
		port := testkit.FreePort(tb) // also skips a port in use on 0.0.0.0 or [::]
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if errors.Is(err, syscall.EADDRINUSE) {
			continue // taken since FreePort closed it; nothing has been started on it
		}
		if err != nil {
			tb.Fatalf("listen: %v", err)
		}
		tb.Cleanup(func() { l.Close() }) // when the test fails before the daemon has it
		return l.(*net.TCPListener)
	}
	tb.Fatalf("listen: no free port of %s in 100 tries", host)
	return nil
}

// listenOn opens a listening socket on s.Addr, for a site whose daemon is not running
// (written with NoStart, or stopped to be started again). Nothing holds the port until then:
// when a socket of a parallel test has it, the site moves to a free one of the same host and
// s.Addr changes (D-465). The daemon is handed the socket, so the port in its -P does not
// matter.
func listenOn(tb testing.TB, s *Site) *net.TCPListener {
	tb.Helper()
	l, err := net.Listen("tcp", s.Addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		host, _, err := net.SplitHostPort(s.Addr)
		if err != nil {
			tb.Fatal(err)
		}
		free := listenFreeOn(tb, host)
		addr := net.JoinHostPort(host, strconv.Itoa(free.Addr().(*net.TCPAddr).Port)) // free.Addr() has no zone
		tb.Logf("the site's address %s is taken, it moves to %s", s.Addr, addr)
		s.Addr = addr
		return free
	}
	if err != nil {
		tb.Fatalf("listen on the site's address %s: %v", s.Addr, err)
	}
	return l.(*net.TCPListener)
}

// startOnListener starts the daemon of o with startSiteTCP and hands it l, a listening
// socket on s.Addr: listenFDArg in o.Args becomes its descriptor (diablo and dreaderd: "-b",
// listenFDArg). o.Path may be a wrapper (/bin/sh -c '... exec "$@"', taskset) that execs
// the daemon; the descriptor stays open across exec. l is closed when the daemon has it.
func startOnListener(tb testing.TB, l *net.TCPListener, o proc.Options, s *Site) *proc.Process {
	tb.Helper()
	defer l.Close()
	if !slices.Contains(o.Args, listenFDArg) {
		tb.Fatalf("startOnListener: no %s in the arguments %q", listenFDArg, o.Args)
	}
	self, err := os.Executable()
	if err != nil {
		tb.Fatal(err)
	}
	sock := filepath.Join(testkit.ShortTempDir(tb), "l")
	u, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		tb.Fatal(err)
	}
	defer u.Close()
	sent := make(chan error, 1)
	go func() { sent <- sendListener(u, l) }()

	o.Args = append([]string{o.Path}, o.Args...)
	o.Path = self
	env := make([]string, 0, len(o.Env)+1)
	for _, e := range o.Env {
		if strings.HasPrefix(e, "LD_PRELOAD") {
			e = handoffKeepPrefix + e
		}
		env = append(env, e)
	}
	o.Env = append(env, listenHandoffEnv+"="+sock)
	p := startSiteTCP(tb, o, s.Addr)
	// The daemon greeted on l, so the handoff is done.
	if err := <-sent; err != nil {
		tb.Fatalf("hand the listening socket to %s: %v", filepath.Base(o.Args[0]), err)
	}
	return p
}

// sendListener sends l's descriptor to the first handoff process that connects to u, waits
// until that process has it, then closes l: the daemon alone serves the socket from then on
// (when it exits, a connection is refused again). Closed before, the socket would be open in
// the message only, and on NetBSD connections to it were then reset now and then, it seems
// because the kernel's collector (unp_gc()) takes it for garbage and flushes it (D-304).
func sendListener(u *net.UnixListener, l *net.TCPListener) error {
	defer l.Close()
	if err := u.SetDeadline(time.Now().Add(testkit.Deadline())); err != nil {
		return err
	}
	c, err := u.AcceptUnix()
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(testkit.Deadline())); err != nil {
		return err
	}
	rc, err := l.SyscallConn() // not File().Fd(): that would make the socket blocking
	if err != nil {
		return err
	}
	var werr error
	if err := rc.Control(func(fd uintptr) {
		_, _, werr = c.WriteMsgUnix([]byte{0}, syscall.UnixRights(int(fd)), nil)
	}); err != nil {
		return err
	}
	if werr != nil {
		return werr
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		return fmt.Errorf("the handoff process did not confirm the socket: %w", err)
	}
	return nil
}

// runListenHandoff makes the test binary the handoff process (see startOnListener) when
// listenHandoffEnv is set: started as "test-binary daemon args...", it fetches the listening
// socket and execs the daemon, or exits 125. Without listenHandoffEnv it returns.
func runListenHandoff() {
	sock := os.Getenv(listenHandoffEnv)
	if sock == "" {
		return
	}
	err := execOnListener(sock, os.Args[1:])
	fmt.Fprintf(os.Stderr, "e2e listen handoff: %v\n", err)
	os.Exit(125)
}

func execOnListener(sock string, args []string) error {
	if len(args) == 0 {
		return errors.New("no program to run")
	}
	c, err := net.DialTimeout("unix", sock, testkit.Deadline())
	if err != nil {
		return err
	}
	uc := c.(*net.UnixConn)
	if err := uc.SetDeadline(time.Now().Add(testkit.Deadline())); err != nil {
		return err
	}
	oob := make([]byte, syscall.CmsgSpace(4))
	_, oobn, _, _, err := uc.ReadMsgUnix(make([]byte, 1), oob)
	if err != nil {
		return fmt.Errorf("receive the listening socket: %w", err)
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return fmt.Errorf("receive the listening socket: %d control messages, %v", len(msgs), err)
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		return fmt.Errorf("receive the listening socket: %d descriptors, %v", len(fds), err)
	}
	if _, err := uc.Write([]byte{0}); err != nil { // sendListener closes its copy now
		return fmt.Errorf("confirm the listening socket: %w", err)
	}
	// The received descriptor may be close-on-exec; a dup of it is not.
	fd, err := syscall.Dup(fds[0])
	if err != nil {
		return err
	}
	syscall.Close(fds[0])

	path := args[0]
	if !strings.ContainsRune(path, filepath.Separator) {
		if path, err = exec.LookPath(path); err != nil {
			return err
		}
	}
	argv := slices.Clone(args)
	for i, a := range argv {
		if a == listenFDArg {
			argv[i] = strconv.Itoa(fd)
		}
	}
	var env []string
	for _, e := range os.Environ() {
		switch {
		case strings.HasPrefix(e, listenHandoffEnv+"="):
		case strings.HasPrefix(e, handoffKeepPrefix):
			env = append(env, strings.TrimPrefix(e, handoffKeepPrefix))
		default:
			env = append(env, e)
		}
	}
	return syscall.Exec(path, argv, env)
}

// TestSiteMovesFromTakenPort (D-465): a reader site is written without a running dreaderd,
// and another socket listens on its port, as one of a parallel test can. startReader must
// start dreaderd on another port, s.Addr must name that one, and the greeting there must come
// from this site's dreaderd. Before, the test ended with "listen on the site's address ...:
// address already in use".
func TestSiteMovesFromTakenPort(t *testing.T) {
	_, spool := spoolStore(t)
	host := "moved." + PathHost
	access := strings.Replace(DefaultReaderAccess, "hostname "+PathHost, "hostname "+host, 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, NoStart: true})
	other := listenOn(t, s)
	defer other.Close()
	taken := other.Addr().String()
	s.Addr = taken
	startReader(t, s, "["+strings.Replace(taken, ":", "]:", 1))
	if s.Addr == taken {
		t.Fatalf("the site is still on %s, where another socket listens", taken)
	}
	c := s.Reader(t)
	if f := strings.Fields(c.Greeting); len(f) < 2 || f[1] != host {
		t.Fatalf("greeting on %s: %q, want one from %s (this site's dreaderd)", s.Addr, c.Greeting, host)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestSitesOwnTheirPorts: reader sites started at the same time each answer on their own
// port: every site's vserver has its own hostname, and the greeting on its address must
// name it. Before listenFree two sites could be given one port, and the greeting on the
// second came from the first site's dreaderd (the second exited with "bind: Address already
// in use"). E2E_PORT_STRESS=n starts n sites instead of 16, to look for that race.
func TestSitesOwnTheirPorts(t *testing.T) {
	n := 16
	if v := os.Getenv("E2E_PORT_STRESS"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 {
			t.Fatalf("E2E_PORT_STRESS=%q: want a number of sites", v)
		}
	}
	for i := range n {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			_, spool := spoolStore(t)
			host := fmt.Sprintf("s%d.%s", i, PathHost)
			access := strings.Replace(DefaultReaderAccess, "hostname "+PathHost, "hostname "+host, 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			c := s.Reader(t)
			if f := strings.Fields(c.Greeting); len(f) < 2 || f[1] != host {
				t.Fatalf("greeting on %s: %q, want one from %s (this site's dreaderd)", s.Addr, c.Greeting, host)
			}
			c.ExpectCmd(205, "QUIT")
		})
	}
}
