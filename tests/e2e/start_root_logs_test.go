package e2e

// Daemons that root starts, and their logs. The tests with giveToNews() need root: CI skips them.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/proc"
)

// giveToNews gives the site's directory, with all in it, to the user news and returns the uid.
// It skips the test unless it runs as root on a host that has this user.
func giveToNews(t *testing.T, s *Site) int {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: starts a program as root")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	if err := os.Chmod(filepath.Dir(s.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := filepath.Walk(s.Dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	}); err != nil {
		t.Fatal(err)
	}
	return uid
}

// logProgram writes a program for "path_generallog |..." that adds the uid it runs as to
// prog.uid and copies the log to prog.log, both in the site's log directory, and returns its
// path and a function that reads the two files.
func logProgram(t *testing.T, s *Site) (string, func() (uids []string, log string)) {
	t.Helper()
	dir := filepath.Join(s.Dir, "log")
	prog := filepath.Join(s.Dir, "logprog")
	body := "#!/bin/sh\nid -u >> '" + dir + "/prog.uid'\nexec cat >> '" + dir + "/prog.log'\n"
	if err := os.WriteFile(prog, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return prog, func() ([]string, string) {
		u, _ := os.ReadFile(filepath.Join(dir, "prog.uid"))
		l, _ := os.ReadFile(filepath.Join(dir, "prog.log"))
		return strings.Fields(string(u)), string(l)
	}
}

// TestReaderPipedLogKept (D-580): the master keeps the program of a "|prog" general log when it
// forks its reader processes. The program here reads its input only after a second, as a slow one
// would. Before, each fork stopped it (SIGINT), unless root had started it, and the first lines,
// such as "Listening on", were lost.
func TestReaderPipedLogKept(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	prog, read := logProgram(t, s)
	b, err := os.ReadFile(prog)
	if err != nil {
		t.Fatal(err)
	}
	// without the trap some shells go on when SIGINT comes while they wait for a command
	slow := strings.NewReplacer("#!/bin/sh\n", "#!/bin/sh\ntrap 'exit 1' INT\n", "exec cat", "sleep 1\nexec cat")
	if err := os.WriteFile(prog, []byte(slow.Replace(string(b))), 0o755); err != nil {
		t.Fatal(err)
	}
	addConfig(t, s, "path_generallog |"+prog)
	if os.Geteuid() == 0 {
		giveToNews(t, s)
	}
	s.Proc = startSiteTCP(t, readerProc(s, s.Addr), s.Addr)
	testkit.WaitFor(t, 10*time.Second, "the first lines in the log program's file", func() bool {
		_, log := read()
		return strings.Contains(log, "Listening on") && strings.Contains(log, "Waiting for connections")
	})
}

// addConfig adds a line at the end of the site's diablo.config.
func addConfig(t *testing.T, s *Site, line string) {
	t.Helper()
	p := filepath.Join(s.Dir, "diablo.config")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, []byte("\n"+line+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wantNewsLog checks that the program of a "|prog" general log ran, always as news, and got the
// line that names the port.
func wantNewsLog(t *testing.T, uid int, read func() ([]string, string)) {
	t.Helper()
	testkit.WaitFor(t, 10*time.Second, "the line \"Listening on\" in the log program's file", func() bool {
		_, log := read()
		return strings.Contains(log, "Listening on")
	})
	uids, _ := read()
	if err := onlyNews(uids, uid); err != nil {
		t.Error(err)
	}
}

// onlyNews checks the uids that the log program has noted: at least one, and all are news.
func onlyNews(uids []string, uid int) error {
	if len(uids) == 0 {
		return errors.New("the log program has not noted who runs it")
	}
	for _, u := range uids {
		if u != strconv.Itoa(uid) {
			return fmt.Errorf("the log program ran as uid %s, want news (%d) only: %v", u, uid, uids)
		}
	}
	return nil
}

// TestOnlyNews: the check above fails without a uid and with another one.
func TestOnlyNews(t *testing.T) {
	for _, c := range []struct {
		uids []string
		ok   bool
	}{{nil, false}, {[]string{"9"}, true}, {[]string{"9", "9"}, true}, {[]string{"9", "0"}, false}} {
		if err := onlyNews(c.uids, 9); (err == nil) != c.ok {
			t.Errorf("%v: %v, want ok %v", c.uids, err, c.ok)
		}
	}
}

// syslogCatchSource writes the lines for syslog to the file $SYSLOGFILE, and with LOG_PERROR to the
// terminal as well.
const syslogCatchSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <syslog.h>
#include <unistd.h>
#include <grp.h>

static int perr;

void openlog(const char *ident, int opt, int facility)
{
	(void)ident;
	(void)facility;
#ifdef LOG_PERROR
	perr = (opt & LOG_PERROR) != 0;
#endif
}

void vsyslog(int pri, const char *fmt, va_list va)
{
	char buf[2048];
	int fd;

	(void)pri;
	vsnprintf(buf, sizeof(buf) - 1, fmt, va);
	strcat(buf, "\n");
	if ((fd = open(getenv("SYSLOGFILE"), O_WRONLY | O_CREAT | O_APPEND, 0644)) >= 0) {
		if (write(fd, buf, strlen(buf)) < 0)
			_exit(99);
		close(fd);
	}
	if (perr && write(2, buf, strlen(buf)) < 0)
		_exit(99);
}

void syslog(int pri, const char *fmt, ...)
{
	va_list va;

	va_start(va, fmt);
	vsyslog(pri, fmt, va);
	va_end(va);
}

#if defined(__GLIBC__)
void __vsyslog_chk(int pri, int flag, const char *fmt, va_list va)
{
	(void)flag;
	vsyslog(pri, fmt, va);
}

void __syslog_chk(int pri, int flag, const char *fmt, ...)
{
	va_list va;

	(void)flag;
	va_start(va, fmt);
	vsyslog(pri, fmt, va);
	va_end(va);
}
#endif
`

// noNewsSource does the same, and makes a daemon believe that root runs it, unless $NOTROOT is set.
// It refuses the change to the group news; with $FAILONCE only the first time, and then the change
// succeeds.
const noNewsSource = syslogCatchSource + `
static int calls;
static int changed;

uid_t geteuid(void)
{
	return getenv("NOTROOT") || changed ? 12345 : 0;
}

int setgid(gid_t g)
{
	(void)g;
	return 0;
}

int setuid(uid_t u)
{
	(void)u;
	changed = 1;
	return 0;
}

#if defined(__linux__)
int setgroups(size_t n, const gid_t *g)
#else
int setgroups(int n, const gid_t *g)
#endif
{
	(void)n;
	(void)g;
	if (calls++ > 0 && getenv("FAILONCE"))
		return 0;
	errno = EPERM;
	return -1;
}
`

// TestStartWithoutUserChange (D-580): root starts a daemon, and the change to the user news fails.
// The daemon does not start, and the reason is once in syslog, whatever path_generallog is, and at
// most once on the terminal: with -d once, without it only from dreaderd, whose start waits for the
// result. The same when a second try would succeed, and for "dreaderd -t". When something else fails, path_generallog NONE stays quiet: a port that is taken is told
// on the terminal only.
func TestStartWithoutUserChange(t *testing.T) {
	so := preloadShim(t, "nonews", noNewsSource)
	run := func(t *testing.T, daemon, generallog, addr string, debug, root bool, more ...string) (terminal, syslog string) {
		t.Helper()
		s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"path_generallog": generallog}})
		if daemon == "dreaderd" {
			_, spool := spoolStore(t)
			s = NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true, Config: map[string]string{"path_generallog": generallog}})
		}
		if addr == "" {
			addr = s.Addr
		}
		args := []string{"-p", PathHost, "-h", PathHost, "-P", addr}
		if debug {
			args = append([]string{"-d"}, args...)
		}
		if daemon == "diablo" {
			args = append(args, "server")
		}
		var env []string
		for _, m := range more {
			if strings.HasPrefix(m, "-") {
				args = append(args, m)
			} else {
				env = append(env, m)
			}
		}
		file := filepath.Join(s.Dir, "syslog")
		cmd := exec.Command(filepath.Join(s.Bin, daemon), args...)
		cmd.Dir = s.Dir
		cmd.Env = append(append(append(os.Environ(), s.Env...), env...), lockFaultEnv(so), "SYSLOGFILE="+file)
		if !root {
			cmd.Env = append(cmd.Env, "NOTROOT=1")
		}
		out, code := runInit(t, cmd)
		wantCode := 1
		if daemon == "diablo" && !debug {
			wantCode = 0 // of the process that has started the one that fails
		}
		if code != wantCode {
			t.Errorf("exit %d, want %d\n%s", code, wantCode, out)
		}
		for i := 0; i < 50 && root; i++ { // diablo has detached and may still be at work
			if b, _ := os.ReadFile(file); len(b) > 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond) // for a second line
		b, _ := os.ReadFile(file)
		if _, err := os.Stat(filepath.Join(s.Dir, "log", "general.log")); err == nil && root {
			t.Error("there is a general.log")
		}
		if l, err := net.Listen("tcp", addr); err != nil && root {
			t.Errorf("the port is not free: %v", err)
		} else if err == nil {
			l.Close()
		}
		return out, string(b)
	}
	const reason = "news" // "supplementary groups to news", or no such user or group
	for _, c := range [][]string{{"diablo"}, {"diablo", "FAILONCE=1"}, {"dreaderd"}, {"dreaderd", "FAILONCE=1"}, {"dreaderd", "-t"}} {
		daemon := c[0]
		for _, generallog := range []string{"NONE", "%s/general.log"} {
			for _, debug := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s debug %v", strings.Join(c, " "), strings.TrimPrefix(generallog, "%s/"), debug), func(t *testing.T) {
					terminal, syslog := run(t, daemon, generallog, "", debug, true, c[1:]...)
					lines := func(s string) (n int) {
						for _, l := range strings.Split(s, "\n") {
							if strings.Contains(l, reason) && !strings.Contains(l, "news@") {
								n++
							}
						}
						return n
					}
					wantTerminal := 1
					if daemon == "diablo" && !debug {
						wantTerminal = 0
					}
					if n := lines(syslog); n != 1 {
						t.Errorf("%d lines in syslog, want 1:\n%s", n, syslog)
					}
					if n := lines(terminal); n != wantTerminal {
						t.Errorf("%d lines on the terminal, want %d:\n%s", n, wantTerminal, terminal)
					}
				})
			}
		}
	}
	t.Run("diablo NONE, port taken", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		terminal, syslog := run(t, "diablo", "NONE", l.Addr().String(), true, false)
		if strings.Count(terminal, "bind: ") != 1 || syslog != "" {
			t.Errorf("want the reason once on the terminal and nothing in syslog\nterminal:\n%s\nsyslog:\n%s", terminal, syslog)
		}
	})
}

// TestReaderRootStartLogsAsNews (D-580): a dreaderd that root starts opens its general log after
// it has changed to the user news: a log program runs only as news, a new general.log is owned by
// news, and both have the line that names the port.
func TestReaderRootStartLogsAsNews(t *testing.T) {
	_, spool := spoolStore(t)
	t.Run("program", func(t *testing.T) {
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		prog, read := logProgram(t, s)
		addConfig(t, s, "path_generallog |"+prog)
		uid := giveToNews(t, s)
		s.Proc = startSiteTCP(t, readerProc(s, s.Addr), s.Addr)
		wantNewsLog(t, uid, read)
	})
	t.Run("file", func(t *testing.T) {
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		log := filepath.Join(s.Dir, "log", "general.log")
		_ = os.Remove(log)
		uid := giveToNews(t, s)
		s.Proc = startSiteTCP(t, readerProc(s, s.Addr), s.Addr)
		testkit.WaitFor(t, 10*time.Second, "the line \"Listening on\" in general.log", func() bool {
			return strings.Contains(generalLog(s), "Listening on")
		})
		st, err := os.Stat(log)
		if err != nil {
			t.Fatal(err)
		}
		if o := st.Sys().(*syscall.Stat_t); int(o.Uid) != uid {
			t.Errorf("general.log is owned by uid %d, want news (%d)", o.Uid, uid)
		}
	})
}

// TestRootToolMakesNoLog (D-580): programs that root runs by hand, here dpath and "dreaderd -t"
// with a diablo.config line that is logged, start no log program and make no general.log: the
// line goes to syslog, once, and with path_generallog NONE nowhere. Before, general.log was owned by
// root, and the daemons could not write to it.
func TestRootToolMakesNoLog(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: starts a program as root")
	}
	so := preloadShim(t, "syslogfile", syslogCatchSource)
	for _, c := range []struct {
		name string
		args []string
	}{
		{"dpath", []string{"home"}},
		{"dreaderd", []string{"-t", "-p", PathHost, "-h", PathHost}},
	} {
		for _, kind := range []string{"file", "program", "NONE"} {
			t.Run(c.name+" "+kind, func(t *testing.T) {
				_, spool := spoolStore(t)
				s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
				prog, read := logProgram(t, s)
				switch kind {
				case "program":
					addConfig(t, s, "path_generallog |"+prog)
				case "NONE":
					addConfig(t, s, "path_generallog NONE")
				}
				addConfig(t, s, "path_dnntpspool %s/dnntpspool.ctl") // logged as ignored
				giveToNews(t, s)
				log := filepath.Join(s.Dir, "log", "general.log")
				_ = os.Remove(log)
				syslog := filepath.Join(s.Dir, "syslog")
				if err := errors.Join(os.WriteFile(syslog, nil, 0o600), os.Chmod(syslog, 0o666)); err != nil { // news writes too
					t.Fatal(err)
				}
				cmd := exec.Command(filepath.Join(s.Bin, c.name), c.args...)
				cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "SYSLOGFILE="+syslog)
				cmd.Dir = s.Dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", c.name, err, out)
				}
				if _, err := os.Stat(log); err == nil {
					t.Error("root made general.log")
				}
				if uids, _ := read(); len(uids) > 0 {
					t.Errorf("the log program ran, as uid %v", uids)
				}
				want := 1
				if kind == "NONE" {
					want = 0
				}
				b, err := os.ReadFile(syslog)
				if n := strings.Count(string(b), "path_dnntpspool is no longer used"); err != nil || n != want {
					t.Errorf("the line is %d times in syslog, want %d (%v):\n%s", n, want, err, b)
				}
			})
		}
	}
}

// TestFeederRootStartLogsAsNews (D-580): the same for diablo: a log program runs only as news, a
// new general.log is owned by news, and both have the line that names the port, also when the
// port is taken and diablo says why it does not start.
func TestFeederRootStartLogsAsNews(t *testing.T) {
	site := func(t *testing.T) *Site {
		t.Helper()
		return NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"path_generallog": "%s/general.log"}})
	}
	options := func(s *Site) proc.Options {
		return proc.Options{Path: filepath.Join(s.Bin, "diablo"), Env: s.Env, Dir: s.Dir,
			Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server"}}
	}
	ofNews := func(t *testing.T, s *Site, uid int) {
		t.Helper()
		st, err := os.Stat(filepath.Join(s.Dir, "log", "general.log"))
		if err != nil {
			t.Fatal(err)
		}
		if o := st.Sys().(*syscall.Stat_t); int(o.Uid) != uid {
			t.Errorf("general.log is owned by uid %d, want news (%d)", o.Uid, uid)
		}
	}
	t.Run("program", func(t *testing.T) {
		s := site(t)
		prog, read := logProgram(t, s)
		addConfig(t, s, "path_generallog |"+prog)
		uid := giveToNews(t, s)
		s.Proc = startSiteTCP(t, options(s), s.Addr)
		wantNewsLog(t, uid, read)
	})
	t.Run("file", func(t *testing.T) {
		s := site(t)
		uid := giveToNews(t, s)
		s.Proc = startSiteTCP(t, options(s), s.Addr)
		testkit.WaitFor(t, 5*time.Second, "the line \"Listening on\" in general.log", func() bool {
			return strings.Contains(generalLog(s), "Listening on")
		})
		ofNews(t, s, uid)
	})
	t.Run("port taken", func(t *testing.T) {
		s := site(t)
		uid := giveToNews(t, s)
		l, err := net.Listen("tcp", "127.0.0.1:0") // held until the end of the test
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		s.Addr = l.Addr().String()
		cmd := exec.Command(filepath.Join(s.Bin, "diablo"), "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
		cmd.Env = append(os.Environ(), s.Env...)
		if out, code := runInit(t, cmd); code != 0 {
			t.Fatalf("diablo: exit %d before it detached\n%s", code, out)
		}
		testkit.WaitFor(t, 5*time.Second, "the reason in general.log", func() bool {
			return strings.Contains(generalLog(s), "not started: bind: "+s.Addr)
		})
		ofNews(t, s, uid)
	})
}
