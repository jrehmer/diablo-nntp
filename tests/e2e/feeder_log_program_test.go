package e2e

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// logProgPid returns the pid that a log program wrote into file.
func logProgPid(file string) (int, bool) {
	b, _ := os.ReadFile(file)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid, err == nil && pid > 0
}

// logProgReaped waits until the main process has waited for these log programs, which have ended.
func logProgReaped(t *testing.T, s *Site, pids ...int) {
	t.Helper()
	testkit.WaitFor(t, 20*time.Second, "the main process to reap its log programs", func() bool {
		s.Dicmd(t, "status") // it looks after each command
		for _, pid := range pids {
			if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	})
}

// TestFeederLogProgramsStartedAgain (D-445): the general, the incoming, the path and the article
// log are programs. Each writes its pid into <log>.<parent pid>, so the test can stop those of the
// main process with SIGTERM. The main process must report each end in syslog (a preloaded syslog()
// writes to a file), and start the program again about ten seconds later: lines for later articles
// are in all four logs. **Fails** on main for the path and the article log.
func TestFeederLogProgramsStartedAgain(t *testing.T) {
	so, dir := preloadShim(t, "syslogfile", syslogFileSource), t.TempDir()
	logs := []struct{ name, line, until string }{ // a part of each line of the main process, and where its lines go
		{"general", "DIABLO uptime=", "logging to syslog"},
		{"incoming", " + <", "logging to syslog"},
		{"path", "Path: ", "its lines are dropped"},
		{"art", " e2e.test\n", "its lines are dropped"},
	}
	sys, conf := filepath.Join(dir, "syslog"), map[string]string{"feederlogfrequency": "1"}
	for _, l := range logs {
		conf["path_"+l.name+"log"] = "|" + pgpvScript(t, dir, l.name+"prog",
			"echo $$ > "+filepath.Join(dir, l.name)+".$PPID", "exec cat >> "+filepath.Join(dir, l.name))
	}
	s := NewSite(t, SiteOptions{Env: []string{lockFaultEnv(so), "SYSLOG_FILE=" + sys}, Config: conf})
	p := s.Peer(t)
	read := func(file string) string { b, _ := os.ReadFile(filepath.Join(dir, file)); return string(b) }
	from := map[string]int{} // where the new lines of each log begin
	logged := func(within time.Duration, when string) {
		t.Helper()
		var missing []string
		if !outqWithin(within, func() bool { // an article, and has each log a new line? If not, the next one
			feedQueueArticle(t, p)
			return outqWithin(3*time.Second, func() bool {
				missing = nil
				for _, l := range logs {
					if !strings.Contains(read(l.name)[from[l.name]:], l.line) {
						missing = append(missing, l.name)
					}
				}
				return missing == nil
			})
		}) {
			t.Fatalf("%s: no line of the main process in the logs %q; syslog:\n%s", when, missing, read("syslog"))
		}
	}
	logged(20*time.Second, "at the start")

	var pids []int
	for _, l := range logs {
		pid, ok := logProgPid(filepath.Join(dir, fmt.Sprintf("%s.%d", l.name, s.Proc.Pid())))
		if !ok {
			t.Fatalf("no pid of the program of the %s log", l.name)
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			t.Fatalf("SIGTERM to the program of the %s log: %v", l.name, err)
		}
		pids = append(pids, pid)
	}
	logProgReaped(t, s, pids...)
	for i, l := range logs {
		from[l.name] = len(read(l.name))
		if want := fmt.Sprintf("log program %s (pid %d) ended (signal %d), %s until it is started again",
			filepath.Join(dir, l.name+"prog"), pids[i], syscall.SIGTERM, l.until); !outqWithin(2*time.Second, func() bool {
			return strings.Contains(read("syslog"), want)
		}) {
			t.Errorf("syslog does not have %q:\n%s", want, read("syslog"))
		}
	}
	logged(30*time.Second, "after the programs have ended")
}

// TestFeederLogProgramReadsNoMore (D-743): the path and the article log are programs that close their
// input after one line and run on. Syslog must have one line for each, at a later article. After
// "dicmd flush" the program is started again and gets the next line. **Fails** on main: the lines of
// both logs are lost and nothing says so.
func TestFeederLogProgramReadsNoMore(t *testing.T) {
	so, dir := preloadShim(t, "syslogfile", syslogFileSource), t.TempDir()
	sys, conf, logs := filepath.Join(dir, "syslog"), map[string]string{}, []string{"path", "art"}
	for _, l := range logs {
		file := filepath.Join(dir, l)
		conf["path_"+l+"log"] = "|" + pgpvScript(t, dir, l+"prog", "echo $$ >> "+file+".starts",
			"read -r l", "echo \"$l\" >> "+file, "exec <&-", "echo closed >> "+file+".closed", "exec sleep 60")
	}
	s := NewSite(t, SiteOptions{Env: []string{lockFaultEnv(so), "SYSLOG_FILE=" + sys}, Config: conf})
	p := s.Peer(t)
	read := func(file string) string { b, _ := os.ReadFile(filepath.Join(dir, file)); return string(b) }
	both := func(within time.Duration, ok func(l string) bool) bool {
		return outqWithin(within, func() bool { return ok(logs[0]) && ok(logs[1]) })
	}
	feedQueueArticle(t, p)
	if !both(10*time.Second, func(l string) bool { return read(l+".closed") != "" }) {
		t.Fatal("the log programs have not read a line")
	}
	report := map[string]string{}
	for _, l := range logs {
		report[l] = fmt.Sprintf("log program %s (pid %s) reads no more lines, they are dropped until it is started again",
			filepath.Join(dir, l+"prog"), strings.TrimSpace(read(l+".starts")))
	}
	for i := 0; i < 3; i++ {
		feedQueueArticle(t, p)
	}
	if !both(10*time.Second, func(l string) bool { return strings.Contains(read("syslog"), report[l]) }) {
		t.Errorf("syslog does not have %q:\n%s", report, read("syslog"))
	}
	feedQueueArticle(t, p)
	s.Dicmd(t, "flush")
	for _, l := range logs {
		if n := strings.Count(read("syslog"), report[l]); n > 1 {
			t.Errorf("syslog has %q %d times, want once", report[l], n)
		}
	}
	feedQueueArticle(t, p)
	if !both(10*time.Second, func(l string) bool { return strings.Count(read(l), "\n") == 2 }) {
		t.Errorf("no line in both logs after dicmd flush: %q, %q", read(logs[0]), read(logs[1]))
	}
}

// pidAgainSource is preloaded into diablo: the first child it starts after one that ended with exit
// status 7 has the pid of that one, for all that fork(), wait3() and waitpid() tell diablo. A
// waitpid() for this pid takes the end of that child, as one just at its end does.
const pidAgainSource = `
#include <dlfcn.h>
#include <sys/types.h>
#include <sys/resource.h>
#include <sys/wait.h>

#ifdef __sun
#define ANY_CHILD 0	/* wait4() there: -1 is the process group 1 */
#else
#define ANY_CHILD -1
#endif

static pid_t old;	/* the pid of the child with exit status 7 */
static pid_t now;	/* the child that has it now; -1: it has ended */

pid_t
fork(void)
{
    pid_t pid = ((pid_t (*)(void))dlsym(RTLD_NEXT, "fork"))();

    if (pid > 0 && old > 0 && now == 0) {
	now = pid;
	return old;
    }
    return pid;
}

pid_t
wait3(int *status, int options, struct rusage *ru)
{
    pid_t pid = wait4(ANY_CHILD, status, options, ru);

    if (pid > 0 && pid == now) {
	now = -1;
	return old;
    }
    if (pid > 0 && old == 0 && WIFEXITED(*status) && WEXITSTATUS(*status) == 7)
	old = pid;
    return pid;
}

pid_t
waitpid(pid_t pid, int *status, int options)
{
    if (pid > 0 && pid == old && now > 0) {
	(void)wait4(now, status, 0, NULL);
	now = -1;
	return pid;
    }
    return wait4(pid == -1 ? ANY_CHILD : pid, status, options, NULL);
}
`

// TestFeederLogProgramPidAgain (D-445): the program of the incoming log ends after one line, and the
// next rebuild of the host cache gets its pid (pidAgainSource). It waits for diablo.hosts, a fifo,
// while the next article is logged. When it has ended, a later diablo.hosts must be read too.
// **Fails** on main: the line of that article takes the exit status of the rebuild, so the main
// process waits for its end for ever and never makes the host cache again.
func TestFeederLogProgramPidAgain(t *testing.T) {
	so, dir := preloadShim(t, "pidagain", syslogFileSource+pidAgainSource), t.TempDir()
	pidFile, sys := filepath.Join(dir, "pid"), filepath.Join(dir, "syslog")
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+pidFile, "read -r l", `echo "$l" >> `+sys, "exit 7")
	s := NewSite(t, SiteOptions{Env: []string{lockFaultEnv(so), "SYSLOG_FILE=" + sys},
		Config: map[string]string{"path_incominglog": "|" + prog}})
	p := s.Peer(t)
	feedQueueArticle(t, p)
	var pid int
	testkit.WaitFor(t, 10*time.Second, "the log program to start", func() (ok bool) {
		pid, ok = logProgPid(pidFile)
		return ok
	})
	logProgReaped(t, s, pid)

	hosts, cache := filepath.Join(s.Dir, "diablo.hosts"), filepath.Join(s.Dir, "dhosts.cache")
	tlMkfifo(t, hosts)
	var fifo *os.File
	testkit.WaitFor(t, 30*time.Second, "the rebuild of the host cache to read diablo.hosts", func() (ok bool) {
		s.Dicmd(t, "status")
		var err error
		fifo, err = os.OpenFile(hosts, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		return err == nil
	})
	defer fifo.Close()
	id := feedQueueArticle(t, p)
	if !outqWithin(10*time.Second, func() bool { b, _ := os.ReadFile(sys); return strings.Contains(string(b), id) }) {
		t.Errorf("the main process does not log the second article while the host cache is made")
	}
	fifo.Close() // the rebuild ends
	if err := os.Remove(hosts); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "diablo.hosts", "127.0.0.3 peer\n")
	if !outqWithin(30*time.Second, func() bool {
		s.Dicmd(t, "status")
		b, _ := os.ReadFile(cache)
		return strings.Contains(string(b), "127.0.0.3")
	}) {
		t.Errorf("the host cache is not made again after a change of diablo.hosts")
	}
	b, _ := os.ReadFile(sys)
	if want := fmt.Sprintf("log program %s (pid %d) ended (exit status 7), logging to syslog", prog, pid); !strings.Contains(string(b), want) {
		t.Errorf("syslog does not have %q:\n%s", want, b)
	}
}
