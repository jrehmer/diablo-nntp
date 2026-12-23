package e2e

// Replies of dreaderd and diablo that echo a word the client sent (ReplyEcho() in lib/subs.c),
// and message-ids with a control byte (MsgId() in lib/msgid.c).

import (
	"bufio"
	"bytes"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// echoConn is a raw connection to dreaderd whose replies are read with their line ends, so a
// CR or LF before the terminating CRLF shows (the testkit client and nulLineConn trim them).
type echoConn struct {
	t *testing.T
	c net.Conn
	r *bufio.Reader
}

func dialEcho(t *testing.T, addr, from string) *echoConn {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}, Timeout: 10 * time.Second}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s from %s: %v", addr, from, err)
	}
	t.Cleanup(func() { c.Close() })
	e := &echoConn{t: t, c: c, r: bufio.NewReader(c)}
	if g := e.raw(); !strings.HasPrefix(g, "20") {
		t.Fatalf("greeting from %s: %q", from, g)
	}
	return e
}

// raw reads one line, up to and with its LF.
func (e *echoConn) raw() string {
	e.t.Helper()
	e.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	l, err := e.r.ReadString('\n')
	if err != nil {
		e.t.Fatalf("read: %q %v", l, err)
	}
	return l
}

// reply reads a reply line and fails the test unless it is one line as RFC 3977 says: CRLF at
// its end and no other CR or LF in it (9.4.1, 9.8), at most 512 octets (3.1). It returns the
// line without its CRLF.
func (e *echoConn) reply(cmd string) string {
	e.t.Helper()
	l := e.raw()
	body, ok := strings.CutSuffix(l, "\r\n")
	switch {
	case !ok:
		e.t.Errorf("%q: reply %q does not end in CRLF", cmd, l)
	case strings.ContainsAny(body, "\r\n"):
		e.t.Errorf("%q: reply %q has a CR or LF before its CRLF", cmd, l)
	case len(l) > 512:
		e.t.Errorf("%q: reply of %d octets, more than 512: %.80q...", cmd, len(l), l)
	}
	return body
}

// cmd sends line with CRLF added and returns its reply, checked as by reply.
func (e *echoConn) cmd(line string) string {
	e.t.Helper()
	e.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := e.c.Write([]byte(line + "\r\n")); err != nil {
		e.t.Fatal(err)
	}
	return e.reply(line)
}

// write sends raw as it is.
func (e *echoConn) write(raw string) {
	e.t.Helper()
	e.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := e.c.Write([]byte(raw)); err != nil {
		e.t.Fatal(err)
	}
}

// expect sends line and fails the test unless the reply is want.
func (e *echoConn) expect(line, want string) {
	e.t.Helper()
	if got := e.cmd(line); got != want {
		e.t.Errorf("%q: reply %q, want %q", line, got, want)
	}
}

// expectPrefix sends line and fails the test unless the reply starts with want.
func (e *echoConn) expectPrefix(line, want string) {
	e.t.Helper()
	if got := e.cmd(line); !strings.HasPrefix(got, want) {
		e.t.Errorf("%q: reply %q, want it to start with %q", line, got, want)
	}
}

// dot reads the lines of a multi-line block up to its "." line.
func (e *echoConn) dot() []string {
	e.t.Helper()
	var lines []string
	for {
		l := e.raw()
		if l == ".\r\n" {
			return lines
		}
		lines = append(lines, l)
	}
}

// TestReplyEchoControlBytes: a reply of dreaderd that echoes a word of the command (a refused
// message-id, a group name, a range, a header name, a reserved newsgroup name of a POST) is one
// line: no CR or LF in it before its CRLF (RFC 3977 3.1, 9.4.1), each control byte of the word
// shown as "?", at most 256 octets of the word, so the line stays within 512 octets. A
// message-id with a control byte is refused (RFC 5536 3.1.3). The connection stays usable after
// each. Before, the word was echoed as sent: "CHECK <a\rb@e2e.test>" got "438 <a\rb@e2e.test>"
// with the bare CR in the reply line, a word of 2000 octets made a reply that MBLogPrintf() cut
// at 1023 octets, without its CRLF, and an id with an ESC was accepted and echoed.
func TestReplyEchoControlBytes(t *testing.T) {
	st, spool := spoolStore(t)
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{})})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "echo subject", "body"))
	// in the spool only, not in dreaderd's overview: XHDR by its message-id goes to the spool
	spoolOnly := msgID(t)
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: spoolOnly,
		Headers: []string{"Message-ID: " + spoolOnly, "Subject: spool only"}, Body: []string{"body"}})

	c := s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "the article in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] != "0"
	})
	c.ExpectCmd(205, "QUIT")

	long := strings.Repeat("x", 2000)

	// feed connection (PeerIP), streaming
	feed := func(t *testing.T) *echoConn {
		e := dialEcho(t, s.Addr, PeerIP)
		e.expectPrefix("MODE STREAM", "203 ")
		return e
	}
	t.Run("CHECK", func(t *testing.T) {
		e := feed(t)
		// a bare CR inside the id -> 438 with "?" in its place
		e.expect("CHECK <a\rb@e2e.test>", "438 <a?b@e2e.test>")
		// a CR right before the CRLF ("CHECK <abc" CR CR LF): the id is "<abc" CR
		e.expect("CHECK <abc\r", "438 <abc?")
		// other control bytes in a refused id
		e.expect("CHECK a\x01b\x7fc", "438 a?b?c")
		e.expect("CHECK <plain@e2e.test>", "238 <plain@e2e.test>")
	})
	// A bare LF ends the command line (dreaderd splits lines at LF), so it never reaches an
	// id: "CHECK <a" LF "b@e2e.test>" CR LF is two lines, CHECK <a (438 <a) and an unknown
	// command (500). Both replies are proper lines, before this change too.
	t.Run("CHECK bare LF", func(t *testing.T) {
		e := feed(t)
		e.expect("CHECK <a\nb@e2e.test>", "438 <a")
		if got := e.reply("b@e2e.test>"); !strings.HasPrefix(got, "500 ") {
			t.Errorf("the line after the LF: reply %q, want 500", got)
		}
		e.expect("CHECK <plain@e2e.test>", "238 <plain@e2e.test>")
	})
	t.Run("IHAVE", func(t *testing.T) {
		e := dialEcho(t, s.Addr, PeerIP)
		e.expect("IHAVE <a\rb@e2e.test>", "435 <a?b@e2e.test> Bad Message-ID")
		// IHAVE echoes the rest of the line: a TAB in it is a control byte too
		e.expect("IHAVE <a b@e2e.test> x\ty", "435 <a b@e2e.test> x?y Bad Message-ID")
		// a long rest of the line: its first 256 octets
		arg := "<a b@e2e.test> " + long
		e.expect("IHAVE "+arg, "435 "+arg[:256]+" Bad Message-ID")
		e.expectPrefix("DATE", "111 ")
	})
	// TAKETHIS echoed only the first word of a refused id, cut at a CR, and "<>" for one with
	// another byte that is not printable US-ASCII (deeprev_takethis_refused_test.go), before
	// this change too: "TAKETHIS <a" CR "b@e2e.test>" -> after its article "439 <a".
	t.Run("TAKETHIS", func(t *testing.T) {
		e := feed(t)
		art := strings.Join(newArticle(msgID(t), "e2e.test", "refused takethis", "body"), "\r\n")
		e.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := e.c.Write([]byte("TAKETHIS <a\rb@e2e.test>\r\n" + art + "\r\n.\r\n")); err != nil {
			t.Fatal(err)
		}
		if got := e.reply("TAKETHIS <a\rb@e2e.test>"); got != "439 <a" {
			t.Errorf("TAKETHIS <a\\rb@e2e.test> and its article: reply %q, want %q", got, "439 <a")
		}
		e.expectPrefix("MODE STREAM", "203 ")
	})

	// A message-id with a control byte other than TAB, CR and LF (ESC, DEL) is refused like
	// one with a space in it (MsgId(), RFC 5536 3.1.3). Before, it was accepted: CHECK got
	// "238 <a" ESC "b@e2e.test>" with the ESC, IHAVE 335.
	t.Run("CHECK ESC and DEL", func(t *testing.T) {
		e := feed(t)
		e.expect("CHECK <a\x1bb@e2e.test>", "438 <a?b@e2e.test>")
		e.expect("CHECK <a\x7fb@e2e.test>", "438 <a?b@e2e.test>")
		e.expect("CHECK <plain@e2e.test>", "238 <plain@e2e.test>")
	})
	t.Run("IHAVE ESC", func(t *testing.T) {
		e := dialEcho(t, s.Addr, PeerIP)
		if got := e.cmd("IHAVE <a\x1bb@e2e.test>"); got != "435 <a?b@e2e.test> Bad Message-ID" {
			// a 335 waits for the article: nothing more on this connection
			t.Fatalf("IHAVE <a\\x1bb@e2e.test>: reply %q, want %q", got, "435 <a?b@e2e.test> Bad Message-ID")
		}
		e.expectPrefix("DATE", "111 ")
	})
	// TAKETHIS echoes "<>" for a refused id with a byte that is not printable (feed.c)
	t.Run("TAKETHIS ESC", func(t *testing.T) {
		e := feed(t)
		bad := "<a\x1bb@e2e.test>"
		art := strings.Join(newArticle(bad, "e2e.test", "takethis esc", "body"), "\r\n")
		e.write("TAKETHIS " + bad + "\r\n" + art + "\r\n.\r\n")
		if got := e.reply("TAKETHIS " + bad); got != "439 <>" {
			t.Errorf("TAKETHIS <a\\x1bb@e2e.test> and its article: reply %q, want %q", got, "439 <>")
		}
		e.expectPrefix("MODE STREAM", "203 ")
	})
	// a reserved newsgroup name of a POST (RFC 5537 3.5 step 4, rfc5537 yes by default)
	t.Run("POST reserved group", func(t *testing.T) {
		e := dialEcho(t, s.Addr, "127.0.0.1")
		e.expectPrefix("POST", "340 ")
		e.write(strings.Join([]string{"From: Poster <poster@example.invalid>", "Newsgroups: ctl.\x1b",
			"Subject: reserved group with ESC", "Message-ID: " + msgID(t), "", "body", "."}, "\r\n") + "\r\n")
		if got := e.reply("POST to ctl.\\x1b"); got != "441 Reserved newsgroup name: ctl.?" {
			t.Errorf("POST to ctl.\\x1b: reply %q, want %q", got, "441 Reserved newsgroup name: ctl.?")
		}
		e.expectPrefix("DATE", "111 ")
	})

	// reader connection (127.0.0.1)
	t.Run("GROUP and LISTGROUP", func(t *testing.T) {
		e := dialEcho(t, s.Addr, "127.0.0.1")
		e.expect("GROUP a\rb", "411 No such group a?b")
		e.expect("LISTGROUP a\rb", "411 No such group a?b")
		e.expect("LISTGROUP e2e.test 1\r2", "501 Bad range 1?2")
		e.expectPrefix("GROUP e2e.test", "211 ")
	})
	t.Run("OVER and HDR range", func(t *testing.T) {
		e := dialEcho(t, s.Addr, "127.0.0.1")
		e.expectPrefix("GROUP e2e.test", "211 ")
		e.expect("OVER 1\r2", "501 Bad range 1?2")
		e.expect("HDR Subject 1\r2", "501 Bad range 1?2")
		// a long range: its first 256 octets
		e.expect("OVER 1"+long, "501 Bad range 1"+long[:255])
		// a number above 9223372036854775807 is refused before the range is read
		big := "99999999999999999999"
		e.expect("OVER "+big+"\rx", "501 Bad range "+big+"?x")
		e.expect("HDR Subject "+big+"\rx", "501 Bad range "+big+"?x")
		e.expect("OVER "+big+long, "501 Bad range "+big+long[:256-len(big)])
		e.expectPrefix("DATE", "111 ")
	})
	t.Run("XHDR and XPAT", func(t *testing.T) {
		e := dialEcho(t, s.Addr, "127.0.0.1")
		e.expectPrefix("GROUP e2e.test", "211 ")
		e.expect("XHDR Sub\rject 1-", "221 Sub?ject data follows")
		e.dot()
		e.expect("XPAT Sub\rject 1- *", "221 Sub?ject matches follow.")
		e.dot()
		e.expectPrefix("DATE", "111 ")
	})
	// no group selected: the HEAD comes from the spool (dreaderd/spool.c)
	t.Run("XHDR via the spool", func(t *testing.T) {
		e := dialEcho(t, s.Addr, "127.0.0.1")
		e.expect("XHDR X-\rAbsent "+spoolOnly, "221 X-?Absent data follows")
		if got := e.dot(); len(got) != 1 || got[0] != spoolOnly+" (none)\r\n" {
			t.Errorf("XHDR X-\\rAbsent %s: lines %q, want [%q]", spoolOnly, got, spoolOnly+" (none)\r\n")
		}
		e.expectPrefix("DATE", "111 ")
	})
}

// TestFeederReplyEchoControlBytes: diablo, the feeder, refuses a message-id with a control byte
// (ESC, DEL, TAB) and echoes it, as any word of the command, with "?" for each control byte.
// diablo splits a command line at CR and LF, so those never reach a reply; a TAB stays in the
// argument of IHAVE and CHECK. Before, "CHECK <a" TAB "b@e2e.test>" got "438 <a" TAB
// "b@e2e.test> Bad Message-ID", an id with an ESC was accepted (CHECK 238, IHAVE 335, TAKETHIS
// 239, each echoing the ESC), and "feedadd e2e" ESC got "490 illegal character: " ESC.
func TestFeederReplyEchoControlBytes(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	peer := func(t *testing.T) *echoConn { return dialEcho(t, s.Addr, PeerIP) }

	t.Run("CHECK", func(t *testing.T) {
		e := peer(t)
		e.expectPrefix("MODE STREAM", "203 ")
		e.expect("CHECK <a\tb@e2e.test>", "438 <a?b@e2e.test> Bad Message-ID")
		e.expect("CHECK <a\x1bb@e2e.test>", "438 <a?b@e2e.test> Bad Message-ID")
		e.expect("CHECK <a\x7fb@e2e.test>", "438 <a?b@e2e.test> Bad Message-ID")
		e.expect("CHECK <plain@e2e.test>", "238 <plain@e2e.test>")
	})
	t.Run("IHAVE TAB", func(t *testing.T) {
		e := peer(t)
		e.expect("IHAVE <a\tb@e2e.test> x\ty", "435 <a?b@e2e.test> x?y Bad Message-ID")
		e.expectPrefix("MODE STREAM", "203 ")
	})
	t.Run("IHAVE ESC", func(t *testing.T) {
		e := peer(t)
		if got := e.cmd("IHAVE <a\x1bb@e2e.test>"); got != "435 <a?b@e2e.test> Bad Message-ID" {
			// a 335 waits for the article: nothing more on this connection
			t.Fatalf("IHAVE <a\\x1bb@e2e.test>: reply %q, want %q", got, "435 <a?b@e2e.test> Bad Message-ID")
		}
		e.expectPrefix("MODE STREAM", "203 ")
	})
	// diablo answers a TAKETHIS without a valid message-id 501 (no echo) and drops its article
	t.Run("TAKETHIS ESC", func(t *testing.T) {
		e := peer(t)
		e.expectPrefix("MODE STREAM", "203 ")
		bad := "<a\x1bb@e2e.test>"
		art := strings.Join(newArticle(bad, "e2e.test", "takethis esc", "body"), "\r\n")
		e.write("TAKETHIS " + bad + "\r\n" + art + "\r\n.\r\n")
		if got := e.reply("TAKETHIS " + bad); got != "501 Syntax error: message-id required" {
			t.Errorf("TAKETHIS <a\\x1bb@e2e.test> and its article: reply %q, want %q", got, "501 Syntax error: message-id required")
		}
		e.expectPrefix("MODE STREAM", "203 ")
	})
	t.Run("feedadd", func(t *testing.T) {
		e := peer(t)
		e.expectPrefix("feedrset", "290 ")
		e.expect("feedadd e2e\x1b", "490 illegal character: ?")
		e.expectPrefix("feedadd e2e.*", "290 ")
	})
}

// TestReaderFeedHeaderMsgIdControlByte: an article fed to dreaderd with IHAVE <id> or TAKETHIS
// <id> whose Message-ID: header has a control byte inside its <...> is refused, "437 Rejected,
// control byte in Message-ID" and "439 <id> control byte in Message-ID", and not listed in the
// overview: <id> with an ESC after its first character, and with a bare CR there (dreaderd
// ends a line at LF only, so the CR stays in the header line). The last article of each connection is a plain
// one; once both of those are in OVER, the records of the articles before them would be too.
//
// On main (4bd30588) the CR ones were taken, 235 and 239, and OVER listed them: the copy of the
// header value (zallocStrTrim2()) drops each CR, so it matched <id> in the D-402 compare. The
// ESC ones were refused there as "437 Rejected, Message-ID mismatch" and "439 <id> Message-ID
// mismatch".
func TestReaderFeedHeaderMsgIdControlByte(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	ihave := s.dialFrom(t, PeerIP)
	stream := s.dialFrom(t, PeerIP)
	stream.ExpectCmd(203, "MODE STREAM")

	const why = "control byte in Message-ID"
	var escLogged []string // the ESC header ids as the refusal log line shows them (ReplyEcho)
	for _, tc := range []struct{ name, ctl string }{{"ESC", "\x1b"}, {"CR", "\r"}} {
		for _, cmd := range []string{"IHAVE", "TAKETHIS"} {
			id := msgID(t)
			hdr := "Message-ID: " + id[:2] + tc.ctl + id[2:]
			if tc.ctl == "\x1b" {
				escLogged = append(escLogged, id[:2]+"?"+id[2:])
			}
			art := msgidLines(newArticle(id, "e2e.test", tc.name+" "+cmd, "x"), hdr)
			var line string
			var err error
			want := "437 Rejected, " + why
			if cmd == "IHAVE" {
				ihave.ExpectCmd(335, "IHAVE %s", id)
				ihave.MustSend(client.Stuff(art))
				_, line, err = ihave.ReadStatus()
			} else {
				want = "439 " + id + " " + why
				stream.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
				_, line, err = stream.ReadStatus()
			}
			if line != want {
				t.Errorf("%s %s with the header %q: %q (%v), want %q", cmd, id, hdr, line, err, want)
			}
		}
	}
	// the plain articles last
	plainI, plainT := msgID(t), msgID(t)
	ihave.ExpectCmd(335, "IHAVE %s", plainI)
	ihave.MustSend(client.Stuff(newArticle(plainI, "e2e.test", "plain IHAVE", "x")))
	if code, line, err := ihave.ReadStatus(); code != 235 {
		t.Errorf("IHAVE %s, a plain article: %q (%v), want 235", plainI, line, err)
	}
	stream.MustSend("TAKETHIS " + plainT + "\r\n" + client.Stuff(newArticle(plainT, "e2e.test", "plain TAKETHIS", "x")))
	if code, line, err := stream.ReadStatus(); code != 239 {
		t.Errorf("TAKETHIS %s, a plain article: %q (%v), want 239", plainT, line, err)
	}
	ihave.ExpectCmd(205, "QUIT")
	stream.ExpectCmd(205, "QUIT")

	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	var got []string // the Message-IDs in OVER of e2e.test
	testkit.WaitFor(t, testkit.Deadline(), "the two plain articles in OVER of e2e.test", func() bool {
		got = nil
		_, line := r.Cmd("GROUP e2e.test")
		if f := strings.Fields(line); len(f) < 2 || f[0] != "211" || f[1] == "0" {
			return false
		}
		r.ExpectCmd(224, "OVER 1-")
		for _, l := range r.ReadDotLines() {
			if f := strings.Split(l, "\t"); len(f) > 4 {
				got = append(got, strings.TrimSpace(f[4]))
			}
		}
		return slices.Contains(got, plainI) && slices.Contains(got, plainT)
	})
	if len(got) != 2 {
		t.Errorf("OVER of e2e.test lists the Message-IDs %q, want only %s and %s", got, plainI, plainT)
	}
	// The refusal log line (readerdetaillog, on by default) names the header copy with each
	// control byte as "?": the copy drops CR but keeps an ESC. On main it read "Message-ID
	// mismatch" with the ESC byte itself.
	var log string
	testkit.WaitFor(t, testkit.Deadline(), "the refusal lines of the ESC header ids in general.log", func() bool {
		log = s.ReadFile(t, "log/general.log")
		for _, id := range escLogged {
			if !strings.Contains(log, "rejected: "+why+" (header "+id+")") {
				return false
			}
		}
		return true
	})
	if strings.Contains(log, "\x1b") {
		t.Errorf("general.log has an ESC byte: the refusal log line wrote the header id raw")
	}
}

// TestStoredMessageIdControlByte pins what happens to an article stored before message-ids
// with a control byte were refused (MsgId(), RFC 5536 3.1.3): one whose Message-ID has an ESC
// is still in dreaderd's overview after the upgrade. The test plants it as an older build
// stored it: dreaderd now refuses such an article, so it is fed as "<stored_esc@e2e.test>",
// and the '_' of that id in the overview data is then set to ESC (patchOverDataFirst()). The
// index keeps the hash of the "_" id; it serves lookups by message-id, which MsgId() now
// refuses for the ESC id before any lookup. The fake spool holds the ESC article.
//
// The article is number 2 of e2e.test (1 and 3 are ordinary) and number 1 of e2e.other.
// NNRetrieveHead() parses the stored id with MsgId(), which refuses it, so ARTICLE, HEAD, BODY
// and STAT by number answer 423, the current article 420, NEXT and LAST skip it, and by
// message-id it is 430. Its neighbours are served. OVER and XOVER still list it, with the ESC
// in its Message-ID field (a data line of the list, not a reply line). dexpireover -a expires
// it by age with the others, and the group takes new articles after that.
//
// Before (cae41213), the article was served: 220 by number and by message-id, NEXT stopped
// on it, each reply line with the ESC.
func TestStoredMessageIdControlByte(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	bad := "<stored\x1besc@e2e.test>"
	idA, idC := msgID(t), msgID(t)

	stand := "<stored_esc@e2e.test>" // bad with '_' for the ESC: the same length
	feedReader(t, s, st, "e2e.test", newArticle(idA, "e2e.test", "before", "body A"))
	feedReader(t, s, st, "e2e.test", newArticle(stand, "e2e.test,e2e.other", "stored with ESC", "body B"))
	feedReader(t, s, st, "e2e.test", newArticle(idC, "e2e.test", "after", "body C"))
	{
		head, body := splitArticle(newArticle(bad, "e2e.test,e2e.other", "stored with ESC", "body B"))
		st.AddArticle("e2e.test", fakeserver.Article{MessageID: bad, Headers: head, Body: body})
	}

	c := s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "three articles in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		return strings.HasPrefix(line, "211 3 1 3 ")
	})
	c.ExpectCmd(205, "QUIT")
	// the record in e2e.test and in e2e.other
	if n := patchOverDataFirst(t, s, stand, bad); n != 2 {
		t.Fatalf("the id %s in %d overview data files, want 2 (e2e.test, e2e.other)", stand, n)
	}

	e := dialEcho(t, s.Addr, "127.0.0.1")
	e.expect("GROUP e2e.test", "211 3 1 3 e2e.test")
	for _, cmd := range []string{"ARTICLE 2", "HEAD 2", "BODY 2", "STAT 2"} {
		if got := e.cmd(cmd); got != "423 No such article number in this group" {
			t.Errorf("%s: reply %q, want 423", cmd, got)
			if strings.HasPrefix(got, "22") && !strings.HasPrefix(got, "223") {
				e.dot()
			}
		}
	}
	for _, cmd := range []string{"ARTICLE " + bad, "HEAD " + bad, "BODY " + bad, "STAT " + bad} {
		if got := e.cmd(cmd); got != "430 No such article" {
			t.Errorf("%q: reply %q, want 430", cmd, got)
			if strings.HasPrefix(got, "22") && !strings.HasPrefix(got, "223") {
				e.dot()
			}
		}
	}
	// the neighbours are served
	e.expect("ARTICLE 1", "220 1 "+idA+" article")
	e.dot()
	e.expect("ARTICLE 3", "220 3 "+idC+" article")
	e.dot()
	// NEXT and LAST skip number 2
	e.expect("STAT 1", "223 1 "+idA+" status")
	e.expect("NEXT", "223 3 "+idC+" Article retrieved; request text separately.")
	e.expect("LAST", "223 1 "+idA+" Article retrieved; request text separately.")

	// A reader's lists still show number 2, its Message-ID field with the ESC (in a data line
	// of the list; RFC 3977 3.1.1 keeps only NUL, CR and LF out of those).
	for _, cmd := range []string{"OVER 1-3", "XOVER 1-3"} {
		e.expectPrefix(cmd, "224 ")
		lines := e.dot()
		if len(lines) != 3 {
			t.Errorf("%s: %d lines, want 3: %q", cmd, len(lines), lines)
			continue
		}
		f := strings.Split(strings.TrimSuffix(lines[1], "\r\n"), "\t")
		if len(f) < 5 || f[0] != "2" || f[1] != "stored with ESC" || f[4] != bad {
			t.Errorf("%s: the line of number 2 is %q, want number 2 with the Message-ID %q", cmd, lines[1], bad)
		}
	}
	e.expectPrefix("XHDR Message-ID 1-3", "221 ")
	if got := e.dot(); len(got) != 3 || got[1] != "2 "+bad+"\r\n" {
		t.Errorf("XHDR Message-ID 1-3: %q, want the line %q among 3", got, "2 "+bad+"\r\n")
	}
	e.expect("LISTGROUP e2e.test", "211 3 1 3 e2e.test list follows")
	if got := e.dot(); strings.Join(got, "") != "1\r\n2\r\n3\r\n" {
		t.Errorf("LISTGROUP e2e.test: %q, want 1, 2, 3", got)
	}

	// e2e.other: the article is its first and only one, so the current article after GROUP
	e.expect("GROUP e2e.other", "211 1 1 1 e2e.other")
	e.expect("STAT", "420 Current article number is invalid")
	e.expect("NEXT", "421 No next to retrieve.")
	e.expect("STAT 1", "423 No such article number in this group")
	e.expectPrefix("DATE", "111 ")

	// dexpireover expires it by age with its neighbours: x0.00002 is about 1.7 s (1 s)
	s.WriteFile(t, "dexpire.ctl", "*:x0.00002\n")
	time.Sleep(3 * time.Second)
	out := s.Run(t, "dexpireover", "-a", "-v")
	t.Logf("dexpireover -a -v:\n%s", out)
	for _, want := range []string{"expired 3 ", "grp=e2e.test", "expired 1 ", "grp=e2e.other"} {
		if !strings.Contains(out, want) {
			t.Errorf("dexpireover -a -v: no %q in its output", want)
		}
	}
	e2 := dialEcho(t, s.Addr, "127.0.0.1")
	t.Logf("GROUP e2e.test after dexpireover: %q", e2.cmd("GROUP e2e.test"))
	e2.expectPrefix("XOVER 1-3", "224 ")
	if got := e2.dot(); len(got) != 0 {
		t.Errorf("XOVER 1-3 after dexpireover -a: %q, want no line", got)
	}
	idD := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(idD, "e2e.test", "after expiry", "body D"))
	testkit.WaitFor(t, testkit.Deadline(), "article 4 in GROUP e2e.test", func() bool {
		f := strings.Fields(e2.cmd("GROUP e2e.test"))
		return len(f) > 3 && f[0] == "211" && f[3] == "4"
	})
	t.Logf("GROUP e2e.test after article 4: %q", e2.cmd("GROUP e2e.test"))
	e2.expect("ARTICLE 4", "220 4 "+idD+" article")
	e2.dot()
}

// patchOverDataFirst replaces the first copy of old in each overview data file (data.*) of the
// site with new, which must have the same length, in place (dreaderd maps the files and sees
// it at its next read), and returns the number of files changed. A test plants with it a
// record that dreaderd's feed no longer writes, as an older build stored it.
func patchOverDataFirst(t *testing.T, s *Site, old, new string) int {
	t.Helper()
	if len(old) != len(new) {
		t.Fatalf("patchOverDataFirst: %q and %q differ in length", old, new)
	}
	root := strings.TrimSpace(s.Run(t, "dpath", "group"))
	n := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "data.") || strings.HasSuffix(d.Name(), ".gz") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		i := bytes.Index(b, []byte(old))
		if i < 0 {
			return nil
		}
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.WriteAt([]byte(new), int64(i)); err != nil {
			return err
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatalf("patchOverDataFirst under %s: %v", root, err)
	}
	return n
}
