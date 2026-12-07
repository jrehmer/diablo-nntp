package e2e

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-392: RFC 5536 3.2.4 allows FWS around the commas of the Distribution: list,
//
//	dist-list = *WSP dist-name *( [FWS] "," [FWS] dist-name ) *WSP
//
// and FWS includes a fold (CRLF followed by white space), so the list may go on over
// continuation lines. diablo's own copy of the list (dist in LoadArticle()), which feed matching
// (adddist, deldist) and the SOUT line use, was made from the Distribution: line only: the names
// on a continuation line were written thru with the article but never seen. These tests offer
// folded Distribution: headers (a value here holds "\r\n" where it folds) by IHAVE and
// TAKETHIS (offerDist()).

// distFoldedName shortens a Distribution: value for the messages: CR LF, CR and TAB are shown
// as <CRLF>, <CR> and <TAB>, and a run of more than 20 spaces or TABs by its length.
func distFoldedName(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); {
		if c := v[i]; c == ' ' || c == '\t' {
			j := i
			for j < len(v) && v[j] == c {
				j++
			}
			if j-i > 20 {
				what := "spaces"
				if c == '\t' {
					what = "TABs"
				}
				fmt.Fprintf(&b, "<%d %s>", j-i, what)
				i = j
				continue
			}
		}
		switch {
		case strings.HasPrefix(v[i:], "\r\n"):
			b.WriteString("<CRLF>")
			i += 2
		case v[i] == '\r':
			b.WriteString("<CR>")
			i++
		case v[i] == '\t':
			b.WriteString("<TAB>")
			i++
		default:
			b.WriteByte(v[i])
			i++
		}
	}
	return b.String()
}

// distFoldedQueues waits until dqueue/dother holds the last of offers, the control article
// ("Distribution: other", offered last by IHAVE and by TAKETHIS), then returns the queues of
// dother and the given labels: the connection's process reports the articles to the master in
// order, so every article before the control is decided by then. Every line of every queue must
// be "<file> <id> <offset>,<size> L1": a TAB in diablo's copy of the list shifts the fields of
// the SOUT line.
func distFoldedQueues(t *testing.T, s *Site, offers []distOffer, labels ...string) map[string][]string {
	t.Helper()
	last := offers[len(offers)-1]
	if last.value != " other" {
		t.Fatalf("the last article offered is Distribution:%s, not the control", distFoldedName(last.value))
	}
	q := map[string][]string{}
	testkit.WaitFor(t, 10*time.Second, "the control article in dqueue/dother", func() bool {
		q["dother"] = s.queue(t, "dother")
		return queueHas(q["dother"], last.id) != ""
	})
	for _, l := range labels {
		q[l] = s.queue(t, l)
	}
	for l, lines := range q {
		for _, line := range lines {
			if !distQueueLine.MatchString(line) {
				t.Errorf("dqueue/%s line %q, want \"<file> <id> <offset>,<size> L1\"", l, line)
			}
		}
	}
	return q
}

// TestDistributionFoldedAccepted (D-392): a folded Distribution: header is accepted, and the
// names on its continuation lines take part in feed matching. distNewsfeeds; input -> expected,
// with wireformat off and on, each by IHAVE and TAKETHIS:
//
//   - "Distribution: world," CRLF " local", the same folded with a TAB ("world," CRLF TAB
//     "local"), over three lines ("a," CRLF " b," CRLF " local"), with the comma after the fold
//     ("world" CRLF " ,local") and with no comma at the fold ("world" CRLF " local"; the fold
//     stands for one, as for Newsgroups:, D-208) -> 235 and 239.
//   - dlocal ("adddist local") gets each of them, dnolocal ("deldist local") and dother
//     ("adddist other") none. Before, "local" was not seen: dnolocal got them all, dlocal none.
//   - The spool holds the Distribution: line and its continuation lines as they came, between
//     the Message-ID: and Date: lines (RFC 5537 3.6; with wireformat off every line ends in LF
//     there), and dnewslink sends them to dlocal's peer with the bytes they came with.
//   - Every queue entry is "<file> <id> <offset>,<size> L1" (no TAB in diablo's copy).
//
// A last article with "Distribution: other" goes to dother and dnolocal, not to dlocal.
func TestDistributionFoldedAccepted(t *testing.T) {
	for _, wire := range []bool{false, true} {
		name, eol := "wireformat off", "\n"
		if wire {
			name, eol = "wireformat on", "\r\n"
		}
		t.Run(name, func(t *testing.T) {
			conf := map[string]string{}
			if wire {
				conf["wireformat"] = "on"
			}
			s := NewSite(t, SiteOptions{Newsfeeds: distNewsfeeds, Config: conf})
			var offers, control []distOffer
			for _, o := range offerDist(t, s, []string{
				" world,\r\n local",
				" world,\r\n\tlocal",
				" a,\r\n b,\r\n local",
				" world\r\n ,local",
				" world\r\n local",
				" other", // the control, last
			}) {
				want := 235
				if o.cmd == "TAKETHIS" {
					want = 239
				}
				if o.code != want {
					t.Errorf("%s with Distribution:%s: %q, want %d", o.cmd, distFoldedName(o.value), o.line, want)
				}
				if o.value == " other" {
					control = append(control, o)
				} else {
					offers = append(offers, o)
				}
			}

			q := distFoldedQueues(t, s, control, "dlocal", "dnolocal")
			for _, c := range control {
				if queueHas(q["dlocal"], c.id) != "" || queueHas(q["dnolocal"], c.id) == "" {
					t.Errorf("Distribution: other: dlocal %q, dnolocal %q; want it in dnolocal only", q["dlocal"], q["dnolocal"])
				}
			}
			for _, o := range offers {
				v := distFoldedName(o.value)
				if l := queueHas(q["dlocal"], o.id); l == "" {
					t.Errorf("%s Distribution:%s: not queued for dlocal (adddist local)", o.cmd, v)
				} else if m := distQueueLine.FindStringSubmatch(l); m == nil || m[1] != o.id {
					t.Errorf("%s Distribution:%s: dqueue/dlocal line %q, want \"<file> %s <offset>,<size> L1\"", o.cmd, v, l, o.id)
				}
				if l := queueHas(q["dnolocal"], o.id); l != "" {
					t.Errorf("%s Distribution:%s: queued for dnolocal (deldist local): %q", o.cmd, v, l)
				}
				if l := queueHas(q["dother"], o.id); l != "" {
					t.Errorf("%s Distribution:%s: queued for dother (adddist other): %q", o.cmd, v, l)
				}

				// stored as it came: the Distribution: line and its continuation lines,
				// between the Message-ID: and Date: lines, with every line end LF
				// (wireformat off) or CR LF (on)
				stored := "Message-ID: " + o.id + eol + "Distribution:" +
					strings.ReplaceAll(o.value, "\r\n", eol) + eol + "Date: "
				b, err := os.ReadFile(spoolFileOf(t, s, o.id))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(b, []byte(stored)) {
					i := bytes.Index(b, []byte(o.id))
					t.Errorf("%s Distribution:%s: the spool does not hold %q; around the id: %q",
						o.cmd, v, stored, b[max(i-20, 0):min(i+160, len(b))])
				}
			}

			// sent to the peer as it came
			var mu sync.Mutex
			raws := map[string][]byte{}
			peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
				OnArticleRaw: func(id string, raw []byte) {
					mu.Lock()
					defer mu.Unlock()
					raws[id] = append([]byte(nil), raw...)
				},
			})})
			out := s.dnewslink(t, peer, "dlocal")
			mu.Lock()
			defer mu.Unlock()
			for _, o := range offers {
				raw, ok := raws[o.id]
				sent := "Message-ID: " + o.id + "\r\nDistribution:" + o.value + "\r\nDate: "
				switch {
				case !ok:
					t.Errorf("%s Distribution:%s: dnewslink did not send it to dlocal's peer\n%s", o.cmd, distFoldedName(o.value), out)
				case !bytes.Contains(raw, []byte(sent)):
					t.Errorf("%s Distribution:%s: the peer got %q, want it to hold %q", o.cmd, distFoldedName(o.value), raw, sent)
				}
			}
		})
	}
}

// TestDistributionFoldedTabRefused (D-392): the TAB rule of the Distribution: line holds for
// its continuation lines too. A continuation line begins with the white space of its fold,
// which is allowed (TestDistributionFoldedAccepted folds with a TAB); a TAB the syntax does not
// allow after that is refused with "437 Rejected ... DistributionTab" and "439 <id> ...
// DistributionTab", as on the first line (TestDistributionTabRefused). Input, each by IHAVE and
// TAKETHIS:
//
//   - "Distribution: world," CRLF " wor<TAB>ld" (inside a name on the continuation line).
//   - "world," CRLF " local<TAB>other" (between two names with no comma).
//   - "a," CRLF " b," CRLF " wor<TAB>ld" (on the third line).
//   - "world," CRLF " local<TAB><CR>e2e.fake" and "world," CRLF "<TAB><CR>local" (next to a
//     bare CR inside the line; the second is the fold's own TAB).
//
// None of them is queued: a plain article afterwards is the only entry for the outgoing feed.
// Before, the continuation lines were not looked at: each was accepted (235, 239) and queued.
func TestDistributionFoldedTabRefused(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds})
	offers := offerDist(t, s, []string{
		" world,\r\n wor\tld",
		" world,\r\n local\tother",
		" a,\r\n b,\r\n wor\tld",
		" world,\r\n local\t\re2e.fake",
		" world,\r\n\t\rlocal",
	})
	for _, o := range offers {
		prefix := "437 Rejected "
		if o.cmd == "TAKETHIS" {
			prefix = "439 " + o.id + " "
		}
		if !strings.HasPrefix(o.line, prefix) || !strings.HasSuffix(o.line, " DistributionTab") {
			t.Errorf("%s with Distribution:%s: %q, want %q...\" DistributionTab\"", o.cmd, distFoldedName(o.value), o.line, prefix)
		}
	}

	plain := s.Inject(t, "e2e.test", 1)
	q := s.waitQueue(t, OutLabel, 1)
	if queueHas(q, plain[0]) == "" {
		t.Errorf("dqueue/%s: %q, want only the plain article %s", OutLabel, q, plain[0])
	}
}

// TestDistributionFoldedWholeNames (D-392): diablo keeps at most 79 bytes of the
// Distribution: list. With the names of the continuation lines added, the list is still cut
// before the first name that does not fit whole, with the comma before it, and nothing after
// the cut is added, from any line; a fold adds a comma only when the name after it fits too.
// distNewsfeeds plus dloc ("adddist loc"); each list begins "world," CRLF " other," (so dother,
// "adddist other", gets the article only if the continuation lines are read; it did not before)
// and input -> expected, by IHAVE and TAKETHIS (235, 239):
//
//   - 73 bytes, then CRLF " local": "...,local" is 79 bytes and fits. dlocal ("adddist local")
//     gets it, dnolocal ("deldist local") not.
//   - 74 bytes, then CRLF " local": the comma fits, "local" not. dnolocal gets it, dlocal not.
//   - 79 bytes, then CRLF " local": not even the comma fits. dnolocal gets it, dlocal not.
//   - 72 bytes, then CRLF " a,localx" CRLF TAB "loc": the limit falls right after "local" of
//     "localx", which is left out with its comma (not matched as "local": dlocal does not get
//     it, dnolocal does), and "loc" on the line after the cut, which would fit in the room the
//     cut left, is not added (dloc does not get it).
func TestDistributionFoldedWholeNames(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: distNewsfeeds + `label dloc
    hostname 127.0.0.1
    alias e2e.dloc
    addgroup *
    adddist loc
end
`})
	const head = " world,\r\n other," // 12 bytes of the list: "world,other,"
	fill := strings.Repeat("abcdefghi,", 6)
	cases := []struct {
		name, value string
		before      int  // bytes of the list before the last fold (checked below), or 0
		local       bool // matched by "local": in dlocal, else in dnolocal
	}{
		{"73 bytes, then local", head + fill + "a\r\n local", 73, true},
		{"74 bytes, then local", head + fill + "ab\r\n local", 74, false},
		{"79 bytes, then local", head + fill + "abcdefg\r\n local", 79, false},
		{"cut after local of localx, then loc", head + "\r\n " + fill + "\r\n a,localx\r\n\tloc", 0, false},
	}
	for _, c := range cases {
		i := strings.LastIndex(c.value, "\r\n")
		if list := strings.NewReplacer("\r\n", "", " ", "").Replace(c.value[:i]); c.before > 0 && len(list) != c.before {
			t.Fatalf("%s: the list before the last fold is %q, %d bytes", c.name, list, len(list))
		}
	}
	var values []string
	for _, c := range cases {
		values = append(values, c.value)
	}
	offers := offerDist(t, s, append(values, " other"))
	for _, o := range offers {
		want := 235
		if o.cmd == "TAKETHIS" {
			want = 239
		}
		if o.code != want {
			t.Errorf("%s with Distribution:%s: %q, want %d", o.cmd, distFoldedName(o.value), o.line, want)
		}
	}
	q := distFoldedQueues(t, s, offers, "dlocal", "dnolocal", "dloc")
	for _, o := range offers {
		if o.value == " other" {
			continue
		}
		var name string
		var local bool
		for _, c := range cases {
			if c.value == o.value {
				name, local = c.name, c.local
			}
		}
		inLocal, inNolocal := queueHas(q["dlocal"], o.id) != "", queueHas(q["dnolocal"], o.id) != ""
		inOther, inLoc := queueHas(q["dother"], o.id) != "", queueHas(q["dloc"], o.id) != ""
		if !inOther {
			t.Errorf("%s %s: not queued for dother (adddist other; \"other\" is on the first continuation line)", o.cmd, name)
		}
		if inLocal != local || inNolocal == local {
			t.Errorf("%s %s: dlocal (adddist local) %v, dnolocal (deldist local) %v; want dlocal %v",
				o.cmd, name, inLocal, inNolocal, local)
		}
		if inLoc {
			t.Errorf("%s %s: queued for dloc (adddist loc)", o.cmd, name)
		}
	}
}

// TestDistributionFoldedLongLine (D-392): a line longer than the feeder's input buffer (one page
// with the default feederbuffersize) comes to LoadArticle() in pieces. Each piece of a
// continuation line of Distribution:, and of the Distribution: line itself, is added to the list
// and has its TABs checked where the one before it ended, as if the line had come whole. Before,
// only the first piece of the Distribution: line was read: a TAB run at its end was taken as
// trailing white space, and nothing after it was seen. feedermaxheadersize 1m makes room for
// lines of two pages; distNewsfeeds; input (n = twice the page size) -> expected, by IHAVE and
// TAKETHIS:
//
//   - "world," CRLF " " + n spaces + "local"; "world," CRLF + n TABs + "local" (the fold's TABs,
//     at the start of the line, over the piece end); "world," + n spaces + "local" on one line
//     -> 235, 239; dlocal ("adddist local") gets them, dnolocal ("deldist local") not. Before,
//     "local" was not seen: dnolocal got them, dlocal not.
//   - "world," CRLF " " + n spaces + "wor<TAB>ld"; "world," + n spaces + "wor<TAB>ld" (a TAB
//     inside a name in a later piece); "world," CRLF " local" + n TABs + "other"; "world" + n
//     TABs + "local" (TABs between two names, over the piece end) -> 437 and 439
//     DistributionTab, not queued. Before, 235 and 239.
//   - The control, which passes before too: "world" + n TABs (trailing, over the piece end)
//     -> 235, 239.
func TestDistributionFoldedLongLine(t *testing.T) {
	n := 2 * os.Getpagesize()
	spaces, tabs := strings.Repeat(" ", n), strings.Repeat("\t", n)
	s := NewSite(t, SiteOptions{Newsfeeds: distNewsfeeds, Config: map[string]string{"feedermaxheadersize": "1m"}})
	cases := []struct {
		value string
		want  int  // 235, or 437 for DistributionTab
		local bool // queued for dlocal, not dnolocal
	}{
		{" world,\r\n " + spaces + "local", 235, true},
		{" world,\r\n" + tabs + "local", 235, true},
		{" world," + spaces + "local", 235, true},
		{" world,\r\n " + spaces + "wor\tld", 437, false},
		{" world," + spaces + "wor\tld", 437, false},
		{" world,\r\n local" + tabs + "other", 437, false},
		{" world" + tabs + "local", 437, false},
		{" world" + tabs, 235, false}, // the control
	}
	var values []string
	for _, c := range cases {
		values = append(values, c.value)
	}
	offers := offerDist(t, s, append(values, " other"))
	q := distFoldedQueues(t, s, offers, "dlocal", "dnolocal")
	for _, o := range offers {
		if o.value == " other" {
			continue
		}
		var want int
		var local bool
		for _, c := range cases {
			if c.value == o.value {
				want, local = c.want, c.local
			}
		}
		v := distFoldedName(o.value)
		inLocal, inNolocal := queueHas(q["dlocal"], o.id) != "", queueHas(q["dnolocal"], o.id) != ""
		if want == 437 {
			prefix := "437 Rejected "
			if o.cmd == "TAKETHIS" {
				prefix = "439 " + o.id + " "
			}
			if !strings.HasPrefix(o.line, prefix) || !strings.HasSuffix(o.line, " DistributionTab") {
				t.Errorf("%s with Distribution:%s: %q, want %q...\" DistributionTab\"", o.cmd, v, o.line, prefix)
			}
			if inLocal || inNolocal {
				t.Errorf("%s with Distribution:%s: queued (dlocal %v, dnolocal %v), want not", o.cmd, v, inLocal, inNolocal)
			}
			continue
		}
		code := 235
		if o.cmd == "TAKETHIS" {
			code = 239
		}
		if o.code != code {
			t.Errorf("%s with Distribution:%s: %q, want %d", o.cmd, v, o.line, code)
		}
		if inLocal != local || inNolocal == local {
			t.Errorf("%s Distribution:%s: dlocal (adddist local) %v, dnolocal (deldist local) %v; want dlocal %v",
				o.cmd, v, inLocal, inNolocal, local)
		}
	}
}
