package e2e

// The logs of diablo's main process and of its connections.

import (
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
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

// TestReaderGeneralLogOwner (D-541): dreaderd started as root, without a general log, gives the
// one it makes to news, so that it can open it again as news. Needs root and a user news.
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
	// it opens the port itself, and logs that as root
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
