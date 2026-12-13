package e2e

import (
	"bufio"
	"errors"
	testkit "github.com/go-while/nntp-testkit"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runDetached starts cmd in its own process group in the site directory and, when the test is
// over, kills the whole group (dreaderd's children too) and waits for it, so that nothing writes
// to the site's log directory while the test directory is removed.
//
// The program's stdout and stderr (unless cmd sets them) go to a file, and when the test has
// failed its last 8 KiB are logged with how the program ended. A program that could not start
// says why only there: dreaderd prints "bind: Address already in use" and exits with status 1
// before it opens its general log.
func runDetached(tb testing.TB, s *Site, cmd *exec.Cmd) {
	tb.Helper()
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := os.Create(filepath.Join(tb.TempDir(), "output"))
	if err != nil {
		tb.Fatal(err)
	}
	defer out.Close() // the program has its own descriptor
	if cmd.Stdout == nil {
		cmd.Stdout = out
	}
	if cmd.Stderr == nil {
		cmd.Stderr = out
	}
	if err := cmd.Start(); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		time.Sleep(200 * time.Millisecond) // the killed children are gone for good
		if !tb.Failed() {
			return
		}
		// only the last 8 KiB are read: the program may have written far more. A Seek before
		// the start of a shorter file fails and leaves the offset at 0.
		var b []byte
		if f, err := os.Open(out.Name()); err == nil {
			if off, err := f.Seek(-8192, io.SeekEnd); err == nil && off > 0 {
				b = []byte("[...]\n")
			}
			tail, _ := io.ReadAll(io.LimitReader(f, 8192))
			b = append(b, tail...)
			f.Close()
		}
		// "signal: killed" is this cleanup; an exit status means it ended before
		tb.Logf("%s (pid %d) ended with %v; its output:\n%s", cmd.Path, cmd.Process.Pid, cmd.ProcessState, b)
	})
}

// startReaderNoWait starts dreaderd -d for a reader site (written with NoStart) without
// waiting for a greeting, which a dreaderd without access definitions does not give.
// As startReader, it opens the listening socket on s.Addr itself and hands it to dreaderd
// (-b 3, its first descriptor after stderr). dreaderd used to bind the port itself, only
// after it had started and read its configuration: in that gap a socket of a parallel test
// could take the port, and dreaderd exited with "bind: Address already in use" before it
// logged anything. The gap left is the one startReader has, between NoStart closing the
// site's socket and this listen, and losing the port there fails the test at once.
func startReaderNoWait(tb testing.TB, s *Site) {
	tb.Helper()
	port := s.Addr[strings.LastIndex(s.Addr, ":")+1:]
	l := listenOn(tb, s.Addr)
	defer l.Close()
	f, err := l.File() // a copy of the descriptor, inherited by dreaderd
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close() // dreaderd has its own
	cmd := exec.Command(filepath.Join(s.Bin, "dreaderd"), "-d", "-p", PathHost, "-h", PathHost, "-P", "[127.0.0.1]:"+port, "-b", "3")
	cmd.ExtraFiles = []*os.File{f}
	runDetached(tb, s, cmd)
}

// TestStartReaderNoWaitHoldsPort: once startReaderNoWait returns, the site's port is held by
// the socket dreaderd serves: another socket that tries to listen there (as a site of a
// parallel test could) is refused, and dreaderd greets on the site's address.
//
// The helper starts a wrapper in dreaderd's place that waits at a checkpoint, a FIFO it opens
// to read, and execs dreaderd only once the test has opened the FIFO to write. The test does
// that after the other socket has tried, so the result does not depend on how fast dreaderd
// starts: when the other socket tries, dreaderd has not run yet. Fails on c960b7a0 every
// time: the port was free until dreaderd bound it, so the other socket got it (in a parallel
// run dreaderd then exited with "bind: Address already in use").
//
// The FIFO and the wrapper are made before the site, so that the start follows the site at
// once: NoStart has closed the site's socket, and the port is free until the helper listens.
// The wrapper gets both paths in its environment, so any characters in them are safe.
func TestStartReaderNoWaitHoldsPort(t *testing.T) {
	dir := t.TempDir()
	checkpoint := filepath.Join(dir, "checkpoint")
	tlMkfifo(t, checkpoint)
	wrapper := "#!/bin/sh\n: <\"$E2E_CHECKPOINT\"\nexec \"$E2E_DREADERD\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "dreaderd"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	bin, env := s.Bin, s.Env
	s.Bin = dir // startReaderNoWait starts dir/dreaderd, the wrapper
	s.Env = append(s.Env, "E2E_CHECKPOINT="+checkpoint, "E2E_DREADERD="+filepath.Join(bin, "dreaderd"))
	startReaderNoWait(t, s)
	s.Bin, s.Env = bin, env
	if l, err := net.Listen("tcp", s.Addr); err == nil {
		l.Close()
		t.Fatalf("another socket could listen on %s after startReaderNoWait returned: the port was free", s.Addr)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("listen on %s: %v, want %v", s.Addr, err, syscall.EADDRINUSE)
	}
	// Let the wrapper go on to exec dreaderd. Opened without waiting, the FIFO's write side
	// fails (ENXIO) until the wrapper has opened it to read; it stays open until the test
	// ends, so the wrapper's open returns whenever it wakes.
	var w *os.File
	testkit.WaitFor(t, 10*time.Second, "the wrapper at its checkpoint", func() bool {
		var err error
		w, err = os.OpenFile(checkpoint, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		return err == nil
	})
	defer w.Close()
	if g := waitGreeting(s.Addr, 10*time.Second); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Errorf("greeting on %s: %q, want 200 or 201", s.Addr, g)
	}
}

// readerGreeting dials addr and returns the first line of the answer ("" for none).
func readerGreeting(addr string) string {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return line
}

func generalLog(s *Site) string {
	b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
	return string(b)
}

var badReaderdefNumbers = []string{"maxconnperhost 1x", "idletimeout abc", "maxconn 99999999999", "bytelimit -5",
	"maxconn " + strings.Repeat("0", 39) + "1", "pathcomponents 3" + strings.Repeat(" ", 40) + "junk"}

func accessWith(line string) string {
	return strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    "+line+"\n", 1)
}

// TestReaderdefNumbersValidated (D-161): a readerdef number that is not all digits (or is out
// of range) is logged ("bad value") and makes dreader.access invalid: it is not installed.
// On a first start there is no other access cache, so dreaderd refuses every client and stays
// up; atoi() made
// "abc" 0 and "1x" 1, and dreaderd served with limits the admin never wrote.
func TestReaderdefNumbersValidated(t *testing.T) {
	for _, bad := range badReaderdefNumbers {
		t.Run(strings.ReplaceAll(bad, " ", "_"), func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessWith(bad), NoStart: true,
				Config: map[string]string{"path_generallog": "%s/general.log"}})
			startReaderNoWait(t, s)
			var log string
			testkit.WaitFor(t, 5*time.Second, "bad value in the log", func() bool {
				log = generalLog(s)
				return strings.Contains(log, "bad value")
			})
			if !strings.Contains(log, "'"+strings.Fields(bad)[0]+"'") {
				t.Errorf("the log does not name the option %q:\n%s", bad, log)
			}
			if g := readerGreeting(s.Addr); strings.HasPrefix(g, "200") || strings.HasPrefix(g, "201") {
				t.Errorf("dreaderd with %q in dreader.access gave service: %q", bad, strings.TrimSpace(g))
			}
		})
	}
}

// TestReaderdefNumbersRejectedReload (D-161): a dreader.access that gets a bad number while
// dreaderd runs is refused (logged) and the access cache from before keeps serving.
func TestReaderdefNumbersRejectedReload(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1",
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	if g := readerGreeting(s.Addr); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Fatalf("no service before the change: %q", g)
	}
	s.WriteFile(t, "dreader.access", accessWith("maxconnperhost 1x"))
	// a new connection makes dreaderd look at dreader.access
	var log string
	testkit.WaitFor(t, 10*time.Second, "bad value in the log", func() bool {
		readerGreeting(s.Addr)
		log = generalLog(s)
		return strings.Contains(log, "bad value")
	})
	if g := readerGreeting(s.Addr); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Errorf("after the rejected reload dreaderd answers %q, want the old access cache to serve", g)
	}
}

// TestReaderdefNumberComment (D-161): an inline "# comment" after a readerdef number is a
// comment, as it was with atoi().
func TestReaderdefNumberComment(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessWith("maxconn 50 # at most fifty"),
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	if g := readerGreeting(s.Addr); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Errorf("dreaderd with an inline comment after a number answers %q, want service", g)
	}
	if log := generalLog(s); strings.Contains(log, "bad value") {
		t.Errorf("the comment was read as part of the number:\n%s", log)
	}
}

// TestAccessCacheWithStdinClosed (D-160): with file descriptor 0 closed the first file dreaderd
// opens gets descriptor 0, which is a valid descriptor. The access cache loader took 0 for a
// failed open, did not load the caches and the reader gave no service.
func TestAccessCacheWithStdinClosed(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	port := s.Addr[strings.LastIndex(s.Addr, ":")+1:]
	cmd := exec.Command("/bin/sh", "-c", `exec "$0" "$@" <&-`, filepath.Join(s.Bin, "dreaderd"),
		"-d", "-p", PathHost, "-h", PathHost, "-P", "[127.0.0.1]:"+port)
	runDetached(t, s, cmd)
	var g string
	testkit.WaitFor(t, 10*time.Second, "a greeting", func() bool {
		g = readerGreeting(s.Addr)
		return g != ""
	})
	if !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Errorf("dreaderd started with stdin closed answers %q, want the greeting", g)
	}
}

// TestDserverHostsNumbers (D-162): dserver.hosts numbers are read whole. A flag number that
// overflows and a cache option that is not a number are logged and ignored (the entry keeps
// its defaults) instead of becoming a clamped or a zero value; a good entry is not touched.
func TestDserverHostsNumbers(t *testing.T) {
	_, spool := spoolStore(t)
	host, port, _ := net.SplitHostPort(spool.Addr())
	hosts := "127.0.0.2\ts1p99999999999999\n" +
		"127.0.0.3\ts1p119 cachemin=abc cachemax=12junk\n" +
		host + "\ts1p" + port + "\n"
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dserver.hosts": hosts},
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(205, "QUIT")
	var log string
	testkit.WaitFor(t, 10*time.Second, "the log lines", func() bool {
		log = generalLog(s)
		return strings.Contains(log, "bad number after 'p'") && strings.Contains(log, "cachemin=abc") && strings.Contains(log, "cachemax=12junk")
	})
}
