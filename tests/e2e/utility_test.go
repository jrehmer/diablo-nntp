package e2e

import (
	"bufio"
	"context"
	"errors"
	"github.com/go-while/nntp-testkit/fakeserver"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// oneLineServer answers on 127.0.0.1 like an NNTP server whose commands all have one-line
// replies: 200 greeting, 111 for DATE, 211 for GROUP, 205 for QUIT, 500 otherwise.
func oneLineServer(t *testing.T) (port int) {
	t.Helper()
	return fakeserver.New(t, fakeserver.Options{Greeting: "200 fake server ready",
		Handler: fakeserver.LineHandler(func(_ *fakeserver.Conn, line string) ([]string, bool) {
			switch strings.ToUpper(strings.Fields(line + " x")[0]) {
			case "DATE":
				return []string{"111 20261026120000"}, false
			case "GROUP":
				return []string{"211 1 1 1 e2e.test"}, false
			case "QUIT":
				return []string{"205 bye"}, true
			}
			return []string{"500 what?"}, false
		})}).Port()
}

// TestDclientOneLineReply: dclient returns after commands with a one-line reply, given on
// the command line or on stdin. Before the fix it waited for a "." line after every reply
// and hung after DATE or GROUP.
func TestDclientOneLineReply(t *testing.T) {
	dclient := filepath.Join(bin(t), "dclient")
	if _, err := os.Stat(dclient); err != nil {
		t.Skipf("no dclient in %s", bin(t))
	}
	port := strconv.Itoa(oneLineServer(t))
	run := func(stdin string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, dclient, append([]string{"-p", port, "127.0.0.1"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("dclient %v hung after a one-line reply; output so far:\n%s", args, out)
		}
		if err != nil {
			t.Fatalf("dclient %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if out := run("", "DATE"); !strings.Contains(out, "111 20261026120000") {
		t.Errorf("dclient DATE: no 111 reply in %q", out)
	}
	out := run("GROUP e2e.test\nDATE\n")
	if !strings.Contains(out, "211 1 1 1 e2e.test") || !strings.Contains(out, "111 ") {
		t.Errorf("dclient with GROUP and DATE on stdin: %q", out)
	}
}

// TestPlockExitStatus: plock returns the exit status of the command it runs (before: 0).
func TestPlockExitStatus(t *testing.T) {
	plock := filepath.Join(bin(t), "plock")
	if _, err := os.Stat(plock); err != nil {
		t.Skipf("no plock in %s", bin(t))
	}
	lock := filepath.Join(t.TempDir(), "lock")
	for want, cmd := range map[int]string{0: "true", 3: "exit 3"} {
		err := exec.Command(plock, lock, cmd).Run()
		got := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("plock %q: %v", cmd, err)
		}
		if got != want {
			t.Errorf("plock %q: exit status %d, want %d", cmd, got, want)
		}
	}
}

// TestDhisbenchNeedsScratchHistory: dhisbench refuses to add its made-up entries to the
// configured dhistory; with -f it adds to the given file (before: it wrote into dhistory).
func TestDhisbenchNeedsScratchHistory(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	out, err := s.TryRun("dhisbench", "-af", "1", "-ac", "10")
	if err == nil || !strings.Contains(out, "scratch history file") {
		t.Errorf("dhisbench adds without -f: err=%v, output %q; want a refusal", err, out)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "dhistory")); err == nil {
		t.Errorf("dhisbench created or wrote the site's dhistory")
	}
	scratch := filepath.Join(t.TempDir(), "dhistory.bench")
	out = s.Run(t, "dhisbench", "-af", "1", "-ac", "10", "-f", scratch, "-m", scratch+".map")
	if !strings.Contains(out, "adds per second") {
		t.Errorf("dhisbench -f: %q", out)
	}
}

// TestDhisbenchLookups (D-697): the lookups of dhisbench walk the chains of the history. Before,
// each one that met an entry failed there (it gave no place for the record), with "dhistory file
// corrupted on lookup" in the log and a second of sleep in the time measured. 1000 lookups of
// made-up ids meet some of the 20000 entries: 7 in 100 table entries of hsize 256k are in use.
func TestDhisbenchLookups(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	scratch := filepath.Join(t.TempDir(), "dhistory.bench")
	s.Run(t, "dhisbench", "-af", "1", "-ac", "20000", "-f", scratch, "-m", scratch+".map")
	out := s.Run(t, "dhisbench", "-lf", "1", "-lc", "1000", "-f", scratch, "-m", scratch+".map")
	if !strings.Contains(out, "Lookups: 1000\n") {
		t.Errorf("dhisbench -lf 1 -lc 1000: %q", out)
	}
	if log := generalLog(s); strings.Contains(log, "corrupted") {
		t.Errorf("the lookups could not read the history:\n%s", log)
	}
}

// TestDclientListExtensions: dclient reads the whole 202 reply of LIST EXTENSIONS up to the
// dot line. Before, 202 was not known as multi-line and the lines after it were lost.
func TestDclientListExtensions(t *testing.T) {
	dclient := filepath.Join(bin(t), "dclient")
	if _, err := os.Stat(dclient); err != nil {
		t.Skipf("no dclient in %s", bin(t))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.Write([]byte("200 fake server ready\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					switch strings.ToUpper(strings.Fields(line + " x")[0]) {
					case "LIST":
						c.Write([]byte("202 Extensions supported:\r\nHDR\r\nOVER\r\n.\r\n"))
					case "QUIT":
						c.Write([]byte("205 bye\r\n"))
						return
					default:
						c.Write([]byte("500 what?\r\n"))
					}
				}
			}(c)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, dclient, "-p", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), "127.0.0.1", "LIST EXTENSIONS")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dclient LIST EXTENSIONS: %v\n%s", err, out)
	}
	for _, want := range []string{"202 ", "HDR", "OVER"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("dclient LIST EXTENSIONS: no %q in %q", want, out)
		}
	}
}

// TestPlockCommandNotRun (D-726): plock does not report success when the command never ran,
// because it could not fork or could not execute the shell.
func TestPlockCommandNotRun(t *testing.T) {
	plock := filepath.Join(bin(t), "plock")
	if _, err := os.Stat(plock); err != nil {
		t.Skipf("no plock in %s", bin(t))
	}
	dir := t.TempDir()
	lock, mark := filepath.Join(dir, "lock"), filepath.Join(dir, "ran")
	t.Run("fork", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("the process limit does not hold for root")
		}
		// the limit is -u in most shells and -p in dash
		cmd := exec.Command("/bin/sh", "-c", `ulimit -u 1 2>/dev/null || ulimit -p 1 || exit 99; exec "$0" "$@"`,
			plock, lock, "echo > '"+mark+"'")
		out, err := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code == 99 {
			t.Skip("the shell cannot set a process limit")
		} else if code != 1 {
			t.Errorf("plock that cannot fork: %v, want exit status 1\n%s", err, out)
		}
		if _, err := os.Stat(mark); err == nil {
			t.Fatalf("the process limit did not stop the fork\n%s", out)
		}
	})
	t.Run("exec", func(t *testing.T) {
		if runtime.GOOS != "linux" || os.Getpagesize() != 4096 {
			t.Skip("needs the Linux limit on the length of one argument, 32 pages")
		}
		// each argument fits, the line that plock joins of them for sh -c does not
		long := strings.Repeat("x", 100000)
		out, err := exec.Command(plock, lock, "true", long, long).CombinedOutput()
		if err == nil {
			t.Errorf("plock that cannot execute the shell: exit status 0\n%.200s", out)
		}
	})
}
