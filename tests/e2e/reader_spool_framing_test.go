package e2e

// dreaderd as the client of its spool server (dserver.hosts): the reply to ARTICLE ends only
// at CRLF "." CRLF (RFC 3977 3.1.1), so an article whose body holds a "." line after a bare LF
// (as a wireformat feeder stores it, TestFeederBareLFDotIsData) reaches the reader client and
// the reader cache whole, and the next request on the same spool connection gets its own reply.
// The same holds for the HEAD reply that HDR by Message-ID asks the spool server for.

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// spoolHold is how long rawSpool holds back the second part of a reply it sends in two parts
// when no request comes in.
const spoolHold = 5 * time.Second

// readerReply sends cmd to dreaderd on c and returns the raw bytes of its reply, unchecked and
// still dot-stuffed: the status line and, after 220, 221 or 222, the lines up to CRLF "." CRLF.
// A reply whose last bytes are a bare LF and "." CRLF is not ended by them (RFC 3977 3.1.1); it
// counts as ended once nothing more has come for a second longer than spoolHold, so that the
// part of a reply that rawSpool holds back is read as part of it. Whatever follows within
// 300 ms is included.
func readerReply(t *testing.T, c *client.Conn, cmd string) []byte {
	t.Helper()
	c.MustSend(cmd + "\r\n")
	var out []byte
	last := time.Now()
	until := last.Add(testkit.Deadline())
	ended := func() bool {
		i := bytes.IndexByte(out, '\n')
		if i < 3 {
			return false
		}
		if code := string(out[:3]); code != "220" && code != "221" && code != "222" {
			return true
		}
		return bytes.HasSuffix(out, []byte("\r\n.\r\n")) ||
			(bytes.HasSuffix(out, []byte("\n.\r\n")) && time.Since(last) >= spoolHold+time.Second)
	}
	for time.Now().Before(until) {
		b, err := c.TryReadUntilQuiet(300*time.Millisecond, 0)
		if len(b) > 0 {
			last = time.Now()
		}
		out = append(out, b...)
		if err != nil {
			break
		}
		if ended() {
			b, _ := c.TryReadUntilQuiet(300*time.Millisecond, 0)
			return append(out, b...)
		}
	}
	return out
}

// statusLine returns the first line of a reply, CRLF removed.
func statusLine(reply []byte) string {
	l, _, _ := strings.Cut(string(reply), "\n")
	return strings.TrimSuffix(l, "\r")
}

// cachedArticles returns the contents of the committed files of the reader cache.
func cachedArticles(t *testing.T, s *Site) []string {
	t.Helper()
	var out []string
	for p := range cacheDirState(t, s).files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

// rawSpool is a fake spool server that answers ARTICLE <id> with replies[id] and HEAD <id>
// with replies["HEAD "+id] exactly as given (status line, text, terminator), 430 for any other
// id. For a key in hold the reply goes out in two parts: the first hold[key] octets at once, the
// rest once the next request line has come in (before its reply), or after spoolHold, as a slow
// network would deliver it.
func rawSpool(t *testing.T, replies map[string]string, hold map[string]int) *fakeserver.Server {
	t.Helper()
	handler := func(c *fakeserver.Conn) {
		nc := c.Raw()
		lines := make(chan string)
		done := make(chan struct{})
		defer close(done)
		go func() {
			defer close(lines)
			for {
				l, err := c.ReadLine()
				if err != nil {
					return
				}
				select {
				case lines <- l:
				case <-done:
					return
				}
			}
		}()
		write := func(s string) bool {
			_ = nc.SetWriteDeadline(time.Now().Add(testkit.Deadline()))
			_, err := io.WriteString(nc, s)
			return err == nil
		}
		pending := ""
		for {
			var line string
			var ok bool
			if pending != "" {
				tm := time.NewTimer(spoolHold)
				select {
				case line, ok = <-lines:
					tm.Stop()
				case <-tm.C:
					if !write(pending) {
						return
					}
					pending = ""
					continue
				}
				if !write(pending) {
					return
				}
				pending = ""
			} else {
				line, ok = <-lines
			}
			if !ok {
				return
			}
			f := strings.Fields(line)
			switch {
			case len(f) >= 2 && (strings.EqualFold(f[0], "ARTICLE") || strings.EqualFold(f[0], "HEAD")):
				key := f[1]
				if strings.EqualFold(f[0], "HEAD") {
					key = "HEAD " + f[1]
				}
				r, have := replies[key]
				if !have {
					ok = write("430 No such article\r\n")
				} else if n, split := hold[key]; split {
					ok = write(r[:n])
					pending = r[n:]
				} else {
					ok = write(r)
				}
			case len(f) > 0 && strings.EqualFold(f[0], "MODE"):
				ok = write("200 reader mode\r\n")
			case len(f) > 0 && strings.EqualFold(f[0], "QUIT"):
				write("205 bye\r\n")
				return
			default:
				ok = write("500 unknown command\r\n")
			}
			if !ok {
				return
			}
		}
	}
	return fakeserver.New(t, fakeserver.Options{Handler: handler})
}

// spoolReply is a spool server's reply to ARTICLE id with the given body (lines as sent).
func spoolReply(id, subject, body string) string {
	return "220 0 " + id + " article\r\n" + crlfHead(id, subject) + "\r\n" + body + ".\r\n"
}

// checkDotAfterLF fetches the article dotID through dreaderd on one reader connection (its body
// is "first line" LF "." CRLF "rest of the body" CRLF) and checks the reply; then, at once, the
// article other, which must come back as its own (the next request on the spool connection);
// then the reader cache, and dotID again. asked counts the spool requests (nil: not counted).
func checkDotAfterLF(t *testing.T, s *Site, dotID, other string, asked func() int) {
	t.Helper()
	if asked == nil {
		asked = func() int { return 0 }
	}
	c := s.Reader(t)
	c.Strict = false // a bare LF is passed on as the spool server sent it

	r1 := readerReply(t, c, "ARTICLE "+dotID)
	t.Logf("reader reply to ARTICLE %s: %q", dotID, r1)
	if st := statusLine(r1); !strings.HasPrefix(st, "220 ") || !strings.Contains(st, dotID) {
		t.Fatalf("ARTICLE %s: status %q, want 220 with the Message-ID", dotID, st)
	}
	if !bytes.Contains(r1, []byte("\nrest of the body\r\n")) {
		t.Errorf("ARTICLE %s: no \"rest of the body\" line, want the whole body up to CRLF \".\" CRLF", dotID)
	}

	start := time.Now()
	r3 := readerReply(t, c, "ARTICLE "+other)
	t.Logf("reader reply to ARTICLE %s after %v: %q", other, time.Since(start).Round(time.Millisecond), r3)
	if st := statusLine(r3); !strings.HasPrefix(st, "220 ") || !strings.Contains(st, other) {
		t.Errorf("ARTICLE %s (the next request): status %q, want 220 with its own Message-ID", other, st)
	} else if !bytes.Contains(r3, []byte("\r\nbody of the other article\r\n")) || bytes.Contains(r3, []byte("rest of the body")) {
		t.Errorf("ARTICLE %s (the next request): want only its own article", other)
	}

	// The cache: a committed file of dotID must hold the whole article (the other article's
	// file is not looked at).
	time.Sleep(time.Second)
	files := cachedArticles(t, s)
	for _, f := range files {
		t.Logf("reader cache file: %q", f)
		if strings.Contains(f, "\nMessage-ID: "+dotID+"\r\n") && !strings.Contains(f, "\nrest of the body\r\n") {
			t.Errorf("the reader cache file of %s has no \"rest of the body\" line, want the whole article", dotID)
		}
	}
	t.Logf("%d cache files; spool requests so far %d", len(files), asked())

	n := asked()
	r2 := readerReply(t, c, "ARTICLE "+dotID)
	t.Logf("reader reply to ARTICLE %s again (%d spool requests for it): %q", dotID, asked()-n, r2)
	if !bytes.Contains(r2, []byte("\nrest of the body\r\n")) {
		t.Errorf("ARTICLE %s again: no \"rest of the body\" line, want the whole body", dotID)
	}
	c.MustSend("QUIT\r\n")
	if l := generalLog(s); l != "" {
		t.Logf("reader general.log:\n%s", l)
	}
}

// TestReaderSpoolBareLFDotFraming: the spool server's reply to ARTICLE holds a bare LF and
// then "." CRLF in the body ("first line" LF "." CRLF "rest of the body" CRLF "." CRLF). Only
// CRLF "." CRLF ends the reply, so the reader client must get "rest of the body", the reader
// cache (readercache on) must hold the whole article, ARTICLE of the same id again must be
// whole, and the next request on the spool connection, ARTICLE of another id, must get that
// article. Three spool servers: a fake one that writes the reply at once; a fake one whose bytes
// after the "." line come only with the next request (or after 5 s); and a wireformat diablo
// that stores such a fed article and serves it. (Short subtest names: dreaderd's socket path in
// t.TempDir must fit sun_path.)
func TestReaderSpoolBareLFDotFraming(t *testing.T) {
	const dotBody = "first line\n" + ".\r\n" + "rest of the body\r\n"
	const otherBody = "body of the other article\r\n"
	for _, tc := range []struct {
		name string
		hold bool
	}{{"fake-spool", false}, {"fake-spool-late", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dotID, other := msgID(t), msgID(t)
			replies := map[string]string{
				dotID: spoolReply(dotID, "dot line after a bare LF", dotBody),
				other: spoolReply(other, "the other article", otherBody),
			}
			hold := map[string]int{}
			if tc.hold {
				hold[dotID] = strings.Index(replies[dotID], "\nrest of the body") + 1
			}
			sp := rawSpool(t, replies, hold)
			s := NewReaderSite(t, ReaderOptions{Spool: sp, Config: map[string]string{"readercache": "on"}})
			checkDotAfterLF(t, s, dotID, other, func() int { return sp.Count("ARTICLE") })
		})
	}

	t.Run("diablo-spool", func(t *testing.T) {
		feeds := GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    alias dummy
    addgroup *
end
`
		feeder := NewSite(t, SiteOptions{Newsfeeds: feeds, Config: map[string]string{"wireformat": "on"}})
		dotID, other := msgID(t), msgID(t)
		p := feeder.Peer(t)
		for _, a := range []struct{ id, raw string }{
			{dotID, crlfHead(dotID, "dot line after a bare LF") + "\r\n" + dotBody + ".\r\n"},
			{other, crlfHead(other, "the other article") + "\r\n" + otherBody + ".\r\n"},
		} {
			p.ExpectCmd(335, "IHAVE %s", a.id)
			p.MustSend(a.raw)
			p.ExpectStatus(235, "IHAVE "+a.id)
		}
		p.ExpectCmd(205, "QUIT")
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Config: map[string]string{"readercache": "on"}})
		checkDotAfterLF(t, s, dotID, other, nil)
		t.Logf("feeder logs:\n%s", feederLogs(feeder))
	})
}

// TestReaderSpoolHdrBareLFDot: HDR by Message-ID for an article that is not in the reader's
// overview asks the spool server for the article's HEAD. Its header holds a "." CRLF line after
// a bare-LF line ("X-A: a" LF "." CRLF "X-B: b" CRLF). Only CRLF "." CRLF ends the reply, and
// only a line after a CRLF is dot-stuffed (RFC 3977 3.1.1), so HDR X-B must give "b", and the
// next request on the spool connection (HDR Subject of another article) must get its own value.
func TestReaderSpoolHdrBareLFDot(t *testing.T) {
	dotID, other := msgID(t), msgID(t)
	headReply := func(id, subject, extra string) string {
		return "221 0 " + id + " head\r\n" + crlfHead(id, subject) + extra + ".\r\n"
	}
	sp := rawSpool(t, map[string]string{
		"HEAD " + dotID: headReply(dotID, "dot line in the header", "X-A: a\n.\r\nX-B: b\r\n"),
		"HEAD " + other: headReply(other, "the other article", ""),
	}, nil)
	s := NewReaderSite(t, ReaderOptions{Spool: sp})
	c := s.Reader(t)
	for _, tc := range []struct{ cmd, want string }{
		{"HDR X-B " + dotID, "0 b"},
		{"HDR Subject " + other, "0 the other article"},
	} {
		code, line := c.Cmd("%s", tc.cmd)
		var got []string
		if code == 225 {
			got = c.ReadDotLines()
		}
		t.Logf("%s: %q %q", tc.cmd, line, got)
		if code != 225 || !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: %q %q, want 225 and [%q]", tc.cmd, line, got, tc.want)
		}
	}
	t.Logf("spool HEAD requests: %d", sp.Count("HEAD"))
	c.ExpectCmd(205, "QUIT")
}
