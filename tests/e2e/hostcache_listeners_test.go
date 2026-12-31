package e2e

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestHostCacheRebuildReleasesListeners (D-264): a slow host-cache rebuild
// must not hold the feeder's port or control socket after dicmd exit. Prime
// the cache so the master can start, then hold the child reading diablo.hosts
// from a FIFO instead of relying on a slow name lookup.
func TestHostCacheRebuildReleasesListeners(t *testing.T) {
	s := NewSite(t, SiteOptions{Setup: func(tb testing.TB, s *Site) {
		PrimeHostCache(tb, s)
		tlMkfifo(t, filepath.Join(s.Dir, "diablo.hosts"))
	}})
	var writer *os.File
	testkit.WaitFor(t, testkit.Deadline(), "cache child reading diablo.hosts", func() bool {
		var err error
		writer, err = os.OpenFile(filepath.Join(s.Dir, "diablo.hosts"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ENXIO) {
			return false // no reader yet
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	})
	lock := filepath.Join(s.Dir, ".hostslock")
	defer func() {
		writer.Close() // EOF lets the child finish, also on a test failure.
		testkit.WaitFor(t, testkit.Deadline(), "cache child to finish", func() bool {
			return spoolLockPid(t, lock) == 0
		})
	}()

	pid := s.Proc.Pid()
	s.Dicmd(t, "exit")
	// The child can still hold the output pipes that Proc.Done waits for.
	testkit.WaitFor(t, testkit.Deadline(), "feeder master to exit", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
	if l, err := net.Listen("tcp4", s.Addr); err != nil {
		t.Errorf("cannot reuse the feeder port during rebuild: %v", err)
	} else {
		l.Close()
	}
	c, err := net.DialTimeout("unix", filepath.Join(s.Dir, "run", ".diablosock"), time.Second)
	if err == nil {
		c.Close()
		t.Error("the control socket still accepts connections during rebuild")
	} else if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checking the control socket: %v", err)
	}
	if _, err := writer.WriteString("127.0.0.7 peer\n"); err != nil {
		t.Fatalf("cache child no longer reading during listener checks: %v", err)
	}

	// As in diablo-ctl stop, send SIGTERM after the master exits. Only
	// the child blocked on our FIFO holds this private site's rebuild lock.
	// Keep the writer open so EOF cannot let the old rebuild finish.
	s.WriteFile(t, "diablo.hosts.next", "127.0.0.9 peer\n")
	if err := os.Rename(filepath.Join(s.Dir, "diablo.hosts.next"), filepath.Join(s.Dir, "diablo.hosts")); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(s.Dir, "dhosts.cache")
	before, err := os.Stat(cache)
	if err != nil {
		t.Fatal(err)
	}
	child := spoolLockPid(t, lock)
	if child <= 1 || child == pid || child == os.Getpid() {
		t.Fatalf("unexpected cache lock owner %d", child)
	}
	if err := syscall.Kill(child, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 5*time.Second, "SIGTERM to release the host cache lock", func() bool {
		return spoolLockPid(t, lock) == 0
	})
	if after, err := os.Stat(cache); err != nil || !os.SameFile(before, after) {
		t.Errorf("stopped rebuild did not preserve the primed cache (stat: %v)", err)
	}
	PrimeHostCache(t, s)
	dump := s.Run(t, "dprimehostcache", "-dump")
	if !strings.Contains(dump, "127.0.0.9 label=peer") || strings.Contains(dump, "127.0.0.7") {
		t.Errorf("wrong hosts after rebuilding the cache:\n%s", dump)
	}
}

// TestHostCacheRebuildHoldsNoSessionPipe (D-733): the child that rebuilds the host cache
// keeps no end of the pipes on which the sessions send their queue lines to the master.
// While it kept them, a session got no error when the master was gone, and answered 235 for
// articles that reached no queue file, until the rebuild ended. The child is held reading
// diablo.hosts from a FIFO; the descriptors are read from /proc.
func TestHostCacheRebuildHoldsNoSessionPipe(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/<pid>/fd")
	}
	s := NewSite(t, SiteOptions{})
	master := s.Proc.Pid()
	pipes := func(pid int) map[string]bool {
		dir := fmt.Sprintf("/proc/%d/fd", pid)
		fds, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, fd := range fds {
			// a descriptor closed meanwhile has no link any more
			if l, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && strings.HasPrefix(l, "pipe:") {
				m[l] = true
			}
		}
		return m
	}
	before := pipes(master)
	for range 2 {
		feedQueueArticle(t, s.Peer(t))
	}
	var session []string
	for p := range pipes(master) {
		if !before[p] {
			session = append(session, p)
		}
	}
	if len(session) != 2 {
		t.Fatalf("setup: the master has %d new pipes for 2 sessions: %v", len(session), session)
	}

	fifo := filepath.Join(s.Dir, "diablo.hosts")
	tlMkfifo(t, fifo)
	var writer *os.File
	testkit.WaitFor(t, testkit.Deadline(), "cache child reading diablo.hosts", func() bool {
		var err error
		writer, err = os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ENXIO) {
			return false // no reader yet
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	})
	defer writer.Close() // EOF lets the child finish

	child := spoolLockPid(t, filepath.Join(s.Dir, ".hostslock"))
	if child <= 1 || child == master {
		t.Fatalf("unexpected cache lock owner %d", child)
	}
	held := pipes(child)
	for _, p := range session {
		if held[p] {
			t.Errorf("the host cache child holds the session pipe %s", p)
		}
	}
}
