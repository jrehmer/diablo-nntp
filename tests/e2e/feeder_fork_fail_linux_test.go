//go:build linux

package e2e

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	testkit "github.com/go-while/nntp-testkit"
)

// rlimitNproc is RLIMIT_NPROC on Linux, which the syscall package does not export (8 on
// MIPS, 6 on the other Go architectures).
func rlimitNproc() int {
	if strings.HasPrefix(runtime.GOARCH, "mips") {
		return 8
	}
	return 6
}

// prlimitNproc sets the RLIMIT_NPROC of pid to set (when not nil) and returns the limits it
// had (prlimit(2), which a process may do to another one of its own user).
func prlimitNproc(t testing.TB, pid int, set *syscall.Rlimit) syscall.Rlimit {
	t.Helper()
	var old syscall.Rlimit
	if _, _, e := syscall.Syscall6(syscall.SYS_PRLIMIT64, uintptr(pid), uintptr(rlimitNproc()),
		uintptr(unsafe.Pointer(set)), uintptr(unsafe.Pointer(&old)), 0, 0); e != 0 {
		t.Fatalf("prlimit(%d, RLIMIT_NPROC): %v", pid, e)
	}
	return old
}

// nprocSoftLimit is the soft "Max processes" limit of pid as /proc/<pid>/limits shows it.
func nprocSoftLimit(t testing.TB, pid int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "limits"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, "Max processes"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				return f[0]
			}
		}
	}
	t.Fatalf("no \"Max processes\" line in /proc/%d/limits:\n%s", pid, b)
	return ""
}

// TestFeederForkFailReply (D-399): when the feeder cannot fork the session process for a
// new connection, it answers one CRLF-terminated 400 line and closes the connection with
// nothing after it, and the log names the fork error, without "Maximum file descriptors
// exceeded". The test lowers the soft RLIMIT_NPROC of the running diablo to 1
// (prlimit(2)); its user already has more processes and threads than that (the diablo and
// the test), so every fork of diablo fails with EAGAIN. Root ignores the limit, so the
// test skips as root. Afterwards the limit is restored: the master holds no more
// descriptors than before, and the next connection gets its 200 greeting and 205 to QUIT.
// Fails on 1ba00238: the connections were closed without a reply, and each "fork failed"
// was followed by "Maximum file descriptors exceeded".
func TestFeederForkFailReply(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores RLIMIT_NPROC: run the tests as a non-root user")
	}
	s := NewSite(t, SiteOptions{})
	pid := s.Proc.Pid()

	// One session first, so that the master has opened what it keeps open; then wait
	// until its children (that session, the host cache build) have exited.
	c := s.Peer(t)
	if !strings.HasPrefix(c.Greeting, "200") {
		t.Fatalf("greeting before the limit: %q", c.Greeting)
	}
	c.ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, testkit.Deadline(), "the master's children to exit", func() bool {
		return len(procChildren(t, pid)) == 0
	})
	before := fdCount(t, pid)

	old := prlimitNproc(t, pid, nil)
	prlimitNproc(t, pid, &syscall.Rlimit{Cur: 1, Max: old.Max})
	restored := false
	restore := func() {
		if !restored {
			restored = true
			prlimitNproc(t, pid, &old)
		}
	}
	t.Cleanup(restore)
	if got := nprocSoftLimit(t, pid); got != "1" {
		t.Fatalf("soft \"Max processes\" of diablo is %s after prlimit, want 1", got)
	}

	const tries = 3
	for i := 1; i <= tries; i++ {
		nc, r := dialPeerRaw(t, s)
		line, err := readCRLFLine(nc, r, 10*time.Second)
		if err == nil && strings.HasPrefix(line, "200 ") {
			t.Skipf("connection %d was greeted under RLIMIT_NPROC 1 (%q): fork does not fail here", i, strings.TrimSpace(line))
		}
		switch {
		case err != nil:
			t.Errorf("connection %d: %v; want one CRLF-terminated 400 line, then the close", i, err)
		case !strings.HasPrefix(line, "400 ") || !strings.Contains(line, "Try again later"):
			t.Errorf("connection %d: %q, want a 400 \"... Try again later\" before the close", i, line)
		case !strings.Contains(line, PathHost+":"):
			t.Errorf("connection %d: %q does not name the host", i, line)
		default:
			if err := expectCloseOnly(nc, r, 10*time.Second); err != nil {
				t.Errorf("connection %d: after the 400: %v", i, err)
			}
		}
		nc.Close()
	}
	restore()

	var log string
	testkit.WaitFor(t, 10*time.Second, "the fork errors in the log", func() bool {
		log = generalLog(s)
		return strings.Count(log, "fork failed: ") >= tries
	})
	sc := bufio.NewScanner(strings.NewReader(log))
	for sc.Scan() {
		l := sc.Text()
		if i := strings.Index(l, "fork failed: "); i >= 0 &&
			!strings.Contains(strings.ToLower(l[i:]), syscall.EAGAIN.Error()) {
			t.Errorf("fork error logged as %q, want %q", l[i:], syscall.EAGAIN.Error())
		}
	}
	if n := strings.Count(log, "Maximum file descriptors exceeded"); n > 0 {
		t.Errorf("\"Maximum file descriptors exceeded\" logged %d times for failed forks", n)
	}

	// The refused connections left no descriptor in the master (the pipe made for each
	// session is closed), and the master forks again once the limit is back.
	ok := false
	deadline := time.Now().Add(10 * time.Second)
	n := 0
	for time.Now().Before(deadline) {
		if n = fdCount(t, pid); n <= before {
			ok = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ok {
		t.Errorf("the master has %d descriptors after the refused connections, %d before", n, before)
	}
	if err := peerSessionQuit(t, s); err != nil {
		t.Errorf("after the limit was restored: %v", err)
	}
}
