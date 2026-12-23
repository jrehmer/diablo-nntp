package e2e

import (
	"errors"
	"net"
	"os"
	"path/filepath"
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
	defer func() {
		writer.Close() // EOF lets the child finish, also on a test failure.
		testkit.WaitFor(t, testkit.Deadline(), "cache child to finish", func() bool {
			_, err := os.Stat(filepath.Join(s.Dir, "dhosts.cache.new"))
			return os.IsNotExist(err)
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
	if _, err := writer.WriteString("#\n"); err != nil {
		t.Fatalf("cache child no longer reading during listener checks: %v", err)
	}
}
