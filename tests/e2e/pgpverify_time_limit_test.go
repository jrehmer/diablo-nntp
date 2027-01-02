package e2e

// The time limit of PGPSigner() (lib/pgp.c, D-397): a pgpverify that does not end is ended, with
// gpgv and what gpgv started, and the control message is not verified.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// alarmShimSource is an LD_PRELOAD shim. alarm(30), the time limit for pgpverify, is $ALARMSHIM
// seconds; every other alarm stays as it is. With $ALARMSHIM_BLOCK a program starts with SIGALRM
// and SIGTERM blocked. With $ALARMSHIM_REAP SIGALRM comes at the moment waitpid() with WNOHANG has
// got a status, where SIGALRM has a handler. A signal to the process group of a process that was
// waited for is not sent but makes the file "late-signal" in $TMPDIR. With $ALARMSHIM_LATE an
// alarm(0) ends with SIGALRM, as when the time is over while it is being cancelled; not where
// SIGALRM has its default action, which would end the program. With $TERMSHIM=n the nth mkstemp()
// of a program ends with SIGTERM.
const alarmShimSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

typedef unsigned int (*alarm_fn)(unsigned int);
typedef int (*mkstemp_fn)(char *);
typedef int (*kill_fn)(pid_t, int);
typedef pid_t (*waitpid_fn)(pid_t, int *, int);

static pid_t reaped;

int
kill(pid_t pid, int sig)
{
    const char *tmp = getenv("TMPDIR");

    if (reaped > 0 && pid == -reaped && tmp != NULL) {
	char path[4200];
	int fd;

	snprintf(path, sizeof(path), "%s/late-signal", tmp);
	if ((fd = open(path, O_CREAT|O_WRONLY, 0644)) < 0)
	    abort();		/* the process is then missing: the test fails */
	close(fd);
	errno = ESRCH;
	return -1;
    }
    return ((kill_fn)dlsym(RTLD_NEXT, "kill"))(pid, sig);
}

/* SIGALRM to this process, unless that would end it */
static void
late(void)
{
    struct sigaction sa;

    if (sigaction(SIGALRM, NULL, &sa) == 0 && sa.sa_handler != SIG_DFL && sa.sa_handler != SIG_IGN)
	kill(getpid(), SIGALRM);
}

pid_t
waitpid(pid_t pid, int *status, int options)
{
    pid_t r = ((waitpid_fn)dlsym(RTLD_NEXT, "waitpid"))(pid, status, options);

    if (r > 0 && r == pid && options == WNOHANG) {
	reaped = r;
	if (getenv("ALARMSHIM_REAP") != NULL)
	    late();
    }
    return r;
}

__attribute__((constructor)) static void
blockAlarm(void)
{
    sigset_t set;

    if (getenv("ALARMSHIM_BLOCK") == NULL)
	return;
    sigemptyset(&set);
    sigaddset(&set, SIGALRM);
    sigaddset(&set, SIGTERM);
    sigprocmask(SIG_BLOCK, &set, NULL);
}

unsigned int
alarm(unsigned int secs)
{
    const char *s = getenv("ALARMSHIM");
    unsigned int r;

    if (secs == 30 && s != NULL)
	secs = atoi(s);
    r = ((alarm_fn)dlsym(RTLD_NEXT, "alarm"))(secs);
    if (secs == 0 && getenv("ALARMSHIM_LATE") != NULL)
	late();
    return r;
}

static int
made(int fd)
{
    static int n;
    const char *s = getenv("TERMSHIM");

    if (s != NULL && ++n == atoi(s))
	kill(getpid(), SIGTERM);
    return fd;
}

int
mkstemp(char *name)
{
    return made(((mkstemp_fn)dlsym(RTLD_NEXT, "mkstemp"))(name));
}

#ifdef __linux__
/* the name with 64-bit file sizes */
int
mkstemp64(char *name)
{
    return made(((mkstemp_fn)dlsym(RTLD_NEXT, "mkstemp64"))(name));
}
#endif
`

// slowPgpSite starts a reader site with one feed process whose limit for pgpverify is limit
// seconds and that has the variables env. With gpgv true the lines are a stand-in gpgv that the real pgpverify runs, else a
// stand-in pgpverify. In the lines @pids@ is a file for the process numbers. It returns the site,
// its spool and a function that gives the numbers in that file.
func slowPgpSite(t *testing.T, limit int, env []string, dcontrol string, gpgv bool, lines ...string) (*Site, *fakeserver.Store, func() []int) {
	t.Helper()
	shim := preloadShim(t, "alarmshim", alarmShimSource)
	pids := filepath.Join(t.TempDir(), "pids")
	for i := range lines {
		lines[i] = strings.ReplaceAll(lines[i], "@pids@", pids)
	}
	config := map[string]string{"readerfeedforks": "1"}
	if gpgv {
		config["pgpverifyargs"] = pgpvScript(t, t.TempDir(), "gpgv-slow", lines...)
		lines = []string{fmt.Sprintf("echo $$ >> %s; exec %s \"$@\"", pids, filepath.Join(bin(t), "pgpverify"))}
	}
	s, st := pgpvSite(t, dcontrol, config, lines...)
	if err := os.Mkdir(filepath.Join(s.Dir, "tmp"), 0o777); err != nil {
		t.Fatal(err)
	}
	// TMPDIR: where pgpverify makes its temporary files
	startReaderEnv(t, s, append([]string{lockFaultEnv(shim), fmt.Sprintf("ALARMSHIM=%d", limit), "TMPDIR=" + filepath.Join(s.Dir, "tmp")}, env...)...)
	started := func() (n []int) {
		b, _ := os.ReadFile(pids)
		for _, f := range strings.Fields(string(b)) {
			if p, err := strconv.Atoi(f); err == nil && p > 1 {
				n = append(n, p)
			}
		}
		return n
	}
	return s, st, started
}

// slowPgpFeed offers art on one feed connection and, once the verifier runs, opens a second one
// to the same feed process. It returns how long the reply to the article took and how long the
// greeting of the second connection took; both must come within most.
func slowPgpFeed(t *testing.T, s *Site, st *fakeserver.Store, started func() []int, art []string, most time.Duration) (reply, greeting time.Duration) {
	t.Helper()
	head, body := splitArticle(art)
	id := headerValue(head, "Message-ID")
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(335, "IHAVE %s", id)
	t0 := time.Now()
	p.MustSend(client.Stuff(art))
	if !outqWithin(10*time.Second, func() bool { return len(started()) > 0 }) {
		t.Fatal("the verifier was not started")
	}
	t1 := time.Now()
	p2 := s.dialFrom(t, PeerIP)
	greeting = time.Since(t1)
	p.ExpectStatus(235, "IHAVE "+id)
	reply = time.Since(t0)
	p2.ExpectCmd(205, "QUIT")
	p.ExpectCmd(205, "QUIT")
	if greeting > most || reply > most {
		t.Errorf("greeting of another feed connection after %v, reply to the control message after %v, want both within %v", greeting, reply, most)
	}
	return reply, greeting
}

// TestPgpverifyTimeLimit (D-397): a verifier that does not end is ended after the limit (4 seconds
// here, 30 without the shim). The control message gets its 235, is not carried out and is in the
// general log; another feed connection of the same process gets its greeting; the peer is not asked
// for the message again; no process and no temporary file stays.
//   - gpgv sleeps, in a process that a script started
//   - the same, with dreaderd started with SIGALRM and SIGTERM blocked
//   - the same as the first, and both ignore SIGTERM
//   - pgpverify reads nothing of an article larger than a pipe takes, and ignores SIGTERM, so
//     that it is SIGKILL that ends it, 2 seconds later
//   - pgpverify closes its output and then hangs, so that the limit comes while its end is waited
//     for, and a process it started ignores SIGTERM
//   - a checkgroups: the line leaves its groups alone, so an earlier doit line does not act on them
//
// Before the fix the greeting did not come while the verifier slept.
func TestPgpverifyTimeLimit(t *testing.T) {
	const limit = 4
	const sleeps = "echo $$ >> @pids@; sleep 90 & echo $! >> @pids@; wait"
	long := func(t *testing.T) []string {
		a := pgpvNewgroup(t)
		for range 4000 {
			a = append(a, strings.Repeat("x", 70))
		}
		return a
	}
	for _, tc := range []struct {
		name     string
		env      []string
		dcontrol string
		gpgv     bool
		script   []string
		art      func(t *testing.T) []string
		least    time.Duration // the reply cannot come before
		command  string
		log      string
	}{
		{"gpgv sleeps", nil, pgpvNewgroupCtl, true, []string{sleeps}, pgpvNewgroup, limit * time.Second,
			"newgroup e2e.new", "pgp verification program took too long"},
		{"signals blocked at the start", []string{"ALARMSHIM_BLOCK=1"}, pgpvNewgroupCtl, true, []string{sleeps}, pgpvNewgroup, limit * time.Second,
			"newgroup e2e.new", "pgp verification program took too long"},
		{"gpgv ignores SIGTERM", nil, pgpvNewgroupCtl, true, []string{"trap '' TERM", sleeps}, pgpvNewgroup, limit * time.Second,
			"newgroup e2e.new", "pgp verification program took too long"},
		{"pgpverify reads nothing and ignores SIGTERM", nil, pgpvNewgroupCtl, false, []string{"trap '' TERM", sleeps}, long, (limit + 2) * time.Second,
			"newgroup e2e.new", "pgp verification program took too long"},
		{"pgpverify closes its output and hangs", nil, pgpvNewgroupCtl, false,
			[]string{"echo $$ >> @pids@; (trap '' TERM; exec sleep 90 > /dev/null) & echo $! >> @pids@; exec >&-; cat > /dev/null; wait"},
			pgpvNewgroup, limit * time.Second, "newgroup e2e.new", "pgp verification program took too long"},
		{"checkgroups", nil, cgLogLine + "checkgroups:*:*:doit\ncheckgroups:*:e2e.*:verify-" + pgpvKeyFpr + "\n" + cgGroupLines, true, []string{sleeps},
			func(t *testing.T) []string {
				return cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"},
					"e2e.test\tThe test group.", "e2e.new\tNew.")
			}, limit * time.Second, "checkgroups", "cannot verify, groups left alone (newsgroups e2e.*)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, st, started := slowPgpSite(t, limit, tc.env, tc.dcontrol, tc.gpgv, tc.script...)
			art := tc.art(t)
			reply, _ := slowPgpFeed(t, s, st, started, art, 15*time.Second)
			if reply < tc.least-100*time.Millisecond {
				t.Errorf("reply after %v, want the limit to pass first (%v)", reply, tc.least)
			}
			pgpvWant(t, s, cgDone(t, s), false, tc.log)

			head, _ := splitArticle(art)
			want := fmt.Sprintf("pgpverify was not done within 30 seconds: %s (Control: %s) is not verified", headerValue(head, "Message-ID"), tc.command)
			if !logWithin(s, 5*time.Second, want) {
				t.Errorf("general log without %q:\n%s", want, generalLog(s))
			}
			if want := 2; len(started()) < want {
				t.Errorf("processes of the verifier: %v, want at least %d", started(), want)
			}
			for _, p := range started() {
				if !outqWithin(5*time.Second, func() bool { return pidGone(p) }) {
					t.Errorf("process %d of the verifier is still there", p)
				}
			}
			if left, err := os.ReadDir(filepath.Join(s.Dir, "tmp")); err != nil || len(left) != 0 {
				t.Errorf("temporary files of pgpverify: %v, %v", left, err)
			}
			if n := feedForks(s); n != 1 {
				t.Errorf("%d feed processes were started, want 1", n)
			}
		})
	}
}

// TestPgpverifyLateAnswer (D-397): an answer that comes late, but within the limit, counts, and the
// limit does not go on after it: the feed process serves later connections when it has passed. So
// it does when the alarm comes at the moment it is cancelled. When it comes before dreaderd has the
// exit status, the good answer does not count. No signal goes to the process group after that. The
// first two cases pass before the fix too, which had no alarm.
func TestPgpverifyLateAnswer(t *testing.T) {
	const limit = 6
	for _, tc := range []struct {
		name string
		env  []string
		made bool
		log  string
	}{
		{"within the limit", nil, true, ">> pgp verification required, validated ok"},
		{"alarm while it is cancelled", []string{"ALARMSHIM_LATE=1"}, true, ">> pgp verification required, validated ok"},
		{"alarm before the exit status", []string{"ALARMSHIM_REAP=1"}, false, "pgp verification program took too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, st, started := slowPgpSite(t, limit, tc.env, pgpvNewgroupCtl, false, "echo $$ >> @pids@; cat > /dev/null; sleep 1", pgpvEchoSigner)
			t0 := time.Now()
			slowPgpFeed(t, s, st, started, pgpvNewgroup(t), limit*time.Second)
			pgpvWant(t, s, cgDone(t, s), tc.made, tc.log)
			time.Sleep(time.Until(t0.Add((limit + 1) * time.Second))) // the limit has passed
			feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "after the limit", "hello"))
			if n := feedForks(s); n != 1 {
				t.Errorf("%d feed processes were started, want 1", n)
			}
			if log := generalLog(s); strings.Contains(log, "pgpverify was not done") == tc.made {
				t.Errorf("general log:\n%s", log)
			}
			if _, err := os.Stat(filepath.Join(s.Dir, "tmp", "late-signal")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a signal to the process group after pgpverify was waited for (%v)", err)
			}
		})
	}
}

// lateSignalSource waits for a child as dreaderd does, and then sends signal 0, which does
// nothing, to the process group of that number. It exits 0 when kill() says that there is none.
const lateSignalSource = `#include <errno.h>
#include <signal.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

int
main(void)
{
    pid_t pid = fork();
    int status;

    if (pid == 0)
	_exit(0);
    if (pid < 0)
	return 2;
    while (waitpid(pid, &status, WNOHANG) == 0)
	usleep(1000);
    return (kill(-pid, 0) < 0 && errno == ESRCH) ? 0 : 1;
}
`

// TestPgpverifyLateSignalSeen: the preloaded library of the tests above does see a signal to the
// process group of a process that was waited for: the file "late-signal" is there, and without a
// directory for it the program is aborted.
func TestPgpverifyLateSignalSeen(t *testing.T) {
	shim := preloadShim(t, "alarmshim", alarmShimSource)
	dir := t.TempDir()
	prog := filepath.Join(dir, "latesignal")
	if err := os.WriteFile(prog+".c", []byte(lateSignalSource), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-o", prog, prog + ".c"}
	if runtime.GOOS == "illumos" {
		args = append([]string{"-m64"}, args...) // as the library (preloadShim)
	}
	if out, err := exec.Command(shimCC(t), args...).CombinedOutput(); err != nil {
		t.Fatalf("compiling the program: %v\n%s", err, out)
	}
	run := func(tmp string) error {
		cmd := exec.Command(prog)
		cmd.Dir = dir // where a core file of the abort goes
		cmd.Env = append(os.Environ(), lockFaultEnv(shim), "TMPDIR="+tmp)
		return cmd.Run()
	}
	if err := run(dir); err != nil {
		t.Errorf("the program: %v, want exit status 0", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "late-signal")); err != nil {
		t.Errorf("the signal was not seen: %v", err)
	}
	var ee *exec.ExitError
	if err := run(filepath.Join(dir, "none")); !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGABRT {
		t.Errorf("without a directory for the file: %v, want SIGABRT", err)
	}
}

// TestPgpverifyTermRemovesTemp (D-397): a pgpverify that gets SIGTERM ends by it and leaves no
// temporary file, also when the signal comes right after the first or the second file was made.
// Before the fix the files stayed.
func TestPgpverifyTermRemovesTemp(t *testing.T) {
	shim := preloadShim(t, "alarmshim", alarmShimSource)
	gpgv := pgpvGoodsigGpgv(t, t.TempDir(), 0)
	for n := 1; n <= 2; n++ {
		t.Run(fmt.Sprintf("file %d", n), func(t *testing.T) {
			tmp := t.TempDir()
			cmd := exec.Command(filepath.Join(bin(t), "pgpverify"), gpgv)
			cmd.Env = append(os.Environ(), pgpverifyConfig(t), "TMPDIR="+tmp, lockFaultEnv(shim), fmt.Sprintf("TERMSHIM=%d", n))
			cmd.Stdin = bytes.NewReader(pgpGoodArt)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
				t.Errorf("%v, want the end by SIGTERM\n%s", err, out)
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("temporary files: %v, %v", left, err)
			}
		})
	}
}
