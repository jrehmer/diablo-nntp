package e2e

import (
	"errors"
	"net"
	"os"
	"path/filepath"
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
