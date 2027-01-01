package e2e

import (
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/proc"
)

// TestFeederRaisesDescriptorLimit (D-747): the master holds a pipe for each session. With a soft
// limit of 40 open files and a higher hard limit diablo raises the soft one and serves 60 peer
// connections at once. It raises it to the hard limit, but not past MAXFDS: 1024 on Linux, at most
// 4096 elsewhere. With a hard limit of 40, which is what DIABLO_NOFILE of diablo-ctl.conf
// sets ("ulimit -n" without -S), it keeps to that.
func TestFeederRaisesDescriptorLimit(t *testing.T) {
	const limit, conns = 40, 60
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		t.Fatal(err)
	}
	hard := uint64(rl.Max)
	if hard < 2*conns {
		t.Skipf("the hard limit of open files is %d here, too low for %d connections", hard, conns)
	}
	for _, tc := range []struct{ name, ulimit string }{
		{"soft", "ulimit -S -n 40"},
		{"hard", "ulimit -n 40"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Setup: PrimeHostCache})
			l := listenOn(t, s)
			s.Proc = startOnListener(t, l, proc.Options{
				Path: "/bin/sh",
				Args: []string{"-c", tc.ulimit + ` && exec "$0" "$@"`, filepath.Join(s.Bin, "diablo"),
					"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "-b", listenFDArg, "server"},
				Env: s.Env,
				Dir: s.Dir,
			}, s)
			t.Cleanup(func() { s.shutdown(t) })

			served := 0
			var open []net.Conn
			for range conns {
				nc, r := dialPeerRaw(t, s)
				open = append(open, nc)
				if line, _ := greetingWithin(nc, r, 10*time.Second); strings.HasPrefix(line, "200 ") {
					served++
				}
			}
			_, to, raised := strings.Cut(generalLog(s), "raised the descriptor limit from 40 to ")
			to, _, _ = strings.Cut(to, "\n")
			t.Logf("%d of %d connections served, limit raised: %v %s", served, conns, raised, to)
			if tc.name == "soft" && (served != conns || !raised) {
				t.Errorf("%d of %d connections served, raised logged: %v; want all, true", served, conns, raised)
			}
			n, err := strconv.ParseUint(to, 10, 64)
			if tc.name == "soft" && (err != nil || n > min(hard, 4096) || runtime.GOOS == "linux" && n != min(hard, 1024)) {
				t.Errorf("limit raised to %q with a hard limit of %d; want the hard limit, but not past MAXFDS", to, hard)
			}
			if tc.name == "hard" && (served == 0 || served >= limit || raised) {
				t.Errorf("%d of %d connections served, raised logged: %v; want 1 to %d, false", served, conns, raised, limit-1)
			}
			for _, nc := range open {
				nc.Close()
			}
		})
	}
}
