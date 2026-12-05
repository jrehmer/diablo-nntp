package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-405: RFC 5536 3.1.5 allows FWS between the elements of the Path: header,
//
//	path      = "Path:" SP *WSP path-list tail-entry *WSP CRLF
//	path-list = *( path-identity [FWS] [path-diagnostic] "!" )
//
// and FWS includes a fold (CRLF followed by white space), so the path may go on over
// continuation lines. diablo's own copy of the path (npath in LoadArticle()), which the feed
// checks (the aliases of a label, maxpath, spamalias), the path log and the SOUT line use, was
// made from the Path: line only: a label whose alias was only on a continuation line still got
// the article, and maxpath counted only the elements of the first line. These tests offer
// folded Path: headers (a value here holds "\r\n" where it folds) by IHAVE and TAKETHIS
// (offerPath()).

// pathNewsfeeds: the peer and two outgoing feeds. loop has the alias e2e.loop, so it must not
// get an article whose Path names e2e.loop; maxpath takes articles with at most 3 elements.
const pathNewsfeeds = GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label loop
    hostname 127.0.0.1
    alias e2e.loop
    addgroup *
end
label maxpath
    hostname 127.0.0.1
    alias e2e.maxpath
    addgroup *
    maxpath 3
end
`

// pathArticle returns a new article for e2e.test with the header line "Path:" + value right
// after its Message-ID: line (not first, where newArticle has it), so that the two lines
// together are found in the spool and at the outgoing peer.
func pathArticle(id, value string) []string {
	art := newArticle(id, "e2e.test", "folded path", "body")
	art = slices.DeleteFunc(art, func(l string) bool { return strings.HasPrefix(l, "Path:") })
	i := slices.IndexFunc(art, func(l string) bool { return strings.HasPrefix(l, "Message-ID: ") })
	return slices.Insert(art, i+1, "Path:"+value)
}

// offerPath offers an article with each Path: value on one peer connection: first all with
// IHAVE, then all with TAKETHIS after MODE STREAM. distOffer.value is what follows "Path:".
func offerPath(t *testing.T, s *Site, values []string) []distOffer {
	t.Helper()
	p := s.Peer(t)
	var out []distOffer
	for _, v := range values {
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(pathArticle(id, v)))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatalf("IHAVE with Path:%q: %v (%q)", v, err, line)
		}
		out = append(out, distOffer{v, id, "IHAVE", code, line})
	}
	p.ExpectCmd(203, "MODE STREAM")
	for _, v := range values {
		id := msgID(t)
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(pathArticle(id, v)))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatalf("TAKETHIS with Path:%q: %v (%q)", v, err, line)
		}
		out = append(out, distOffer{v, id, "TAKETHIS", code, line})
	}
	p.ExpectCmd(205, "QUIT")
	return out
}

// pathControl is offered last in every test: two elements and no alias of a feed, so it goes
// to loop and to maxpath.
const pathControl = " e2e.peer!not-for-mail"

// pathQueues waits until dqueue/loop and dqueue/maxpath hold the last of offers, the control
// (pathControl, offered last by IHAVE and by TAKETHIS), then returns both queues: the
// connection's process reports the articles to the master in order, so every article before
// the control is decided by then. Every line of both queues must be "<file> <id>
// <offset>,<size> L1": a TAB in diablo's copy of the path shifts the fields of the SOUT line.
func pathQueues(t *testing.T, s *Site, offers []distOffer) map[string][]string {
	t.Helper()
	last := offers[len(offers)-1]
	if last.value != pathControl {
		t.Fatalf("the last article offered is Path:%s, not the control", distFoldedName(last.value))
	}
	q := map[string][]string{}
	testkit.WaitFor(t, 10*time.Second, "the control article in dqueue/loop and dqueue/maxpath", func() bool {
		q["loop"] = s.queue(t, "loop")
		q["maxpath"] = s.queue(t, "maxpath")
		return queueHas(q["loop"], last.id) != "" && queueHas(q["maxpath"], last.id) != ""
	})
	for l, lines := range q {
		for _, line := range lines {
			if !distQueueLine.MatchString(line) {
				t.Errorf("dqueue/%s line %q, want \"<file> <id> <offset>,<size> L1\"", l, line)
			}
		}
	}
	return q
}

// pathCode is the reply an accepted article gets: 235 for IHAVE, 239 for TAKETHIS.
func pathCode(cmd string) int {
	if cmd == "TAKETHIS" {
		return 239
	}
	return 235
}

// TestPathFoldedFeedChecks (D-405): a folded Path: header is accepted, and the elements on its
// continuation lines take part in the feed checks and go into the path log. pathNewsfeeds,
// path_pathlog set; input -> expected, with wireformat off and on, each by IHAVE and TAKETHIS
// (235, 239):
//
//   - "e2e.peer!one.example!" CRLF " e2e.loop!not-for-mail" (a space fold after a "!"), the
//     same with a TAB fold, "e2e.peer!one.example" CRLF " !e2e.loop!not-for-mail" (the fold
//     before the "!", where the syntax has FWS), "e2e.peer!one.example" CRLF
//     " e2e.loop!not-for-mail" (no "!" at the fold: it stands for one, as in Newsgroups:,
//     D-208), and over three lines -> not queued for loop (alias e2e.loop) nor for maxpath
//     (4 elements, maxpath 3), as the unfolded control "e2e.peer!one.example!e2e.loop!
//     not-for-mail". Before, loop got the folded ones, and maxpath those with at most three
//     elements on the first line.
//   - "e2e.peer!h1!" CRLF " h2!not-for-mail" (4 elements) -> loop gets it, maxpath not, as the
//     unfolded control. Before, maxpath got it too (3 elements on the first line).
//   - "e2e.peer!h1" CRLF " !not-for-mail" (3 elements) -> loop and maxpath get it: the fold
//     before a "!" adds no element.
//   - White space next to a "!" on a continuation line (RFC 5536 3.1.5 allows FWS between a
//     path-identity and the "!"): "e2e.peer!" CRLF " e2e.loop<TAB>!not-for-mail" -> not
//     queued for loop, maxpath gets it (3 elements); "e2e.peer!one.example!" CRLF
//     "<TAB>e2e.loop <TAB>! not-for-mail" -> neither. The copy keeps none of that white space
//     ("e2e.peer!e2e.loop!not-for-mail"). Before, loop got both.
//   - The same on the Path: line: "e2e.peer<TAB>!e2e.loop <TAB>!not-for-mail" -> not queued
//     for loop, maxpath gets it, and the stored Path: has no ".MISMATCH!": the first element
//     still matches the peer's alias e2e.peer with the TAB after it. Before (up to 54d92d9c),
//     437 and 439 PathTab. "e2e.peer! e2e.loop!not-for-mail" -> not queued for loop (on
//     1ba00238 loop got it: the copy kept the space, and the element " e2e.loop" was not
//     matched).
//   - The path log has each path unfolded ("Path: e2e.peer!one.example!e2e.loop!not-for-mail"),
//     one line per article in the order offered.
//   - The spool holds the Path: line, with this site's name in front, and its continuation
//     lines as they came (with wireformat off every line ends in LF there), and dnewslink sends
//     the folded article queued for loop with those bytes.
//   - Every queue entry is "<file> <id> <offset>,<size> L1" (no TAB in diablo's copy).
//
// The control "e2e.peer!not-for-mail", offered last, goes to loop and to maxpath.
func TestPathFoldedFeedChecks(t *testing.T) {
	type pathFeedCase struct {
		value    string
		unfolded string // the path in the path log
		loop     bool   // queued for loop
		maxpath  bool   // queued for maxpath
	}
	cases := []pathFeedCase{
		{" e2e.peer!one.example!\r\n e2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!one.example!\r\n\te2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!one.example\r\n !e2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!one.example\r\n e2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!\r\n one.example!\r\n e2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!one.example!e2e.loop!not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer!h1!\r\n h2!not-for-mail", "e2e.peer!h1!h2!not-for-mail", true, false},
		{" e2e.peer!h1!h2!not-for-mail", "e2e.peer!h1!h2!not-for-mail", true, false},
		{" e2e.peer!h1\r\n !not-for-mail", "e2e.peer!h1!not-for-mail", true, true},
		{" e2e.peer!\r\n e2e.loop\t!not-for-mail", "e2e.peer!e2e.loop!not-for-mail", false, true},
		{" e2e.peer!one.example!\r\n\te2e.loop \t! not-for-mail", "e2e.peer!one.example!e2e.loop!not-for-mail", false, false},
		{" e2e.peer\t!e2e.loop \t!not-for-mail", "e2e.peer!e2e.loop!not-for-mail", false, true},
		{" e2e.peer! e2e.loop!not-for-mail", "e2e.peer!e2e.loop!not-for-mail", false, true},
	}
	// sent on to loop's peer, and checked there
	const sentValue = " e2e.peer!h1!\r\n h2!not-for-mail"
	for _, wire := range []bool{false, true} {
		name, eol := "wireformat off", "\n"
		if wire {
			name, eol = "wireformat on", "\r\n"
		}
		t.Run(name, func(t *testing.T) {
			conf := map[string]string{"path_pathlog": "%s/path.log"}
			if wire {
				conf["wireformat"] = "on"
			}
			s := NewSite(t, SiteOptions{Newsfeeds: pathNewsfeeds, Config: conf})
			var values []string
			for _, c := range cases {
				values = append(values, c.value)
			}
			offers := offerPath(t, s, append(values, pathControl))
			for _, o := range offers {
				if want := pathCode(o.cmd); o.code != want {
					t.Errorf("%s with Path:%s: %q, want %d", o.cmd, distFoldedName(o.value), o.line, want)
				}
			}
			q := pathQueues(t, s, offers)
			// the path log: one line for each article, in the order they were offered (the
			// control's included: it is the path of a label's queue entry)
			plog, err := os.ReadFile(filepath.Join(s.Dir, "log", "path.log"))
			if err != nil {
				t.Fatalf("the path log: %v", err)
			}
			var wantLog []string
			for _, o := range offers {
				u := strings.TrimPrefix(pathControl, " ")
				if i := slices.IndexFunc(cases, func(c pathFeedCase) bool { return c.value == o.value }); i >= 0 {
					u = cases[i].unfolded
				}
				wantLog = append(wantLog, "Path: "+u)
			}
			if got := strings.Split(strings.TrimSuffix(string(plog), "\n"), "\n"); !slices.Equal(got, wantLog) {
				t.Errorf("the path log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantLog, "\n"))
			}
			var sent []distOffer
			for _, o := range offers {
				if o.value == pathControl {
					continue
				}
				c := cases[slices.IndexFunc(cases, func(c pathFeedCase) bool { return c.value == o.value })]
				v := distFoldedName(o.value)
				if l := queueHas(q["loop"], o.id); (l != "") != c.loop {
					t.Errorf("%s Path:%s: queued for loop (alias e2e.loop) %v, want %v", o.cmd, v, l != "", c.loop)
				}
				if l := queueHas(q["maxpath"], o.id); (l != "") != c.maxpath {
					t.Errorf("%s Path:%s: queued for maxpath (maxpath 3) %v, want %v", o.cmd, v, l != "", c.maxpath)
				}

				// stored as it came, with this site's name in front: the Path: line and
				// its continuation lines, between the Message-ID: and Date: lines, with
				// every line end LF (wireformat off) or CR LF (on)
				stored := "Message-ID: " + o.id + eol + "Path: " + PathHost + "!" +
					strings.ReplaceAll(strings.TrimPrefix(o.value, " "), "\r\n", eol) + eol + "Date: "
				b, err := os.ReadFile(spoolFileOf(t, s, o.id))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(b, []byte(stored)) {
					i := bytes.Index(b, []byte(o.id))
					t.Errorf("%s Path:%s: the spool does not hold %q; around the id: %q",
						o.cmd, v, stored, b[max(i-20, 0):min(i+160, len(b))])
				}
				if o.value == sentValue {
					sent = append(sent, o)
				}
			}

			// sent on to loop's peer as it is stored, CR LF at every line end
			var mu sync.Mutex
			raws := map[string][]byte{}
			peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
				OnArticleRaw: func(id string, raw []byte) {
					mu.Lock()
					defer mu.Unlock()
					raws[id] = append([]byte(nil), raw...)
				},
			})})
			out := s.dnewslink(t, peer, "loop")
			mu.Lock()
			defer mu.Unlock()
			for _, o := range sent {
				raw, ok := raws[o.id]
				want := "Message-ID: " + o.id + "\r\nPath: " + PathHost + "!" +
					strings.TrimPrefix(o.value, " ") + "\r\nDate: "
				switch {
				case !ok:
					t.Errorf("%s Path:%s: dnewslink did not send it to loop's peer\n%s", o.cmd, distFoldedName(o.value), out)
				case !bytes.Contains(raw, []byte(want)):
					t.Errorf("%s Path:%s: the peer got %q, want it to hold %q", o.cmd, distFoldedName(o.value), raw, want)
				}
			}
		})
	}
}

// TestPathFoldedTabRefused (D-405): one TAB rule for the Path: line and its continuation
// lines. A TAB that the syntax does not allow, and that would go into diablo's copy of the path
// and so into the TAB-separated SOUT line, refuses the article with "437 Rejected ... PathTab"
// and "439 <id> ... PathTab". The white space of the fold, at the end of a line and right
// before or after a "!" (the FWS RFC 5536 3.1.5 allows between a path-identity and the "!";
// RFC 5322 3.2.2 has TAB in FWS) is left out of the copy and allowed. Input -> expected, each
// by IHAVE and TAKETHIS:
//
//   - A TAB inside a name, on a continuation line ("e2e.peer!" CRLF
//     " one<TAB>.example!not-for-mail") and on the Path: line ("e2e.peer!one<TAB>.example!
//     not-for-mail"); a TAB next to a bare CR inside a continuation line ("e2e.peer!one.example!"
//     CRLF " e2e<TAB><CR>loop!not-for-mail"), which the copy drops; a bare CR in the run before
//     a "!" (not FWS), on a continuation line ("e2e.peer!" CRLF
//     " one.example<TAB><CR>!not-for-mail") and on the Path: line -> 437, 439 PathTab, not
//     queued. Before, the continuation lines were not looked at (235, 239); the Path: line
//     cases were refused before too.
//   - "e2e.peer!" CRLF "<TAB><TAB>one.example!not-for-mail<TAB>" (the fold's TABs and a
//     trailing TAB), and "e2e.peer!" CRLF " one.example" + w + "!" + w' + "not-for-mail" with a
//     TAB or a space before the "!", after it, or " <TAB>" before and "<TAB> " after it ->
//     235, 239, queued for loop and for maxpath (pass on 1ba00238 too).
//   - The same on the Path: line: "e2e.peer!one.example" + w + "!" + w' + "not-for-mail", and
//     "e2e.peer!one.example!not-for-mail<TAB> <TAB>" (trailing white space) -> 235, 239,
//     queued. Before (up to 54d92d9c), the Path: line refused every TAB not right before its
//     line end: the TAB cases got 437, 439 PathTab; the space cases passed.
func TestPathFoldedTabRefused(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: pathNewsfeeds})
	refused := []string{
		" e2e.peer!\r\n one\t.example!not-for-mail",
		" e2e.peer!one\t.example!not-for-mail",
		" e2e.peer!one.example!\r\n e2e\t\rloop!not-for-mail",
		" e2e.peer!\r\n one.example\t\r!not-for-mail",
		" e2e.peer!one.example\t\r!not-for-mail",
	}
	accepted := []string{
		" e2e.peer!\r\n\t\tone.example!not-for-mail\t",
		" e2e.peer!\r\n one.example\t!not-for-mail",
		" e2e.peer!\r\n one.example!\tnot-for-mail",
		" e2e.peer!\r\n one.example !not-for-mail",
		" e2e.peer!\r\n one.example! not-for-mail",
		" e2e.peer!\r\n one.example \t!\t not-for-mail",
		" e2e.peer!one.example\t!not-for-mail",
		" e2e.peer!one.example!\tnot-for-mail",
		" e2e.peer!one.example !not-for-mail",
		" e2e.peer!one.example! not-for-mail",
		" e2e.peer!one.example \t!\t not-for-mail",
		" e2e.peer!one.example!not-for-mail\t \t",
	}
	offers := offerPath(t, s, append(append(slices.Clone(refused), accepted...), pathControl))
	q := pathQueues(t, s, offers)
	for _, o := range offers {
		v := distFoldedName(o.value)
		if !slices.Contains(refused, o.value) {
			if want := pathCode(o.cmd); o.code != want {
				t.Errorf("%s with Path:%s: %q, want %d", o.cmd, v, o.line, want)
			}
			if queueHas(q["loop"], o.id) == "" {
				t.Errorf("%s with Path:%s: not queued for loop", o.cmd, v)
			}
			if queueHas(q["maxpath"], o.id) == "" {
				t.Errorf("%s with Path:%s: not queued for maxpath (3 elements, maxpath 3)", o.cmd, v)
			}
			continue
		}
		prefix := "437 Rejected "
		if o.cmd == "TAKETHIS" {
			prefix = "439 " + o.id + " "
		}
		if !strings.HasPrefix(o.line, prefix) || !strings.HasSuffix(o.line, " PathTab") {
			t.Errorf("%s with Path:%s: %q, want %q...\" PathTab\"", o.cmd, v, o.line, prefix)
		}
		if queueHas(q["loop"], o.id) != "" || queueHas(q["maxpath"], o.id) != "" {
			t.Errorf("%s with Path:%s: queued", o.cmd, v)
		}
	}
}

// TestPathFoldedLongLine (D-405): a line longer than the feeder's input buffer (one page with
// the default feederbuffersize) comes to LoadArticle() in pieces. Each piece of the Path: line
// and of its continuation lines is added to diablo's copy of the path where the one before it
// ended. feedermaxheadersize 1m makes room for lines of two pages; pathNewsfeeds; input (n =
// twice the page size) -> expected, by IHAVE and TAKETHIS:
//
//   - "e2e.peer!one.example!" CRLF " " + n spaces + "e2e.loop!not-for-mail" and the same with
//     the fold made of n TABs (the fold's white space over the piece end) -> 235, 239, not
//     queued for loop. Before, loop got them.
//   - "e2e.peer!" + about a page of "h.example!" elements + "e2e.loop!not-for-mail" on one
//     line (e2e.loop in the second piece) -> 235, 239, not queued for loop. Before, only the
//     first piece was read and loop got it. Skipped where a page is more than 8 KiB: the path
//     would not fit the 16383 bytes diablo keeps of it.
//   - "e2e.peer!" CRLF " " + n spaces + "one<TAB>.example!not-for-mail" (a TAB inside a name
//     in a later piece) -> 437, 439 PathTab. Before, 235 and 239.
//   - "e2e.peer!" CRLF " e2e.loop" + n TABs + "!not-for-mail" (FWS before the "!", over the
//     piece end) -> 235, 239, not queued for loop. Before, loop got it. The same on the Path:
//     line ("e2e.peer!e2e.loop" + n TABs + "!not-for-mail") -> the same; up to 54d92d9c 437,
//     439 PathTab.
//   - The control, which passes before too: "e2e.peer!" CRLF " one.example!not-for-mail" + n
//     TABs (trailing, over the piece end) -> 235, 239, queued for loop.
func TestPathFoldedLongLine(t *testing.T) {
	page := os.Getpagesize()
	n := 2 * page
	spaces, tabs := strings.Repeat(" ", n), strings.Repeat("\t", n)
	s := NewSite(t, SiteOptions{Newsfeeds: pathNewsfeeds, Config: map[string]string{"feedermaxheadersize": "1m"}})
	type pathCase struct {
		value string
		want  int  // 235, or 437 for PathTab
		loop  bool // queued for loop
	}
	cases := []pathCase{
		{" e2e.peer!one.example!\r\n " + spaces + "e2e.loop!not-for-mail", 235, false},
		{" e2e.peer!one.example!\r\n" + tabs + "e2e.loop!not-for-mail", 235, false},
		{" e2e.peer!\r\n " + spaces + "one\t.example!not-for-mail", 437, false},
		{" e2e.peer!\r\n e2e.loop" + tabs + "!not-for-mail", 235, false},
		{" e2e.peer!e2e.loop" + tabs + "!not-for-mail", 235, false},
		{" e2e.peer!\r\n one.example!not-for-mail" + tabs, 235, true}, // the control
	}
	if page <= 8192 {
		long := " e2e.peer!" + strings.Repeat("h.example!", page/10+10) + "e2e.loop!not-for-mail"
		cases = append(cases, pathCase{long, 235, false})
	} else {
		t.Logf("page size %d: the Path: line of one piece and more is not offered", page)
	}
	var values []string
	for _, c := range cases {
		values = append(values, c.value)
	}
	offers := offerPath(t, s, append(values, pathControl))
	q := pathQueues(t, s, offers)
	for _, o := range offers {
		if o.value == pathControl {
			continue
		}
		c := cases[slices.IndexFunc(cases, func(c pathCase) bool { return c.value == o.value })]
		v := distFoldedName(o.value)
		inLoop := queueHas(q["loop"], o.id) != ""
		if c.want == 437 {
			prefix := "437 Rejected "
			if o.cmd == "TAKETHIS" {
				prefix = "439 " + o.id + " "
			}
			if !strings.HasPrefix(o.line, prefix) || !strings.HasSuffix(o.line, " PathTab") {
				t.Errorf("%s with Path:%s: %q, want %q...\" PathTab\"", o.cmd, v, o.line, prefix)
			}
			if inLoop {
				t.Errorf("%s with Path:%s: queued for loop, want not", o.cmd, v)
			}
			continue
		}
		if want := pathCode(o.cmd); o.code != want {
			t.Errorf("%s with Path:%s: %q, want %d", o.cmd, v, o.line, want)
		}
		if inLoop != c.loop {
			t.Errorf("%s with Path:%s: queued for loop (alias e2e.loop) %v, want %v", o.cmd, v, inLoop, c.loop)
		}
	}
}

// TestPathFirstElementAlias (D-405): the first Path: element is checked against the
// sending peer's aliases (PathElmMatches()); when it matches none, the feeder puts
// "<peer>.MISMATCH!" in front of it in the stored Path:. White space between that element
// and its "!" is FWS (RFC 5536 3.1.5) and not part of the element; white space inside it is.
// pathNewsfeeds (the peer has alias e2e.peer); input -> expected, by IHAVE and TAKETHIS, all
// accepted (235, 239):
//
//   - "e2e.peer !one.example!not-for-mail", "e2e.peer<TAB>!...", and folded before the "!"
//     ("e2e.peer" CRLF " !one.example!not-for-mail", "e2e.peer " CRLF " !...") -> the stored
//     Path: is "e2e.test!" + the value as it came, no ".MISMATCH!".
//   - "e2e.peer extra!one.example!not-for-mail", and the same folded ("e2e.peer extra" CRLF
//     " !...") -> compared as "e2e.peer extra", which is no alias: the stored Path: is
//     "e2e.test!<peer>.MISMATCH!" + the value. On 6a3f635b the element ended at the first
//     white space ("e2e.peer"), matched, and got no ".MISMATCH!".
func TestPathFirstElementAlias(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: pathNewsfeeds})
	type aliasCase struct {
		value    string
		mismatch bool // ".MISMATCH!" expected in the stored Path:
	}
	cases := []aliasCase{
		{" e2e.peer !one.example!not-for-mail", false},
		{" e2e.peer\t!one.example!not-for-mail", false},
		{" e2e.peer\r\n !one.example!not-for-mail", false},
		{" e2e.peer \r\n !one.example!not-for-mail", false},
		{" e2e.peer extra!one.example!not-for-mail", true},
		{" e2e.peer extra\r\n !one.example!not-for-mail", true},
		{pathControl, false},
	}
	var values []string
	for _, c := range cases {
		values = append(values, c.value)
	}
	offers := offerPath(t, s, values)
	pathQueues(t, s, offers)
	for _, o := range offers {
		v := distFoldedName(o.value)
		if want := pathCode(o.cmd); o.code != want {
			t.Errorf("%s with Path:%s: %q, want %d", o.cmd, v, o.line, want)
			continue
		}
		mismatch := cases[slices.IndexFunc(cases, func(c aliasCase) bool { return c.value == o.value })].mismatch
		b, err := os.ReadFile(spoolFileOf(t, s, o.id))
		if err != nil {
			t.Fatal(err)
		}
		// the stored Path: line follows the Message-ID: line (pathArticle()); wireformat is
		// off, so the lines end in LF
		_, rest, ok := bytes.Cut(b, []byte("Message-ID: "+o.id+"\n"))
		line, _, _ := bytes.Cut(rest, []byte("\n"))
		first, _, _ := strings.Cut(strings.TrimPrefix(o.value, " "), "\r\n")
		got := string(line)
		switch {
		case !ok:
			t.Errorf("%s Path:%s: no \"Message-ID: %s\" line in the spool", o.cmd, v, o.id)
		case mismatch && !(strings.HasPrefix(got, "Path: "+PathHost+"!") && strings.HasSuffix(got, ".MISMATCH!"+first)):
			t.Errorf("%s Path:%s: stored %q, want \"Path: %s!<peer>.MISMATCH!%s\" (the first element is no alias)", o.cmd, v, got, PathHost, first)
		case !mismatch && got != "Path: "+PathHost+"!"+first:
			t.Errorf("%s Path:%s: stored %q, want %q (the first element is the alias e2e.peer)", o.cmd, v, got, "Path: "+PathHost+"!"+first)
		}
	}
}
