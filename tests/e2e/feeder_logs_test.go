package e2e

// The logs of diablo's main process and of its connections.

import (
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/proc"
)

// TestFeederPipedLogsKept (D-539): the general and the incoming log are programs. A connection
// that comes and goes must not stop those of the main process: its line for a second article
// must be in the incoming log, and its last line at "exit" in the general log. Before, each
// new connection sent them SIGINT, and the main process wrote on into the pipes.
func TestFeederPipedLogsKept(t *testing.T) {
	dir := t.TempDir()
	general, incoming := filepath.Join(dir, "general"), filepath.Join(dir, "incoming")
	s := NewSite(t, SiteOptions{Config: map[string]string{
		"path_generallog":  "|" + pgpvScript(t, dir, "generalprog", "exec cat >> "+general),
		"path_incominglog": "|" + pgpvScript(t, dir, "incomingprog", "exec cat >> "+incoming),
	}})
	has := func(file, text string) bool {
		return outqWithin(5*time.Second, func() bool {
			b, _ := os.ReadFile(file)
			return strings.Contains(string(b), text)
		})
	}
	for i := 1; i <= 2; i++ {
		p := s.Peer(t)
		id := feedQueueArticle(t, p)
		p.ExpectCmd(205, "QUIT")
		if !has(incoming, " + "+id) {
			t.Errorf("article %d is not in the incoming log", i)
		}
	}
	s.Dicmd(t, "exit")
	if want := "Exiting, waiting on children"; !has(general, want) {
		t.Errorf("the main process's line %q is not in the general log", want)
	}
}

// noSndbufSource refuses every size of a send buffer, as other systems do for one that is too big.
const noSndbufSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <sys/socket.h>

int setsockopt(int fd, int level, int name, const void *val, socklen_t len)
{
	static int (*real)(int, int, int, const void *, socklen_t);

	if (level == SOL_SOCKET && name == SO_SNDBUF) {
		errno = ENOBUFS;
		return -1;
	}
	if (!real)
		real = (int (*)(int, int, int, const void *, socklen_t))dlsym(RTLD_NEXT, "setsockopt");
	return real(fd, level, name, val, len);
}
`

// TestFeederLogProgramNoPort (D-584): the program of the general log goes on after diablo has
// ended. It must not hold diablo's port, with a port that diablo opens itself and with a socket
// it is given (-b), and when the program is started before diablo has bound its socket, by the line
// about a buffer size that the system refuses: the port can be opened again at once.
func TestFeederLogProgramNoPort(t *testing.T) {
	for _, name := range []string{"own port", "given socket", "own port, buffer size refused"} {
		given := name == "given socket"
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// each process of diablo has its own log program; only the master's, whose
			// parent the file "stay" names, goes on after the end of its input
			stay := filepath.Join(dir, "stay")
			prog := pgpvScript(t, dir, "logprog", "echo $$ > "+filepath.Join(dir, "prog.")+"$PPID", "trap '' INT TERM",
				"cat > /dev/null", "[ \"$PPID\" = \"$(cat "+stay+")\" ] || exit 0", "exec sleep 60")
			s := NewSite(t, SiteOptions{NoStart: !given, Config: map[string]string{"path_generallog": "|" + prog}})
			if !given {
				o := proc.Options{Path: filepath.Join(s.Bin, "diablo"), Env: s.Env, Dir: s.Dir,
					Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr}}
				if strings.HasSuffix(name, "refused") {
					// the first log line comes between socket() and bind(). Linux takes every size.
					o.Args = append(o.Args, "-T", "1000000000")
					if runtime.GOOS == "linux" {
						o.Env = append(append([]string{}, o.Env...), lockFaultEnv(preloadShim(t, "sndbuf", noSndbufSource)))
					}
				}
				o.Args = append(o.Args, "server")
				s.Proc = startSiteTCP(t, o, s.Addr)
			}
			var pid int
			testkit.WaitFor(t, 10*time.Second, "the log program", func() bool {
				b, _ := os.ReadFile(filepath.Join(dir, "prog."+strconv.Itoa(s.Proc.Pid())))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				return pid > 0
			})
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if err := os.WriteFile(stay, []byte(strconv.Itoa(s.Proc.Pid())), 0o644); err != nil {
				t.Fatal(err)
			}
			s.Dicmd(t, "exit")
			testkit.WaitFor(t, 15*time.Second, "the end of diablo", func() bool { return syscall.Kill(s.Proc.Pid(), 0) != nil })
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("the log program ended with diablo: %v", err)
			}
			l, err := net.Listen("tcp", s.Addr)
			if err != nil {
				t.Fatalf("diablo has ended, its port is still taken: %v", err)
			}
			l.Close()
		})
	}
}

// TestLogProgramStderr (D-584): the value of -A looks like the option -b with descriptor 2. The
// daemons take it for the newsadmin only: their log program still has the error output (2).
func TestLogProgramStderr(t *testing.T) {
	for _, daemon := range []string{"diablo", "dreaderd"} {
		t.Run(daemon, func(t *testing.T) {
			var s *Site
			if daemon == "diablo" {
				s = NewSite(t, SiteOptions{NoStart: true})
			} else {
				_, spool := spoolStore(t)
				s = NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
			}
			// in the site, where news can run it when root starts the daemon
			prog := pgpvScript(t, s.Dir, "logprog", "echo the log program can write here >&2", "exec cat > /dev/null")
			addConfig(t, s, "path_generallog |"+prog)
			if os.Geteuid() == 0 {
				giveToNews(t, s)
			}
			args := []string{"-d", "-A", "-b2x", "-p", PathHost, "-h", PathHost, "-P", s.Addr}
			if daemon == "diablo" {
				args = append(args, "server")
			}
			file := filepath.Join(t.TempDir(), "stderr")
			f, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd := exec.Command(filepath.Join(s.Bin, daemon), args...)
			cmd.Dir, cmd.Env, cmd.Stderr = s.Dir, append(os.Environ(), s.Env...), f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				done := make(chan struct{})
				go func() { _ = cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					_ = cmd.Process.Kill()
					<-done
				}
			})
			testkit.WaitFor(t, 10*time.Second, "the line of the log program on stderr", func() bool {
				b, _ := os.ReadFile(file)
				return strings.Contains(string(b), "the log program can write here")
			})
		})
	}
}

// TestFeederLogProgramNoSocket (D-584): programs of the incoming log that go on after the end of
// their input, one of the main process and one of a session. The session's does not keep the
// peer's connection open after QUIT, nor the main process waiting after "exit"; the main
// process's does not hold the control socket: a dicmd after the end is refused at once.
func TestFeederLogProgramNoSocket(t *testing.T) {
	dir := t.TempDir()
	prog := pgpvScript(t, dir, "logprog", "echo $$ > "+filepath.Join(dir, "prog.")+"$PPID", "trap '' INT TERM", "cat > /dev/null", "exec sleep 60")
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_incominglog": "|" + prog}})
	pids := func() (master int, others []int) {
		m, _ := filepath.Glob(filepath.Join(dir, "prog.*"))
		for _, p := range m {
			b, _ := os.ReadFile(p)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			if strings.HasSuffix(p, "."+strconv.Itoa(s.Proc.Pid())) {
				master = pid
			} else if pid > 0 {
				others = append(others, pid)
			}
		}
		return master, others
	}
	t.Cleanup(func() {
		m, o := pids()
		for _, p := range append(o, m) {
			if p > 0 {
				_ = syscall.Kill(p, syscall.SIGKILL)
			}
		}
	})
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(PeerIP)}, Timeout: testkit.Deadline()}
	nc, err := d.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	p := client.New(t, nc)
	p.ExpectStatus(200, "greeting")
	// the main process logs an accepted article, the session a duplicate
	id := fedArticle(t, p, "log programs")
	p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "log programs", "body")))
	p.ExpectStatus(439, "TAKETHIS of a duplicate")
	var master int
	testkit.WaitFor(t, 10*time.Second, "both log programs", func() bool {
		m, o := pids()
		master = m
		return m > 0 && len(o) > 0
	})
	p.ExpectCmd(205, "QUIT")
	if text, eof := readToEOF(nc, 5*time.Second); !eof {
		t.Errorf("the connection is still open 5 seconds after QUIT (%q)", text)
	}
	s.Dicmd(t, "exit")
	testkit.WaitFor(t, 15*time.Second, "the end of diablo", func() bool { return syscall.Kill(s.Proc.Pid(), 0) != nil })
	if err := syscall.Kill(master, 0); err != nil {
		t.Fatalf("the log program ended with diablo: %v", err)
	}
	if c, err := net.Dial("unix", filepath.Join(s.Dir, "run", ".diablosock")); err == nil {
		c.Close()
		t.Error("diablo has ended, its control socket still takes connections")
	}
}

// TestFeederSyslogNotToPeer (D-540): the general log is a file and the incoming log SYSLOG. A
// peer that connects before anything was accepted sends an article that IFILTER refuses, which
// is logged with syslog(). The peer must read the 437 and nothing before it. Before, the line
// for syslog went to the peer: its connection had got the descriptor number of syslog().
func TestFeederSyslogNotToPeer(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: DefaultNewsfeeds + "label IFILTER\n    addgroup e2e.bad\nend\n",
		Config: map[string]string{"path_incominglog": "SYSLOG"}})
	nc, r := dialPeerRaw(t, s)
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	id := msgID(t)
	for _, c := range []struct{ send, want string }{
		{"", "200 "},
		{"IHAVE " + id + "\r\n", "335 "},
		{client.Stuff(newArticle(id, "e2e.bad", "refused", "body")), "437 "},
		{"QUIT\r\n", "205 "},
	} {
		if _, err := io.WriteString(nc, c.send); err != nil {
			t.Fatal(err)
		}
		if line, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(line, c.want) {
			t.Fatalf("the peer reads %q, %v; want %s", line, err, c.want)
		}
	}
}

// TestFeederConnectionLogProgramEnds (D-656): the incoming log is a program. The one that a
// connection has started for an article it refused is stopped, and the connection goes on. It
// must start the program again about ten seconds later, so that a later refused article is in
// the log. Before, the lines of that connection were lost until it ended.
func TestFeederConnectionLogProgramEnds(t *testing.T) {
	dir := t.TempDir()
	log, pidFile := filepath.Join(dir, "log"), filepath.Join(dir, "pid")
	s := NewSite(t, SiteOptions{Newsfeeds: DefaultNewsfeeds + "label IFILTER\n    addgroup e2e.bad\nend\n",
		Config: map[string]string{"path_incominglog": "|" + pgpvScript(t, dir, "logprog", "echo $$ > "+pidFile, "exec cat >> "+log)}})
	p := s.Peer(t)
	refusedAndLogged := func(within time.Duration) bool {
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.bad", "refused", "body")))
		p.ExpectStatus(437, "IHAVE "+id)
		return outqWithin(within, func() bool {
			b, _ := os.ReadFile(log)
			return strings.Contains(string(b), id)
		})
	}
	if !refusedAndLogged(10 * time.Second) {
		t.Fatal("the first refused article is not in the log")
	}
	b, _ := os.ReadFile(pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("the pid of the log program is %q (%v)", b, err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !outqWithin(25*time.Second, func() bool { return refusedAndLogged(500 * time.Millisecond) }) {
		t.Fatal("no article refused after the end of the log program is in the log")
	}
}

// TestReaderGeneralLogOwner (D-541): dreaderd started as root, without a general log, creates
// one that is owned by news, so that it can open it again as the user news. Needs root and a user news.
func TestReaderGeneralLogOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: starts dreaderd as root")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	log := filepath.Join(s.Dir, "log", "general.log")
	_ = os.Remove(log)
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
	// it opens the port itself, as root, and the log as the user news
	s.Proc = startSiteTCP(t, readerProc(s, s.Addr), s.Addr)
	s.Reader(t).ExpectCmd(205, "QUIT")
	st, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	if o := st.Sys().(*syscall.Stat_t); int(o.Uid) != uid {
		t.Errorf("general.log belongs to uid %d, want news (%d)", o.Uid, uid)
	}
	testkit.WaitFor(t, 10*time.Second, "the reader's connection in general.log", func() bool {
		return strings.Contains(generalLog(s), "connect(")
	})
}
