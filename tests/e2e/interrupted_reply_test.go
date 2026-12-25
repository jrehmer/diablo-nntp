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
// 1) to answer, which returns false to have the connection closed. It listens on ip.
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
			if len(f) < 2 || !(strings.EqualFold(f[0], "article") || strings.EqualFold(f[0], "head")) {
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
// each time it is asked, and nothing has gone to the client. The request comes to an
// end: a 430 after the second time, or the answer of another server. Nothing of the article is
// in the cache then but the copy of the other server, and the client is in step.
func TestReaderSpoolClosesEachTime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines int // whole lines of the reply that come: 1 is the status line, 3 has two header lines
		last  string
	}{
		{"status line", 0, "22"},
		{"after the status line", 1, ""},
		{"between header lines", 3, ""},
		{"header line", 3, "Subj"},
		{"header, dot, CR and NUL", 3, ".\r\x00"},
	} {
		for _, cmd := range []string{"ARTICLE", "BODY", "HDR Subject"} {
			for _, servers := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s, %s, %d", tc.name, cmd, servers), func(t *testing.T) {
					t.Parallel()
					id := msgID(t)
					head, body := splitArticle(newArticle(id, "e2e.test", "each time", "body"))
					reply := func(cmd, id string) []string {
						return slices.Concat([]string{map[string]string{"ARTICLE": "220", "HEAD": "221"}[cmd] + " 0 " + id}, head)
					}
					bad, asked := articleServer(t, "127.0.0.1", func(c *fakeserver.Conn, _ int32, cmd, id string) bool {
						_ = c.WriteLines(reply(cmd, id)[:tc.lines]...)
						_, _ = c.Raw().Write([]byte(tc.last))
						return false
					})
					hosts := fmt.Sprintf("127.0.0.1\ts1p%d\n", bad.Port())
					if servers == 2 {
						good, _ := articleServer(t, "127.0.0.2", func(c *fakeserver.Conn, _ int32, cmd, id string) bool {
							l := reply(cmd, id)
							if cmd == "ARTICLE" {
								l = append(append(l, ""), body...)
							}
							return c.WriteLines(append(l, ".")...) == nil
						})
						hosts += fmt.Sprintf("127.0.0.2\ts2p%d\n", good.Port())
					}
					s := NewReaderSite(t, ReaderOptions{Spool: bad, Config: map[string]string{"readercache": "on"},
						Files: map[string]string{"dserver.hosts": hosts}})
					defer keepBusy(t, s)()
					c := s.Reader(t)
					c.Deadline = 60 * time.Second
					want := 430
					if servers == 2 {
						testkit.WaitFor(t, 30*time.Second, "the second server", func() bool {
							return strings.Contains(generalLog(s), "connect(127.0.0.2) 200")
						})
						want = map[string]int{"ARTICLE": 220, "BODY": 222, "HDR Subject": 225}[cmd]
					}
					c.ExpectCmd(want, "%s %s", cmd, id)
					if servers == 2 {
						l := c.ReadDotLines()
						if cmd == "ARTICLE" {
							_, l = splitArticle(l)
						}
						if w := body; cmd != "HDR Subject" && !slices.Equal(l, w) || cmd == "HDR Subject" && (len(l) != 1 || !strings.HasSuffix(l[0], " each time")) {
							t.Errorf("%s: %q", cmd, l)
						}
					}
					c.ExpectCmd(111, "DATE")
					if n := asked.Load(); servers == 1 && n != 2 || n > 2 {
						t.Errorf("%d commands at the server that closes, want 2", n)
					}
					cached := 0
					if servers == 2 && cmd != "HDR Subject" {
						cached = 1
					}
					testkit.WaitFor(t, 10*time.Second, fmt.Sprintf("%d files in the cache", cached), func() bool {
						return len(filesBelow(t, s.Dir+"/spool/cache")) == cached
					})
				})
			}
		}
	}
}

// TestReaderSpoolClosesWithoutReply (D-582): a spool server that closes the connection without any
// reply, as while it is restarted, does not count: the request waits for it, and the client gets
// the article the fourth time.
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
