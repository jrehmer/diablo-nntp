package e2e

// dreaderd: a readerdef that is removed from dreader.access, or renamed, while a client that
// uses it is connected.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestReaderRemovedReaderdef (D-365): dreader.access has a readerdef DEFAULT with read and post,
// and a client is connected with another readerdef. The other readerdef is removed or renamed.
// The open session then has no rights: GROUP gets 480, POST 440, and a POST that has its 340
// gets 441. The clients of DEFAULT keep their rights, and so does an unchanged readerdef. Fails
// before the fix: the session got the rights of DEFAULT, 211 for a group that is not in its
// groups, 340 for POST and 240 for the article. Its commands and its group stay in the log.
func TestReaderRemovedReaderdef(t *testing.T) {
	const old = "readerdef members\n    read yes\n    post yes\n    groups own\nend\n" +
		"readerdef guests\n    read yes\n    groups own\nend\n" +
		"access 127.0.0.3 guests\naccess 127.0.0.4 members\n"
	const rest = "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
		"groupdef own\n    group e2e.test\nend\n" +
		"readerdef DEFAULT\n    read yes\n    post yes\nend\n" +
		"readerdef same\n    read yes\n    groups own\nend\n" +
		"access 127.0.0.5 DEFAULT\naccess 127.0.0.6 same\n"
	for _, c := range []struct{ name, now, greeting string }{
		{"removed", "", "502"},
		{"renamed", strings.NewReplacer("guests", "visitors", "members", "staff").Replace(old), "201"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			sink, post := newPostSink(t, nil)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: rest + "access 127.0.0.1 DEFAULT\n" + old,
				Config: map[string]string{"readerthreads": "16"}})
			guest := openSessions(t, s, "127.0.0.3", 1)[0]
			member := openSessions(t, s, "127.0.0.4", 1)[0]
			dflt := openSessions(t, s, "127.0.0.5", 1)[0]
			same := openSessions(t, s, "127.0.0.6", 1)[0]
			guest.ExpectCmd(211, "GROUP e2e.test")
			guest.ExpectCmd(411, "GROUP e2e.other")
			guest.ExpectCmd(440, "POST")
			member.ExpectCmd(340, "POST")

			// 127.0.0.2 is let in by the new file only; its process has the new rules then
			writeAccessAtomic(t, s, rest+"access 127.0.0.1,127.0.0.2 DEFAULT\n"+c.now)
			testkit.WaitFor(t, 20*time.Second, "the new dreader.access", func() bool {
				nc, _, line, err := rawDialFrom(t, s.Addr, "127.0.0.2", 5*time.Second)
				nc.Close()
				return err == nil && strings.HasPrefix(line, "200")
			})

			guest.ExpectCmd(480, "GROUP e2e.other")
			guest.ExpectCmd(480, "GROUP e2e.logged")
			guest.ExpectCmd(440, "POST")
			member.MustSend(strings.Replace(requeuePostHead(msgID(t), "x"), "e2e.test", "e2e.other", 1) + "x\r\n.\r\n")
			member.ExpectStatus(441, "the article of the open POST")
			if n := len(sink.got()); n != 0 {
				t.Errorf("the post server got %d articles, want none", n)
			}
			// vstats counts the harness's first connection and the one above until they are closed
			for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
				testkit.WaitFor(t, 20*time.Second, "the end of the connection from "+ip, func() bool {
					return strings.Contains(generalLog(s), "closed from "+ip+" ")
				})
			}
			stats := s.Run(t, "drcmd", "vstats")
			for _, want := range []string{"reader (none)=2 vs DEFAULT=2", "reader DEFAULT=1 vs", "reader same=1 vs"} {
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

			// the log of the open session, before another connection from its address
			guest.ExpectCmd(205, "QUIT")
			testkit.WaitFor(t, 20*time.Second, "the closed-from line of the open session", func() bool {
				return strings.Contains(generalLog(s), "closed from 127.0.0.3 ")
			})
			for _, want := range []string{"< GROUP e2e.logged", "$ group e2e.test articles 0"} {
				if !strings.Contains(generalLog(s), want) {
					t.Errorf("no %q in general.log", want)
				}
			}

			// a new connection has the readerdef of the new file
			nc, _, line, err := rawDialFrom(t, s.Addr, "127.0.0.3", 5*time.Second)
			nc.Close()
			if err != nil || !strings.HasPrefix(line, c.greeting) {
				t.Errorf("new connection: %q (%v), want %s", line, err, c.greeting)
			}
		})
	}
}

// TestReaderRemovedReaderdefTimeout (D-365): a session whose readerdef is removed from
// dreader.access has the idletimeout and sessiontimeout of the readerdef DEFAULT in the new
// file: it gets the 400 and the close. The start of a line, without its end, makes dreaderd look
// at the session at once, not in its pass over all sessions every 30 seconds.
func TestReaderRemovedReaderdefTimeout(t *testing.T) {
	for _, c := range []struct{ option, want string }{
		{"idletimeout", "Idle timeout."},
		{"sessiontimeout", "Session timeout."},
	} {
		t.Run(c.option, func(t *testing.T) {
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
			writeAccessAtomic(t, s, "readerdef DEFAULT\n    read yes\n    "+c.option+" 2\nend\naccess 127.0.0.1,127.0.0.2 DEFAULT\n")
			testkit.WaitFor(t, 20*time.Second, "the new dreader.access", func() bool {
				nc, _, line, err := rawDialFrom(t, s.Addr, "127.0.0.2", 5*time.Second)
				nc.Close()
				return err == nil && strings.HasPrefix(line, "201")
			})
			time.Sleep(4 * time.Second)
			if _, err := nc.Write([]byte("DA")); err != nil {
				t.Fatal(err)
			}
			lines, closed := readToClose(nc, br, 15*time.Second)
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "400 ") || !strings.HasSuffix(lines[0], c.want) || !closed {
				t.Errorf("after 4 seconds: %q, closed %v; want one 400 with %q and the close", lines, closed, c.want)
			}
		})
	}
}
