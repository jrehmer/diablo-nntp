package e2e

// D-429: dreaderd with a piped general log (path_generallog |prog). ForkPipe() closes the
// general log before each fork (CloseLog(NULL, 1)), which stops the log program; the master
// reaps its children with wait3(). CloseLog() waits a short time for the program it stopped,
// and the master logs and skips a child that is not one of its reader, feed or DNS processes.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// d429Other is the start of the line the master logs for a child that is not one of its
// reader, feed or DNS processes.
const d429Other = "not a reader, feed or DNS process, ended ("

// d429LogProgram writes a log program into dir that appends its input to dir/piped.log, and
// returns the program and the log. With slow, it exits a second after the end of its input,
// later than CloseLog() waits for it (when SIGINT does not stop it).
func d429LogProgram(t *testing.T, dir string, slow bool) (string, string) {
	t.Helper()
	log := filepath.Join(dir, "piped.log")
	if slow {
		return pgpvScript(t, dir, "logprog", "cat >> "+log, "sleep 1"), log
	}
	return pgpvScript(t, dir, "logprog", "exec cat >> "+log), log
}

// d429IgnoreIntSource is a wrapper that runs its arguments with SIGINT ignored, which exec
// keeps, as a non-interactive shell does for a program it starts in the background. dreaderd
// leaves SIGINT alone, so its log programs then ignore it too.
const d429IgnoreIntSource = `#include <signal.h>
#include <unistd.h>

int
main(int ac, char **av)
{
    (void)ac;
    signal(SIGINT, SIG_IGN);
    execv(av[1], av + 1);
    return 127;
}
`

// d429IgnoreIntWrapper compiles d429IgnoreIntSource and returns the program's path (needs cc;
// skipped with E2E_NO_CC=1, see shimCC).
func d429IgnoreIntWrapper(t *testing.T) string {
	t.Helper()
	cc := shimCC(t)
	wrapper := filepath.Join(t.TempDir(), "ignoreint")
	if err := os.WriteFile(wrapper+".c", []byte(d429IgnoreIntSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-o", wrapper, wrapper+".c").CombinedOutput(); err != nil {
		t.Fatalf("compiling the SIGINT wrapper: %v\n%s", err, out)
	}
	return wrapper
}

// d429StartWrapped starts dreaderd of s through wrapper (a program that sets a signal's
// handling and execs the rest of its arguments).
func d429StartWrapped(t *testing.T, s *Site, wrapper string) {
	t.Helper()
	_, port, _ := strings.Cut(s.Addr, ":")
	o := readerProc(s, "[127.0.0.1]:"+port)
	o.Args = append(append([]string{o.Path}, o.Args...), "-b", listenFDArg)
	o.Path = wrapper
	s.Proc = startOnListener(t, listenOn(t, s.Addr), o, s.Addr)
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
//   - log program outlives CloseLog: dreaderd started with SIGINT ignored (through a C wrapper
//     the test compiles), so its log programs ignore the SIGINT of CloseLog(); the program exits
//     a second after the end of its input, later than CloseLog() waits. The master reaps it,
//     logs "process N, not a reader, feed or DNS process, ended (exit status 0)" and goes on
//     serving. Fails on 9d6959ef (the master exits).
//   - SIGCHLD ignored: dreaderd started through the C wrapper of TestPgpverifySigchldIgnored;
//     the same as default handling. Passes on 9d6959ef too (a control).
func TestReaderPipedGeneralLog(t *testing.T) {
	t.Run("default handling", func(t *testing.T) {
		prog, log := d429LogProgram(t, t.TempDir(), false)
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

	t.Run("log program outlives CloseLog", func(t *testing.T) {
		wrapper := d429IgnoreIntWrapper(t)
		prog, log := d429LogProgram(t, t.TempDir(), true)
		s := d429Site(t, prog)
		d429StartWrapped(t, s, wrapper)
		d429Logs(t, s, log, d429Other+"exit status 0)", 30*time.Second)
		d429Logs(t, s, log, "connect(", 15*time.Second)
	})

	t.Run("SIGCHLD ignored", func(t *testing.T) {
		wrapper := pgpvIgnoreChldWrapper(t)
		prog, log := d429LogProgram(t, t.TempDir(), false)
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
