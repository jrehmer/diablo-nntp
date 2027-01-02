package e2e

// dreaderd/spool.c: what a client gets when the reply of the spool server ends inside a line
// (D-582), or when the overview record of the article it asked for by number goes away while the
// spool server answers (D-583).

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// articleServer is a spool server that hands the answer to the nth ARTICLE or HEAD command (from
// 1) to answer, which returns false to have the connection closed. A "mode reader" (flag M of
// dserver.hosts) goes to answer too, as MODE with n 0. It listens on ip.
func articleServer(t *testing.T, ip string, answer func(c *fakeserver.Conn, n int32, cmd, id string) bool) (*fakeserver.Server, *atomic.Int32) {
	t.Helper()
	asked := &atomic.Int32{}
	return fakeserver.New(t, fakeserver.Options{Addr: ip + ":0", Deadline: 2 * time.Minute, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if strings.EqualFold(line, "mode reader") {
				if !answer(c, 0, "MODE", "") {
					return
				}
			} else if len(f) < 2 || !(strings.EqualFold(f[0], "article") || strings.EqualFold(f[0], "head")) {
				_ = c.WriteLines("500 unknown command")
			} else if !answer(c, asked.Add(1), strings.ToUpper(f[0]), f[1]) {
				return
			}
		}
	}}), asked
}

// TestReaderSpoolClosesInsideLine (D-582): the spool server sends some lines, then a part of a
// line, and closes the connection. In the body the reply to the client ends after the last whole
// line, with the line about it and ".", every line with CRLF. In the header nothing has gone to
// the client yet: it gets the whole article from the next connection, and so does HDR by
// Message-ID, for which dreaderd asks with HEAD. The same goes for a part of the status line,
// and for a part of the reply to WHEREIS (localspool=), whose length can lack its last digits.
func TestReaderSpoolClosesInsideLine(t *testing.T) {
	for _, tc := range []struct{ name, cmd, last string }{
		{"text", "ARTICLE", "abc"},
		{"text and CR", "ARTICLE", "abc\r"},
		{"dot", "ARTICLE", "."},
		{"dot and CR", "ARTICLE", ".\r"},
		{"text and NUL", "ARTICLE", "abc\x00"},
		{"dot, CR and NUL", "ARTICLE", ".\r\x00"},
		{"body command", "BODY", "abc"},
		{"whole line", "ARTICLE", "abc\r\n"},
		{"header", "ARTICLE", "Subj"},
		{"header, dot, CR and NUL", "ARTICLE", ".\r\x00"},
		{"header of hdr", "HDR Subject", "Subj"},
		{"header of hdr, dot, CR and NUL", "HDR Subject", ".\r\x00"},
		{"status line, 1 octet", "ARTICLE", "2"},
		{"status line, 2 octets", "ARTICLE", "22"},
		{"status line, code only", "ARTICLE", "220"},
		{"status line, part of the id", "ARTICLE", "220 0 article <TestR"},
		{"status line of hdr", "HDR Subject", "221 0 <TestR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			head, body := splitArticle(newArticle(id, "e2e.test", "inside a line", "first line", "second line"))
			inStatus := strings.HasPrefix(tc.name, "status line")
			inHeader := inStatus || strings.HasPrefix(tc.name, "header")
			release := make(chan struct{})
			spool, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32, cmd, id string) bool {
				lines := slices.Concat([]string{map[string]string{"ARTICLE": "220", "HEAD": "221"}[cmd] + " 0 " + id}, head)
				if n == 1 && inHeader {
					if !inStatus {
						_ = c.WriteLines(lines[:3]...)
					}
					_, _ = c.Raw().Write([]byte(tc.last))
					return false
				}
				if cmd == "ARTICLE" {
					lines = append(append(lines, ""), body...)
				}
				_ = c.WriteLines(lines...)
				if n == 1 {
					select { // the client has the lines above
					case <-release:
					case <-time.After(30 * time.Second):
					}
					_, _ = c.Raw().Write([]byte(tc.last))
					return false
				}
				_ = c.WriteLines(".")
				return true
			})
			s := NewReaderSite(t, ReaderOptions{Spool: spool})
			defer keepBusy(t, s)()
			c := s.Reader(t)
			c.Deadline = 60 * time.Second
			c.MustSend(tc.cmd + " " + id + "\r\n")
			ok := map[string]int{"ARTICLE": 220, "BODY": 222, "HDR Subject": 225}[tc.cmd]
			if code, line, err := c.ReadStatus(); err != nil || code != ok {
				t.Fatalf("%s: %q %v, want %d", tc.cmd, line, err, ok)
			}
			close(release)
			got := c.ReadDotLines() // fails on a line without CRLF
			want := slices.Clone(body)
			switch {
			case tc.cmd == "HDR Subject":
				if len(got) != 1 || !strings.HasSuffix(got[0], " inside a line") {
					t.Errorf("HDR Subject: %q", got)
				}
			case tc.name == "whole line":
				want = append(want, "abc", cutReplyLine)
			case !inHeader:
				want = append(want, cutReplyLine)
			}
			if tc.cmd == "ARTICLE" {
				_, got = splitArticle(got)
			}
			if tc.cmd != "HDR Subject" && !slices.Equal(got, want) {
				t.Errorf("the server sends %q and closes: the client gets the body %q, want %q", tc.last, got, want)
			}
			c.ExpectCmd(111, "DATE") // the client is in step
			if n := asked.Load(); inHeader && n != 2 || !inHeader && n != 1 {
				t.Errorf("%d commands for the article at the spool server", n)
			}
		})
	}
	t.Run("whereis line", func(t *testing.T) {
		t.Parallel()
		id := msgID(t)
		art := newArticle(id, "e2e.test", "whereis", slices.Repeat([]string{strings.Repeat("w", 60)}, 40)...)
		text := strings.Join(art, "\n") + "\n"
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "art1"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		reply := "223 0 whereis " + id + " in art1 offset 0 length " + strconv.Itoa(len(text))
		var asked atomic.Int32
		spool := fakeserver.New(t, fakeserver.Options{Deadline: 2 * time.Minute, Handler: func(c *fakeserver.Conn) {
			for {
				line, err := c.ReadLine()
				if err != nil {
					return
				}
				if !strings.HasPrefix(line, "whereis ") {
					_ = c.WriteLines("500 unknown command")
				} else if asked.Add(1) == 1 {
					_, _ = c.Raw().Write([]byte(reply[:len(reply)-1]))
					return
				} else {
					_ = c.WriteLines(reply)
				}
			}
		}})
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{
			"dserver.hosts": "127.0.0.1\ts1p" + strconv.Itoa(spool.Port()) + "\tlocalspool=" + dir + "\n"}})
		defer keepBusy(t, s)()
		c := s.Reader(t)
		c.Deadline = 60 * time.Second
		c.ExpectCmd(220, "ARTICLE %s", id)
		_, want := splitArticle(art)
		if _, got := splitArticle(c.ReadDotLines()); !slices.Equal(got, want) {
			t.Errorf("the client gets %d body lines, the last %.70q, want %d", len(got), tailOfLines(got), len(want))
		}
		c.ExpectCmd(111, "DATE")
		if n := asked.Load(); n != 2 {
			t.Errorf("%d WHEREIS commands, want 2", n)
		}
	})
}

// TestReaderSpoolClosesEachTime (D-582): a spool server closes the connection inside the reply,
// each time it is asked, and nothing has gone to the client. The request comes to an end after
// the second time: a 430, or the answer of the other server, which gets ready during the second
// request. Nothing of the article is in the cache then but the copy of the other server, and the
// client is in step.
func TestReaderSpoolClosesEachTime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines int // whole lines of the reply that come: 1 is the status line, 3 has two header lines, 5 ends with the Subject
		last  string
	}{
		{"status line", 0, "22"},
		{"after the status line", 1, ""},
		{"between header lines", 3, ""},
		{"after the Subject", 5, ""},
		{"header line", 3, "Subj"},
		{"header, dot, CR and NUL", 3, ".\r\x00"},
	} {
		for _, cmd := range []string{"ARTICLE", "BODY", "HDR Subject"} {
			for _, servers := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s, %s, %d", tc.name, cmd, servers), func(t *testing.T) {
					t.Parallel()
					id := msgID(t)
					head, body := splitArticle(newArticle(id, "e2e.test", "each time", "body"))
					wantHead := lsRewritten(head) // the Path has this site's name in front
					// the server that closes has other values, so nothing of its replies can pass for the other's
					badHead := slices.Clone(head)
					for i, l := range badHead {
						badHead[i] = strings.NewReplacer("e2e.peer", "closes.peer", "E2E Test", "Closes", "each time", "closes").Replace(l)
					}
					reply := func(head []string, cmd, id string) []string {
						return slices.Concat([]string{map[string]string{"ARTICLE": "220", "HEAD": "221"}[cmd] + " 0 " + id}, head)
					}
					wait := func(c <-chan struct{}) {
						select {
						case <-c:
						case <-time.After(60 * time.Second):
						}
					}
					start, ready := make(chan struct{}), make(chan struct{})
					bad, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32, cmd, id string) bool {
						if cmd == "MODE" {
							return c.WriteLines("200 reader mode") == nil
						}
						_ = c.WriteLines(reply(badHead, cmd, id)[:tc.lines]...)
						_, _ = c.Raw().Write([]byte(tc.last))
						if n == 2 && servers == 2 {
							wait(ready)
						}
						return false
					})
					hosts := fmt.Sprintf("127.0.0.1\ts1p%dM\n", bad.Port())
					other := &atomic.Int32{}
					if servers == 2 {
						var good *fakeserver.Server
						good, other = articleServer(t, "127.0.0.2", func(c *fakeserver.Conn, _ int32, cmd, id string) bool {
							if cmd == "MODE" {
								wait(start) // not in service before
								return c.WriteLines("200 reader mode") == nil
							}
							l := reply(head, cmd, id)
							if cmd == "ARTICLE" {
								l = append(append(l, ""), body...)
							}
							return c.WriteLines(append(l, ".")...) == nil
						})
						hosts += fmt.Sprintf("127.0.0.2\ts2p%dM\n", good.Port())
					}
					s := NewReaderSite(t, ReaderOptions{Spool: bad, Config: map[string]string{"readercache": "on"},
						Files: map[string]string{"dserver.hosts": hosts}})
					defer keepBusy(t, s)()
					waitSpoolConnects(t, s, "127.0.0.1")
					c := s.Reader(t)
					c.Deadline = 60 * time.Second
					c.MustSend(cmd + " " + id + "\r\n")
					want := 430
					if servers == 2 {
						testkit.WaitFor(t, 60*time.Second, "the second request", func() bool { return asked.Load() == 2 })
						close(start)
						waitSpoolConnects(t, s, "127.0.0.2")
						close(ready)
						want = map[string]int{"ARTICLE": 220, "BODY": 222, "HDR Subject": 225}[cmd]
					}
					if code, line, err := c.ReadStatus(); err != nil || code != want {
						t.Fatalf("%s: %q %v, want %d", cmd, line, err, want)
					}
					if servers == 2 {
						l := c.ReadDotLines()
						if cmd == "ARTICLE" {
							var h []string
							if h, l = splitArticle(l); !slices.Equal(h, wantHead) {
								t.Errorf("%s: header %q, want %q", cmd, h, wantHead)
							}
						}
						if cmd != "HDR Subject" && !slices.Equal(l, body) || cmd == "HDR Subject" && (len(l) != 1 || !strings.HasSuffix(l[0], " each time")) {
							t.Errorf("%s: %q", cmd, l)
						}
					}
					c.ExpectCmd(111, "DATE")
					if servers == 2 && cmd != "HDR Subject" { // the whole article is in the cache
						c.ExpectCmd(220, "ARTICLE %s", id)
						if h, b := splitArticle(c.ReadDotLines()); !slices.Equal(h, wantHead) || !slices.Equal(b, body) {
							t.Errorf("ARTICLE after it: header %q, body %q, want %q and %q", h, b, wantHead, body)
						}
					} else if f := filesBelow(t, s.Dir+"/spool/cache"); len(f) != 0 {
						t.Errorf("in the cache: %q, want nothing", f)
					}
					if n, m := asked.Load(), other.Load(); n != 2 || m != int32(servers-1) {
						t.Errorf("%d commands at the server that closes and %d at the other one, want 2 and %d", n, m, servers-1)
					}
				})
			}
		}
	}
}

// TestReaderSpoolClosesNumberedArticle (D-582): the same for ARTICLE by number with one server.
// The status line and the header from the overview have gone to the client when the reply is cut
// in its header, so the end of the request is in the same reply: "(article not available)" in
// place of the body.
func TestReaderSpoolClosesNumberedArticle(t *testing.T) {
	id := msgID(t)
	spool, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, _ int32, _, id string) bool {
		_ = c.WriteLines("220 0 "+id, "Path: e2e.peer!not-for-mail")
		_, _ = c.Raw().Write([]byte("Subj"))
		return false
	})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercache": "on"}})
	fed := fakeserver.NewStore()
	fed.AddGroup("e2e.test", "x")
	feedReader(t, s, fed, "e2e.test", newArticle(id, "e2e.test", "numbered", "body"))
	defer keepBusy(t, s)()
	c := s.Reader(t)
	waitCount(t, c, "e2e.test", 1)
	c.Deadline = 60 * time.Second
	c.ExpectCmd(220, "ARTICLE 1")
	h, b := splitArticle(c.ReadDotLines())
	if headerValue(h, "Message-ID") != id || !slices.Equal(b, []string{"(article not available)"}) {
		t.Errorf("ARTICLE 1: header %q, body %q", h, b)
	}
	c.ExpectCmd(111, "DATE")
	if n := asked.Load(); n != 2 {
		t.Errorf("%d commands at the spool server, want 2", n)
	}
	if f := filesBelow(t, s.Dir+"/spool/cache"); len(f) != 0 {
		t.Errorf("in the cache: %q, want nothing", f)
	}
}

// TestReaderSpoolClosesWithoutReply (D-582): a spool server that closes the connection without any
// reply, as while it is restarted, does not count as a cut reply: the request waits for it, and the
// client gets the article the fourth time. For the limit see TestReaderSpoolAlwaysClosesSilently.
func TestReaderSpoolClosesWithoutReply(t *testing.T) {
	art := newArticle(msgID(t), "e2e.test", "restarted", "body")
	spool, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32, _, id string) bool {
		return n > 3 && c.WriteLines(slices.Concat([]string{"220 0 " + id}, art, []string{"."})...) == nil
	})
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	defer keepBusy(t, s)()
	c := s.Reader(t)
	c.Deadline = 90 * time.Second
	h, body := splitArticle(art)
	c.ExpectCmd(220, "ARTICLE %s", headerValue(h, "Message-ID"))
	if _, got := splitArticle(c.ReadDotLines()); !slices.Equal(got, body) {
		t.Errorf("the client gets the body %q, want %q", got, body)
	}
	if n := asked.Load(); n != 4 {
		t.Errorf("%d commands at the spool server, want 4", n)
	}
}

// TestReaderOverviewRecordGone (D-583): a client asks for an article by number, and the article
// is cancelled before the spool server answers. ARTICLE gets a 423 with the 220 of the spool
// server, whether the article comes with it or later; BODY, which needs nothing of the overview
// any more, gets the body. The commands sent after it get their own answers. The reader cache has
// the whole article afterwards, or nothing when the spool server closes before the end. When the
// headers of the overview have gone to the client before the cancel, it gets the rest from the
// next connection.
func TestReaderOverviewRecordGone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cmd   string
		piece int  // lines that come with the 220 (the others follow later); all with -1
		cut   bool // the connection closes after them
		late  bool // the cancel comes after the client's status line
	}{
		{"one piece", "ARTICLE", -1, false, false},
		{"status line first", "ARTICLE", 0, false, false},
		{"part of the header first", "ARTICLE", 2, false, false},
		{"part of the body first", "ARTICLE", 9, false, false},
		{"closed in the body", "ARTICLE", 9, true, false},
		{"body command", "BODY", 2, false, false},
		{"after the headers", "ARTICLE", 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			art := newArticle(id, "e2e.test", "record gone", "line 1", "line 2", "line 3", "line 4")
			head, body := splitArticle(art)
			cancelled, answered := make(chan struct{}), make(chan struct{})
			wait := func(c <-chan struct{}, d time.Duration) {
				select {
				case <-c:
				case <-time.After(d):
				}
			}
			spool, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, n int32, _, id string) bool {
				if n == 1 && !tc.late {
					wait(cancelled, 60*time.Second)
				}
				lines := append([]string{"220 0 article " + id}, art...)
				if n == 1 && tc.piece >= 0 {
					_, _ = c.Raw().Write([]byte(strings.Join(lines[:1+tc.piece], "\r\n") + "\r\n"))
					wait(answered, 2*time.Second) // before the fix there is no answer yet
					if tc.late {
						wait(cancelled, 60*time.Second)
					}
					if tc.cut {
						return false
					}
					lines = lines[1+tc.piece:]
				}
				_, _ = c.Raw().Write([]byte(strings.Join(append(lines, "."), "\r\n") + "\r\n"))
				return true
			})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"},
				Config: map[string]string{"readercache": "on", "readercanlock": "all"}})
			defer keepBusy(t, s)() // a closed connection to the spool server is soon made again
			feed := s.dialFrom(t, PeerIP)
			ihave := func(id string, a []string) {
				t.Helper()
				feed.ExpectCmd(335, "IHAVE %s", id)
				feed.MustSend(client.Stuff(a))
				if code, line, err := feed.ReadStatus(); err != nil || code != 235 {
					t.Fatalf("IHAVE: %q %v", line, err)
				}
			}
			ihave(id, art)
			c, other := s.Reader(t), s.Reader(t)
			waitCount(t, c, "e2e.test", 1)
			c.Deadline = 60 * time.Second
			cancel := func() {
				t.Helper()
				ca := cancelArticle(t, id, "e2e.test")
				h, _ := splitArticle(ca)
				ihave(headerValue(h, "Message-ID"), ca)
				testkit.WaitFor(t, 30*time.Second, "the article to be cancelled", func() bool {
					_, _ = other.Cmd("GROUP e2e.test")
					code, _ := other.Cmd("STAT 1")
					return code == 423
				})
				close(cancelled)
			}

			// RFC 3977 3.5: the answers come in the order of the commands
			c.MustSend(tc.cmd + " 1\r\nHEAD 1\r\nSTAT 1\r\nBODY 1\r\nHDR Subject 1\r\nDATE\r\n")
			testkit.WaitFor(t, 30*time.Second, "the request at the spool server", func() bool { return asked.Load() == 1 })
			if !tc.late {
				cancel()
			}
			line, err := c.ReadLine()
			if err != nil {
				t.Fatal(err)
			}
			close(answered)
			if tc.late {
				cancel()
			}
			want, commands := "423 ", int32(1)
			switch {
			case tc.cmd == "BODY":
				want = "222 1 " + id
			case tc.late:
				want, commands = "220 1 "+id, 2
			case tc.cut:
				commands = 2 // of the later client
			}
			if !strings.HasPrefix(line, want) {
				t.Fatalf("%s 1: the first line of the answer is %q, want %q", tc.cmd, line, want+"...")
			}
			if want != "423 " {
				got := c.ReadDotLines()
				if tc.cmd == "ARTICLE" {
					_, got = splitArticle(got)
				}
				if !slices.Equal(got, body) {
					t.Errorf("%s 1: body %q, want %q", tc.cmd, got, body)
				}
			}
			for _, cmd := range []string{"HEAD 1", "STAT 1", "BODY 1", "HDR Subject 1"} {
				code, line, err := c.ReadStatus()
				if code == 225 && strings.HasPrefix(cmd, "HDR") {
					if l := c.ReadDotLines(); len(l) != 0 { // dreaderd's answer for a range without articles
						t.Errorf("%s after it: %q, want an empty list", cmd, l)
					}
				} else if err != nil || code != 423 {
					t.Errorf("%s after it: %q %v, want 423", cmd, line, err)
				}
			}
			if code, line, err := c.ReadStatus(); err != nil || code != 111 {
				t.Errorf("DATE after them: %q %v, want 111", line, err)
			}

			if !tc.cut { // the 423 comes before the end of the article
				testkit.WaitFor(t, 30*time.Second, "the cache file", func() bool {
					return slices.ContainsFunc(filesBelow(t, s.Dir+"/spool/cache"), func(f string) bool { return !strings.HasSuffix(f, ".tmp") })
				})
			}
			for k := range 2 {
				code, line := other.Cmd("ARTICLE %s", id)
				if code != 220 {
					t.Fatalf("later ARTICLE %d by Message-ID: %q", k+1, line)
				}
				if h, b := splitArticle(other.ReadDotLines()); len(h) != len(head) || !slices.Equal(b, body) {
					t.Errorf("later ARTICLE %d by Message-ID: header %q, body %q, want %d header lines and %q", k+1, h, b, len(head), body)
				}
			}
			if n := asked.Load(); n != commands {
				t.Errorf("%d ARTICLE commands at the spool server, want %d: the article is in the cache", n, commands)
			}
		})
	}
}
