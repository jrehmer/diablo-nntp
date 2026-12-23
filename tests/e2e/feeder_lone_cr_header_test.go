package e2e

// The end of the header block in a feeder article whose header has a line that holds a lone CR
// (the octets CR CR LF). RFC 5322 2.1 and RFC 5536 3: the header ends at the first empty line,
// CRLF alone; a CR CR LF line is not one. With wireformat off LoadArticle() (util/diablo.c)
// turns each CRLF into LF before it looks for the empty line, so the lone-CR line became "\r\n"
// and was taken for it, while the stored article kept the line, and ARTICLE, HEAD, BODY and
// dnewslink then disagreed on where the header ends.

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// loneCRLines splits a multi-line block (rfcBlock, the "." CRLF terminator not included) into
// its lines as RFC 3977 3.1.1 frames them: a line ends at CRLF only, and the "." a sender adds
// in front of a line that starts with "." is taken off.
func loneCRLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	ls := strings.Split(strings.TrimSuffix(string(raw), "\r\n"), "\r\n")
	for i, l := range ls {
		ls[i] = strings.TrimPrefix(l, ".")
	}
	return ls
}

// loneCRSplit splits an article's lines at the first empty line.
func loneCRSplit(lines []string) (head, body []string) {
	if i := slices.Index(lines, ""); i >= 0 {
		return lines[:i], lines[i+1:]
	}
	return lines, nil
}

// loneCRFetch sends cmd (ARTICLE, HEAD or BODY) for id to the feeder s, once STAT finds the
// article, and returns the lines of the reply (loneCRLines).
func loneCRFetch(t *testing.T, s *Site, cmd, id string) []string {
	t.Helper()
	want := map[string]int{"ARTICLE": 220, "HEAD": 221, "BODY": 222}[cmd]
	p := s.Peer(t)
	defer p.Close()
	testkit.WaitFor(t, 10*time.Second, "STAT "+id+" to give 223", func() bool {
		code, _ := p.Cmd("STAT %s", id)
		return code == 223
	})
	p.MustSend(cmd + " " + id + "\r\n")
	code, line, err := p.ReadStatus()
	if err != nil || code != want {
		t.Fatalf("%s %s: %d %q (%v), want %d", cmd, id, code, line, err, want)
	}
	_ = p.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	raw, ok := rfcBlock(p.R, 1<<20)
	if !ok {
		t.Fatalf("%s %s: %q, want the reply ended by CRLF \".\" CRLF", cmd, id, raw)
	}
	p.ExpectCmd(205, "QUIT")
	return loneCRLines(raw)
}

// loneCRDnewslink runs dnewslink for OutLabel against a harness peer and returns the lines of
// the one article the peer read (loneCRLines).
func loneCRDnewslink(t *testing.T, s *Site, id string) []string {
	t.Helper()
	fp := newFramingPeer(t)
	args := []string{"-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10"}
	out, err := s.TryRun("dnewslink", args...)
	t.Logf("dnewslink %s: err=%v\n%s", strings.Join(args, " "), err, out)
	testkit.WaitFor(t, 10*time.Second, "the harness peer's connections to end", func() bool {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		return fp.ended == fp.Accepted()
	})
	_, arts, unexpected := fp.result()
	if len(unexpected) != 0 {
		t.Errorf("the peer read %d other lines: %q", len(unexpected), unexpected)
	}
	if len(arts) != 1 || !arts[0].complete || !strings.Contains(arts[0].cmd, id) {
		t.Fatalf("the peer read %d articles, want one complete article for %s", len(arts), id)
	}
	return loneCRLines(arts[0].raw)
}

var loneCRQueueLines = regexp.MustCompile(` L([0-9]+)`)

// loneCRNewsfeeds is OutNewsfeeds plus the outgoing label loop, which must not get an article
// whose Path: names its alias e2e.loop.
const loneCRNewsfeeds = OutNewsfeeds + `label loop
    hostname 127.0.0.1
    alias e2e.loop
    addgroup *
end
`

// loneCRFoldedPath is a Path: header folded (D-405, #567) with the alias of the label loop on
// its continuation line.
const loneCRFoldedPath = "Path: e2e.peer!one.example!\r\n e2e.loop!not-for-mail"

// loneCRFoldedPathHead is crlfHead with loneCRFoldedPath as its last header line, right before
// where the test puts the lone-CR line.
func loneCRFoldedPathHead(id, subject string) string {
	head, _ := splitArticle(newArticle(id, "e2e.test", subject))
	head = slices.DeleteFunc(head, func(l string) bool { return strings.HasPrefix(l, "Path:") })
	return strings.Join(head, "\r\n") + "\r\n" + loneCRFoldedPath + "\r\n"
}

// TestFeederLoneCRHeaderLine: a TAKETHIS article whose header has a line of a lone CR (CR CR
// LF), then the neutral header line "X-After-Cr: 1", then the empty line and one body line;
// rejectartswithbarecr off (the default). Run with wireformat off and on, each with three forms
// of the article:
//
//   - "lone CR": the line is CR CR LF;
//   - "dot-stuffed lone CR": the line comes as "." CR CR LF (RFC 3977 3.1.1: the receiver takes
//     the "." off, with wireformat off before it looks for the empty line);
//   - "folded Path before the lone CR": the Path: header is folded (D-405, #567), its
//     continuation " e2e.loop!not-for-mail" is the line right before the lone-CR line.
//
// Expected, with either setting and every form: one header block on every path. The article is
// taken (239), the header ends at the real empty line, so "X-After-Cr: 1" is in HEAD and not in
// BODY; HEAD is the lines of ARTICLE before its empty line and BODY the lines after it; the queue
// line's L<n> is the number of BODY lines (1); and dnewslink sends the same header and body. The
// label loop gets the first two forms, not the third: the alias e2e.loop on the Path:
// continuation line still counts (the lone-CR line ends the fold, after it), and in HEAD that
// continuation line is followed by the lone-CR line.
//
// **Fails** on main with wireformat off, for every form: the lone-CR line was taken for the end
// of the header, so HEAD left out "X-After-Cr: 1", BODY left out it and the empty line, the queue
// line said L3, while ARTICLE and dnewslink sent "X-After-Cr: 1" before the empty line.
// wireformat on passes on main and is the control.
func TestFeederLoneCRHeaderLine(t *testing.T) {
	const marker = "X-After-Cr: 1"
	cases := []struct {
		name string
		head func(id, subject string) string // the header lines before the lone-CR line, each ended by CRLF
		cr   string                          // the lone-CR line as the peer sends it
		loop bool                            // queued for the label loop
	}{
		{"lone CR", crlfHead, "\r\r\n", true},
		{"dot-stuffed lone CR", crlfHead, ".\r\r\n", true},
		{"folded Path before the lone CR", loneCRFoldedPathHead, "\r\r\n", false},
	}
	for _, wire := range []string{"on", "off"} {
		for _, c := range cases {
			t.Run("wireformat-"+wire+"/"+c.name, func(t *testing.T) {
				s := NewSite(t, SiteOptions{Newsfeeds: loneCRNewsfeeds, Config: map[string]string{"wireformat": wire}})
				id := msgID(t)
				raw := c.head(id, c.name) + c.cr + marker + "\r\n" + "\r\n" + "body line\r\n" + ".\r\n"
				if code, line := feedTakethis(t, s, id, raw); code != 239 {
					t.Fatalf("TAKETHIS %s: %q, want 239", id, line)
				}
				head := loneCRFetch(t, s, "HEAD", id)
				artHead, artBody := loneCRSplit(loneCRFetch(t, s, "ARTICLE", id))
				body := loneCRFetch(t, s, "BODY", id)
				if !slices.Equal(head, artHead) {
					t.Errorf("HEAD %q, want the header of ARTICLE %q", head, artHead)
				}
				if !slices.Equal(body, artBody) {
					t.Errorf("BODY %q, want the body of ARTICLE %q", body, artBody)
				}
				if !containsLine(head, marker) || containsLine(body, marker) {
					t.Errorf("%q in HEAD %v, in BODY %v; want it in HEAD only", marker,
						containsLine(head, marker), containsLine(body, marker))
				}
				if want := []string{"body line"}; !slices.Equal(body, want) {
					t.Errorf("BODY %q, want %q", body, want)
				}
				if !c.loop && !hasRun(head, " e2e.loop!not-for-mail", "\r", marker) {
					t.Errorf("HEAD %q, want the Path: continuation line, the lone-CR line and %q in a row", head, marker)
				}
				q := s.waitQueue(t, OutLabel, 1)
				if m := loneCRQueueLines.FindStringSubmatch(q[0]); m == nil || m[1] != strconv.Itoa(len(body)) {
					t.Errorf("queue line %q, want L%d (the BODY lines)", q[0], len(body))
				}
				// the master queues an article for every label at once (FeedWrite())
				if got := queueHas(s.queue(t, "loop"), id) != ""; got != c.loop {
					t.Errorf("queued for loop (alias e2e.loop) %v, want %v", got, c.loop)
				}
				peerHead, peerBody := loneCRSplit(loneCRDnewslink(t, s, id))
				if !slices.Equal(peerHead, head) {
					t.Errorf("dnewslink sent the header %q, want HEAD's %q", peerHead, head)
				}
				if !slices.Equal(peerBody, body) {
					t.Errorf("dnewslink sent the body %q, want BODY's %q", peerBody, body)
				}
			})
		}
	}
}

// TestFeederLoneCRNoEmptyLine: a TAKETHIS article whose header has a lone-CR line (CR CR LF),
// then "X-After-Cr: 1" and then the "." line: no real empty line, so no body. Run with
// wireformat off and on.
//
// Expected, with either setting: the header block is still open at the ".", so the article is
// refused as having no end of header, "439 <id> <size> <type> NoHdrEnd", and is not stored
// (STAT 430).
//
// **Fails** on main with wireformat off: the lone-CR line ended the header, "X-After-Cr: 1" was
// the body, and the article was taken (239). wireformat on passes on main and is the control.
func TestFeederLoneCRNoEmptyLine(t *testing.T) {
	for _, wire := range []string{"on", "off"} {
		t.Run("wireformat-"+wire, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": wire}})
			id := msgID(t)
			raw := crlfHead(id, "lone CR, no empty line") + "\r\r\n" + "X-After-Cr: 1\r\n" + ".\r\n"
			code, line := feedTakethis(t, s, id, raw)
			if f := strings.Fields(line); code != 439 || len(f) != 5 || f[1] != id || f[4] != "NoHdrEnd" {
				t.Errorf("TAKETHIS %s: %q, want 439 %s <size> <type> NoHdrEnd", id, line, id)
			}
			p := s.Peer(t)
			defer p.Close()
			if code, line := p.Cmd("STAT %s", id); code != 430 {
				t.Errorf("STAT %s: %q, want 430 (not stored)", id, line)
			}
		})
	}
}

// TestFeederLoneCRNoEmptyLineIhave: the article of TestFeederLoneCRNoEmptyLine (a lone-CR header
// line, CR CR LF, then "X-After-Cr: 1" and the "." line, no real empty line), offered with IHAVE
// instead of TAKETHIS. Run with wireformat off and on.
//
// Expected, with either setting: the feeder asks for the article (335) and refuses it as having
// no end of header with the IHAVE reply to a refusal, "437 Rejected <size> <type> NoHdrEnd"
// (util/diablo.c, RCREJECT), and does not store it (STAT 430).
//
// **Fails** on main with wireformat off: the lone-CR line ended the header, "X-After-Cr: 1" was
// the body, and the article was taken (235). wireformat on passes on main and is the control.
func TestFeederLoneCRNoEmptyLineIhave(t *testing.T) {
	for _, wire := range []string{"on", "off"} {
		t.Run("wireformat-"+wire, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": wire}})
			id := msgID(t)
			raw := crlfHead(id, "lone CR, no empty line, IHAVE") + "\r\r\n" + "X-After-Cr: 1\r\n" + ".\r\n"
			p := s.Peer(t)
			defer p.Close()
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(raw)
			code, line, err := p.ReadStatus()
			if err != nil {
				t.Fatalf("IHAVE %s: %v", id, err)
			}
			if f := strings.Fields(line); code != 437 || len(f) != 5 || f[1] != "Rejected" || f[4] != "NoHdrEnd" {
				t.Errorf("IHAVE %s: %q, want 437 Rejected <size> <type> NoHdrEnd", id, line)
			}
			if code, line := p.Cmd("STAT %s", id); code != 430 {
				t.Errorf("STAT %s: %q, want 430 (not stored)", id, line)
			}
		})
	}
}

// loneCRIFilter lets PeerIP feed every group and refuses binaries and HTML articles in every
// group (the IFILTER label).
const loneCRIFilter = DefaultNewsfeeds + "label IFILTER\n    addgroup *\n    arttypes binary,html\nend\n"

// loneCRRefusedType returns the article type in a TAKETHIS refusal by the IFILTER label,
// "439 <id> <size> <type> IncomingFilter" (SETREJECT in util/diablo.c), or -1 when line is not
// one.
func loneCRRefusedType(line string) int {
	f := strings.Fields(line)
	if len(f) != 5 || f[0] != "439" || f[4] != "IncomingFilter" {
		return -1
	}
	n, err := strconv.ParseInt(f[3], 16, 64)
	if err != nil {
		return -1
	}
	return int(n)
}

// TestFeederLoneCRHeaderArtType: the article type (lib/arttype.c) of a TAKETHIS article whose
// header has a line of a lone CR (CR CR LF) followed by MIME header lines, then the empty line
// and the body; loneCRIFilter, feederarttypes on (the default). Run with wireformat off and on.
//
// Expected, with either setting: the article type sees the same header block as the rest of
// diablo, which ends at the real empty line. "Content-Type: text/html" after the lone-CR line
// makes the article HTML, and "Content-Type: application/octet-stream" with
// "Content-Transfer-Encoding: base64" after it (two lines of base64, too few for the base64 line
// count) a base64 binary: both are refused by the IFILTER label, 439 <id> <size> <type>
// IncomingFilter, with the HTML bit (002000) or the binary bit (000200) in the type. The same
// articles without the lone-CR line are refused the same way (the control), and a text/plain
// article with the lone-CR line is taken (239): the line alone is not refused.
//
// **Fails** on main with either setting: arttype ended its header block at the lone-CR line
// (LoadArticle() passed it with its CR cut off, as an empty line, with wireformat off, and as a
// lone CR, which arttype also took for the blank line, with wireformat on), so the MIME header
// lines after it were text to it: the HTML article and the binary were taken (239).
func TestFeederLoneCRHeaderArtType(t *testing.T) {
	html := []string{"Mime-Version: 1.0", "Content-Type: text/html; charset=UTF-8"}
	octet := []string{"Mime-Version: 1.0", "Content-Type: application/octet-stream; name=\"data.bin\"", "Content-Transfer-Encoding: base64"}
	plain := []string{"Mime-Version: 1.0", "Content-Type: text/plain; charset=UTF-8"}
	b64 := b64Wrap(randBytes(100, 41), 76)
	if len(b64) != 2 {
		t.Fatalf("the base64 body has %d lines, want 2", len(b64))
	}
	cases := []struct {
		name string
		cr   string   // the line before the MIME header lines: a lone CR (CR CR LF) or none
		mime []string // the MIME header lines
		body []string
		bit  int // the type bit the refusal must have; 0: the article is taken (239)
	}{
		{"html after the lone CR", "\r\r\n", html, []string{"<p>hello</p>"}, atHTML},
		{"base64 binary after the lone CR", "\r\r\n", octet, b64, atBinary},
		{"html, no lone CR (control)", "", html, []string{"<p>hello</p>"}, atHTML},
		{"base64 binary, no lone CR (control)", "", octet, b64, atBinary},
		{"text after the lone CR (control)", "\r\r\n", plain, []string{"hello"}, 0},
	}
	for _, wire := range []string{"off", "on"} {
		t.Run("wireformat-"+wire, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: loneCRIFilter, Config: map[string]string{"wireformat": wire}})
			for _, c := range cases {
				id := msgID(t)
				raw := crlfHead(id, c.name) + c.cr + strings.Join(c.mime, "\r\n") + "\r\n" + "\r\n" +
					strings.Join(c.body, "\r\n") + "\r\n" + ".\r\n"
				code, line := feedTakethis(t, s, id, raw)
				if c.bit == 0 {
					if code != 239 {
						t.Errorf("%s: TAKETHIS %q, want 239", c.name, line)
					}
					continue
				}
				if typ := loneCRRefusedType(line); typ < 0 || typ&c.bit == 0 {
					t.Errorf("%s: TAKETHIS %q, want 439 <id> <size> <type> IncomingFilter with the type bit %06x",
						c.name, line, c.bit)
				}
			}
		})
	}
}

// TestFeederLoneCRFirstHeaderLine: a TAKETHIS article whose first header line is a lone CR (CR
// CR LF), before Path: and the other header lines, then the empty line and the body. Run with
// wireformat off and on, each with two articles:
//
//   - "header": one body line, fed to a site with OutNewsfeeds and checked as in
//     TestFeederLoneCRHeaderLine;
//   - "arttype": "Mime-Version: 1.0" and "Content-Type: text/html" as the last header lines and
//     an HTML body, fed to a site with loneCRIFilter.
//
// Expected, with either setting: the lone-CR line is the article's first header line and the
// header ends at the real empty line. The "header" article is taken (239); HEAD starts with the
// lone-CR line and holds "Message-ID: <id>"; HEAD is the lines of ARTICLE before its empty line
// and BODY ("body line") the lines after it; the queue line says L1; and dnewslink sends the same
// header and body. The "arttype" article is refused by the IFILTER label as HTML, 439 <id> <size>
// <type> IncomingFilter with the HTML bit (002000) in the type.
//
// **Fails** on main with wireformat off, for both articles: LoadArticle() took the lone-CR line
// for the empty line, so the header block ended at its first line and the article had none of
// the required header lines (Message-ID:, Newsgroups:, ...): refused as 439 <id> <size> <type>
// MissingHeader. With wireformat on main takes the "header" article as expected (the control) but
// also the "arttype" one (239): arttype took the lone CR for the blank line that ends the header
// block, so "Content-Type: text/html" was text to it.
func TestFeederLoneCRFirstHeaderLine(t *testing.T) {
	html := []string{"Mime-Version: 1.0", "Content-Type: text/html; charset=UTF-8"}
	for _, wire := range []string{"off", "on"} {
		t.Run("wireformat-"+wire+"/header", func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": wire}})
			id := msgID(t)
			raw := "\r\r\n" + crlfHead(id, "lone CR first") + "\r\n" + "body line\r\n" + ".\r\n"
			if code, line := feedTakethis(t, s, id, raw); code != 239 {
				t.Fatalf("TAKETHIS %s: %q, want 239", id, line)
			}
			head := loneCRFetch(t, s, "HEAD", id)
			artHead, artBody := loneCRSplit(loneCRFetch(t, s, "ARTICLE", id))
			body := loneCRFetch(t, s, "BODY", id)
			if !slices.Equal(head, artHead) {
				t.Errorf("HEAD %q, want the header of ARTICLE %q", head, artHead)
			}
			if !slices.Equal(body, artBody) {
				t.Errorf("BODY %q, want the body of ARTICLE %q", body, artBody)
			}
			if len(head) == 0 || head[0] != "\r" || !containsLine(head, "Message-ID: "+id) {
				t.Errorf("HEAD %q, want the lone-CR line first and %q in it", head, "Message-ID: "+id)
			}
			if want := []string{"body line"}; !slices.Equal(body, want) {
				t.Errorf("BODY %q, want %q", body, want)
			}
			q := s.waitQueue(t, OutLabel, 1)
			if m := loneCRQueueLines.FindStringSubmatch(q[0]); m == nil || m[1] != strconv.Itoa(len(body)) {
				t.Errorf("queue line %q, want L%d (the BODY lines)", q[0], len(body))
			}
			peerHead, peerBody := loneCRSplit(loneCRDnewslink(t, s, id))
			if !slices.Equal(peerHead, head) {
				t.Errorf("dnewslink sent the header %q, want HEAD's %q", peerHead, head)
			}
			if !slices.Equal(peerBody, body) {
				t.Errorf("dnewslink sent the body %q, want BODY's %q", peerBody, body)
			}
		})
		t.Run("wireformat-"+wire+"/arttype", func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: loneCRIFilter, Config: map[string]string{"wireformat": wire}})
			id := msgID(t)
			raw := "\r\r\n" + crlfHead(id, "lone CR first, html") + strings.Join(html, "\r\n") + "\r\n" + "\r\n" +
				"<p>hello</p>\r\n" + ".\r\n"
			_, line := feedTakethis(t, s, id, raw)
			if typ := loneCRRefusedType(line); typ < 0 || typ&atHTML == 0 {
				t.Errorf("TAKETHIS %q, want 439 <id> <size> <type> IncomingFilter with the type bit %06x", line, atHTML)
			}
		})
	}
}

// TestFeederPieceBoundaryHeaderArtType: the article type (lib/arttype.c) of a TAKETHIS article
// with a header line longer than the feeder's input buffer whose CRLF falls on the boundary of
// two pieces, followed by MIME header lines, then the empty line and the body; loneCRIFilter,
// feederarttypes on (the default). LoadArticle() (util/diablo.c) reads a line longer than its
// buffer in pieces of bu_DataMax octets from the line's start (splitDataMaxes) and hands each
// piece to ArticleTypePiece(); the end of the line comes with the next read. For every
// candidate piece size d of splitDataMaxes (one is the real one; at the others the long line
// does not split at its end and the cases pass on main too), the long line has three forms:
//
//   - "fills the piece": d octets before its CRLF, so the piece is the line without its CRLF
//     and the next read is the CRLF alone;
//   - "CR ends the piece": d - 1 octets, so the CR is the last octet of a full piece;
//     LoadArticle() puts the CR back (with either setting) and the next read is the CRLF alone;
//   - "first CR of CR CR LF ends the piece": d - 1 octets ended by CR CR LF, so the first CR is
//     the last octet of a full piece; LoadArticle() puts it back and the next read is CR CR LF
//     alone, which comes to arttype as a lone CR with either setting.
//
// Each form with "Content-Type: text/html" after the long line, with "Content-Type:
// application/octet-stream" and "Content-Transfer-Encoding: base64" after it (two lines of
// base64, too few for the base64 line count), and with "Content-Type: text/plain" after it (the
// control). Run with wireformat off and on: the piece size is the same with both. The header
// limit is raised (feedermaxheadersize 1m) so that a line of a page fits with 64 KiB pages.
//
// The guard: the test fails unless exactly one candidate is the real piece size. Per candidate d
// a probe article, the long line in the form "CR ends the piece" and no empty line, is refused
// as NoHdrEnd with its size in the reply (439 <id> <size> <type> NoHdrEnd). With wireformat off
// LoadArticle() counts the CR it puts back twice (size is added before the CR is put back and
// again when it is read with the LF; with wireformat on the size is corrected), so the size in
// the reply is one more than at the other candidates exactly where the CR ended a full piece:
// that d is the real piece size, and the forms above split there as described.
//
// Expected, with either setting, every piece size and every form: the end of line alone after the
// piece ends the long header line and is not the empty line, so the HTML article and the binary
// are refused by the IFILTER label, 439 <id> <size> <type> IncomingFilter with the HTML bit
// (002000) or the binary bit (000200) in the type, and the text article is taken (239).
//
// **Fails** on main with either setting, at the real piece size, for every form: LoadArticle()
// passed the end of line alone after the piece as an empty line (length 0, its CR and LF cut) or,
// for CR CR LF, as an empty line with wireformat off and as the lone CR with it on, and arttype
// took either for the empty line that ends the header block, so the MIME header lines after it
// were text to it: the HTML article and the binary were taken (239). The guard passes on main
// too (the probe is refused as NoHdrEnd there as well).
func TestFeederPieceBoundaryHeaderArtType(t *testing.T) {
	const padName = "X-Pad: "
	html := []string{"Mime-Version: 1.0", "Content-Type: text/html; charset=UTF-8"}
	octet := []string{"Mime-Version: 1.0", "Content-Type: application/octet-stream; name=\"data.bin\"", "Content-Transfer-Encoding: base64"}
	plain := []string{"Mime-Version: 1.0", "Content-Type: text/plain; charset=UTF-8"}
	b64 := b64Wrap(randBytes(100, 41), 76)
	if len(b64) != 2 {
		t.Fatalf("the base64 body has %d lines, want 2", len(b64))
	}
	forms := []struct {
		name  string
		short int    // octets the long line has less than the piece size, its end of line not counted
		eol   string // the long line's end of line
	}{
		{"fills the piece", 0, "\r\n"},
		{"CR ends the piece", 1, "\r\n"},
		{"first CR of CR CR LF ends the piece", 1, "\r\r\n"},
	}
	kinds := []struct {
		name string
		mime []string // the MIME header lines after the long line
		body []string
		bit  int // the type bit the refusal must have; 0: the article is taken (239)
	}{
		{"html", html, []string{"<p>hello</p>"}, atHTML},
		{"base64 binary", octet, b64, atBinary},
		{"text (control)", plain, []string{"hello"}, 0},
	}
	ds := splitDataMaxes()
	t.Logf("page %d, candidate piece sizes %v", os.Getpagesize(), ds)
	for _, wire := range []string{"off", "on"} {
		t.Run("wireformat-"+wire, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: loneCRIFilter,
				Config: map[string]string{"wireformat": wire, "feedermaxheadersize": "1m"}})
			// the size in the probe's NoHdrEnd reply less the octets sent, per candidate
			delta := make(map[int]int, len(ds))
			for _, d := range ds {
				// one connection per piece size, the articles pipelined, the probe last
				type sent struct {
					name, id string
					bit      int // -1: the probe
					size     int // the octets sent after the TAKETHIS line, "." CRLF included
				}
				var arts []sent
				var b strings.Builder
				for _, f := range forms {
					for _, k := range kinds {
						id := msgID(t)
						name := k.name + ", " + f.name
						long := padName + strings.Repeat("p", d-f.short-len(padName))
						raw := crlfHead(id, name) + long + f.eol + strings.Join(k.mime, "\r\n") + "\r\n" + "\r\n" +
							strings.Join(k.body, "\r\n") + "\r\n" + ".\r\n"
						fmt.Fprintf(&b, "TAKETHIS %s\r\n%s", id, raw)
						arts = append(arts, sent{name, id, k.bit, len(raw)})
					}
				}
				id := msgID(t)
				raw := crlfHead(id, "probe") + padName + strings.Repeat("p", d-1-len(padName)) + "\r\n" + ".\r\n"
				fmt.Fprintf(&b, "TAKETHIS %s\r\n%s", id, raw)
				arts = append(arts, sent{"probe (CR ends the piece, no empty line)", id, -1, len(raw)})
				p := s.Peer(t)
				p.Deadline = 10 * time.Second
				p.ExpectCmd(203, "MODE STREAM")
				p.MustSend(b.String())
				for _, a := range arts {
					code, line, err := p.ReadStatus()
					if err != nil {
						t.Fatalf("piece size %d, %s: TAKETHIS %s: %v", d, a.name, a.id, err)
					}
					f := strings.Fields(line)
					if len(f) < 2 || f[1] != a.id {
						t.Fatalf("piece size %d, %s: TAKETHIS %s: %q, want the reply for %s", d, a.name, a.id, line, a.id)
					}
					switch {
					case a.bit < 0:
						if code != 439 || len(f) != 5 || f[4] != "NoHdrEnd" {
							t.Fatalf("piece size %d, %s: TAKETHIS %q, want 439 %s <size> <type> NoHdrEnd", d, a.name, line, a.id)
						}
						n, err := strconv.Atoi(f[2])
						if err != nil {
							t.Fatalf("piece size %d, %s: TAKETHIS %q: the size %q is not a number", d, a.name, line, f[2])
						}
						delta[d] = n - a.size
					case a.bit == 0:
						if code != 239 {
							t.Errorf("piece size %d, %s: TAKETHIS %q, want 239", d, a.name, line)
						}
					default:
						if typ := loneCRRefusedType(line); typ < 0 || typ&a.bit == 0 {
							t.Errorf("piece size %d, %s: TAKETHIS %q, want 439 <id> <size> <type> IncomingFilter with the type bit %06x",
								d, a.name, line, a.bit)
						}
					}
				}
				p.ExpectCmd(205, "QUIT")
				p.Close()
			}
			t.Logf("probe size less octets sent, per candidate piece size: %v", delta)
			if wire != "off" {
				return // the size is corrected for a put-back CR: no sign of the split
			}
			// the guard: exactly one candidate counted the put-back CR twice
			low := delta[ds[0]]
			for _, d := range ds {
				low = min(low, delta[d])
			}
			var split []int
			for _, d := range ds {
				switch delta[d] {
				case low:
				case low + 1:
					split = append(split, d)
				default:
					t.Fatalf("probe at piece size %d: size less octets sent %d, want %d or %d (%v)",
						d, delta[d], low, low+1, delta)
				}
			}
			if len(split) != 1 {
				t.Fatalf("no single candidate piece size %v is the real one (probe size less octets sent: %v): "+
					"the long line did not split where the cases need it, so they did not test the boundary; "+
					"the feeder's piece size (lib/buffer.c bopen, splitDataMaxes) or its count of a put-back CR "+
					"with wireformat off (util/diablo.c LoadArticle) changed", ds, delta)
			}
			t.Logf("real piece size %d (page %d)", split[0], os.Getpagesize())
		})
	}
}
