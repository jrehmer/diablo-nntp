package e2e

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// clockJumpSource moves the clock of gettimeofday() (which the reader's idle and session
// timeouts go by) forward by the number of seconds in the file CLOCKJUMP_FILE, read on every
// call, and marks each new shift it sees, once per process.
const clockJumpSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/select.h>
#include <unistd.h>
/*MARK*/
/*
 * <sys/time.h> is not included: its prototype differs between systems (struct timezone * or
 * void *). NetBSD's header renames gettimeofday() to __gettimeofday50 (today's struct
 * timeval); a program built there calls that name, and "gettimeofday" is the old one.
 */
#ifdef __NetBSD__
#define GTOD __gettimeofday50
#define GTOD_NAME "__gettimeofday50"
#else
#define GTOD gettimeofday
#define GTOD_NAME "gettimeofday"
#endif

int
GTOD(struct timeval *tv, void *tz)
{
    static int (*real)(struct timeval *, void *);
    static long seen;
    const char *f = getenv("CLOCKJUMP_FILE");
    long shift = 0;
    int fd;
    int r;

    if (real == NULL)
	real = (int (*)(struct timeval *, void *))dlsym(RTLD_NEXT, GTOD_NAME);
    if (real == NULL) {
	shim_mark("dlsym(%s) failed", GTOD_NAME);
	abort();
    }
    r = real(tv, tz);
    if (r != 0 || tv == NULL)
	return r;
    if (f != NULL && (fd = open(f, O_RDONLY)) >= 0) {
	char buf[32];
	ssize_t n = read(fd, buf, sizeof(buf) - 1);

	if (n > 0) {
	    buf[n] = 0;
	    shift = strtol(buf, NULL, 10);
	}
	close(fd);
    }
    tv->tv_sec += shift;
    if (shift != seen) {
	seen = shift;
	shim_mark("gettimeofday shifted by %ld", shift);
    }
    return r;
}
`

// TestDeepRevListCacheUnlockOnce: NEWGROUPS is answered from a cache of the group list, which
// a reader process builds once and shares between its connections; a connection that reads
// it holds a read lock, and the cache is rebuilt (after a new group) only when no one does.
// NNTerminate() gave the read lock back, but left the connection marked as a reader of the
// cache. When the idle and the session timeout end a connection in the same pass, it runs
// twice, and the lock count went to -1: from then on the cache was never built again (and a
// rebuild could free it under a connection that reads it). Since D-443 it runs only once here:
// the test shows that a connection closed in the middle of the answer gives the lock back, not
// that a second NNTerminate() does no harm.
//
// The cache answers NEWGROUPS in the order of creation time (groups of the same second in
// the reverse order), a scan of the group list in its own order: that tells the answers
// apart. With idletimeout and sessiontimeout 600 (no timeout during the setup), a client from
// an address of its own (its timeout lines are its own) sends NEWGROUPS, reads the answer up
// to the first group where the cache order and the scan order differ (so the answer comes
// from the cache and the connection holds the read lock), then stops reading; on Linux the
// server side of the connection must show unsent bytes and the client's unread bytes must
// stay the same for 600 ms (the reader can write no more: a write would refresh the idle
// time), and one check of all descriptors must have run since. Then a preloaded gettimeofday()
// moves the reader's clock an hour on, past both limits, the reader's next check of all
// descriptors must find the client past both limits and log one timeout (since D-443 a session
// past both limits gets one 400, the idle one, after the reply going out, and the connection
// is closed once its output is out). The
// answer is still going out, so the session goes on; the clock moves another hour on, the
// client has taken none of its output in that time, and the next check closes the connection
// ("timeout output", NNTerminate() with the read lock still held). The client, reading again,
// must see the connection closed (not a read timeout) before the end of the answer, with no
// 400. Then a new group: the second NEWGROUPS after it must come from the rebuilt cache again.
//
// The test needs LD_PRELOAD (it is skipped where preloadShim cannot build or load the
// injector, e.g. OpenBSD). On 32-bit musl with 64-bit time_t (_REDIR_TIME64) the program
// calls __gettimeofday_time64, which the injector does not define: no mark, the test fails.
func TestDeepRevListCacheUnlockOnce(t *testing.T) {
	so := preloadShim(t, "clockjump", withMark(clockJumpSource))
	dir := t.TempDir()
	jump := filepath.Join(dir, "jump")
	mark := filepath.Join(dir, "mark")
	// enough groups for an answer that does not fit into the socket buffers (txbufsize 512)
	var groups []string
	for i := 0; i < 400; i++ {
		groups = append(groups, fmt.Sprintf("e2e.lc%03d.%s", i, strings.Repeat("x", 190)))
	}
	access := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef rp
    read yes
    idletimeout 600
    sessiontimeout 600
    txbufsize 512
end
access 127.0.0.1 rp
access 127.0.0.6 rp
`
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups, Access: access, NoStart: true})
	s.Env = append(s.Env, lockFaultEnv(so), "CLOCKJUMP_FILE="+jump, "SHIM_MARK="+mark)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("general.log:\n%s\nmarks:\n%s", generalLog(s), strings.Join(shimMarks(mark), "\n"))
		}
	})
	startReader(t, s, "[127.0.0.1]:"+strings.TrimPrefix(s.Addr, "127.0.0.1:"))

	newgroups := func() []string {
		t.Helper()
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(231, "NEWGROUPS 000101 000000 GMT")
		var names []string
		for _, l := range c.ReadDotLines() {
			names = append(names, strings.Fields(l)[0])
		}
		c.ExpectCmd(205, "QUIT")
		return names
	}
	scan := newgroups()   // builds the cache
	cached := newgroups() // from the cache
	if len(scan) != len(groups) || slices.Equal(scan, cached) {
		t.Fatalf("the scenario did not develop: NEWGROUPS gave %d groups, and the same order from the cache as from the scan: %v",
			len(scan), slices.Equal(scan, cached))
	}

	// A client, from an address of its own so that its timeout lines are its own, asks and
	// reads only a little: it stays in the middle of the answer from the cache.
	const client = "127.0.0.6"
	count := func(what string) int { return strings.Count(generalLog(s), "timeout "+what+" "+client) }
	d := net.Dialer{Timeout: 10 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(client)},
		Control: func(_, _ string, rc syscall.RawConn) error {
			var err error
			rc.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 1024) })
			return err
		}}
	v, err := d.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	r := bufio.NewReader(v)
	v.SetReadDeadline(time.Now().Add(10 * time.Second))
	if g, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from %s: %q %v", client, g, err)
	}
	if _, err := fmt.Fprintf(v, "NEWGROUPS 000101 000000 GMT\r\n"); err != nil {
		t.Fatal(err)
	}
	// Barrier before the jump: the client reads the answer up to the first group where the
	// order of the cache and that of the scan differ, so the answer comes from the cache (the
	// connection holds the read lock), then stops reading.
	k := 0
	for k < len(cached) && k < len(scan) && cached[k] == scan[k] {
		k++
	}
	k++
	if k > len(groups)/2 {
		t.Fatalf("the scenario did not develop: the cache and the scan order agree for the first %d groups", k-1)
	}
	if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "231 ") {
		t.Fatalf("NEWGROUPS from %s: %q %v", client, l, err)
	}
	for i := 0; i < k; i++ {
		l, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("NEWGROUPS from %s: group %d: %v", client, i+1, err)
		}
		if f := strings.Fields(l); len(f) == 0 || f[0] != cached[i] {
			t.Fatalf("the scenario did not develop: group %d of the answer is %q, want %s of the cache order", i+1, l, cached[i])
		}
	}
	// ... and the reader has more to write than the buffers take: the rest of the answer (about
	// 200 bytes a group) is far more than the socket buffers (txbufsize 512, a client buffer
	// of 1 KB, a few KB of slack) and dreaderd's output buffer (7 KB) can hold. What the client
	// read made room, and the reader fills it again; every write it makes refreshes the idle
	// time, so the clock may only jump once it can write no more. On Linux: the server side of
	// the connection shows unsent bytes and the client's unread bytes stay the same for
	// 600 ms. Elsewhere there is nothing to look at: 2 s for the reader to fill the buffers.
	if runtime.GOOS == "linux" {
		lp := v.LocalAddr().(*net.TCPAddr).Port
		sp := v.RemoteAddr().(*net.TCPAddr).Port
		last, same := -1, 0
		testkit.WaitFor(t, 15*time.Second, "the reader blocked writing to the client", func() bool {
			tx, _ := tcpQueues(sp, lp)
			_, rx := tcpQueues(lp, sp)
			if tx > 0 && rx > 0 && rx == last {
				same++
			} else {
				same = 0
			}
			last = rx
			time.Sleep(200 * time.Millisecond)
			return same >= 3
		})
	} else {
		time.Sleep(2 * time.Second)
	}
	got := k

	// The check of all descriptors writes to each client before it looks at its times, and that
	// write can still find a little room, less than select() waits for: the client would not be
	// idle then. So one check runs first, with the clock a minute on (it is due every 30 s, and
	// the clock is looked at every ten passes; each DATE is a pass or more).
	if err := os.WriteFile(jump, []byte("60"), 0o644); err != nil {
		t.Fatal(err)
	}
	fill := s.Reader(t)
	for range 30 {
		fill.ExpectCmd(111, "DATE")
	}
	fill.Close()

	// both limits are past at once
	if err := os.WriteFile(jump, []byte("3600"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A busy connection makes the reader loop turn, so that it looks at its clock (every ten
	// passes) and then checks all descriptors; the timeouts end it too, as it started before the
	// jump.
	busy := s.Reader(t)
	testkit.WaitFor(t, 60*time.Second, "the timeouts of the client that does not read", func() bool {
		busy.TryCmd("DATE")
		return count("idle") > 0 || count("session") > 0
	})
	busy.Close()
	time.Sleep(time.Second)
	if len(shimMarked(mark, "gettimeofday shifted by 3600")) == 0 {
		t.Fatalf("no process saw the clock moved on through the injector")
	}
	if count("idle") != 1 || count("session") != 0 {
		t.Fatalf("the scenario did not develop: the idle timeout fired %d and the session timeout %d times for the client, want the idle one once (one 400 for both)",
			count("idle"), count("session"))
	}
	// The answer is still going out: the session goes on. Another hour on, with none of the
	// output taken, the check closes the connection.
	if err := os.WriteFile(jump, []byte("7200"), 0o644); err != nil {
		t.Fatal(err)
	}
	busy = s.Reader(t)
	testkit.WaitFor(t, 60*time.Second, "the close of the client that takes none of its output", func() bool {
		busy.TryCmd("DATE")
		return count("output") > 0
	})
	busy.Close()
	// the client is closed (EOF, not a read timeout), in the middle of the answer, with no 400
	v.SetReadDeadline(time.Now().Add(10 * time.Second))
	closed, reply400 := false, false
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			var ne net.Error
			closed = !(errors.As(err, &ne) && ne.Timeout())
			break
		}
		if strings.HasPrefix(l, "e2e.lc") {
			got++
		}
		reply400 = reply400 || strings.HasPrefix(l, "400 ")
	}
	if !closed {
		t.Fatalf("the client was not closed after its timeout (the read ran into its deadline)")
	}
	if got >= len(groups) {
		t.Fatalf("the scenario did not develop: the client that did not read got all %d groups", got)
	}
	if reply400 {
		t.Errorf("a 400 line within the answer to NEWGROUPS: the timeout's 400 must not go inside a reply")
	}
	t.Logf("idle timeout (both limits past), then closed with its output not taken, after %d of %d groups", got, len(groups))

	const added = "e2e.lcnew"
	s.Run(t, "dgrpctl", "newgroup", added, "y")
	rescan := newgroups()
	if !slices.Contains(rescan, added) {
		t.Fatalf("NEWGROUPS after the new group: %s is not in it", added)
	}
	if got, want := newgroups(), append(slices.Clone(cached), added); !slices.Equal(got, want) {
		if slices.Equal(got, rescan) {
			t.Errorf("the cache of the group list was not built again after a connection ended by both timeouts at once: " +
				"NEWGROUPS keeps the order of the scan (the read lock count went below zero)")
		} else {
			t.Errorf("NEWGROUPS after the new group, the second time: %d groups, neither in the order of the cache nor of the scan", len(got))
		}
	}
}

// tcpQueues returns the bytes queued for sending and those received but not yet read on the
// IPv4 TCP connection from local port lport to remote port rport (Linux, /proc/net/tcp);
// -1, -1 when it is not found.
func tcpQueues(lport, rport int) (tx, rx int) {
	b, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return -1, -1
	}
	for _, line := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		la, ra := strings.Split(f[1], ":"), strings.Split(f[2], ":")
		if len(la) != 2 || len(ra) != 2 {
			continue
		}
		lp, err1 := strconv.ParseInt(la[1], 16, 32)
		rp, err2 := strconv.ParseInt(ra[1], 16, 32)
		if err1 != nil || err2 != nil || int(lp) != lport || int(rp) != rport {
			continue
		}
		q := strings.Split(f[4], ":")
		if len(q) != 2 {
			return -1, -1
		}
		t, err1 := strconv.ParseInt(q[0], 16, 64)
		r, err2 := strconv.ParseInt(q[1], 16, 64)
		if err1 != nil || err2 != nil {
			return -1, -1
		}
		return int(t), int(r)
	}
	return -1, -1
}
