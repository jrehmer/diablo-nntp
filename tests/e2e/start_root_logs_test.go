package e2e

// Daemons that root starts, and their logs. The tests with giveToNews() need root: CI skips them.

import (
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
	for _, u := range uids {
		if u != strconv.Itoa(uid) {
			t.Errorf("the log program ran as uid %s, want news (%d) only: %v", u, uid, uids)
			break
		}
	}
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
// line goes to syslog. Before, general.log was owned by root, and the daemons could not write to it.
func TestRootToolMakesNoLog(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
	}{
		{"dpath", []string{"home"}},
		{"dreaderd", []string{"-t", "-p", PathHost, "-h", PathHost}},
	} {
		for _, kind := range []string{"file", "program"} {
			t.Run(c.name+" "+kind, func(t *testing.T) {
				_, spool := spoolStore(t)
				s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
				prog, read := logProgram(t, s)
				if kind == "program" {
					addConfig(t, s, "path_generallog |"+prog)
				}
				addConfig(t, s, "path_dnntpspool %s/dnntpspool.ctl") // logged as ignored
				giveToNews(t, s)
				log := filepath.Join(s.Dir, "log", "general.log")
				_ = os.Remove(log)
				cmd := exec.Command(filepath.Join(s.Bin, c.name), c.args...)
				cmd.Env = append(os.Environ(), s.Env...)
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
