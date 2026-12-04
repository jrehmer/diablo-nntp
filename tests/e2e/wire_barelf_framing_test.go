package e2e

// Wire-format articles with bare-LF lines, sent on by dnewslink and served by the feeder.
//
// Only CRLF "." CRLF ends an article (RFC 3977 3.1.1), and with "wireformat on" the feeder
// stores an article's bytes as received, bare LFs included (TestFeederBareLFDotIsData). The
// programs that read the stored article later must keep its framing and its header/body split
// (RFC 5322 2.1: the first empty line): dnewslink (a normal feed and a header-only feed, -H)
// must send the receiving peer exactly one article per TAKETHIS, with the header and body as
// stored, and the feeder's ARTICLE, HEAD and BODY must return the stored lines.

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// rfcBlock reads a multi-line block from r up to its terminator the way RFC 3977 3.1.1 frames
// it: the terminator is a "." CRLF line at the start of the block or after a line that ended
// in CRLF; a "." line after a bare LF is data. It returns the bytes before the terminator
// (still dot-stuffed, every line end as sent) and false when the stream ended first or the
// block grew past max bytes.
func rfcBlock(r *bufio.Reader, max int) ([]byte, bool) {
	var raw []byte
	afterCRLF := true
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return append(raw, line...), false
		}
		if afterCRLF && bytes.Equal(line, []byte(".\r\n")) {
			return raw, true
		}
		raw = append(raw, line...)
		if len(raw) > max {
			return raw, false
		}
		afterCRLF = bytes.HasSuffix(line, []byte("\r\n"))
	}
}

// blockLines splits block bytes into lines at LF, drops each line's CRLF or LF and takes one
// dot off a line that starts with two (dot-stuffing). An article then compares the same
// whether its bare LFs were kept or turned into CRLF and its "." lines stuffed.
func blockLines(raw []byte) []string {
	s := strings.TrimSuffix(string(raw), "\n")
	if s == "" {
		return nil
	}
	ls := strings.Split(s, "\n")
	for i, l := range ls {
		l = strings.TrimSuffix(l, "\r")
		if strings.HasPrefix(l, "..") {
			l = l[1:]
		}
		ls[i] = l
	}
	return ls
}

// dotAfterBareLF returns the offset of the first "." that follows a bare LF (an LF with no CR
// before it) in raw, or -1. When there is none, a receiver that ends lines only at CRLF (RFC
// 3977 3.1.1) and one that ends them at any LF read the same lines.
func dotAfterBareLF(raw []byte) int {
	for i := 0; i+1 < len(raw); i++ {
		if raw[i] == '\n' && raw[i+1] == '.' && (i == 0 || raw[i-1] != '\r') {
			return i + 1
		}
	}
	return -1
}

// hasRun reports whether lines holds run as consecutive lines.
func hasRun(lines []string, run ...string) bool {
	for i := 0; i+len(run) <= len(lines); i++ {
		if slices.Equal(lines[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

// crlfHead returns the header lines of a test article in e2e.test, each ended by CRLF,
// without the empty line after them.
func crlfHead(id, subject string) string {
	head, _ := splitArticle(newArticle(id, "e2e.test", subject))
	return strings.Join(head, "\r\n") + "\r\n"
}

// framedArticle is one article a framingPeer read after TAKETHIS or IHAVE.
type framedArticle struct {
	cmd      string // the command line, line end removed
	raw      []byte // the bytes after the command line, up to the "." CRLF terminator
	complete bool   // false: the connection ended (or the block passed 1 MiB) first
}

// framingPeer is a fake receiving peer that reads the stream as RFC 3977 3.1.1 frames it (see
// rfcBlock). It records every byte it reads, each article, and any other line it reads (the
// tests expect none).
type framingPeer struct {
	*fakeserver.Server
	mu         sync.Mutex
	stream     []byte
	articles   []framedArticle
	unexpected []string
	ended      int // connections the handler is done with
}

func newFramingPeer(tb testing.TB) *framingPeer {
	tb.Helper()
	fp := &framingPeer{}
	fp.Server = fakeserver.New(tb, fakeserver.Options{Greeting: "200 e2e framing peer", Handler: fp.serve})
	return fp
}

// recordingReader passes reads through and appends the bytes to the peer's stream.
type recordingReader struct {
	r  io.Reader
	fp *framingPeer
}

func (rr recordingReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	rr.fp.mu.Lock()
	rr.fp.stream = append(rr.fp.stream, p[:n]...)
	rr.fp.mu.Unlock()
	return n, err
}

func (fp *framingPeer) serve(c *fakeserver.Conn) {
	defer func() {
		fp.mu.Lock()
		fp.ended++
		fp.mu.Unlock()
	}()
	nc := c.Raw()
	r := bufio.NewReader(recordingReader{nc, fp})
	reply := func(s string) bool {
		_ = nc.SetWriteDeadline(time.Now().Add(testkit.Deadline()))
		_, err := io.WriteString(nc, s+"\r\n")
		return err == nil
	}
	article := func(cmd string) bool {
		raw, ok := rfcBlock(r, 1<<20)
		fp.mu.Lock()
		fp.articles = append(fp.articles, framedArticle{cmd, raw, ok})
		fp.mu.Unlock()
		return ok
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		f := strings.Fields(cmd)
		verb, arg := "", ""
		if len(f) > 0 {
			verb = strings.ToUpper(f[0])
		}
		if len(f) > 1 {
			arg = f[1]
		}
		ok := true
		switch {
		case verb == "MODE" && strings.EqualFold(arg, "STREAM"):
			ok = reply("203 StreamOK")
		case verb == "MODE" && strings.EqualFold(arg, "HEADFEED"):
			ok = reply("250 header feed OK")
		case verb == "CHECK" && arg != "":
			ok = reply("238 " + arg)
		case verb == "TAKETHIS" && arg != "":
			ok = article(cmd) && reply("239 "+arg)
		case verb == "IHAVE" && arg != "":
			ok = reply("335 send it") && article(cmd) && reply("235 "+arg)
		case verb == "QUIT":
			reply("205 bye")
			return
		default:
			fp.mu.Lock()
			fp.unexpected = append(fp.unexpected, line)
			fp.mu.Unlock()
			ok = reply("500 unknown command")
		}
		if !ok {
			return
		}
	}
}

// result returns what the peer read: the whole stream, the articles and the other lines.
func (fp *framingPeer) result() ([]byte, []framedArticle, []string) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return slices.Clone(fp.stream), slices.Clone(fp.articles), slices.Clone(fp.unexpected)
}

// feedTakethis sends raw (an article as a peer sends it, terminator included) to the feeder
// with TAKETHIS id from PeerIP and returns the feeder's reply.
func feedTakethis(t *testing.T, s *Site, id, raw string) (int, string) {
	t.Helper()
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	p.MustSend("TAKETHIS " + id + "\r\n" + raw)
	code, line, err := p.ReadStatus()
	if err != nil {
		t.Fatalf("TAKETHIS %s: %v", id, err)
	}
	p.ExpectCmd(205, "QUIT")
	return code, line
}

// wireSendThrough feeds raw into a wireformat feeder with TAKETHIS (the reply must be 239),
// sends the queue of OutLabel with dnewslink (-H for a header-only feed) to a framingPeer and
// returns the one article the peer read. It fails the test unless the peer read exactly one
// complete article and no other line, and the article has no "." after a bare LF (a peer that
// ends a line at any LF must read the same article, see dotAfterBareLF).
func wireSendThrough(t *testing.T, id, raw string, headOnly bool) []string {
	t.Helper()
	return wireSendStored(t, id, raw, headOnly, nil)
}

// wireSendStored is wireSendThrough that runs patch (when not nil) on the site once the article
// is stored and queued, before dnewslink sends it.
func wireSendStored(t *testing.T, id, raw string, headOnly bool, patch func(*Site)) []string {
	t.Helper()
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": "on"}})
	code, line := feedTakethis(t, s, id, raw)
	t.Logf("feeder reply to TAKETHIS: %q", line)
	if code != 239 {
		t.Fatalf("the feeder did not store the article: %q, want 239", line)
	}
	s.waitQueue(t, OutLabel, 1)
	if patch != nil {
		patch(s)
	}

	fp := newFramingPeer(t)
	args := []string{"-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10"}
	if headOnly {
		args = append(args, "-H")
	}
	out, err := s.TryRun("dnewslink", args...)
	t.Logf("dnewslink %s: err=%v\n%s", strings.Join(args, " "), err, out)
	testkit.WaitFor(t, 10*time.Second, "the fake peer's connections to end", func() bool {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		return fp.ended == fp.Accepted()
	})

	stream, arts, unexpected := fp.result()
	t.Logf("stored article as sent to the feeder: %q", raw)
	t.Logf("bytes the fake peer received (%d connections): %q", fp.Accepted(), stream)
	for i, a := range arts {
		t.Logf("article %d after %q (complete %v): %q", i+1, a.cmd, a.complete, a.raw)
	}
	if len(unexpected) != 0 {
		t.Errorf("the peer read %d other lines, want only the article: %q", len(unexpected), unexpected)
	}
	if len(arts) != 1 || !arts[0].complete || !strings.Contains(arts[0].cmd, id) {
		t.Fatalf("the peer read %d articles, want exactly one complete article for %s", len(arts), id)
	}
	if i := dotAfterBareLF(arts[0].raw); i >= 0 {
		t.Errorf("the article holds a \".\" after a bare LF (offset %d), want that LF sent as CRLF and the \".\" stuffed", i)
	}
	return blockLines(arts[0].raw)
}

// feedModes are the two ways dnewslink sends an article: the whole article, and a header-only
// feed (-H, MODE HEADFEED, as for a reader). The names are short: t.TempDir is named after the
// test, and diablo's control socket path in it must fit sun_path.
var feedModes = []struct {
	name     string
	headOnly bool
}{{"article", false}, {"headfeed", true}}

// TestWireBareLFHeaderDotFraming: with "wireformat on" a fed article has a header line ended by
// a bare LF and then a line "." CRLF, still in the header ("X-A: a" LF "." CRLF "X-B: b" CRLF).
// The feeder takes the "." as data (only CRLF "." CRLF ends an article) and stores it (239).
// dnewslink must send the peer exactly one article holding the lines "X-A: a", "." and
// "X-B: b", and the body; the "." line goes out stuffed to ".." after a CRLF (wireSendThrough).
// Both for the whole article and for a header-only feed.
func TestWireBareLFHeaderDotFraming(t *testing.T) {
	for _, m := range feedModes {
		t.Run(m.name, func(t *testing.T) {
			id := msgID(t)
			raw := crlfHead(id, "dot line in the header") +
				"X-A: a\n" + // a header line ended by a bare LF
				".\r\n" + // data: the line before it did not end in CRLF
				"X-B: b\r\n" +
				"\r\n" +
				"body line\r\n" +
				".\r\n"
			lines := wireSendThrough(t, id, raw, m.headOnly)
			i := slices.Index(lines, "")
			if i < 0 {
				t.Fatalf("no empty line in the article the peer read: %q", lines)
			}
			if !hasRun(lines[:i], "X-A: a", ".", "X-B: b") {
				t.Errorf("header the peer read %q, want the lines \"X-A: a\", \".\", \"X-B: b\"", lines[:i])
			}
			want := []string{"body line"}
			if m.headOnly {
				want = nil
			}
			if got := lines[i+1:]; !slices.Equal(got, want) {
				t.Errorf("body the peer read %q, want %q", got, want)
			}
		})
	}
}

// TestWireBareLFBodyDotFraming: the same "." CRLF line after a bare LF in the body ("body one"
// LF "." CRLF "body two" CRLF). The peer reads one article whose body is "body one", ".",
// "body two" (and, for a header-only feed, no body). A peer that frames as RFC 3977 3.1.1 does
// also reads that from the body as stored; one that ends a line at any LF needs the bare LF
// sent as CRLF and the "." stuffed (the dotAfterBareLF check in wireSendThrough).
func TestWireBareLFBodyDotFraming(t *testing.T) {
	for _, m := range feedModes {
		t.Run(m.name, func(t *testing.T) {
			id := msgID(t)
			raw := crlfHead(id, "dot line in the body") +
				"\r\n" +
				"body one\n" +
				".\r\n" +
				"body two\r\n" +
				".\r\n"
			lines := wireSendThrough(t, id, raw, m.headOnly)
			i := slices.Index(lines, "")
			if i < 0 {
				t.Fatalf("no empty line in the article the peer read: %q", lines)
			}
			if headerValue(lines[:i], "Message-ID") != id {
				t.Errorf("header the peer read %q has no Message-ID %s", lines[:i], id)
			}
			want := []string{"body one", ".", "body two"}
			if m.headOnly {
				want = nil
			}
			if got := lines[i+1:]; !slices.Equal(got, want) {
				t.Errorf("body the peer read %q, want %q", got, want)
			}
		})
	}
}

// TestWireBareLFBigArticle: dnewslink sends a wireformat article bigger than its 32 KiB output
// buffer (CMDBUFFSIZE) in one write. One with the header of TestWireBareLFHeaderDotFraming and
// a "." CRLF line after a bare LF in its body must reach the peer as one article with the lines
// as stored ("X-A: a", ".", "X-B: b"; "body one", ".", then the filler lines) and no "." after
// a bare LF, as a smaller one does.
func TestWireBareLFBigArticle(t *testing.T) {
	id := msgID(t)
	filler := make([]string, 600) // 600 lines of 72 octets: 43200 octets
	for i := range filler {
		filler[i] = strings.Repeat(string(rune('a'+i%26)), 70)
	}
	raw := crlfHead(id, "big article with dot lines") +
		"X-A: a\n" + ".\r\n" + "X-B: b\r\n" +
		"\r\n" +
		"body one\n" + ".\r\n" +
		strings.Join(filler, "\r\n") + "\r\n" +
		".\r\n"
	lines := wireSendThrough(t, id, raw, false)
	i := slices.Index(lines, "")
	if i < 0 {
		t.Fatalf("no empty line in the article the peer read: %q", lines)
	}
	if !hasRun(lines[:i], "X-A: a", ".", "X-B: b") {
		t.Errorf("header the peer read %q, want the lines \"X-A: a\", \".\", \"X-B: b\"", lines[:i])
	}
	want := append([]string{"body one", "."}, filler...)
	if got := lines[i+1:]; !slices.Equal(got, want) {
		t.Errorf("body the peer read has %d lines, want the %d stored lines", len(got), len(want))
	}
}

// TestWireBareLFSeparatorFraming: with "wireformat on" the empty line after a fed article's
// header is a bare LF, after header lines that all end in CRLF ("crlf") or whose last line
// ends in a bare LF too ("lf": "Date: ..." LF, LF). The feeder ends the header there (RFC 5322
// 2.1: the first empty line) and stores the article. dnewslink must send the same split: the
// header lines as stored, then the empty line, then the body lines ("body-one", "X-Body: two",
// ...). For a header-only feed the body is not sent at all. Two bodies: one with a CRLF empty
// line further down, one without.
func TestWireBareLFSeparatorFraming(t *testing.T) {
	bodies := []struct {
		name string
		raw  string
		want []string
	}{
		{"later", // a CRLF empty line further down the body
			"body-one\r\nX-Body: two\r\n\r\nbody-three\r\n",
			[]string{"body-one", "X-Body: two", "", "body-three"}},
		{"none", // no other empty line
			"body-one\r\nX-Body: two\r\n",
			[]string{"body-one", "X-Body: two"}},
	}
	for _, h := range []string{"crlf", "lf"} {
		for _, b := range bodies {
			for _, m := range feedModes {
				t.Run(h+"-"+b.name+"-"+m.name, func(t *testing.T) {
					id := msgID(t)
					head := crlfHead(id, "bare LF separator")
					if h == "lf" {
						head = strings.TrimSuffix(head, "\r\n") + "\n"
					}
					raw := head + "\n" + b.raw + ".\r\n"
					lines := wireSendThrough(t, id, raw, m.headOnly)
					i := slices.Index(lines, "")
					if i < 0 {
						t.Fatalf("no empty line in the article the peer read: %q", lines)
					}
					if slices.Contains(lines[:i], "body-one") || slices.Contains(lines[:i], "X-Body: two") {
						t.Errorf("header the peer read %q holds body lines, want them after the empty line", lines[:i])
					}
					want := b.want
					if m.headOnly {
						want = nil
					}
					if got := lines[i+1:]; !slices.Equal(got, want) {
						t.Errorf("body the peer read %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// TestWireBareLFSeparatorBody: BODY on the feeder port returns the stored body (RFC 3977
// 6.2.3), also when the article's empty line after the header was a bare LF (1 octet, not
// CRLF's 2): the body "body-one" CRLF "body-two" CRLF must come back whole. ARTICLE of the same
// article must hold the same body. The control is the same article with a CRLF empty line.
func TestWireBareLFSeparatorBody(t *testing.T) {
	const body = "body-one\r\nbody-two\r\n"
	for _, sep := range []struct{ name, raw string }{{"bare-LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(sep.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": "on"}})
			id := msgID(t)
			raw := crlfHead(id, "BODY after a "+sep.name) + sep.raw + body + ".\r\n"
			code, line := feedTakethis(t, s, id, raw)
			if code != 239 {
				t.Fatalf("the feeder did not store the article: %q, want 239", line)
			}

			p := s.Peer(t)
			for _, cmd := range []string{"BODY", "ARTICLE"} {
				want := 222
				if cmd == "ARTICLE" {
					want = 220
				}
				p.MustSend(cmd + " " + id + "\r\n")
				code, line, err := p.ReadStatus()
				if err != nil || code != want {
					t.Fatalf("%s %s: %d %q (%v), want %d", cmd, id, code, line, err, want)
				}
				_ = p.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
				got, ok := rfcBlock(p.R, 1<<20)
				t.Logf("%s %s: %q then %q (terminated %v)", cmd, id, line, got, ok)
				if !ok {
					t.Fatalf("%s %s: want the reply to end with CRLF \".\" CRLF", cmd, id)
				}
				if cmd == "BODY" && string(got) != body {
					t.Errorf("BODY returned %q, want %q", got, body)
				}
				if cmd == "ARTICLE" && !strings.HasSuffix(string(got), sep.raw+body) {
					t.Errorf("ARTICLE returned %q, want it to end with the empty line and %q", got, body)
				}
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}

// TestWireBareLFFeederReplies: ARTICLE, HEAD and BODY on the feeder port for a wireformat
// article whose header has a "." CRLF line after a bare-LF line and a last line ended by a bare
// LF, whose empty line after the header is a bare LF, and whose body starts with a "." (data:
// it follows a bare LF) and has a "." CRLF line after a bare LF. Each reply must end at its
// terminator for a client that frames as RFC 3977 3.1.1 does (rfcBlock), hold the stored lines
// (LF-agnostic, a stuffed dot taken off) and have no "." after a bare LF, so that a client that
// ends a line at any LF reads the same lines; QUIT must then get 205.
func TestWireBareLFFeederReplies(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": "on"}})
	id := msgID(t)
	raw := crlfHead(id, "bare LF lines in header and body") +
		"X-A: a\n" + ".\r\n" + // data: the line before did not end in CRLF
		"X-B: b\n" + // the last header line ends in a bare LF
		"\n" + // the empty line after the header: a bare LF
		".first\r\n" + // data: it follows a bare LF
		"body one\n" + ".\r\n" + "body two\r\n" +
		".\r\n"
	code, line := feedTakethis(t, s, id, raw)
	if code != 239 {
		t.Fatalf("the feeder did not store the article: %q, want 239", line)
	}
	wantBody := []string{".first", "body one", ".", "body two"}
	for _, tc := range []struct {
		cmd  string
		code int
	}{{"ARTICLE", 220}, {"HEAD", 221}, {"BODY", 222}} {
		t.Run(tc.cmd, func(t *testing.T) {
			p := s.Peer(t)
			p.MustSend(tc.cmd + " " + id + "\r\n")
			code, line, err := p.ReadStatus()
			if err != nil || code != tc.code {
				t.Fatalf("%s %s: %d %q (%v), want %d", tc.cmd, id, code, line, err, tc.code)
			}
			_ = p.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
			got, ok := rfcBlock(p.R, 1<<20)
			t.Logf("%s %s: %q then %q (terminated %v)", tc.cmd, id, line, got, ok)
			if !ok {
				t.Fatalf("%s %s: want the reply to end with CRLF \".\" CRLF", tc.cmd, id)
			}
			if i := dotAfterBareLF(got); i >= 0 {
				t.Errorf("%s %s: a \".\" after a bare LF (offset %d), want that LF sent as CRLF and the \".\" stuffed", tc.cmd, id, i)
			}
			lines := blockLines(got)
			head, body := lines, []string(nil)
			switch tc.cmd {
			case "ARTICLE":
				i := slices.Index(lines, "")
				if i < 0 {
					t.Fatalf("ARTICLE %s: no empty line after the header: %q", id, lines)
				}
				head, body = lines[:i], lines[i+1:]
			case "BODY":
				head, body = nil, lines
			}
			if tc.cmd != "BODY" && (len(head) < 3 || !slices.Equal(head[len(head)-3:], []string{"X-A: a", ".", "X-B: b"})) {
				t.Errorf("%s %s: header %q, want it to end with the lines \"X-A: a\", \".\", \"X-B: b\"", tc.cmd, id, head)
			}
			if tc.cmd != "HEAD" && !slices.Equal(body, wantBody) {
				t.Errorf("%s %s: body %q, want %q", tc.cmd, id, body, wantBody)
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}

// lastLineBody is the body of TestWireBareLFLastLine as fed: its last line ends in CRLF.
const lastLineBody = "body one\r\n" + "the last line\r\n"

// storeLastLineBareLF changes the stored article id on s so that its last line, before the
// "." CRLF terminator, ends in a bare LF: the CR becomes a space, which keeps the entry's length.
// A spool entry written before the feeder took a "." after a bare LF as data can end so.
func storeLastLineBareLF(t *testing.T, s *Site, id string) {
	t.Helper()
	file := spoolFileOf(t, s, id)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte("\r\nthe last line\r\n.\r\n")
	if bytes.Count(b, old) != 1 {
		t.Fatalf("%s holds %q %d times, want once", file, old, bytes.Count(b, old))
	}
	b = bytes.Replace(b, old, []byte("\r\nthe last line \n.\r\n"), 1)
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestWireBareLFLastLine: a wireformat spool entry whose last line ends in a bare LF before the
// "." CRLF terminator (storeLastLineBareLF). That "." CRLF is the terminator: ARTICLE and BODY
// on the feeder port, and dnewslink to a peer, must send the last line ended by CRLF and then
// the terminator, so that a client or peer that ends lines only at CRLF (RFC 3977 3.1.1) and
// one that ends them at any LF read the same end, and the body must hold the lines "body one",
// "the last line ".
func TestWireBareLFLastLine(t *testing.T) {
	want := []string{"body one", "the last line "}
	t.Run("replies", func(t *testing.T) {
		s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": "on"}})
		id := msgID(t)
		code, line := feedTakethis(t, s, id, crlfHead(id, "last line")+"\r\n"+lastLineBody+".\r\n")
		if code != 239 {
			t.Fatalf("the feeder did not store the article: %q, want 239", line)
		}
		storeLastLineBareLF(t, s, id)
		for _, tc := range []struct {
			cmd  string
			code int
		}{{"ARTICLE", 220}, {"BODY", 222}} {
			p := s.Peer(t)
			p.MustSend(tc.cmd + " " + id + "\r\n")
			code, line, err := p.ReadStatus()
			if err != nil || code != tc.code {
				t.Fatalf("%s %s: %d %q (%v), want %d", tc.cmd, id, code, line, err, tc.code)
			}
			_ = p.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
			got, ok := rfcBlock(p.R, 1<<20)
			t.Logf("%s %s: %q then %q (terminated %v)", tc.cmd, id, line, got, ok)
			if !ok {
				t.Errorf("%s %s: want the reply to end with CRLF \".\" CRLF", tc.cmd, id)
				continue
			}
			if i := dotAfterBareLF(got); i >= 0 {
				t.Errorf("%s %s: a \".\" after a bare LF (offset %d), want none", tc.cmd, id, i)
			}
			lines := blockLines(got)
			if i := slices.Index(lines, ""); tc.cmd == "ARTICLE" && i >= 0 {
				lines = lines[i+1:]
			}
			if !slices.Equal(lines, want) {
				t.Errorf("%s %s: body %q, want %q", tc.cmd, id, lines, want)
			}
			p.ExpectCmd(205, "QUIT")
		}
	})
	t.Run("dnewslink", func(t *testing.T) {
		id := msgID(t)
		lines := wireSendStored(t, id, crlfHead(id, "last line")+"\r\n"+lastLineBody+".\r\n", false,
			func(s *Site) { storeLastLineBareLF(t, s, id) })
		if i := slices.Index(lines, ""); i < 0 || !slices.Equal(lines[i+1:], want) {
			t.Errorf("the peer read %q, want the body %q", lines, want)
		}
	})
}
