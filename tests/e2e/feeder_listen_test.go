package e2e

import (
	"net"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestFeederListenBacklog: while diablo is stopped, the kernel completes handshakes into its
// listen backlog, as in TestReaderListenBacklog. diablo must ask for as much as the kernel allows:
// past the backlog a new connection is dropped, and the peer tries again 1 s, then 3 s later
// (D-687). Fails before the fix: diablo asked for 10.
func TestFeederListenBacklog(t *testing.T) {
	const want = 100
	lim, key, err := listenBacklogLimit()
	if err != nil {
		t.Skipf("kernel listen limit: %v", err)
	}
	if lim < want {
		t.Skipf("%s is %d, below the %d this test needs", key, lim, want)
	}
	s := NewSite(t, SiteOptions{})
	if err := s.Proc.Signal(syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP diablo: %v", err)
	}
	defer s.Proc.Signal(syscall.SIGCONT)
	var cs []net.Conn
	for len(cs) < want {
		// a SYN past the backlog is dropped, so the dial times out
		c, err := net.DialTimeout("tcp", s.Addr, 2*time.Second)
		if err != nil {
			break
		}
		cs = append(cs, c)
	}
	for _, c := range cs {
		c.Close()
	}
	s.Proc.Signal(syscall.SIGCONT)
	if len(cs) < want {
		t.Errorf("only %d connections fit in the listen backlog of the stopped diablo, want %d", len(cs), want)
	}
	// it still serves once it has worked through the closed ones
	testkit.WaitFor(t, 20*time.Second, "a greeting after the backlog drained", func() bool {
		c, err := net.DialTimeout("tcp", s.Addr, 2*time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 3)
		n, _ := c.Read(b)
		return string(b[:n]) == "200"
	})
}
