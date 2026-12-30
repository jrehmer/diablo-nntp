package e2e

// dreaderd: limits of dreader.access and diablo.config that did not work on their own, and the
// memory a connection that posts keeps.

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// TestReaderMaxConnPerVsAlone: maxconnpervs limits the connections to a vserver also in a
// readerdef that sets neither maxconnpergroup nor maxconnperuser.
func TestReaderMaxConnPerVsAlone(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: accessWith("maxconnpervs 2")})
	var open []*client.Conn
	// the connection of the harness's first greeting may still be counted for a moment
	testkit.WaitFor(t, 10*time.Second, "two connections", func() bool {
		c, err := client.TryDial(s.Addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(c.Greeting, "200") {
			c.Close()
			return false
		}
		t.Cleanup(c.Close)
		open = append(open, c)
		return len(open) == 2
	})
	expectRefusal(t, s, "127.0.0.1", "400 "+PathHost+": Vserver overload - too many connections (max 2)")
}

// TestReaderLimitsVserversWithoutInterface (D-701): two readerdefs name a vserver each, neither has an
// interface, and maxconnpervs is 1 in both. One session of each is greeted, the second one of a
// vserver gets a 400, and the "closed from" line of the log names the vserver. Fails before the
// fix: the first session of the second vserver got the 400.
func TestReaderLimitsVserversWithoutInterface(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: DefaultReaderAccess +
		"vserverdef va\n    hostname va.example\nend\nvserverdef vb\n    hostname vb.example\nend\n" +
		"readerdef ra\n    read yes\n    vserver va\n    maxconnpervs 1\nend\n" +
		"readerdef rb\n    read yes\n    vserver vb\n    maxconnpervs 1\nend\n" +
		"access 127.0.0.3 ra\naccess 127.0.0.4 rb\n"})
	a := openSessions(t, s, "127.0.0.3", 1)[0]
	openSessions(t, s, "127.0.0.4", 1)
	expectRefusal(t, s, "127.0.0.3", "400 va.example: Vserver overload - too many connections (max 1)")
	expectRefusal(t, s, "127.0.0.4", "400 vb.example: Vserver overload - too many connections (max 1)")
	a.ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, 10*time.Second, "a closed-from line with vserv=va in general.log", func() bool {
		for l := range strings.Lines(generalLog(s)) {
			if strings.Contains(l, "closed from") && strings.Contains(l, "(127.0.0.3:") {
				return strings.Contains(l, " vserv=va ")
			}
		}
		return false
	})
}

// TestReaderLimitsVserverReload keeps both vservers defined while ra moves.
// The held session must occupy the only place on vb and free its place on va.
func TestReaderLimitsVserverReload(t *testing.T) {
	_, spool := spoolStore(t)
	access := DefaultReaderAccess +
		"vserverdef va\n    hostname va.example\nend\nvserverdef vb\n    hostname vb.example\nend\n" +
		"readerdef ra\n    read yes\n    post no\n    vserver va\n    maxconnpervs 1\nend\n" +
		"readerdef rb\n    read yes\n    vserver va\n    maxconnpervs 1\nend\n" +
		"access 127.0.0.3 ra\naccess 127.0.0.4 rb\n"
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	a := openSessions(t, s, "127.0.0.3", 1)[0]
	if !strings.Contains(a.Greeting, "va.example") {
		t.Fatalf("first greeting %q, want va.example", a.Greeting)
	}
	writeAccessAtomic(t, s, strings.Replace(access, "vserver va\n", "vserver vb\n", 1))
	testkit.WaitFor(t, 15*time.Second, "the held reader to use vb", func() bool {
		readerGreeting(s.Addr) // a connection to DEFAULT triggers the access check
		return strings.Contains(a.ExpectCmd(201, "MODE READER"), "vb.example")
	})
	expectRefusal(t, s, "127.0.0.3", "400 vb.example: Vserver overload - too many connections (max 1)")
	b := openSessions(t, s, "127.0.0.4", 1)[0]
	if !strings.Contains(b.Greeting, "va.example") {
		t.Fatalf("other greeting %q, want va.example", b.Greeting)
	}
	if stats := s.Run(t, "drcmd", "vstats"); !strings.Contains(stats, "reader ra=1 vs vb=1") {
		t.Errorf("vstats after reload %q, want ra on vb", stats)
	}
	a.ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, 10*time.Second, "the held reader to close on vb", func() bool {
		for l := range strings.Lines(generalLog(s)) {
			if strings.Contains(l, "closed from") && strings.Contains(l, "(127.0.0.3:") && strings.Contains(l, " vserv=vb ") {
				return true
			}
		}
		return false
	})
	b.ExpectCmd(205, "QUIT")
}

// TestReaderForksZeroTakesFeeds: with readerforks 0 and a feed-only process dreaderd goes on
// taking connections after the first: feeds are greeted, a reader gets a 400.
func TestReaderForksZeroTakesFeeds(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true, Config: map[string]string{"readerforks": "0"}})
	startReaderNoWait(t, s)
	for i := range 3 {
		if _, _, line, err := rawDialFrom(t, s.Addr, PeerIP, 20*time.Second); err != nil || !strings.HasPrefix(line, "20") {
			t.Fatalf("feed connection %d: %q (%v), want a greeting", i+1, line, err)
		}
	}
	expectRefusal(t, s, "127.0.0.1", "400 "+PathHost+": Global connection limit reached")
}

// TestReaderRateLimitRangeHighRate: ratelimit 25000000 with ratelimitrange 100-120 sends an
// article of 100 kB at once.
func TestReaderRateLimitRangeHighRate(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: accessWith("ratelimit 25000000\n    ratelimitrange 100-120")})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "ratelimit", strings.Split(strings.Repeat("0123456789012345678901234567890123456789\n", 2500), "\n")...))
	nc, br, line, err := rawDialFrom(t, s.Addr, "127.0.0.1", 10*time.Second)
	if err != nil || !strings.HasPrefix(line, "200") {
		t.Fatalf("greeting %q (%v)", line, err)
	}
	start := time.Now()
	fmt.Fprintf(nc, "ARTICLE %s\r\n", id)
	nc.SetReadDeadline(start.Add(10 * time.Second))
	n := 0
	for line != ".\r\n" {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatalf("%d bytes of the article in %v: %v", n, time.Since(start), err)
		}
		n += len(line)
	}
	if n < 100000 {
		t.Errorf("the article has %d bytes, want 100000", n)
	}
}

// postMemory sends n posts, each answered want, over one connection to s and checks that the
// memory of dreaderd and its forks grows by at most 4 MiB after the first ten.
func postMemory(t *testing.T, s *Site, n, want int, post func(i int) string) {
	t.Helper()
	c := s.Reader(t)
	var r0 int64
	for i := range n + 10 {
		if i == 10 {
			r0 = feedTreeAnonKB(t, s.Proc.Pid())
		}
		c.ExpectCmd(340, "POST")
		c.MustSend(post(i))
		c.ExpectStatus(want, "POST")
	}
	d := feedTreeAnonKB(t, s.Proc.Pid()) - r0
	t.Logf("RssAnon of dreaderd and its forks: %+d kB in %d posts", d, n)
	if d > 4*1024 && !asanBuild() { // ASan keeps freed memory
		t.Errorf("%d posts over one connection: the memory grew by %d kB, want at most 4096", n, d)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestReaderEqualPostsMemory: a connection that posts many articles of the same size does not
// keep the memory of an article for each of them.
func TestReaderEqualPostsMemory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	_, spool := spoolStore(t)
	_, post := newPostSink(t, nil)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post})
	body := strings.Repeat(strings.Repeat("y", 126)+"\r\n", 480000/128)
	postMemory(t, s, 30, 240, func(i int) string {
		return requeuePostHead(msgID(t), fmt.Sprintf("segment %04d", i)) + body + ".\r\n"
	})
}

// TestReaderGrowingPostsMemory: the same for articles that are each a little larger than the last.
func TestReaderGrowingPostsMemory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	_, spool := spoolStore(t)
	_, post := newPostSink(t, nil)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post})
	line := strings.Repeat("y", 126) + "\r\n"
	postMemory(t, s, 60, 240, func(i int) string {
		return requeuePostHead(msgID(t), fmt.Sprintf("post %04d", i)) + strings.Repeat(line, 1500+32*i) + ".\r\n"
	})
}

// TestReaderRefusedGroupPostsMemory: a post refused because its first group is not in the
// reader's groups does not keep the rest of its Newsgroups list.
func TestReaderRefusedGroupPostsMemory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	_, spool := spoolStore(t)
	_, post := newPostSink(t, nil)
	access := "groupdef own\n    group local.*\nend\n" + accessWith("groups own")
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: access, Groups: []string{"other.x", "local.a"}})
	var names strings.Builder
	for i := range 40 { // 40 folded lines of 15 names, about 34 kB
		names.WriteString(strings.Repeat(fmt.Sprintf("local.a%02d.%s,", i, strings.Repeat("n", 46)), 15) + "\r\n ")
	}
	postMemory(t, s, 300, 441, func(int) string {
		return "From: a <a@example.invalid>\r\nSubject: x\r\nNewsgroups: other.x," + names.String() + "local.a\r\n\r\nbody\r\n.\r\n"
	})
}
