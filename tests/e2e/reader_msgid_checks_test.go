package e2e

// D-401 and D-402: dreaderd takes an article for a Message-ID only when it is that article.
// The spool server's 220 to "article <a>" (or 221 to "head <a>") names the article it is for
// in its status line (RFC 3977 6.2.1.2: "220 n message-id"); one that names another article is
// not served or cached as <a>. An article fed with IHAVE or TAKETHIS <a> must have one
// Message-ID header, and it must be <a> (RFC 5536 3.1.3); else it is refused with 437 or 439
// (RFC 3977 6.3.2, RFC 4644 2.5) and no overview record is written.

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// msgidSpoolArt is what msgidSpool holds for a Message-ID: the status line it answers
// "article <id>" with (to "head <id>" the same line with code 221) and the article's lines
// (head, blank line, body, as newArticle builds them).
type msgidSpoolArt struct {
	status string
	art    []string
}

// msgidSpool is a fake spool server at addr ("" = 127.0.0.1) that answers "article <id>" with
// arts[id]'s status line, its lines and ".", and "head <id>" with the same up to the blank
// line; 430 for an id it does not hold.
func msgidSpool(t *testing.T, addr string, arts map[string]msgidSpoolArt) *fakeserver.Server {
	t.Helper()
	handler := func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			switch {
			case len(f) >= 2 && (strings.EqualFold(f[0], "ARTICLE") || strings.EqualFold(f[0], "HEAD")):
				a, ok := arts[f[1]]
				if !ok {
					c.WriteLines("430 No such article")
					continue
				}
				status, lines := a.status, a.art
				if strings.EqualFold(f[0], "HEAD") {
					status = "221" + status[3:]
					lines, _ = splitArticle(a.art)
				}
				c.WriteLines(append(append([]string{status}, lines...), ".")...)
			case len(f) > 0 && strings.EqualFold(f[0], "MODE"): // dreaderd's priming
				c.WriteLines("200 reader mode")
			case len(f) > 0 && strings.EqualFold(f[0], "QUIT"):
				c.WriteLines("205 bye")
				return
			default:
				c.WriteLines("500 What?")
			}
		}
	}
	return fakeserver.New(t, fakeserver.Options{Addr: addr, Handler: handler})
}

// upperDomain returns the Message-ID id with the part after "@" in upper case: another
// Message-ID (RFC 3977 3.6 compares octets).
func upperDomain(id string) string {
	l, r, _ := strings.Cut(id, "@")
	return l + "@" + strings.ToUpper(r)
}

// readerCacheTexts returns the contents of the committed files of the reader cache.
func readerCacheTexts(t *testing.T, s *Site) []string {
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

// cachedAndServed checks that the accepted spool reply to ARTICLE id left a committed reader
// cache file with that article (Message-ID id, body line body), and that ARTICLE id on c again
// is answered from it: 220 with the same article and no further spool request (asked counts
// them).
func cachedAndServed(t *testing.T, s *Site, c *client.Conn, id, body string, asked func() int) {
	t.Helper()
	testkit.WaitFor(t, 10*time.Second, "a committed reader cache file with "+id, func() bool {
		for _, f := range readerCacheTexts(t, s) {
			if strings.Contains(f, "Message-ID: "+id) && strings.Contains(f, body) {
				return true
			}
		}
		return false
	})
	n := asked()
	code, line, lines := readerArticle(t, c, id)
	head, got := splitArticle(lines)
	if code != 220 || headerValue(head, "Message-ID") != id || !slices.Equal(got, []string{body}) {
		t.Errorf("ARTICLE %s again: %d %q, Message-ID %q, body %q; want 220 with the article", id, code, line, headerValue(head, "Message-ID"), got)
	}
	if more := asked() - n; more != 0 {
		t.Errorf("ARTICLE %s again: %d more spool requests, want none: not answered from the reader cache", id, more)
	}
}

// readerArticle sends ARTICLE id on c and returns the reply code and line and, after 220, the
// article's lines.
func readerArticle(t *testing.T, c *client.Conn, id string) (int, string, []string) {
	t.Helper()
	code, line := c.Cmd("ARTICLE %s", id)
	if code != 220 {
		return code, line, nil
	}
	return code, line, c.ReadDotLines()
}

// TestReaderSpoolReplyMsgIdMismatch (D-401): the spool server answers "article <a>" with a 220
// whose status line names another article. The reader client must get 430 for ARTICLE <a>,
// as when the spool server does not have it, and the reader cache must keep nothing for it
// ("other": the text of <b> after "220 0 <b> article"; "diablo": "220 0 article <b>", the
// form a Diablo spool server sends; "case": <a> with its domain in upper case, a's own text).
// A status line that names no article, or <a> itself in either form, is served as before
// ("noid", "own", "text"), cached, and served from the cache the second time. "next": with a
// second spool server (priority 2) that has <a>, the request goes there, the client gets <a>,
// and it is cached. "hdr": HDR by Message-ID (the spool's "head"):
// a 221 that names another article gives 430. Fails before #571 (at 1ba00238): the client got the other text
// as <a>, and the reader cache kept it under <a>.
func TestReaderSpoolReplyMsgIdMismatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status func(a, b string) string // the 220 line to "article <a>"
		other  bool                     // the text that follows is <b>'s, else <a>'s
		want   int                      // the reader's reply to ARTICLE <a>
	}{
		{"other", func(a, b string) string { return "220 0 " + b + " article" }, true, 430},
		{"diablo", func(a, b string) string { return "220 0 article " + b }, true, 430},
		{"case", func(a, b string) string { return "220 0 " + upperDomain(a) }, false, 430},
		{"noid", func(a, b string) string { return "220 0 article" }, false, 220},
		{"own", func(a, b string) string { return "220 0 article " + a }, false, 220},
		{"text", func(a, b string) string { return "220 0 " + a + " article retrieved - head and body follow" }, false, 220},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := msgID(t), msgID(t)
			art := newArticle(a, "e2e.test", "article a", "body of a")
			if tc.other {
				art = newArticle(b, "e2e.test", "article b", "body of b")
			}
			status := tc.status(a, b)
			sp := msgidSpool(t, "", map[string]msgidSpoolArt{a: {status, art}})
			s := NewReaderSite(t, ReaderOptions{Spool: sp, Config: map[string]string{"readercache": "on"}})
			c := s.Reader(t)
			defer c.ExpectCmd(205, "QUIT")

			code, line, lines := readerArticle(t, c, a)
			t.Logf("spool: %q; reader: ARTICLE %s: %d %q", status, a, code, line)
			if code != tc.want {
				head, _ := splitArticle(lines)
				t.Errorf("ARTICLE %s, spool answers %q: %d %q (Message-ID: %q), want %d", a, status, code, line, headerValue(head, "Message-ID"), tc.want)
			} else if code == 220 {
				head, body := splitArticle(lines)
				if got := headerValue(head, "Message-ID"); got != a || !slices.Equal(body, []string{"body of a"}) {
					t.Errorf("ARTICLE %s: Message-ID %q, body %q; want %s, [\"body of a\"]", a, got, body, a)
				}
			}
			// the reader keeps serving this client
			c.ExpectCmd(111, "DATE")

			time.Sleep(time.Second) // a cache file is committed after the reply
			for _, f := range readerCacheTexts(t, s) {
				if tc.want == 430 {
					t.Errorf("ARTICLE %s answered %q by the spool server: the reader cache keeps %q", a, status, f)
				} else if !strings.Contains(f, "body of a") {
					t.Errorf("the reader cache keeps %q for %s", f, a)
				}
			}
			if tc.want == 220 {
				cachedAndServed(t, s, c, a, "body of a", func() int { return sp.Count("ARTICLE") })
			}
		})
	}

	// next: server 1 (priority 1) answers with another article, server 2 (priority 2) has <a>
	t.Run("next", func(t *testing.T) {
		a, b := msgID(t), msgID(t)
		sp1 := msgidSpool(t, "", map[string]msgidSpoolArt{
			a: {"220 0 " + b + " article", newArticle(b, "e2e.test", "article b", "body of b")}})
		sp2 := msgidSpool(t, "127.0.0.2:0", map[string]msgidSpoolArt{
			a: {"220 0 " + a + " article", newArticle(a, "e2e.test", "article a", "body of a")}})
		hosts := "127.0.0.1\ts1p" + strconv.Itoa(sp1.Port()) + "M\n127.0.0.2\ts2p" + strconv.Itoa(sp2.Port()) + "M\n"
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: sp1.Addr(), Config: map[string]string{"readercache": "on"},
			Files: map[string]string{"dserver.hosts": hosts}})
		// with only server 2 up the request would go straight to it
		waitSpoolConnects(t, s, "127.0.0.1", "127.0.0.2")
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")

		code, line, lines := readerArticle(t, c, a)
		head, body := splitArticle(lines)
		t.Logf("reader: ARTICLE %s: %d %q, Message-ID %q; spool requests: server 1 %d, server 2 %d",
			a, code, line, headerValue(head, "Message-ID"), sp1.Count("ARTICLE"), sp2.Count("ARTICLE"))
		if code != 220 || headerValue(head, "Message-ID") != a || !slices.Equal(body, []string{"body of a"}) {
			t.Errorf("ARTICLE %s: %d %q, Message-ID %q, body %q; want 220 with server 2's article %s",
				a, code, line, headerValue(head, "Message-ID"), body, a)
		}
		if n1, n2 := sp1.Count("ARTICLE"), sp2.Count("ARTICLE"); n1 != 1 || n2 != 1 {
			t.Errorf("spool requests: server 1 %d, server 2 %d; want 1 and 1 (the request goes on to server 2)", n1, n2)
		}
		time.Sleep(time.Second)
		for _, f := range readerCacheTexts(t, s) {
			if strings.Contains(f, "body of b") {
				t.Errorf("the reader cache keeps the article %s for the request %s", b, a)
			}
		}
		cachedAndServed(t, s, c, a, "body of a", func() int { return sp1.Count("ARTICLE") + sp2.Count("ARTICLE") })
	})

	// hdr: HDR by Message-ID of an article not in the overview asks the spool server "head";
	// first <c>, whose 221 names <c> (225), then <a>, whose 221 names <b> (430)
	t.Run("hdr", func(t *testing.T) {
		a, b, c := msgID(t), msgID(t), msgID(t)
		sp := msgidSpool(t, "", map[string]msgidSpoolArt{
			c: {"220 0 " + c + " article", newArticle(c, "e2e.test", "article c", "body of c")},
			a: {"220 0 " + b + " article", newArticle(b, "e2e.test", "article b", "body of b")},
		})
		s := NewReaderSite(t, ReaderOptions{Spool: sp})
		r := s.Reader(t)
		defer r.ExpectCmd(205, "QUIT")
		r.ExpectCmd(225, "HDR Subject %s", c)
		if got := r.ReadDotLines(); !slices.Equal(got, []string{"0 article c"}) {
			t.Errorf("HDR Subject %s: %q, want [\"0 article c\"]", c, got)
		}
		code, line := r.Cmd("HDR Subject %s", a)
		var got []string
		if code == 225 {
			got = r.ReadDotLines()
		}
		t.Logf("HDR Subject %s: %d %q %q", a, code, line, got)
		if code != 430 {
			t.Errorf("HDR Subject %s, spool answers \"221 0 %s article\": %d %q %q, want 430", a, b, code, line, got)
		}
		r.ExpectCmd(111, "DATE")
	})
}

// msgidLines returns art (built by newArticle) with its Message-ID line replaced by lines.
func msgidLines(art []string, lines ...string) []string {
	i := slices.IndexFunc(art, func(l string) bool { return strings.HasPrefix(l, "Message-ID: ") })
	return slices.Concat(art[:i], lines, art[i+1:])
}

// TestReaderFeedHeaderMsgIdMismatch (D-402): articles fed to dreaderd with IHAVE <id> and with
// TAKETHIS <id> whose header has another Message-ID ("other", also "case": <id> with its
// domain in upper case), no Message-ID ("none"), or two Message-ID headers ("two": <id>
// then another; "same": <id> twice) are refused with 437 and 439 <id>, and no overview record
// is written for them: GROUP e2e.test and OVER list only the articles fed as they are
// ("plain"), with the header name in lower case ("lower") or folded ("folded"). Fails before #571 (at 1ba00238):
// every one but "none" was taken (235, 239), and "other" and "two" are listed in OVER under
// the header's (the last header's) Message-ID.
func TestReaderFeedHeaderMsgIdMismatch(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	ihave := s.dialFrom(t, PeerIP)
	stream := s.dialFrom(t, PeerIP)
	stream.ExpectCmd(203, "MODE STREAM")

	var want []string // the Message-IDs fed that must be in OVER
	for _, tc := range []struct {
		name  string
		lines func(id, other string) []string // the Message-ID lines of the article fed as id
		ok    bool
	}{
		{"other", func(id, o string) []string { return []string{"Message-ID: " + o} }, false},
		{"case", func(id, o string) []string { return []string{"Message-ID: " + upperDomain(id)} }, false},
		{"none", func(id, o string) []string { return nil }, false},
		{"two", func(id, o string) []string { return []string{"Message-ID: " + id, "Message-ID: " + o} }, false},
		{"same", func(id, o string) []string { return []string{"Message-ID: " + id, "Message-ID: " + id} }, false},
		{"plain", func(id, o string) []string { return []string{"Message-ID: " + id} }, true},
		{"lower", func(id, o string) []string { return []string{"message-id: " + id} }, true},
		{"folded", func(id, o string) []string { return []string{"Message-ID:", "\t" + id} }, true},
	} {
		for _, cmd := range []string{"IHAVE", "TAKETHIS"} {
			id, other := msgID(t), msgID(t)
			hdr := tc.lines(id, other)
			art := msgidLines(newArticle(id, "e2e.test", tc.name+" "+cmd, "x"), hdr...)
			var code int
			var line string
			var err error
			wantCode := map[bool]int{true: 235, false: 437}[tc.ok]
			if cmd == "IHAVE" {
				ihave.ExpectCmd(335, "IHAVE %s", id)
				ihave.MustSend(client.Stuff(art))
				code, line, err = ihave.ReadStatus()
			} else {
				wantCode = map[bool]int{true: 239, false: 439}[tc.ok]
				stream.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
				code, line, err = stream.ReadStatus()
			}
			t.Logf("%s %s %s, Message-ID lines %q: %d %q (%v)", tc.name, cmd, id, hdr, code, line, err)
			if code != wantCode {
				t.Errorf("%s: %s %s with the Message-ID lines %q: %d %q, want %d", tc.name, cmd, id, hdr, code, line, wantCode)
			} else if cmd == "TAKETHIS" {
				if f := strings.Fields(line); len(f) < 2 || f[1] != id {
					t.Errorf("%s: TAKETHIS %s: %q, want the Message-ID after the code", tc.name, id, line)
				}
			}
			if tc.ok {
				want = append(want, id)
			}
		}
	}
	ihave.ExpectCmd(205, "QUIT")
	stream.ExpectCmd(205, "QUIT")

	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	count := func() int {
		_, line := r.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "211" {
			t.Fatalf("GROUP e2e.test: %q", line)
		}
		n, _ := strconv.Atoi(f[1])
		return n
	}
	testkit.WaitFor(t, testkit.Deadline(), "the articles taken in GROUP e2e.test", func() bool { return count() >= len(want) })
	time.Sleep(time.Second) // the feed process writes a record after its reply
	n := count()
	var got []string
	if n > 0 {
		r.ExpectCmd(224, "OVER 1-")
		for _, l := range r.ReadDotLines() {
			if f := strings.Split(l, "\t"); len(f) > 4 {
				got = append(got, strings.TrimSpace(f[4]))
			}
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if n != len(want) || !slices.Equal(got, want) {
		t.Errorf("GROUP e2e.test: %d articles, OVER Message-IDs %q; want %d: %q", n, got, len(want), want)
	}
}
