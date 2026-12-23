package e2e

// dreaderd: what a connection may do without read access. A readerdef reads only with
// "read yes" (the default is no, samples/dreader.access).

import (
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// The client addresses of readAccessConf besides 127.0.0.1 (post only; a login as fred
// selects rpfred, which reads) and PeerIP (feed only: feeds the test's articles).
const (
	readAccessReadIP     = "127.0.0.3" // read and post
	readAccessLoginIP    = "127.0.0.4" // post only, after a login as fred
	readAccessFeedPostIP = "127.0.0.5" // feed and post
	readAccessFeedReadIP = "127.0.0.6" // feed and read
)

const readAccessConf = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
authdef fred
    user fred
    pass fredspass
end
readerdef po
    post yes
    allownewnews yes
end
readerdef rpfred
    read yes
    post yes
    allownewnews yes
    auth fred
end
readerdef rp
    read yes
    post yes
    allownewnews yes
end
readerdef pologin
    post yes
    allownewnews yes
    auth fred
end
readerdef feedpost
    feed yes
    post yes
end
readerdef feedread
    feed yes
    read yes
end
readerdef feed
    feed yes
end
access 127.0.0.1 po
access 127.0.0.1 rpfred
access ` + readAccessReadIP + ` rp
access ` + readAccessLoginIP + ` pologin
access ` + readAccessFeedPostIP + ` feedpost
access ` + readAccessFeedReadIP + ` feedread
access ` + PeerIP + ` feed
`

// readAccessCmd is a command, the code it gets when it is served, and whether a data block
// follows that code.
type readAccessCmd struct {
	cmd   string
	ok    int
	multi bool
}

// readAccessCmds are the commands that return articles, overview or header data, or groups
// and their contents, for e2e.test holding id1 (number 1) and id2 (number 2). In this order
// a reader gets ok from each: GROUP selects the group, ARTICLE 1 makes 1 the current article
// for NEXT and LAST.
func readAccessCmds(id1, id2 string) []readAccessCmd {
	return []readAccessCmd{
		{"GROUP e2e.test", 211, false},
		{"LISTGROUP e2e.test", 211, true},
		{"STAT 1", 223, false},
		{"ARTICLE 1", 220, true},
		{"NEXT", 223, false},
		{"LAST", 223, false},
		{"HEAD 2", 221, true},
		{"BODY 1", 222, true},
		{"ARTICLE " + id2, 220, true},
		{"HEAD " + id1, 221, true},
		{"BODY " + id2, 222, true},
		{"STAT " + id1, 223, false},
		{"OVER 1-2", 224, true},
		{"XOVER 1-2", 224, true},
		{"HDR Subject 1-2", 225, true},
		{"XHDR Subject 1-2", 221, true},
		{"XPAT Subject 1-2 *", 221, true},
		{"NEWNEWS e2e.* 20000101 000000 GMT", 230, true},
		{"NEWGROUPS 20000101 000000 GMT", 231, true},
		{"XGTITLE e2e.*", 282, true},
		{"LIST", 215, true},
		{"LIST ACTIVE", 215, true},
		{"LIST ACTIVE.TIMES", 215, true},
		{"LIST NEWSGROUPS", 215, true},
		{"LIST SUBSCRIPTIONS", 215, true},
	}
}

// readAccessFree are commands that stay available without read access: they describe the
// server, not its articles or groups.
var readAccessFree = []readAccessCmd{
	{"DATE", 111, false},
	{"LIST OVERVIEW.FMT", 215, true},
	{"LIST HEADERS", 215, true},
	{"LIST DISTRIB.PATS", 215, true},
	{"LIST DISTRIBUTIONS", 215, true},
	{"LIST MODERATORS", 215, true},
}

// readAccessServe sends each command and wants its ok code (and reads its data block).
func readAccessServe(t *testing.T, c *client.Conn, who string, cmds []readAccessCmd) {
	t.Helper()
	for _, rc := range cmds {
		code, line := c.Cmd("%s", rc.cmd)
		if code != rc.ok {
			t.Errorf("%s: %s: %q, want %d", who, rc.cmd, line, rc.ok)
			continue
		}
		if rc.multi {
			c.ReadDotLines()
		}
	}
}

// readAccessRefuse sends each command and wants the refusal code want. A command served
// instead has its data block read, so that the next one is checked as well.
func readAccessRefuse(t *testing.T, c *client.Conn, who string, want int, cmds []readAccessCmd) {
	t.Helper()
	for _, rc := range cmds {
		code, line := c.Cmd("%s", rc.cmd)
		if code == want {
			continue
		}
		if code == rc.ok && rc.multi {
			lines := c.ReadDotLines()
			t.Errorf("%s: %s: %q and %d lines, want %d", who, rc.cmd, line, len(lines), want)
			continue
		}
		t.Errorf("%s: %s: %q, want %d", who, rc.cmd, line, want)
	}
}

// readAccessHelp returns the command names HELP lists.
func readAccessHelp(t *testing.T, c *client.Conn) []string {
	t.Helper()
	c.ExpectCmd(100, "HELP")
	var names []string
	for _, l := range c.ReadDotLines() {
		if f := strings.Fields(l); len(f) > 0 {
			names = append(names, f[0])
		}
	}
	return names
}

// readAccessPost posts an article on c and waits until the outgoing server has it.
func readAccessPost(t *testing.T, c *client.Conn, posted *collector, subject string) {
	t.Helper()
	id := msgID(t)
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff([]string{
		"From: E2E Poster <poster@example.invalid>",
		"Newsgroups: e2e.test",
		"Subject: " + subject,
		"Message-ID: " + id,
		"",
		"posted body",
	}))
	c.ExpectStatus(240, "POST article")
	testkit.WaitFor(t, 15*time.Second, "the post at the outgoing server", func() bool {
		return slices.Contains(posted.list(), id)
	})
}

// readAccessIhave feeds a new article to e2e.other with IHAVE on the feed connection p.
func readAccessIhave(t *testing.T, p *client.Conn, st *fakeserver.Store, subject string) {
	t.Helper()
	id := msgID(t)
	a := newArticle(id, "e2e.other", subject, "fed body")
	head, body := splitArticle(a)
	st.AddArticle("e2e.other", fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(a))
	p.ExpectStatus(235, "IHAVE "+id)
}

// TestReaderReadAccess: a connection whose readerdef has no "read yes" gets no articles,
// overview or header data, and no groups or group lists. GROUP, LISTGROUP, STAT, ARTICLE,
// NEXT, LAST, HEAD, BODY (by number and message-id), OVER, XOVER, XZVER, HDR, XHDR, XPAT,
// NEWNEWS, NEWGROUPS, XGTITLE, LIST (no keyword), LIST ACTIVE, ACTIVE.TIMES, NEWSGROUPS and
// SUBSCRIPTIONS answer 480 while the client may still log in (a login can select a readerdef
// that reads) and 502 after a login (RFC 3977 3.2.1). The connection stays usable: DATE, the
// LIST keywords that describe the server (OVERVIEW.FMT, HEADERS, DISTRIB.PATS,
// DISTRIBUTIONS, MODERATORS), CAPABILITIES (POST, no READER), MODE READER and POST work, and
// HELP leaves the refused commands out. A feed and post peer without read gets 480 for
// ARTICLE, HEAD and BODY in transit mode and for GROUP, ARTICLE and LIST ACTIVE after MODE
// READER, while IHAVE, CHECK and TAKETHIS work. Controls: a readerdef with read, a login that
// selects one, and a feed and read peer are served as before. Before the fix the readerdef's
// read setting only changed the greeting ("(no reading)"): every command was served.
func TestReaderReadAccess(t *testing.T) {
	st, spool := spoolStore(t)
	st.AddGroup("e2e.other", "e2e other group")
	post, posted := newPeer(t, &fakeserver.PeerOptions{})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: readAccessConf})
	id1, id2 := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test",
		newArticle(id1, "e2e.test", "read access one", "body one"),
		newArticle(id2, "e2e.test", "read access two", "body two"))
	r := s.dialFrom(t, readAccessReadIP)
	testkit.WaitFor(t, testkit.Deadline(), "the two articles in GROUP e2e.test", func() bool {
		_, line := r.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] == "2"
	})
	r.ExpectCmd(205, "QUIT")
	cmds := readAccessCmds(id1, id2)

	t.Run("read", func(t *testing.T) {
		c := s.dialFrom(t, readAccessReadIP)
		defer c.ExpectCmd(205, "QUIT")
		readAccessServe(t, c, "read", cmds)
		readAccessServe(t, c, "read", readAccessFree)
		if help := readAccessHelp(t, c); !slices.Contains(help, "article") || !slices.Contains(help, "group") {
			t.Errorf("read: HELP lists %q, want article and group in it", help)
		}
		readAccessPost(t, c, posted, "read access read")
	})

	t.Run("post-only", func(t *testing.T) {
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		if !strings.Contains(c.Greeting, "(no reading)") {
			t.Errorf("post-only greeting %q, want \"(no reading)\" in it", c.Greeting)
		}
		// before GROUP: without a group XZVER is no data block when it is served
		readAccessRefuse(t, c, "post-only", 480, []readAccessCmd{{"XZVER 1-2", 224, false}})
		readAccessRefuse(t, c, "post-only", 480, cmds)
		readAccessServe(t, c, "post-only", readAccessFree)
		caps, lines := c.Capabilities()
		if _, ok := caps["POST"]; !ok {
			t.Errorf("post-only: CAPABILITIES %q, want POST", lines)
		}
		if _, ok := caps["READER"]; ok {
			t.Errorf("post-only: CAPABILITIES %q, want no READER", lines)
		}
		help := readAccessHelp(t, c)
		for _, name := range []string{"article", "body", "head", "stat", "group", "listgroup", "over", "xover", "hdr", "xhdr", "xpat", "newgroups"} {
			if slices.Contains(help, name) {
				t.Errorf("post-only: HELP lists %s: %q", name, help)
			}
		}
		for _, name := range []string{"post", "date", "list", "quit"} {
			if !slices.Contains(help, name) {
				t.Errorf("post-only: HELP does not list %s: %q", name, help)
			}
		}
		if line := c.ExpectCmd(200, "MODE READER"); !strings.Contains(line, "(no reading)") {
			t.Errorf("post-only: MODE READER %q, want \"(no reading)\" in it", line)
		}
		readAccessPost(t, c, posted, "read access post-only")
		readAccessRefuse(t, c, "post-only after POST", 480, cmds[:1])
	})

	t.Run("post-only after login", func(t *testing.T) {
		c := s.dialFrom(t, readAccessLoginIP)
		defer c.ExpectCmd(205, "QUIT")
		c.ExpectCmd(381, "AUTHINFO USER fred")
		c.ExpectCmd(281, "AUTHINFO PASS fredspass")
		readAccessRefuse(t, c, "post-only after login", 502, cmds)
		readAccessServe(t, c, "post-only after login", readAccessFree)
		readAccessPost(t, c, posted, "read access post-only after login")
	})

	t.Run("login selects read", func(t *testing.T) {
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		readAccessRefuse(t, c, "before login", 480, cmds[:1])
		c.ExpectCmd(381, "AUTHINFO USER fred")
		c.ExpectCmd(281, "AUTHINFO PASS fredspass")
		readAccessServe(t, c, "after login", cmds)
	})

	t.Run("feed and post", func(t *testing.T) {
		p := s.dialFrom(t, readAccessFeedPostIP)
		defer p.ExpectCmd(205, "QUIT")
		transit := []readAccessCmd{
			{"ARTICLE " + id1, 220, true},
			{"HEAD " + id1, 221, true},
			{"BODY " + id2, 222, true},
		}
		readAccessRefuse(t, p, "feed and post, transit", 480, transit)
		readAccessIhave(t, p, st, "read access feed and post")
		p.ExpectCmd(200, "MODE READER")
		readAccessRefuse(t, p, "feed and post, reader mode", 480, []readAccessCmd{
			{"GROUP e2e.test", 211, false},
			{"ARTICLE " + id1, 220, true},
			{"LIST ACTIVE", 215, true},
		})
		p.ExpectCmd(111, "DATE")

		// streaming
		q := s.dialFrom(t, readAccessFeedPostIP)
		defer q.ExpectCmd(205, "QUIT")
		q.ExpectCmd(203, "MODE STREAM")
		id := msgID(t)
		a := newArticle(id, "e2e.other", "read access takethis", "taken body")
		head, body := splitArticle(a)
		st.AddArticle("e2e.other", fakeserver.Article{MessageID: id, Headers: head, Body: body})
		q.ExpectCmd(238, "CHECK %s", id)
		q.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(a))
		q.ExpectStatus(239, "TAKETHIS "+id)
		readAccessRefuse(t, q, "feed and post, streaming", 480, transit[:1])
	})

	t.Run("feed and read", func(t *testing.T) {
		p := s.dialFrom(t, readAccessFeedReadIP)
		defer p.ExpectCmd(205, "QUIT")
		readAccessServe(t, p, "feed and read, transit", []readAccessCmd{
			{"ARTICLE " + id1, 220, true},
			{"HEAD " + id1, 221, true},
			{"BODY " + id2, 222, true},
		})
		readAccessIhave(t, p, st, "read access feed and read")
		p.ExpectCmd(201, "MODE READER")
		readAccessServe(t, p, "feed and read, reader mode", []readAccessCmd{
			{"GROUP e2e.test", 211, false},
			{"ARTICLE " + id1, 220, true},
			{"LIST ACTIVE", 215, true},
		})
	})
}
