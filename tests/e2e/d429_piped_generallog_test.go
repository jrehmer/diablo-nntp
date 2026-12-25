package e2e

// D-429: dreaderd with a piped general log (path_generallog |prog). The master reaps its children
// with wait3(), and the log program is one of them that is not a reader, feed or DNS process.
// The master keeps its log program when it forks (D-580), so it meets the program only when that
// ends on its own.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// d429Other is the start of the line the master logs for a child that is not one of its
// reader, feed or DNS processes.
const d429Other = "not a reader, feed or DNS process, ended ("

// d429LogProgram writes a log program into dir that appends its input to dir/piped.log, and
// returns the program and the log.
func d429LogProgram(t *testing.T, dir string) (string, string) {
	t.Helper()
	log := filepath.Join(dir, "piped.log")
	return pgpvScript(t, dir, "logprog", "exec cat >> "+log), log
}

// d429StartWrapped starts dreaderd of s through wrapper (a program that sets a signal's
// handling and execs the rest of its arguments).
func d429StartWrapped(t *testing.T, s *Site, wrapper string) {
	t.Helper()
	_, port, _ := strings.Cut(s.Addr, ":")
	o := readerProc(s, "[127.0.0.1]:"+port)
	o.Args = append(append([]string{o.Path}, o.Args...), "-b", listenFDArg)
	o.Path = wrapper
	s.Proc = startOnListener(t, listenOn(t, s), o, s)
}

// d429Site writes a reader site (readerforks 1) whose general log is the program prog, and
// does not start dreaderd.
func d429Site(t *testing.T, prog string) *Site {
	t.Helper()
	_, spool := spoolStore(t)
	return NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
		Config: map[string]string{"path_generallog": "|" + prog, "readerforks": "1"}})
}

// d429Session checks that dreaderd of s greets a reader and answers QUIT.
func d429Session(t *testing.T, s *Site) {
	t.Helper()
	c := s.Reader(t)
	c.ExpectCmd(205, "QUIT")
}

// d429Read returns the piped log.
func d429Read(log string) string {
	b, _ := os.ReadFile(log)
	return string(b)
}

// d429Logs waits until the piped log has want, with a reader session every half second so
// that the master goes through its loop (and reaps its children); dreaderd must serve each.
func d429Logs(t *testing.T, s *Site, log, want string, within time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(500 * time.Millisecond) {
		d429Session(t, s)
		if strings.Contains(d429Read(log), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the piped general log has no %q after %v:\n%s", want, within, d429Read(log))
		}
	}
}

// TestReaderPipedGeneralLog (D-429): dreaderd with path_generallog |prog, a log program the test
// writes, starts, serves readers and writes its general log through the program.
//   - default handling: the reader's "connect(" line is in the log; the master meets no child
//     it does not know (no "not a reader, feed or DNS process" line). Fails on 9d6959ef:
//     dreaderd exits at startup ("main loop, wait3() pid N, pid is not known to me!").
//   - SIGCHLD ignored: dreaderd started through the C wrapper of TestPgpverifySigchldIgnored;
//     the same as default handling. Passes on 9d6959ef too (a control).
func TestReaderPipedGeneralLog(t *testing.T) {
	t.Run("default handling", func(t *testing.T) {
		prog, log := d429LogProgram(t, t.TempDir())
		s := d429Site(t, prog)
		pgpvStartReader(t, s)
		d429Logs(t, s, log, "connect(", 15*time.Second)
		d429Session(t, s)
		time.Sleep(time.Second)
		d429Session(t, s)
		if strings.Contains(d429Read(log), d429Other) {
			t.Errorf("the master met a child it does not know:\n%s", d429Read(log))
		}
	})

	t.Run("SIGCHLD ignored", func(t *testing.T) {
		wrapper := pgpvIgnoreChldWrapper(t)
		prog, log := d429LogProgram(t, t.TempDir())
		s := d429Site(t, prog)
		d429StartWrapped(t, s, wrapper)
		d429Logs(t, s, log, "connect(", 15*time.Second)
		d429Session(t, s)
		time.Sleep(time.Second)
		d429Session(t, s)
		if strings.Contains(d429Read(log), d429Other) {
			t.Errorf("the master met a child it does not know:\n%s", d429Read(log))
		}
	})
}

// TestReaderLogProgramNoSocket (D-584): the log program of dreaderd's master has ended and is
// started again, when the master logs a client that connects. The program does not hold that
// client's connection: each client that says QUIT sees its connection closed. Nor does it hold
// the control socket when dreaderd has ended. On Linux the test also looks at the log programs of
// the master and of its processes: none of them has a socket open.
func TestReaderLogProgramNoSocket(t *testing.T) {
	dir := t.TempDir()
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+filepath.Join(dir, "prog.")+"$PPID", "trap '' INT", "cat > /dev/null", "exec sleep 60")
	s := d429Site(t, prog)
	pgpvStartReader(t, s)
	pid := func() int {
		b, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("prog.%d", s.Proc.Pid())))
		p, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		return p
	}
	session := func() {
		t.Helper()
		nc, err := net.DialTimeout("tcp", s.Addr, testkit.Deadline())
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		if _, err := nc.Write([]byte("QUIT\r\n")); err != nil {
			t.Fatal(err)
		}
		if text, eof := readToEOF(nc, 5*time.Second); !eof {
			t.Fatalf("the connection is still open 5 seconds after QUIT (%q)", text)
		}
	}
	testkit.WaitFor(t, 10*time.Second, "the master's log program", func() bool { session(); return pid() > 0 })
	first := pid()
	if err := syscall.Kill(first, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	programs := func() (pids []int) {
		m, _ := filepath.Glob(filepath.Join(dir, "prog.*"))
		for _, p := range m {
			b, _ := os.ReadFile(p)
			if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); n > 0 && syscall.Kill(n, 0) == nil {
				pids = append(pids, n)
			}
		}
		return pids
	}
	t.Cleanup(func() {
		for _, p := range programs() {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	})
	testkit.WaitFor(t, 30*time.Second, "a new log program", func() bool { session(); time.Sleep(200 * time.Millisecond); return pid() != first })
	session()
	if runtime.GOOS == "linux" {
		pids := programs()
		if len(pids) < 2 {
			t.Errorf("log programs: %v, want the master's and one of a reader process", pids)
		}
		for _, p := range pids {
			fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", p))
			for _, fd := range fds {
				if to, _ := os.Readlink(fd); strings.HasPrefix(to, "socket:") {
					t.Errorf("log program %d (the master's is %d) has a socket open: %s", p, pid(), fd)
				}
			}
		}
	}
	s.Run(t, "drcmd", "exit")
	testkit.WaitFor(t, 15*time.Second, "the end of dreaderd", func() bool { return syscall.Kill(s.Proc.Pid(), 0) != nil })
	if err := syscall.Kill(pid(), 0); err != nil {
		t.Fatalf("the log program ended with dreaderd: %v", err)
	}
	if c, err := net.Dial("unix", filepath.Join(s.Dir, "run", ".dreadersock")); err == nil {
		c.Close()
		t.Error("dreaderd has ended, its control socket still takes connections")
	}
}

// TestReaderDetachedLogProgram (D-580): dreaderd is started without -d, and a line of diablo.config
// is logged before it detaches, so the first log program is a child of the process that ends. The
// master has a program of its own then: when that ends, the master notices it and starts another
// one, which gets the lines that follow.
func TestReaderDetachedLogProgram(t *testing.T) {
	dir := t.TempDir()
	// each program has a file of its own, named after its parent and itself
	prog := pgpvScript(t, dir, "logprog", "exec cat > "+filepath.Join(dir, "log.")+"$PPID.$$")
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
		Config: map[string]string{"path_generallog": "|" + prog, "readerforks": "1", "path_dnntpspool": "%s/dnntpspool.ctl"}})
	o := readerProc(s, s.Addr)
	cmd := exec.Command(o.Path, o.Args[1:]...) // without -d
	cmd.Env, cmd.Dir = append(os.Environ(), o.Env...), o.Dir
	if out, code := runInit(t, cmd); code != 0 {
		t.Fatalf("dreaderd: exit %d\n%s", code, out)
	}
	master := readMainPid(t, s)
	t.Cleanup(func() {
		_ = syscall.Kill(master, syscall.SIGTERM)
		for i := 0; i < 100 && syscall.Kill(master, 0) == nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		_ = syscall.Kill(master, syscall.SIGKILL)
	})
	// own returns the pid of a program of the master that has the text, except the one given
	own := func(text string, except int) (pid int) {
		m, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("log.%d.*", master)))
		for _, p := range m {
			if n, _ := strconv.Atoi(p[strings.LastIndex(p, ".")+1:]); n != except && strings.Contains(d429Read(p), text) {
				pid = n
			}
		}
		return pid
	}
	var first int
	testkit.WaitFor(t, 10*time.Second, "a log program of the master with \"Listening on\"", func() bool {
		first = own("Listening on", 0)
		return first > 0
	})
	if err := syscall.Kill(first, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 30*time.Second, "another log program of the master with its later lines", func() bool {
		d429Session(t, s)
		time.Sleep(300 * time.Millisecond)
		return own(d429MasterLine, first) > 0
	})
}

// lateLogProgSource waits for the socket pair of the first DNS worker. Then the log program, whose
// name did not exist, is put in place ($LATEPROG.off becomes $LATEPROG), and the clock goes on by
// 20 seconds: the next log line starts the program.
const lateLogProgSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/socket.h>
#include <time.h>

static int ahead;

time_t time(time_t *t)
{
	struct timespec ts;

	clock_gettime(CLOCK_REALTIME, &ts);
	ts.tv_sec += ahead;
	if (t)
		*t = ts.tv_sec;
	return ts.tv_sec;
}

int socketpair(int domain, int type, int protocol, int sv[2])
{
	static int (*real)(int, int, int, int *);
	int r;

	if (!real)
		real = (int (*)(int, int, int, int *))dlsym(RTLD_NEXT, "socketpair");
	r = real(domain, type, protocol, sv);
	if (r == 0 && type == SOCK_SEQPACKET && !ahead) {
		char off[4096];
		const char *prog = getenv("LATEPROG");

		snprintf(off, sizeof(off), "%s.off", prog);
		if (rename(off, prog) == 0)
			ahead = 20;
	}
	return r;
}
`

// TestReaderLogProgramNoPair (D-584): the log program starts at the line about the DNS workers, when
// dreaderd has just made the pair of sockets for the first one. The program has no socket open.
func TestReaderLogProgramNoPair(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/<pid>/fd (Linux)")
	}
	dir := t.TempDir()
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+filepath.Join(dir, "prog.")+"$PPID", "exec cat > "+filepath.Join(dir, "log.")+"$PPID")
	if err := os.Rename(prog, prog+".off"); err != nil {
		t.Fatal(err)
	}
	s := d429Site(t, prog)
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "lateprog", lateLogProgSource)), "LATEPROG="+prog)
	pgpvStartReader(t, s)
	line := "DNS worker IPC uses"
	testkit.WaitFor(t, 10*time.Second, "the line about the DNS workers in the program's file", func() bool {
		return strings.Contains(d429Read(filepath.Join(dir, fmt.Sprintf("log.%d", s.Proc.Pid()))), line)
	})
	if log := d429Read(filepath.Join(dir, fmt.Sprintf("log.%d", s.Proc.Pid()))); !strings.Contains(strings.SplitN(log, "\n", 2)[0], line) {
		t.Fatalf("the program did not start at the line %q:\n%s", line, log)
	}
	b, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("prog.%d", s.Proc.Pid())))
	fds, _ := filepath.Glob("/proc/" + strings.TrimSpace(string(b)) + "/fd/*")
	if len(fds) == 0 {
		t.Fatalf("no open files of the log program %q", b)
	}
	for _, fd := range fds {
		if to, _ := os.Readlink(fd); strings.HasPrefix(to, "socket:") {
			t.Errorf("the log program has a socket open: %s", fd)
		}
	}
}

// d429MasterLine is the line dreaderd's master logs for each reader session.
const d429MasterLine = " dreaderd: connect to DEFAULT from "

// TestReaderPipedGeneralLogProgramEnds: the log program the master of dreaderd writes its
// general log to (path_generallog |prog) ends on its own (the test stops it with SIGTERM), and
// the master reaps it. The master then no longer writes into that program's pipe: its general
// log goes to syslog for about ten seconds, then the master starts the log program again, and
// its "connect to DEFAULT from" line of a later reader session is in the piped log. The log
// program the test writes puts its pid into prog.<parent pid>, which names the master's
// program.
//
// Fails on 2bd31622: the master keeps the pipe of the program that ended and writes its lines
// into it, so none of them reaches the log.
func TestReaderPipedGeneralLogProgramEnds(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "piped.log")
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+filepath.Join(dir, "prog.")+"$PPID", "exec cat >> "+log)
	s := d429Site(t, prog)
	pgpvStartReader(t, s)

	// two sessions logged by the master: its forks are done and its program runs
	for deadline := time.Now().Add(15 * time.Second); strings.Count(d429Read(log), d429MasterLine) < 2; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the piped general log has fewer than two %q lines:\n%s", d429MasterLine, d429Read(log))
		}
		d429Session(t, s)
	}
	b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("prog.%d", s.Proc.Pid())))
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || p <= 0 {
		t.Fatalf("pid of the master's log program: %q (%v)", b, err)
	}
	if err := syscall.Kill(p, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM to the master's log program %d: %v", p, err)
	}
	// reader sessions take the master through its loop, where it reaps the program
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(p, 0) == nil; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the master's log program %d was not reaped within 10s", p)
		}
		d429Session(t, s)
	}

	from := len(d429Read(log))
	for deadline := time.Now().Add(25 * time.Second); ; time.Sleep(time.Second) {
		d429Session(t, s)
		if strings.Contains(d429Read(log)[from:], d429MasterLine) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q line in the piped general log in the 25s after the master's log program %d ended:\n%s",
				d429MasterLine, p, d429Read(log))
		}
	}
}

// TestReaderPipedGeneralLogProgramReadsNoMore (D-656): the first log program of each process of
// dreaderd closes its input at once and ends after 12 seconds. The lines of that time are in syslog
// (a preloaded syslog() writes to a file), those of the master and of the reader process, and each
// has the name of its process, also after a look at the program that still runs. The master knows its
// program when that ends, and starts the next one, which has the later lines. Before, the lines of
// the reader process were lost, and those of the master until its program ended.
func TestReaderPipedGeneralLogProgramReadsNoMore(t *testing.T) {
	so := preloadShim(t, "syslogfile", syslogFileSource)
	dir := t.TempDir()
	log, sys := filepath.Join(dir, "piped.log"), filepath.Join(dir, "syslog")
	s := d429Site(t, pgpvScript(t, dir, "logprog", "[ -e "+dir+"/pid.$PPID ] && exec cat >> "+log,
		"echo $$ > "+dir+"/pid.$PPID", "exec <&-", "sleep 12"))
	s.Env = append(s.Env, lockFaultEnv(so), "SYSLOG_FILE="+sys)
	pgpvStartReader(t, s)
	d429Logs(t, s, log, d429MasterLine, 40*time.Second)

	pid := strings.TrimSpace(d429Read(filepath.Join(dir, fmt.Sprintf("pid.%d", s.Proc.Pid()))))
	lines := "\n" + d429Read(sys)
	for _, want := range []string{" (pid " + pid + ") still runs but reads no more lines", "\ndreaderd: connect to DEFAULT from ", "\nreader: 127.0.0.1 "} {
		if !strings.Contains(lines, want) {
			t.Errorf("syslog does not have %q:\n%.4000s", want, lines)
		}
	}
	for _, bad := range []string{d429Other, "\n: "} { // a program that the master does not know; a line without a name
		if strings.Contains(lines, bad) {
			t.Errorf("syslog has %q:\n%.4000s", bad, lines)
		}
	}
}
