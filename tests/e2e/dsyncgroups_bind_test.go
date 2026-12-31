package e2e

import (
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// D-597: the last colon of an IPv6 address is not a port separator.
func TestDsyncgroupsBind(t *testing.T) {
	t.Run("bad-brackets", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		for _, bind := range []string{"::1]", "::1]:8000", "[::1", "[::1]extra", "[[::1]", "[]"} {
			out, err := s.TryRun("dsyncgroups", "-B", bind)
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 ||
				!strings.Contains(out, "dsyncgroups -h remotehost") {
				t.Errorf("-B %q: want usage before the host check, got %v:\n%s", bind, err, out)
			}
		}
	})
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			if host == "::1" {
				free6(t, 0)
			}
			binds := []string{host, net.JoinHostPort(host, "0"), "busy"}
			if host == "::1" {
				binds = append(binds, "[::1]")
			}
			for _, bind := range binds {
				t.Run(bind, func(t *testing.T) {
					checkDsyncBind(t, host, bind)
				})
			}
		})
	}
}

func checkDsyncBind(t *testing.T, host, bind string) {
	t.Helper()
	s := NewSite(t, SiteOptions{NoStart: true})
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	peer := dsyncPeer{Active: []string{"e2e.bind 10 1 y"}}
	port := strconv.Itoa(peer.serve(t, ln))
	db := filepath.Join(s.Dir, "new.kp")
	args := []string{"-h", host, "-p", port, "-F", db, "-g", "-B"}
	if bind == "busy" {
		// If the port is ignored, the connection will succeed.
		out, err := s.TryRun("dsyncgroups", append(args, ln.Addr().String())...)
		if err == nil || !strings.Contains(out, "Unable to connect to ") {
			t.Fatalf("want a failed bind to the listening port, got %v:\n%s", err, out)
		}
		return
	}
	out := s.Run(t, "dsyncgroups", append(args, bind)...)
	if live, _, _ := kpRecords(t, db, "e2e.bind"); len(live) != 1 {
		t.Fatalf("e2e.bind missing after sync:\n%s", out)
	}
}
