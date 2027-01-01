package e2e

// dreaderd: the reader. A reader-only site (README.READER topology C) whose spool is a
// fake NNTP server holding the article bodies, and whose outgoing (post) server is a fake
// transit peer.

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

// ReaderOptions configures a throwaway dreaderd site.
type ReaderOptions struct {
	Groups []string           // groups created with dgrpctl; nil = e2e.test, e2e.other
	Spool  *fakeserver.Server // the 's' server of dserver.hosts (article bodies)
	// SpoolAddr is the 's' server as host:port when it is not a fakeserver (e.g. a diablo
	// site); one of Spool and SpoolAddr is required.
	SpoolAddr string
	Post      *fakeserver.Server // the 'o' server (POST is sent there with IHAVE); nil = none
	Access    string             // dreader.access; "" = DefaultReaderAccess
	Config    map[string]string  // diablo.config directives added or replacing the generated ones

	// PlainBind passes -P as "127.0.0.1:port" instead of "[127.0.0.1]:port", and dreaderd
	// binds it itself instead of being handed the test's listening socket.
	PlainBind bool

	// NoStart writes the site and its groups but doesn't start dreaderd.
	NoStart bool

	// Env is added to the site's Env after its groups are created (so not for the dgrpctl
	// runs), before dreaderd starts. A test that needs an environment variable (an LD_PRELOAD
	// shim) in dreaderd takes it here instead of NoStart and startReader: the listening socket
	// then stays open from the free-port search until dreaderd has it. With NoStart it is
	// closed and opened again by startReader, on another port if that one was taken in between.
	Env []string

	// Files are further files in the home directory, by name (e.g. dcontrol.ctl).
	Files map[string]string
}

// DefaultReaderAccess lets 127.0.0.1 read and post and PeerIP feed.
const DefaultReaderAccess = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef rp
    read yes
    post yes
end
readerdef feed
    feed yes
end
access 127.0.0.1 rp
access ` + PeerIP + ` feed
`

// NewReaderSite writes a reader site into a temporary directory, creates its groups,
// starts dreaderd -d (in the foreground) on a free port of 127.0.0.1, whose listening
// socket the test opens and hands over (listenFree, startOnListener), and waits for its
// greeting. proc's cleanup stops it with SIGTERM, then SIGKILL.
func NewReaderSite(tb testing.TB, o ReaderOptions) *Site {
	tb.Helper()
	spoolAddr := o.SpoolAddr
	if o.Spool != nil {
		spoolAddr = o.Spool.Addr()
	}
	spoolHost, spoolPort, err := net.SplitHostPort(spoolAddr)
	if err != nil {
		tb.Fatalf("NewReaderSite: Spool or SpoolAddr is required: %v", err)
	}
	// bin first: without DIABLO_BIN the test is skipped, also with a TMPDIR that shortDir refuses
	s := &Site{Bin: bin(tb), Dir: shortDir(tb)}
	logGeneralOnFailure(tb, s)
	l := listenFree(tb) // dreaderd is handed this socket (-b) instead of binding the port
	s.Addr = l.Addr().String()
	s.Env = []string{"DIABLO_CONFIG_PATH=" + filepath.Join(s.Dir, "diablo.config")}

	for _, d := range []string{"spool/group", "spool/cache", "spool/postq", "log", "run", "dqueue"} {
		if err := os.MkdirAll(filepath.Join(s.Dir, d), 0o755); err != nil {
			tb.Fatal(err)
		}
	}
	conf := map[string]string{
		"path_home":       s.Dir,
		"readerforks":     "1",
		"readerthreads":   "4",
		"readerdns":       "1",
		"readerfeedforks": "1",
		"readercache":     "off",
		// Log into the site's own log directory, not the host's syslog (the default).
		"path_generallog": "%s/general.log",
	}
	if os.Getenv("E2E_HISTORYINDEX") == "64" {
		conf["historyindex"] = "64"
	}
	for k, v := range o.Config {
		conf[k] = s.expand(v)
	}
	var b strings.Builder
	b.WriteString("version 2.0\n")
	for _, k := range sortedKeys(conf) {
		b.WriteString(k + "\t" + conf[k] + "\n")
	}
	s.WriteFile(tb, "diablo.config", b.String())
	s.WriteFile(tb, "dreader.access", or(o.Access, DefaultReaderAccess))
	hosts := spoolHost + "\ts1p" + spoolPort + "\n"
	if o.Post != nil {
		// the same host twice: dserver.hosts tells entries apart by the name's case
		hosts += "127.0.0.1\to1p" + strconv.Itoa(o.Post.Port()) + "\n"
	}
	s.WriteFile(tb, "dserver.hosts", hosts)
	s.WriteFile(tb, "dexpire.ctl", "*:x30\n")
	for name, content := range o.Files {
		s.WriteFile(tb, name, content)
	}
	s.WriteFile(tb, "moderators", "")

	// An empty dactive.kp gets its KP header on the first open; dgrpctl does not create it.
	s.WriteFile(tb, "dactive.kp", "")
	groups := o.Groups
	if groups == nil {
		groups = []string{"e2e.test", "e2e.other"}
	}
	for _, g := range groups {
		s.Run(tb, "dgrpctl", "newgroup", g, "y")
	}

	s.Env = append(s.Env, o.Env...)
	switch {
	case o.NoStart:
		l.Close() // whatever starts dreaderd binds s.Addr itself, or startReader or startReaderNoWait listens there
	case o.PlainBind:
		l.Close()
		s.Proc = startSiteTCP(tb, readerProc(s, s.Addr), s.Addr)
	default:
		// "[host]:port": before the -P fix (jrehmer/diablo-nntp PR "dreaderd: -P/-B
		// host:port") dreaderd kept the ":port" in the host of a plain "host:port".
		startOnReader(tb, s, l, "[127.0.0.1]:"+strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	}
	return s
}

// startReader starts dreaderd -d for a reader site (written with NoStart, or whose
// dreaderd has stopped) on a listening socket the test opens on s.Addr and hands over, and
// waits for its greeting. bind is passed as -P too, as a site would, but dreaderd serves
// the socket it is handed (-b) and binds nothing.
func startReader(tb testing.TB, s *Site, bind string) {
	tb.Helper()
	startOnReader(tb, s, listenOn(tb, s), bind)
}

func startOnReader(tb testing.TB, s *Site, l *net.TCPListener, bind string) {
	tb.Helper()
	o := readerProc(s, bind)
	o.Args = append(o.Args, "-b", listenFDArg)
	s.Proc = startOnListener(tb, l, o, s)
}

// readerProc is how a reader site runs dreaderd -d with -P bind.
func readerProc(s *Site, bind string) proc.Options {
	return proc.Options{
		Path: filepath.Join(s.Bin, "dreaderd"),
		Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", bind},
		Env:  s.Env,
		Dir:  s.Dir,
	}
}

// Reader dials dreaderd from 127.0.0.1 (read and post in the default dreader.access).
func (s *Site) Reader(tb testing.TB) *client.Conn {
	tb.Helper()
	return client.DialWith(tb, s.Addr, testkit.Deadline())
}

// spoolStore returns a Store with group e2e.test and a fake spool server serving it.
func spoolStore(tb testing.TB) (*fakeserver.Store, *fakeserver.Server) {
	tb.Helper()
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "e2e test group")
	return st, fakeserver.New(tb, fakeserver.Options{Store: st})
}

// feedReader feeds articles (as built by newArticle) to the reader with IHAVE from PeerIP
// and stores them in the spool st, where dreaderd fetches the bodies.
func feedReader(tb testing.TB, s *Site, st *fakeserver.Store, group string, arts ...[]string) {
	tb.Helper()
	p := s.dialFrom(tb, PeerIP)
	for _, a := range arts {
		head, body := splitArticle(a)
		id := headerValue(head, "Message-ID")
		st.AddArticle(group, fakeserver.Article{MessageID: id, Headers: head, Body: body})
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(a))
		p.ExpectStatus(235, "IHAVE "+id)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestReaderFeedAndRead feeds an article into dreaderd and reads it back: GROUP, OVER,
// HEAD, BODY and ARTICLE (the body fetched from the spool server).
func TestReaderFeedAndRead(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "reader test", "hello reader", ".dot line"))

	c := s.Reader(t)
	if code, _ := client.ParseCode(c.Greeting); code != 200 {
		t.Fatalf("reader greeting %q, want 200", c.Greeting)
	}
	testkit.WaitFor(t, testkit.Deadline(), "the article in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] != "0"
	})
	c.ExpectCmd(224, "OVER 1")
	over := c.ReadDotLines()
	if len(over) != 1 || !strings.Contains(over[0], id) {
		t.Fatalf("OVER 1: %q, want one line with %s", over, id)
	}
	c.ExpectCmd(222, "BODY %s", id)
	if got := c.ReadDotLines(); len(got) != 2 || got[0] != "hello reader" || got[1] != ".dot line" {
		t.Errorf("BODY: %q", got)
	}
	c.ExpectCmd(220, "ARTICLE 1")
	if got := c.ReadDotLines(); !containsLine(got, "Message-ID: "+id) {
		t.Errorf("ARTICLE 1: no Message-ID %s in %q", id, got)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderQuitAlone: QUIT on an idle dreaderd connection gets 205 and the connection closes
// with nothing after the 205.
func TestReaderQuitAlone(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	for i := range 3 {
		c := s.Reader(t)
		c.ExpectCmd(205, "QUIT")
		if err := c.ExpectNoPending(500 * time.Millisecond); err != nil {
			t.Errorf("connection %d: after QUIT's 205: %v", i+1, err)
		}
	}
}

// TestReaderPost: an article POSTed to dreaderd is passed to the outgoing ('o') server with
// IHAVE: the peer gets it with the body as posted and the vserver's postpath in the Path.
func TestReaderPost(t *testing.T) {
	_, spool := spoolStore(t)
	var mu sync.Mutex
	var arts [][]string
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, wire []string) {
			mu.Lock()
			defer mu.Unlock()
			arts = append(arts, wire)
		},
	})})
	// postpath: dreaderd adds this to the Path of local posts (without it the Path stays as
	// posted).
	access := strings.Replace(DefaultReaderAccess, "    hostname "+PathHost+"\n",
		"    hostname "+PathHost+"\n    postpath "+PathHost+"\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: access})
	c := s.Reader(t)
	id := msgID(t)
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff([]string{
		"From: E2E Poster <poster@example.invalid>",
		"Newsgroups: e2e.test",
		"Subject: posted through dreaderd",
		"Message-ID: " + id,
		"",
		"posted body",
		".dot line",
	}))
	c.ExpectStatus(240, "POST article")
	testkit.WaitFor(t, 15*time.Second, "the outgoing server to receive the post", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(arts) > 0
	})
	mu.Lock()
	got := slices.Clone(arts[0])
	mu.Unlock()
	head, body := splitArticle(got)
	if v := headerValue(head, "Message-ID"); v != id {
		t.Errorf("Message-ID at the peer %q, want %q", v, id)
	}
	if p := headerValue(head, "Path"); !strings.Contains(p, PathHost) {
		t.Errorf("Path at the peer %q, want it to name %s", p, PathHost)
	}
	// wire lines are dot-stuffed as sent
	if want := []string{"posted body", "..dot line"}; !slices.Equal(body, want) {
		t.Errorf("body at the peer %q, want %q", body, want)
	}
}

// TestReaderQuitWhileConnecting: a client that QUITs while another client is connecting gets
// 205 and nothing after it. With one DNS worker (readerdns 1), the end-of-session accounting of
// the first connection finds the worker busy with the second; dreaderd then writes "400 Server
// too busy" to the connection that already got its 205 (dreaderd/main.c SendDns).
func TestReaderQuitWhileConnecting(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	prev := s.Reader(t)
	for i := range 20 {
		next := make(chan *client.Conn, 1)
		go func() {
			c, err := client.TryDial(s.Addr, testkit.Deadline())
			if err != nil {
				t.Errorf("round %d: dial: %v", i+1, err)
			}
			next <- c
		}()
		prev.ExpectCmd(205, "QUIT")
		if err := prev.ExpectNoPending(300 * time.Millisecond); err != nil {
			t.Errorf("round %d: after QUIT's 205: %v", i+1, err)
		}
		prev.Close()
		prev = <-next
		if prev == nil {
			return
		}
		prev = prev.WithTB(t)
		t.Cleanup(prev.Close)
	}
	prev.ExpectCmd(205, "QUIT")
}

// TestHeaderFeedToReader: diablo feeds dreaderd a header-only feed (dnewsfeeds headfeed,
// dnewslink -H), and dreaderd fetches the body from diablo as its spool server: GROUP, OVER and
// BODY on the reader show the article fed into diablo.
func TestHeaderFeedToReader(t *testing.T) {
	const label = "reader"
	feeds := GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label ` + label + `
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    headfeed on
    addgroup *
end
`
	feeder := NewSite(t, SiteOptions{Newsfeeds: feeds})
	r := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr})

	id := msgID(t)
	p := feeder.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "header feed", "body from the spool", ".dot")))
	p.ExpectStatus(235, "IHAVE "+id)
	p.ExpectCmd(205, "QUIT")
	feeder.waitQueue(t, label, 1)

	_, rport, _ := net.SplitHostPort(r.Addr)
	// from PeerIP: the feed address in the reader's dreader.access
	feeder.Run(t, "dnewslink", "-b", label, "-h", "127.0.0.1", "-P", rport, "-H", "-B", PeerIP)

	c := r.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "the article in the reader's GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] == "1"
	})
	c.ExpectCmd(224, "OVER 1")
	if over := c.ReadDotLines(); len(over) != 1 || !strings.Contains(over[0], id) {
		t.Fatalf("OVER 1: %q, want one line with %s", over, id)
	}
	c.ExpectCmd(222, "BODY %s", id)
	if got := c.ReadDotLines(); len(got) != 2 || got[0] != "body from the spool" || got[1] != ".dot" {
		t.Errorf("BODY (fetched from diablo): %q", got)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderBindHostPort: dreaderd -P 127.0.0.1:port listens there (before the fix it passed
// "127.0.0.1:port" as the host to getaddrinfo and exited).
func TestReaderBindHostPort(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, PlainBind: true})
	c := s.Reader(t)
	if code, _ := client.ParseCode(c.Greeting); code != 200 {
		t.Fatalf("greeting %q, want 200", c.Greeting)
	}
	c.ExpectCmd(205, "QUIT")
}
