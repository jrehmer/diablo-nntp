package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestDeepRevDamagedSpoolHeader (L1-07): every stored article starts with a small header
// (SpoolArtHdr) that holds its own length and the length of the article's head. For an
// article that is not compressed diablo did not check them before SendArticle() stepped over
// that many bytes of the mapped file: a damaged header made BODY answer 222 with data from
// the wrong place or none at all, HEAD run past the head, or the session crash. Such an
// article must be answered 430, as a compressed one with a damaged header already is.
func TestDeepRevDamagedSpoolHeader(t *testing.T) {
	for _, c := range []struct {
		name   string
		damage func(hdr []byte)
	}{
		// uint32 ArtHdrLen at offset 8 (after five bytes and padding)
		{"arthdrlen", func(h []byte) { binary.NativeEndian.PutUint32(h[8:], 0x7fffffff) }},
		// uint8 HeadLen at offset 3
		{"headlen", func(h []byte) { h[3] = 200 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{})
			id := s.Inject(t, "e2e.test", 1)[0]
			p := s.Peer(t)
			p.ExpectCmd(222, "BODY %s", id)
			p.ReadDotLines()
			p.ExpectCmd(205, "QUIT")

			file := spoolFileOf(t, s, id)
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			// The first article of the file: its header is at offset 0.
			if len(b) < 24 || !bytes.Equal(b[:2], []byte{0xff, 0x99}) {
				t.Fatalf("%s does not start with a spool article header: % x", file, b[:min(len(b), 24)])
			}
			c.damage(b)
			if err := os.WriteFile(file, b, 0o644); err != nil {
				t.Fatal(err)
			}

			for _, cmd := range []string{"BODY", "HEAD", "ARTICLE"} {
				p := s.Peer(t)
				code, line, err := p.TryCmd("%s %s", cmd, id)
				if err != nil || code != 430 {
					t.Errorf("%s of an article with a damaged spool header (%s): %q, %v; want 430", cmd, c.name, line, err)
				}
				p.Close()
			}
		})
	}
}

// TestArticleWithoutSpoolHeader (D-653): an article stored before November 2001 has no header in
// front of it in the spool file, so its fifth letter stands where the flag of a compressed article is
// now. With "Path:", "From:" or "Newsgroups:" first that looked like the flag, and diablo answered
// 430; with "Subject:" it does not. The same with a name of one letter and a tab behind it, and with
// one that is longer than the spool header. diablo must give the article, its header and its body.
func TestArticleWithoutSpoolHeader(t *testing.T) {
	for _, first := range []string{
		"Path: e2e.peer!not-for-mail", "From: E2E Test <e2e@example.invalid>", "Newsgroups: e2e.test",
		"X: \tBlue", "X-Received-By-A-Gateway-Of: e2e.test", "Subject: old",
	} {
		name, _, _ := strings.Cut(first, ":")
		t.Run(name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Setup: PrimeHostCache})
			id, hist := msgID(t), filepath.Join(s.Dir, "dhistory")
			head, body := []string{first, "Message-ID: " + id}, []string{"body of " + id}
			var text []byte
			for _, l := range slices.Concat(head, []string{""}, body) {
				text = append(text, l+"\n"...)
			}
			rebuildWrite(t, s, fmt.Sprintf("D.%08x/B.0001", rebuildSlot()), append(text, 0))
			if _, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-q", "-F", hist); exit != 0 || stderr != "" {
				t.Fatalf("setup: diloadfromspool: exit status %d, %q", exit, stderr)
			}
			rebuildStart(t, s)
			p := s.Peer(t)
			p.Strict = false
			for _, c := range []struct {
				cmd  string
				code int
				want []string
			}{{"ARTICLE", 220, slices.Concat(head, []string{""}, body)}, {"HEAD", 221, head}, {"BODY", 222, body}} {
				code, line := p.Cmd("%s %s", c.cmd, id)
				if code != c.code {
					t.Errorf("%s: %q, want %d", c.cmd, line, c.code)
				} else if got := p.ReadDotLines(); !slices.Equal(got, c.want) {
					t.Errorf("%s gives %q, want %q", c.cmd, got, c.want)
				}
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}

// wantFeed sends the queue to a streaming peer, which must get the articles ids and no other. It returns
// all that the peer read.
func wantFeed(t *testing.T, s *Site, opt string, bad int, ids ...string) string {
	t.Helper()
	fp := newFramingPeer(t)
	out, err := s.TryRun("dnewslink", strings.Fields(fmt.Sprintf("-b %s -h 127.0.0.1 -P %d -d -t 5 %s", OutLabel, fp.Port(), opt))...)
	var got []string
	stream, arts, _ := fp.result()
	for _, a := range arts {
		got = append(got, strings.Fields(a.cmd)[1]) // takethis <id>
	}
	if err != nil || !slices.Equal(got, ids) {
		t.Errorf("dnewslink: %v, the peer has %q, want %q\n%s", err, got, ids, out)
	}
	if bad > 0 {
		wantGoneLog(t, out, 0, bad, 0)
	}
	return string(stream)
}

// TestDamagedArticleFormat (D-654): one octet of the spool header says whether an article is stored as
// text or in wire format, which ends with its "." line. A text article with the bit for wire format, and
// a wire format article without that line, went out without an end: the peer took the next article as a
// part of it, and the reply to ARTICLE did not end. A wire format article without its bit got a CR too
// many in each line. With a damaged octet in the name of the spool header or in its length, the header or
// a part of it went out as the first line of the article, or the article began too late. An article of
// zeros went out from dnewslink (D-659). One with zeros for its body went out from dnewslink and dreadart,
// and WHEREIS named its place. With the middle one of three control messages damaged (dnewslink -H sends
// those whole), dnewslink must send the other two and count one bad. diablo must answer 430, and WHEREIS
// must not name a place. dreadart must end with exit status 1 and say why.
func TestDamagedArticleFormat(t *testing.T) {
	for _, c := range []struct {
		name, ctl, wire, opt, msg string
		at, octet                 int // the new octet at a place in the spool header; -1: "xxx" for the "." line; -2: zeros from there on; -3: zeros for the body
	}{
		{"text with the wire bit", "", "off", "", "badArtHeader", 4, 5},
		{"text named wire", "", "off", "", "badArtHeader", 4, 4},
		{"compressed with the wire bit", compressedSpoolCtl, "off", "", "badArtHeader", 4, 7},
		{"wire without its bit", "", "on", "", "badArtHeader", 4, 0},
		{"wire without its end", "", "on", "", "badArtHeader", 0, -1},
		{"wire without its end, header feed", "", "on", "-H", "badArtHeader", 0, -1},
		{"first magic octet", "", "off", "", "badArtHeader", 0, 0xfe},
		{"first magic octet zero", "", "off", "", "nullArtBody", 0, 0},
		{"second magic octet", "", "on", "", "badArtHeader", 1, 0},
		{"a shorter header", "", "off", "", "badArtHeader", 3, 16},
		{"a shorter header, compressed", compressedSpoolCtl, "off", "", "Bad article header length", 3, 16},
		{"a longer header", "", "off", "", "badArtHeader", 3, 200},
		{"zeros", "", "off", "", "nullArtBody", 0, -2},
		{"zeros behind the spool header", "", "off", "", "badArtHeader", 24, -2},
		{"zeros at the end", "", "off", "", "badArtHeader", 0, -3},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{SpoolCtl: c.ctl, Config: map[string]string{"wireformat": c.wire},
				Newsfeeds: strings.Replace(OutNewsfeeds, "addgroup *\n", "addgroup *\n    whereis yes\n", 1)})
			ids := []string{msgID(t), msgID(t), msgID(t)}
			p := s.Peer(t)
			for _, id := range ids {
				ihave(t, p, append([]string{"Control: checkgroups"}, newArticle(id, "e2e.test", "injected", "body")...))
			}
			p.ExpectCmd(205, "QUIT")
			rel, place := damagedPlace(t, s.waitQueue(t, OutLabel, 3), ids[1])
			off, _ := strconv.Atoi(place)
			file := filepath.Join(s.Dir, "spool", "news", rel)
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			switch c.octet {
			case -1:
				copy(b[off+bytes.Index(b[off:], []byte("\n.\r\n"))+1:], "xxx")
			case -2:
				clear(b[off+c.at : off+bytes.Index(b[off:], []byte("\n\x00"))+1])
			case -3:
				copy(b[off+bytes.Index(b[off:], []byte("\nbody\n\x00"))+1:], "\x00\x00\x00\x00\x00")
			default:
				b[off+c.at] = byte(c.octet)
			}
			if err := os.WriteFile(file, b, 0o644); err != nil {
				t.Fatal(err)
			}
			wantFeed(t, s, c.opt, 1, ids[0], ids[2])
			for cmd, want := range map[string]int{"ARTICLE": 430, "HEAD": 430, "BODY": 430, "WHEREIS": 503} {
				p := s.Peer(t)
				if code, line, err := p.TryCmd("%s %s", cmd, ids[1]); err != nil || code != want {
					t.Errorf("%s: %q, %v, want %d", cmd, line, err, want)
				}
				p.Close()
			}
			if out, err := s.TryRun("dreadart", ids[1]); fmt.Sprint(err) != "exit status 1" || !strings.Contains(out, c.msg) || strings.Contains(out, "Subject:") {
				t.Errorf("dreadart: %v, want exit status 1, %s and no article:\n%s", err, c.msg, out)
			}
		})
	}
}

// TestHeaderFeedLostEnd (D-654): dnewslink -H reads the first 4096 octets of an entry. When that is the
// whole article in wire format, it must see that the "." line is lost and count the article as bad. When
// the end was not read, the header goes out. The whole articles before and behind it always go out.
func TestHeaderFeedLostEnd(t *testing.T) {
	for _, size := range []int{4095, 4096, 4097} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			var file, queue []byte
			ids := rebuildIDs(t, 3)
			for i, id := range ids {
				end := ".\r\n"
				if i == 1 {
					end = "xxx"
				}
				text := strings.ReplaceAll(rebuildText(id), "\n", "\r\n")
				art := rebuildArt(text+strings.Repeat("x", size-24-len(text)-2-len(end))+"\r\n"+end, false)
				art[4] = 4 // wire format
				queue = fmt.Appendf(queue, "D.00000001/B.0001 %s %d,%d\n", id, len(file), size)
				file = append(file, art...)
			}
			rebuildWrite(t, s, "D.00000001/B.0001", file)
			if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", OutLabel), queue, 0o644); err != nil {
				t.Fatal(err)
			}
			if size <= 4096 {
				wantFeed(t, s, "-H", 1, ids[0], ids[2])
			} else {
				wantFeed(t, s, "-H", 0, ids...)
			}
		})
	}
}

// TestFeedShortOldArticles (D-670): four entries of an old spool file, without spool headers and as long as
// one: a text of 24 octets, 24 zeros, the text with a zero in place of its last octet, the text again.
// dnewslink offers all four. It must send the two whole texts, with -H their header only, and count the
// other two as bad.
func TestFeedShortOldArticles(t *testing.T) {
	const text = "Subject: short\n\noctets.\n"
	for _, opt := range []string{"", "-H"} {
		t.Run("dnewslink"+opt, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			rebuildWrite(t, s, "D.00000001/B.0001", []byte(text+"\x00"), make([]byte, len(text)+1),
				[]byte(text[:len(text)-1]+"\x00\x00"), []byte(text+"\x00"))
			ids, queue := rebuildIDs(t, 4), []byte(nil)
			for i, id := range ids {
				queue = fmt.Appendf(queue, "D.00000001/B.0001 %s %d,%d\n", id, i*(len(text)+1), len(text))
			}
			if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", OutLabel), queue, 0o644); err != nil {
				t.Fatal(err)
			}
			got := wantFeed(t, s, opt, 2, ids[0], ids[3])
			for i, id := range ids {
				if !strings.Contains(got, "check "+id+"\r\n") {
					t.Errorf("no offer of article %d: the peer read %q", i, got)
				}
			}
			if art := "\r\nSubject: short\r\n"; strings.Count(got, art) != 2 || strings.Contains(got, "\x00") {
				t.Errorf("the peer read %q, want the text twice and no zeros", got)
			}
			bodies := 2
			if opt == "-H" {
				bodies = 0
			}
			if n := strings.Count(got, "\r\noctets.\r\n"); n != bodies {
				t.Errorf("%d bodies, want %d: the peer read %q", n, bodies, got)
			}
		})
	}
}

// TestDreadartOldGzip (D-654): in a compressed spool an article from before November 2001 can be gzip
// data without a spool header. dreadart must give it, but not when it is longer than the history says.
// The same when the level has been set to 0 since (D-271).
func TestDreadartOldGzip(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, SpoolCtl: compressedSpoolCtl})
	id, file := msgID(t), fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
	text := rebuildText(id)
	rebuildWrite(t, s, file, []byte(text+"\x00")) // the history gets its place and its length from this
	if _, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-q", "-F", filepath.Join(s.Dir, "dhistory")); exit != 0 || stderr != "" {
		t.Fatalf("setup: diloadfromspool: exit status %d, %q", exit, stderr)
	}
	for _, lvl := range []string{"6", "0"} {
		s.WriteFile(t, "dspool.ctl", strings.Replace(compressedSpoolCtl, "lvl 6", "lvl "+lvl, 1))
		rebuildWrite(t, s, file, gzipBytes([]byte(text)), []byte{0})
		if out, err := s.TryRun("dreadart", id); err != nil || !strings.HasSuffix(out, "OK\n"+text) {
			t.Errorf("dreadart, level %s: %v, want the article:\n%s", lvl, err, out)
		}
		rebuildWrite(t, s, file, gzipBytes([]byte(text+"x\n")), []byte{0})
		if out, err := s.TryRun("dreadart", id); fmt.Sprint(err) != "exit status 1" || !strings.Contains(out, "Error uncompressing article") || strings.Contains(out, "Subject:") {
			t.Errorf("dreadart, level %s, 2 octets more than in the history: %v, want exit status 1, the reason and no article:\n%s", lvl, err, out)
		}
	}
}
