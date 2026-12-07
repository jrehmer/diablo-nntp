package e2e

import (
	"bytes"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// distNewsfeeds: the peer and three outgoing feeds that choose articles by their
// Distribution: list (adddist, deldist): dlocal takes "local", dother only "other", and
// dnolocal everything but "local".
const distNewsfeeds = GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label dlocal
    hostname 127.0.0.1
    alias e2e.dlocal
    addgroup *
    adddist local
end
label dother
    hostname 127.0.0.1
    alias e2e.dother
    addgroup *
    adddist other
end
label dnolocal
    hostname 127.0.0.1
    alias e2e.dnolocal
    addgroup *
    deldist local
end
`

// distArticle returns a new article for e2e.test with the header line "Distribution:" + value
// right after its Message-ID: line, so that the two lines together are found in the spool and
// at the outgoing peer.
func distArticle(id, value string) []string {
	art := newArticle(id, "e2e.test", "distribution", "body")
	i := slices.IndexFunc(art, func(l string) bool { return strings.HasPrefix(l, "Message-ID: ") })
	return slices.Insert(art, i+1, "Distribution:"+value)
}

// distOffer is one article offered with IHAVE or TAKETHIS and the reply it got.
type distOffer struct {
	value string // what follows "Distribution:"
	id    string
	cmd   string // IHAVE or TAKETHIS
	code  int
	line  string
}

// offerDist offers an article with each Distribution: value on one peer connection: first all
// with IHAVE, then all with TAKETHIS after MODE STREAM.
func offerDist(t *testing.T, s *Site, values []string) []distOffer {
	t.Helper()
	p := s.Peer(t)
	var out []distOffer
	for _, v := range values {
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(distArticle(id, v)))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatalf("IHAVE with Distribution:%q: %v (%q)", v, err, line)
		}
		out = append(out, distOffer{v, id, "IHAVE", code, line})
	}
	p.ExpectCmd(203, "MODE STREAM")
	for _, v := range values {
		id := msgID(t)
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(distArticle(id, v)))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatalf("TAKETHIS with Distribution:%q: %v (%q)", v, err, line)
		}
		out = append(out, distOffer{v, id, "TAKETHIS", code, line})
	}
	p.ExpectCmd(205, "QUIT")
	return out
}

// queueHas returns the line of dqueue lines q for id, or "".
func queueHas(q []string, id string) string {
	for _, l := range q {
		if f := strings.Fields(l); len(f) > 1 && f[1] == id {
			return l
		}
	}
	return ""
}

// distQueueLine is a queue entry of an article stored uncompressed with one body line, not
// header-only: spool file, Message-ID, offset,size and L1 (writeFeedOut()).
var distQueueLine = regexp.MustCompile(`^[^ \t]+ (<[^ \t]+>) [0-9]+,[0-9]+ L1$`)

// TestDistributionWhiteSpaceAccepted: RFC 5536 3.2.4 allows white space, TAB included, at
// either end of the Distribution: list and around its commas, and says it MUST be accepted:
//
//	dist-list = *WSP dist-name *( [FWS] "," [FWS] dist-name ) *WSP
//
// Input -> expected, with wireformat off and on, each value offered with IHAVE and TAKETHIS:
//
//   - "Distribution: world,<TAB>local", "Distribution: world ,<TAB> local" and
//     "Distribution: <TAB>world,local<TAB> " -> 235 and 239. Before, 437 and 439
//     DistributionTab.
//   - "Distribution: world , local" (spaces only), "Distribution: world,local" and
//     "Distribution: world,local<TAB><CR> " (trailing white space with a bare CR in it, which
//     the copy of the list drops and trims) -> 235 and 239, as before.
//   - The article is stored with its Distribution: line as it came (RFC 5537 3.6), TAB
//     included, and dnewslink sends it to the peer with the same bytes.
//   - Feed matching sees both names: dlocal ("adddist local") gets every one of these
//     articles, dother ("adddist other") and dnolocal ("deldist local") none. Before, "local"
//     after "world ," was not seen: dlocal did not get "world , local", dnolocal did.
//   - Every queue entry is "<file> <id> <offset>,<size> L1": the TAB is not in diablo's own
//     copy of the list, which goes into the TAB-separated SOUT line from which the master
//     writes the entries. A TAB there shifts the fields: "<file> <id> <offset>,<size>
//     C000001" (the article type as the compressed size, no L1).
//
// A last article with "Distribution: other" goes to dother and dnolocal, not to dlocal.
func TestDistributionWhiteSpaceAccepted(t *testing.T) {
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
				" world,\tlocal",
				" world ,\t local",
				" \tworld,local\t ",
				" world , local",
				" world,local",
				" world,local\t\r ", // TAB, bare CR, space at the end: trimmed, as before
				" other",            // the control, last
			}) {
				want := 235
				if o.cmd == "TAKETHIS" {
					want = 239
				}
				if o.code != want {
					t.Errorf("%s with Distribution:%q: %q, want %d", o.cmd, o.value, o.line, want)
				}
				if o.value == " other" {
					control = append(control, o)
				} else {
					offers = append(offers, o)
				}
			}

			// The connection's process reports the articles to the master in order, and the
			// TAKETHIS of the control comes last: once both control articles are queued for
			// dother, every article before them is decided.
			other := s.waitQueue(t, "dother", 2)
			local := s.queue(t, "dlocal")
			nolocal := s.queue(t, "dnolocal")
			for _, c := range control {
				if queueHas(local, c.id) != "" || queueHas(nolocal, c.id) == "" {
					t.Errorf("Distribution: other: dlocal %q, dnolocal %q; want it in dnolocal only", local, nolocal)
				}
			}
			// Every entry has its fields in place: a TAB in the SOUT line would shift them
			// (the article type in the C<size> slot, no L1).
			for label, q := range map[string][]string{"dlocal": local, "dother": other, "dnolocal": nolocal} {
				for _, l := range q {
					if !distQueueLine.MatchString(l) {
						t.Errorf("dqueue/%s line %q, want \"<file> <id> <offset>,<size> L1\"", label, l)
					}
				}
			}

			for _, o := range offers {
				// stored as it came
				if o.code == 235 || o.code == 239 {
					b, err := os.ReadFile(spoolFileOf(t, s, o.id))
					if err != nil {
						t.Fatal(err)
					}
					stored := "Message-ID: " + o.id + eol + "Distribution:" + o.value + eol
					if !bytes.Contains(b, []byte(stored)) {
						i := bytes.Index(b, []byte(o.id))
						t.Errorf("%s Distribution:%q: the spool does not hold %q; around the id: %q",
							o.cmd, o.value, stored, b[max(i-20, 0):min(i+120, len(b))])
					}
				}
				// matched by both names, queued with the right fields
				l := queueHas(local, o.id)
				if l == "" {
					t.Errorf("%s Distribution:%q: not queued for dlocal (adddist local): %q", o.cmd, o.value, local)
				} else if m := distQueueLine.FindStringSubmatch(l); m == nil || m[1] != o.id {
					t.Errorf("%s Distribution:%q: dqueue/dlocal line %q, want \"<file> %s <offset>,<size> L1\"",
						o.cmd, o.value, l, o.id)
				}
				if l := queueHas(other, o.id); l != "" {
					t.Errorf("%s Distribution:%q: queued for dother (adddist other): %q", o.cmd, o.value, l)
				}
				if l := queueHas(nolocal, o.id); l != "" {
					t.Errorf("%s Distribution:%q: queued for dnolocal (deldist local): %q", o.cmd, o.value, l)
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
				sent := "Message-ID: " + o.id + "\r\nDistribution:" + o.value + "\r\n"
				switch {
				case !ok:
					t.Errorf("%s Distribution:%q: dnewslink did not send it to dlocal's peer\n%s", o.cmd, o.value, out)
				case !bytes.Contains(raw, []byte(sent)):
					t.Errorf("%s Distribution:%q: the peer got %q, want it to hold %q", o.cmd, o.value, raw, sent)
				}
			}
		})
	}
}

// TestDistributionTabRefused: a TAB that RFC 5536 3.2.4 does not allow in Distribution: still
// refuses the article with the reason it had before, DistributionTab: diablo cannot keep it
// out of its own copy of the list by taking white space around a comma out.
//
// Input -> expected, each offered with IHAVE and TAKETHIS:
//
//   - "Distribution: wor<TAB>ld" (inside a name) -> "437 Rejected ... DistributionTab" and
//     "439 <id> ... DistributionTab".
//   - "Distribution: world<TAB>local" (two names, no comma) -> the same.
//   - Next to a CR inside the line, which the copy of the value drops (57d8174a, also in
//     TestDeepRevSoutTabBeforeCR): "world<TAB><CR>e2e.fake", "world,<TAB><CR>e2e.fake" and
//     "world,<CR><TAB>local" -> the same. rejectartswithbarecr is off by default.
//
// None of them is queued: a plain article afterwards is the only entry for the outgoing feed.
// These pass on main too; they guard the refusals the change keeps.
func TestDistributionTabRefused(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds})
	offers := offerDist(t, s, []string{
		" wor\tld",
		" world\tlocal",
		" world\t\re2e.fake",
		" world,\t\re2e.fake",
		" world,\r\tlocal",
	})
	for _, o := range offers {
		prefix := "437 Rejected "
		if o.cmd == "TAKETHIS" {
			prefix = "439 " + o.id + " "
		}
		if !strings.HasPrefix(o.line, prefix) || !strings.HasSuffix(o.line, " DistributionTab") {
			t.Errorf("%s with Distribution:%q: %q, want %q...\" DistributionTab\"", o.cmd, o.value, o.line, prefix)
		}
	}

	plain := s.Inject(t, "e2e.test", 1)
	q := s.waitQueue(t, OutLabel, 1)
	if queueHas(q, plain[0]) == "" {
		t.Errorf("dqueue/%s: %q, want only the plain article %s", OutLabel, q, plain[0])
	}
}

// TestDistributionWhiteSpaceTakesNoRoom: diablo keeps at most 79 bytes of the Distribution:
// list (dist in LoadArticle()) for feed matching. It cut the value to that size first and took
// the white space out after, so white space the grammar allows (RFC 5536 3.2.4) used up the
// room and the names after it were lost. Now the list is taken out of the whole value.
// distNewsfeeds plus dloc ("adddist loc"); input -> expected, by IHAVE and TAKETHIS:
//
//   - "Distribution: world," + 100 spaces + "local", the same with 100 TABs, and "world" +
//     100 spaces + "," + 100 TABs + "local" -> 235 and 239; dlocal ("adddist local") gets
//     them and dnolocal ("deldist local") not, and the spool holds the line as it came.
//     Before, "local" was lost: dnolocal got them, dlocal not.
//   - A list longer than 79 bytes without white space, "world," + 7 x "abcdefghi," +
//     "localdist" (85 bytes): the name the limit cuts is left out, not matched by its first
//     bytes. dloc does not get it, dnolocal does. Before, "loc" was matched: dloc got it.
//
// A last article with "Distribution: other" goes to dother; once it is there, the others are
// decided.
func TestDistributionWhiteSpaceTakesNoRoom(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: distNewsfeeds + `label dloc
    hostname 127.0.0.1
    alias e2e.dloc
    addgroup *
    adddist loc
end
`})
	spaces, tabs := strings.Repeat(" ", 100), strings.Repeat("\t", 100)
	long := " world," + strings.Repeat("abcdefghi,", 7) + "localdist"
	name := map[string]string{ // for the messages
		" world," + spaces + "local":             "world, + 100 spaces + local",
		" world," + tabs + "local":               "world, + 100 TABs + local",
		" world" + spaces + "," + tabs + "local": "world + 100 spaces + , + 100 TABs + local",
		long:                                     "world,abcdefghi,... (85 bytes)",
		" other":                                 "other",
	}
	values := slices.Sorted(maps.Keys(name))
	values = append(slices.DeleteFunc(values, func(v string) bool { return v == " other" }), " other") // the control, last
	offers := offerDist(t, s, values)
	for _, o := range offers {
		want := 235
		if o.cmd == "TAKETHIS" {
			want = 239
		}
		if o.code != want {
			t.Errorf("%s with Distribution: %s: %q, want %d", o.cmd, name[o.value], o.line, want)
		}
	}
	s.waitQueue(t, "dother", 2)
	local, nolocal, loc := s.queue(t, "dlocal"), s.queue(t, "dnolocal"), s.queue(t, "dloc")
	for label, q := range map[string][]string{"dlocal": local, "dnolocal": nolocal, "dloc": loc} {
		for _, l := range q {
			if !distQueueLine.MatchString(l) {
				t.Errorf("dqueue/%s line %q, want \"<file> <id> <offset>,<size> L1\"", label, l)
			}
		}
	}
	for _, o := range offers {
		inLocal, inNolocal, inLoc := queueHas(local, o.id) != "", queueHas(nolocal, o.id) != "", queueHas(loc, o.id) != ""
		switch o.value {
		case " other":
			continue
		case long:
			if inLoc || !inNolocal || inLocal {
				t.Errorf("%s Distribution: %s: dloc %v, dnolocal %v, dlocal %v; want it in dnolocal only, not matched by \"loc\"",
					o.cmd, name[o.value], inLoc, inNolocal, inLocal)
			}
			continue
		}
		if !inLocal || inNolocal {
			t.Errorf("%s Distribution: %s: dlocal (adddist local) %v, dnolocal (deldist local) %v; want it in dlocal only",
				o.cmd, name[o.value], inLocal, inNolocal)
		}
		b, err := os.ReadFile(spoolFileOf(t, s, o.id))
		if err != nil {
			t.Fatal(err)
		}
		if stored := "Message-ID: " + o.id + "\nDistribution:" + o.value + "\n"; !bytes.Contains(b, []byte(stored)) {
			t.Errorf("%s Distribution: %s: the spool does not hold the line as it came", o.cmd, name[o.value])
		}
	}
}

// distLongRunBound is how long diablo may take to answer IHAVE for an article whose
// Distribution: line holds a run of 60000 TABs. On the Debian test VM one pass over the line
// took 1-1.5 ms; the scan that looked at the whole run again for every TAB took 3.1-3.6 s
// for trailing TABs, 2.7-3.4 s for TABs after a comma and 0.5-0.7 s for TAB CR pairs.
const distLongRunBound = 250 * time.Millisecond

// TestDistributionLongTabRun: DistributionBadTab() decides in one pass over the
// Distribution: value. It used to look at the whole run of white space, and at what follows
// it, again for every TAB in it, so a long run took time in the square of its length. With
// feederbuffersize 64k a header line of 60000 octets comes to LoadArticle() in one piece.
//
// Input -> expected, by IHAVE, answered within distLongRunBound (a case that takes longer is
// offered once more, and fails only if that takes longer too):
//
//   - "Distribution: world" + 60000 TABs (trailing white space) -> 235.
//   - "Distribution: world," + 60000 TABs + "local" (after a comma) -> 235.
//   - "Distribution: world" + 30000 x TAB CR (TABs and bare CRs at the end, which the copy of
//     the list drops and trims) -> 235.
//   - "Distribution: world" + 60000 TABs + "local" (between two names) -> 437 ... DistributionTab.
//   - "Distribution: world" + 60000 spaces (no TAB, the control) -> 235.
//
// It runs alone (ci/serial-tests): it measures time.
func TestDistributionLongTabRun(t *testing.T) {
	const n = 60000
	tabs := strings.Repeat("\t", n)
	s := NewSite(t, SiteOptions{Config: map[string]string{"feederbuffersize": "64k"}})
	p := s.Peer(t)
	for _, c := range []struct {
		name, value string
		want        int
	}{
		{"trailing TABs", " world" + tabs, 235},
		{"TABs after a comma", " world," + tabs + "local", 235},
		{"TAB CR pairs at the end", " world" + strings.Repeat("\t\r", n/2), 235},
		{"TABs between two names", " world" + tabs + "local", 437},
		{"spaces (control)", " world" + strings.Repeat(" ", n), 235},
	} {
		var took []time.Duration
		for len(took) < 2 && (len(took) == 0 || took[len(took)-1] > distLongRunBound) {
			id := msgID(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			art := client.Stuff(distArticle(id, c.value))
			start := time.Now()
			p.MustSend(art)
			code, line, err := p.ReadStatus()
			took = append(took, time.Since(start))
			if err != nil {
				t.Fatalf("%s: IHAVE: %v (%q) after %v", c.name, err, line, took)
			}
			t.Logf("%s: %q in %v", c.name, line, took[len(took)-1])
			if code != c.want || (code == 437 && !strings.HasSuffix(line, " DistributionTab")) {
				t.Errorf("%s: %q, want %d", c.name, line, c.want)
			}
		}
		if slices.Min(took) > distLongRunBound {
			t.Errorf("%s: the replies took %v, want at most %v", c.name, took, distLongRunBound)
		}
	}
	p.ExpectCmd(205, "QUIT")
}
