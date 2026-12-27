package e2e

// dnewslink tries the addresses of its peer in random order within each family, so that the
// dnewslinks of a peer with several addresses spread over them.

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// orderPeers starts a refusingPeer on each of addrs, all on one port, and returns them with
// the port. It skips the test where one of the addresses is not there (127.0.0.2 and up are
// loopback addresses on Linux, elsewhere only when somebody added them). The first peer gets a
// port that is free on its address; a parallel test can have the same port in use on one of the
// others, and then all peers move to another port.
func orderPeers(t *testing.T, addrs ...string) ([]*fakeserver.Server, int) {
	t.Helper()
	for _, a := range addrs {
		l, err := net.Listen("tcp", net.JoinHostPort(a, "0"))
		if err != nil {
			t.Skipf("no address %s on this machine: %v", a, err)
		}
		l.Close()
	}
	const tries = 100
	for range tries {
		var (
			srvs []*fakeserver.Server
			port int
			err  error
		)
		for _, a := range addrs {
			o, _ := refusingPeerOptions(net.JoinHostPort(a, strconv.Itoa(port)))
			var srv *fakeserver.Server
			if srv, err = fakeserver.Start(o); err != nil {
				break
			}
			port = srv.Port()
			srvs = append(srvs, srv)
		}
		if err == nil {
			for _, srv := range srvs {
				t.Cleanup(srv.Close)
			}
			return srvs, port
		}
		for _, srv := range srvs {
			srv.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatal(err)
		}
		t.Logf("port %d is taken, trying another one: %v", port, err)
	}
	t.Fatalf("no port that is free on all of %v in %d tries", addrs, tries)
	return nil, 0
}

// orderRun runs one dnewslink in s with the queue files out.S<first> and up (files of them,
// one entry and one connection each) and waits until it has exited.
func orderRun(t *testing.T, s *Site, env []string, port, first, files int) {
	t.Helper()
	for i := first; i < first+files; i++ {
		s.WriteFile(t, fmt.Sprintf("dqueue/out.S%05d", i),
			fmt.Sprintf("D.00000001/B.0001 <order-%d@e2e.test> 0,99\n", i))
	}
	_, out, done := startDnewslink(t, s, env, "-d", "-N", strconv.Itoa(files), "-S", strconv.Itoa(first),
		"-b", "out.S%05d", "-h", dualName, "-P", strconv.Itoa(port), "-t", "5")
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("dnewslink still running after 30 s\n%s", out.String())
	}
	if log := out.String(); strings.Contains(log, "failed") {
		t.Fatalf("a connection failed:\n%s", log)
	}
}

// accepted is the number of connections each of srvs got.
func accepted(srvs []*fakeserver.Server) []int {
	var n []int
	for _, srv := range srvs {
		n = append(n, int(srv.Accepted()))
	}
	return n
}

// TestDnewslinkSpreadsOverAddresses: the peer's name resolves to 127.0.0.1 and 127.0.0.2
// ("two"), or to 127.0.0.1, 127.0.0.2 and 127.0.0.3 ("three"), always in this order, and the
// peer listens on all of them. Input: 40 dnewslinks, one after the other, each with one queue
// file. Expected: 40 connections, and each address got some of them (by chance one gets none in
// fewer than one of a million runs). Fails before the change: all 40 go to 127.0.0.1. With the
// low bits of random() "two" can fail on illumos: there they follow from the second of the start.
func TestDnewslinkSpreadsOverAddresses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		addrs []string
	}{
		{"two", []string{"127.0.0.1", "127.0.0.2"}},
		{"three", []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srvs, port := orderPeers(t, tc.addrs...)
			env, _ := gaiShimEnv(t, tc.addrs...)
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			const runs = 40
			for i := 0; i < runs; i++ {
				orderRun(t, s, env, port, i, 1)
			}
			got, sum := accepted(srvs), 0
			t.Logf("connections to %v: %v", tc.addrs, got)
			for i, n := range got {
				sum += n
				if n == 0 {
					t.Errorf("no connection to %s in %d runs: %v", tc.addrs[i], runs, got)
				}
			}
			if sum != runs {
				t.Errorf("%d connections in %d runs, want one each", sum, runs)
			}
		})
	}
}

// TestDnewslinkKeepsFamilyOrder: the peer listens on ::1, 127.0.0.1 and 127.0.0.2. Input: 20
// dnewslinks for a name that resolves to ::1 first ("inet6"), and 20 for one that resolves to
// it last ("inet"). Expected: all 20 connect to ::1, and none does: only addresses of one family
// change places. Passes before the change too (guard).
func TestDnewslinkKeepsFamilyOrder(t *testing.T) {
	const runs = 20
	for _, tc := range []struct {
		name  string
		addrs []string
		v6    int
	}{
		{"inet6", []string{"::1", "127.0.0.1", "127.0.0.2"}, runs},
		{"inet", []string{"127.0.0.1", "127.0.0.2", "::1"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srvs, port := orderPeers(t, "::1", "127.0.0.1", "127.0.0.2")
			env, _ := gaiShimEnv(t, tc.addrs...)
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			for i := 0; i < runs; i++ {
				orderRun(t, s, env, port, i, 1)
			}
			got := accepted(srvs)
			t.Logf("connections to ::1, 127.0.0.1, 127.0.0.2: %v", got)
			if got[0] != tc.v6 || got[0]+got[1]+got[2] != runs {
				t.Errorf("connections to ::1, 127.0.0.1, 127.0.0.2: %v, want %d of %d to ::1", got, tc.v6, runs)
			}
		})
	}
}

// TestDnewslinkReconnectKeepsAddress: one dnewslink that connects again stays with the address
// that worked. The peer listens on 127.0.0.1, 127.0.0.2 and 127.0.0.3. Input: one dnewslink with
// 12 queue files (-N 12, a new connection for each). Expected: 12 connections, all to one
// address. Passes before the change too (guard).
func TestDnewslinkReconnectKeepsAddress(t *testing.T) {
	addrs := []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"}
	srvs, port := orderPeers(t, addrs...)
	env, _ := gaiShimEnv(t, addrs...)
	s := NewSite(t, SiteOptions{NoStart: true})
	dnlSpool(t, s)
	const files = 12
	orderRun(t, s, env, port, 0, files)
	got, all := accepted(srvs), false
	t.Logf("connections to %v: %v", addrs, got)
	for _, n := range got {
		all = all || n == files
	}
	if !all {
		t.Errorf("connections to %v: %v, want all %d to one address", addrs, got, files)
	}
}
