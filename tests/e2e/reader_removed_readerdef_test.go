package e2e

// dreaderd: a readerdef that is removed from dreader.access, or renamed, while a client that
// uses it is connected.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// TestReaderRemovedReaderdef (D-365): dreader.access has a readerdef DEFAULT with read and post,
// and a client is connected with another readerdef. The other readerdef is removed or renamed.
// The open session then has no rights: GROUP gets 480, or 502 after a login, POST 440, and a POST
// that has its 340 gets 441. The clients of DEFAULT keep their rights, and so does an unchanged
// readerdef. When the readerdef is back under its name, the session has its rights again. Fails
// before the fix: the session got the rights of DEFAULT, 211 for a group that is not in its
// groups, 340 for POST and 240 for the article. Its commands and its group stay in the log.
func TestReaderRemovedReaderdef(t *testing.T) {
	const old = "readerdef members\n    read yes\n    post yes\n    groups own\nend\n" +
		"readerdef guests\n    read yes\n    groups own\nend\n" +
		"readerdef logins\n    read yes\n    groups own\n    auth pw\nend\n" +
		"access 127.0.0.3 guests\naccess 127.0.0.4 members\naccess 127.0.0.9 logins\n"
	const rest = "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
		"groupdef own\n    group e2e.test\nend\nauthdef pw\n    user fred\n    pass secret\nend\n" +
		"readerdef DEFAULT\n    read yes\n    post yes\nend\n" +
		"readerdef same\n    read yes\n    groups own\nend\n" +
		"access 127.0.0.5 DEFAULT\naccess 127.0.0.6 same\n"
	for _, c := range []struct{ name, now, greeting string }{
		{"removed", "", "502"},
		{"renamed", strings.NewReplacer("guests", "visitors", "members", "staff", "logins", "users").Replace(old), "200"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			sink, post := newPostSink(t, nil)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: rest + "access 127.0.0.1 DEFAULT\n" + old,
				Config: map[string]string{"readerthreads": "16"}})
			guest := openSessions(t, s, "127.0.0.3", 1)[0]
			member := openSessions(t, s, "127.0.0.4", 1)[0]
			login := openSessions(t, s, "127.0.0.9", 1)[0]
			login.ExpectCmd(381, "AUTHINFO USER fred")
			login.ExpectCmd(281, "AUTHINFO PASS secret")
			login.ExpectCmd(211, "GROUP e2e.test")
			dflt := openSessions(t, s, "127.0.0.5", 1)[0]
			same := openSessions(t, s, "127.0.0.6", 1)[0]
			guest.ExpectCmd(211, "GROUP e2e.test")
			guest.ExpectCmd(411, "GROUP e2e.other")
			guest.ExpectCmd(440, "POST")
			member.ExpectCmd(340, "POST")

			// 127.0.0.2 is let in by the new file only
			installAccess(t, s, rest+"access 127.0.0.1,127.0.0.2 DEFAULT\n"+c.now, "127.0.0.2")

			guest.ExpectCmd(480, "GROUP e2e.other")
			guest.ExpectCmd(480, "GROUP e2e.logged")
			guest.ExpectCmd(440, "POST")
			login.ExpectCmd(502, "GROUP e2e.test")
			login.ExpectCmd(440, "POST")
			member.MustSend(strings.Replace(requeuePostHead(msgID(t), "x"), "e2e.test", "e2e.other", 1) + "x\r\n.\r\n")
			member.ExpectStatus(441, "the article of the open POST")
			if n := len(sink.got()); n != 0 {
				t.Errorf("the post server got %d articles, want none", n)
			}
			stats := s.Run(t, "drcmd", "vstats")
			for _, want := range []string{"reader (none)=3 vs DEFAULT=3", "reader DEFAULT=1 vs", "reader same=1 vs"} {
				if !strings.Contains(stats, want) {
					t.Errorf("vstats %q, want %q", stats, want)
				}
			}

			// the controls
			dflt.ExpectCmd(211, "GROUP e2e.other")
			dflt.ExpectCmd(340, "POST")
			dflt.MustSend(requeuePostHead(msgID(t), "y") + "y\r\n.\r\n")
			dflt.ExpectStatus(240, "the article of DEFAULT")
			same.ExpectCmd(211, "GROUP e2e.test")
			same.ExpectCmd(411, "GROUP e2e.other")

			// the log of a session that ends while its readerdef is gone, the only one from its address
			guest.ExpectCmd(205, "QUIT")
			testkit.WaitFor(t, 20*time.Second, "the closed-from line of the open session", func() bool {
				return strings.Contains(generalLog(s), "closed from 127.0.0.3 ")
			})
			for _, want := range []string{"< GROUP e2e.logged", "$ group e2e.test articles 0"} {
				found := false
				for l := range strings.Lines(generalLog(s)) {
					found = found || strings.Contains(l, " 127.0.0.3 [") && strings.Contains(l, want)
				}
				if !found {
					t.Errorf("no %q of 127.0.0.3 in general.log", want)
				}
			}

			// a new connection has the readerdef of the new file
			nc, _, line, err := rawDialFrom(t, s.Addr, "127.0.0.4", 5*time.Second)
			nc.Close()
			if err != nil || !strings.HasPrefix(line, c.greeting) {
				t.Errorf("new connection: %q (%v), want %s", line, err, c.greeting)
			}

			// the readerdefs are back under their names; 127.0.0.10 is let in by this file only
			installAccess(t, s, rest+"access 127.0.0.1,127.0.0.10 DEFAULT\n"+old, "127.0.0.10")
			for _, c := range []*client.Conn{member, login} {
				c.ExpectCmd(211, "GROUP e2e.test")
				c.ExpectCmd(411, "GROUP e2e.other")
			}
		})
	}
}

// installAccess writes a new dreader.access and waits until the reader process has loaded it: ip,
// which only this file lets in, is greeted. It then waits for the end of that connection and of the
// harness's first one, which the main process counts for a moment longer.
func installAccess(t *testing.T, s *Site, access, ip string) {
	t.Helper()
	writeAccessAtomic(t, s, access)
	testkit.WaitFor(t, 20*time.Second, "the new dreader.access", func() bool {
		nc, _, line, err := rawDialFrom(t, s.Addr, ip, 5*time.Second)
		nc.Close()
		return err == nil && strings.HasPrefix(line, "20")
	})
	for _, ip := range []string{"127.0.0.1", ip} {
		testkit.WaitFor(t, 20*time.Second, "the end of the connection from "+ip, func() bool {
			return strings.Contains(generalLog(s), "closed from "+ip+" ")
		})
	}
}

// TestReaderRemovedReaderdefVserver (D-365): a session whose readerdef is removed from
// dreader.access has the vserver of the readerdef DEFAULT, here va. It is counted there and leaves
// the only place of the vserver DEFAULT (maxconnpervs 1) to a client of that vserver. A vserver
// that the interface has selected, vb, stays.
func TestReaderRemovedReaderdefVserver(t *testing.T) {
	t.Run("interface", func(t *testing.T) {
		const rest = "vserverdef va\n    hostname va.example\nend\nvserverdef vb\n    hostname vb.example\n    interface 127.0.0.1\nend\n" +
			"readerdef DEFAULT\n    read yes\n    vserver va\nend\n"
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerthreads": "16"},
			Access: rest + "access 127.0.0.1 DEFAULT\nreaderdef members\n    read yes\nend\naccess 127.0.0.3 members\n"})
		member := openSessions(t, s, "127.0.0.3", 1)[0]
		installAccess(t, s, rest+"access 127.0.0.1,127.0.0.2 DEFAULT\n", "127.0.0.2")
		if stats, want := s.Run(t, "drcmd", "vstats"), "reader (none)=1 vs vb=1"; !strings.Contains(stats, want) {
			t.Errorf("vstats %q, want %q", stats, want)
		}
		if code, line := member.Cmd("MODE READER"); code != 502 || !strings.HasPrefix(line, "502 vb.example: ") {
			t.Errorf("MODE READER in the open session: %q, want 502 vb.example", line)
		}
	})

	const rest = "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\nvserverdef va\n    hostname va.example\nend\n" +
		"readerdef DEFAULT\n    read yes\n    vserver va\nend\n" +
		"readerdef plain\n    read yes\n    vserver DEFAULT\n    maxconnpervs 1\nend\naccess 127.0.0.4 plain\n"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerthreads": "16"},
		Access: rest + "access 127.0.0.1 DEFAULT\nreaderdef members\n    read yes\n    vserver va\nend\naccess 127.0.0.3 members\n"})
	member := openSessions(t, s, "127.0.0.3", 1)[0]
	installAccess(t, s, rest+"access 127.0.0.1,127.0.0.2 DEFAULT\n", "127.0.0.2")
	plain := s.dialFrom(t, "127.0.0.4")
	if want := "201 " + PathHost + " "; !strings.HasPrefix(plain.Greeting, want) {
		t.Errorf("greeting on the vserver DEFAULT: %q, want %q", plain.Greeting, want)
	}
	stats := s.Run(t, "drcmd", "vstats")
	for _, want := range []string{"reader (none)=1 vs va=1", "reader plain=1 vs DEFAULT=1"} {
		if !strings.Contains(stats, want) {
			t.Errorf("vstats %q, want %q", stats, want)
		}
	}
	if code, line := member.Cmd("MODE READER"); code != 502 || !strings.HasPrefix(line, "502 va.example: ") {
		t.Errorf("MODE READER in the open session: %q, want 502 va.example", line)
	}
}

// TestReaderRemovedReaderdefTimeout (D-365): a session whose readerdef is removed from
// dreader.access has the idletimeout and sessiontimeout of the readerdef DEFAULT in the new
// file: it gets the 400 and the close. The start of a line, without its end, makes dreaderd look
// at the session at once, not in its pass over all sessions every 30 seconds. The bytelimit of
// DEFAULT ends the session after its next command, and its ratelimit holds for the replies.
func TestReaderRemovedReaderdefTimeout(t *testing.T) {
	for _, c := range []struct {
		option, send, want string
		lines              int
	}{
		{"idletimeout 2", "DA", "Idle timeout.", 1},
		{"sessiontimeout 2", "DA", "Session timeout.", 1},
		{"bytelimit 20", "DATE\r\n", "Session byte limit reached.", 2},
		{"ratelimit 100 other", "HELP\r\n", "", 0},
	} {
		t.Run(strings.Fields(c.option)[0], func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerthreads": "16"},
				Access: "readerdef DEFAULT\n    read yes\nend\nreaderdef guests\n    read yes\nend\n" +
					"access 127.0.0.1 DEFAULT\naccess 127.0.0.3 guests\n"})
			nc, br, line, err := rawDialFrom(t, s.Addr, "127.0.0.3", 10*time.Second)
			if err != nil || !strings.HasPrefix(line, "201") {
				t.Fatalf("greeting %q (%v), want 201", line, err)
			}
			fmt.Fprint(nc, "DATE\r\n") // a command, so that readerinitialtimeout does not end the session
			if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "111 ") {
				t.Fatalf("DATE: %q (%v), want 111", line, err)
			}
			installAccess(t, s, "readerdef DEFAULT\n    read yes\n    "+c.option+"\nend\naccess 127.0.0.1,127.0.0.2 DEFAULT\n", "127.0.0.2")
			if strings.HasSuffix(c.option, "timeout 2") {
				time.Sleep(4 * time.Second)
			}
			start := time.Now()
			if _, err := nc.Write([]byte(c.send)); err != nil {
				t.Fatal(err)
			}
			if c.lines == 0 { // HELP has several hundred bytes: some seconds at 100 a second
				nc.SetReadDeadline(start.Add(60 * time.Second))
				n := 0
				for line != ".\r\n" {
					if line, err = br.ReadString('\n'); err != nil {
						t.Fatalf("HELP: %v after %d bytes", err, n)
					}
					n += len(line)
				}
				if d := time.Since(start); d < 1500*time.Millisecond {
					t.Errorf("HELP: %d bytes in %v, want 100 a second", n, d)
				}
				return
			}
			lines, closed := readToClose(nc, br, 15*time.Second)
			last := strings.Join(lines[max(0, len(lines)-1):], "")
			if len(lines) != c.lines || !strings.HasPrefix(last, "400 ") || !strings.HasSuffix(last, c.want) || !closed {
				t.Errorf("%q, closed %v; want %d lines, the last a 400 with %q, and the close", lines, closed, c.lines, c.want)
			}
		})
	}
}
