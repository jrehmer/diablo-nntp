package e2e

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-347: with zlib 1.3.2, gzopen()/gzdopen() in the default read mode ("r", gzip or plain data
// auto-detected) read a gzip stream whose first deflate block is damaged as the end of an empty
// stream: gzread() returns 0 and gzerror() Z_OK. zlib 1.3.1 returns -1 ("invalid block type").
// The readers now read gzip data as gzip only and report zlib's error. These tests damage
// the first deflate block (the byte after the 10-byte gzip header made 0xff: BFINAL 1, BTYPE 11,
// reserved) and check that the error is reported, not an empty or short success. On zlib 1.3.1
// they check the message and the handling; the illumos CI job (OmniOS, zlib 1.3.2) checks "rG" (dreadover).
//
// TestD347GzipTrailerError damages the gzip trailer (CRC32) instead. zlib 1.3.2 returns the data
// it decoded before an error and only records the error, so gzread() can return the whole length
// with a bad CRC32 or ISIZE; the readers now ask gzerror() also after a full read. zlib 1.3.1
// already returns -1 there, so on 1.3.1 these checks pass before that change too; without it
// they were shown failing on zlib 1.4 (an OmniOS VM run), and on 1.3.2 by reading zlib's source.
// TestD347GzipTrailerNextChunk is a spool article whose trailer zlib has not read when the output
// is full: the readers go on to the end of the gzip member. That check is for spool
// articles (one gzip member each); an overview data file is one stream, whose trailer is at the
// end of the file, so dreadover reports a bad trailer only when its read reaches it.

// damageGzip makes the first deflate block of the gzip stream at b[0:] a reserved block type.
func damageGzip(t *testing.T, b []byte) {
	t.Helper()
	if len(b) < 11 || b[0] != 0x1f || b[1] != 0x8b {
		t.Fatalf("no gzip header: % x", b[:min(len(b), 11)])
	}
	b[10] = 0xff
}

// damagedSpoolSite injects three articles into a compressed spool object (compresslvl 6) and
// damages the gzip stream of the middle one in its spool file: its first deflate block
// (damageGzip). It returns the site, the ids and diablo's queue lines for OutLabel.
func damagedSpoolSite(t *testing.T) (s *Site, ids, q []string) {
	t.Helper()
	return damagedSpoolSiteAt(t, "block")
}

// damagedSpoolSiteAt is damagedSpoolSite; with "trailer" it changes the first byte of the
// middle article's CRC32 instead: its gzip member ends before the NUL terminator that comes
// right before the third article, and ends in CRC32 and ISIZE (4 bytes each). With "magic" it
// zeroes the first byte of that member, with "flag" it clears the gzip flag in its spool header.
func damagedSpoolSiteAt(t *testing.T, part string) (s *Site, ids, q []string) {
	t.Helper()
	s = NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, SpoolCtl: compressedSpoolCtl})
	ids = s.Inject(t, "e2e.test", 3)
	q = s.waitQueue(t, OutLabel, 3)
	offs := map[string]int64{}
	var path string
	for _, l := range q {
		f := strings.Fields(l)
		off, err := strconv.ParseInt(strings.SplitN(f[2], ",", 2)[0], 10, 64)
		if err != nil {
			t.Fatalf("queue line %q: %v", l, err)
		}
		offs[f[1]] = off
		if f[1] == ids[1] {
			path = filepath.Join(s.Dir, "spool", "news", f[0])
		}
	}
	off, ok := offs[ids[1]]
	if !ok {
		t.Fatalf("no queue line for %s: %q", ids[1], q)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if data[off] != 0xff || data[off+1] != 0x99 {
		t.Fatalf("no spool article header at %d of %s", off, path)
	}
	gz := off + int64(data[off+3]) // HeadLen
	at := gz
	if part == "magic" {
		data[at] = 0
	} else if part == "flag" {
		at = off + 4 // StoreType
		data[at] &^= 2
	} else if part == "trailer" {
		next, ok := offs[ids[2]]
		if !ok || next <= gz+18 || data[next-1] != 0 {
			t.Fatalf("the third article (at %d) does not follow the middle one's member (at %d) in %s", next, gz, path)
		}
		at = next - 1 - 8 // the first byte of the CRC32
		data[at] ^= 0xff
	} else {
		damageGzip(t, data[gz:])
		at = gz + 10
	}
	fo, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fo.WriteAt(data[at:at+1], at); err != nil {
		t.Fatal(err)
	}
	if err := fo.Close(); err != nil {
		t.Fatal(err)
	}
	return s, ids, q
}

// damagedPlace returns the spool file (relative, D.xxxxxxxx/B.xxxx) and the offset of the
// article id from diablo's queue lines q.
func damagedPlace(t *testing.T, q []string, id string) (rel, off string) {
	t.Helper()
	for _, l := range q {
		if f := strings.Fields(l); f[1] == id {
			return f[0], strings.SplitN(f[2], ",", 2)[0]
		}
	}
	t.Fatalf("no queue line for %s: %q", id, q)
	return
}

// wantNamed checks that out reports the damaged article with its spool file, its offset and
// zlib's text alone: no "<fd:N>: " (zlib's name for a gzdopen()ed descriptor) in front of it.
func wantNamed(t *testing.T, what, out, rel, off string) {
	t.Helper()
	wantNamedErr(t, what, out, rel, off, ": invalid block type")
}

// wantNamedErr is wantNamed for the line that ends in zerr.
func wantNamedErr(t *testing.T, what, out, rel, off, zerr string) {
	t.Helper()
	if strings.Contains(out, "<fd:") {
		t.Errorf("%s: zlib's \"<fd:N>\" is in the output:\n%s", what, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, rel) && strings.Contains(l, off) && strings.HasSuffix(strings.TrimSpace(l), zerr) {
			return
		}
	}
	t.Errorf("%s: no line has %q, %q and ends in %q:\n%s", what, rel, off, zerr, out)
}

// overDataSite makes a reader site (readergrouphash hierarchy) whose group e2e.test has article 1
// in its over file at offset 0 of the data file, and returns the site, the record (with its NUL
// guard) and the data file's path; the caller writes the data file (or its .gz).
func overDataSite(t *testing.T) (s *Site, raw []byte, data string) {
	t.Helper()
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	raw = []byte("Subject: overview data\r\nMessage-ID: <gz@example.com>\r\nX-Note: " +
		strings.Repeat("some header text ", 30) + "\r\n\x00")
	head := overHead("e2e.test")
	index := append(head, make([]byte, 1000*32)...)
	slot := index[len(head)+32:]
	o := binary.NativeEndian
	o.PutUint32(slot[0:], 1)
	o.PutUint32(slot[4:], 0)
	o.PutUint32(slot[8:], uint32(len(raw)-1))
	o.PutUint32(slot[12:], 0x952a1fae)
	o.PutUint32(slot[16:], 0x54dcbdde)
	o.PutUint32(slot[20:], 1000)
	o.PutUint32(slot[24:], uint32(time.Now().Unix()))
	writeOver(t, filepath.Join(home, "e2e", "o.0.e2e.test"), index)
	return s, raw, filepath.Join(home, "e2e", "d.0.e2e.test")
}

// gzipBytes is raw gzipped, as dexpireover -z leaves a data file.
func gzipBytes(raw []byte) []byte {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	w.Write(raw)
	w.Close()
	return z.Bytes()
}

// TestD347DreadoverGzipDataError: dreadover -v reads an overview record from the .gz of the
// group's data file. A damaged first block is reported with zlib's text ("Cannot read overview
// data: <path>.gz: invalid block type"), and nothing of the record is printed. Before, the read
// loop just stopped: no record and no message. An intact .gz and a plain data file (read through
// the same gzopen() in its auto-detect mode) still print the record.
func TestD347DreadoverGzipDataError(t *testing.T) {
	for _, kind := range []string{"damaged", "gzip", "plain"} {
		t.Run(kind, func(t *testing.T) {
			s, raw, data := overDataSite(t)
			if kind == "plain" {
				writeOver(t, data, raw)
			} else {
				b := gzipBytes(raw)
				if kind == "damaged" {
					damageGzip(t, b)
				}
				writeOver(t, data+".gz", b)
			}

			out, err := s.TryRun("dreadover", "-v", "e2e.test:1")
			// exit 0 also on damaged data: this pins D-359 (e), dreadover exits 0 after it
			// reported a read error
			if err != nil {
				t.Errorf("dreadover -v: %v\n%s", err, out)
			}
			if kind != "damaged" {
				if !strings.Contains(out, "Message-ID: <gz@example.com>") || strings.Contains(out, "Cannot read") {
					t.Errorf("dreadover -v on %s data:\n%s", kind, out)
				}
				return
			}
			if !strings.Contains(out, "Cannot read overview data: "+data+".gz: invalid block type") {
				t.Errorf("the damaged .gz is not reported with zlib's error:\n%s", out)
			}
			if strings.Contains(out, "Subject: overview data") {
				t.Errorf("a record was printed from the damaged .gz:\n%s", out)
			}
		})
	}
}

// TestD347DspoolrefeedGzipDataError: dspoolrefeed on a compressed spool whose middle article has
// a damaged gzip stream. That article cannot be counted: it is left out with a message that
// names its file, its offset and zlib's error (not zlib's "<fd:N>"), the summary counts it as
// damaged (not as gone), and the other two get their queue lines. Before, it was left out
// without a word (or, with zlib 1.3.2, counted as an empty article).
func TestD347DspoolrefeedGzipDataError(t *testing.T) {
	s, ids, q := damagedSpoolSite(t)
	out := s.Run(t, "dspoolrefeed", "-o", "dqueue/refeed")
	got := refeedLines(t, s, "dqueue/refeed")
	var want []string
	for _, l := range q {
		if !strings.Contains(l, ids[1]) {
			want = append(want, l)
		}
	}
	if !slices.Equal(sorted(got), sorted(want)) {
		t.Errorf("dspoolrefeed wrote\n%q\nwant the queue lines of the two intact articles\n%q\n%s", got, want, out)
	}
	if !strings.Contains(out, "cannot uncompress the article: ") || !strings.Contains(out, "invalid block type") {
		t.Errorf("the damaged article is not reported with zlib's error:\n%s", out)
	}
	if !strings.Contains(out, "2 written") {
		t.Errorf("dspoolrefeed counts:\n%s", out)
	}
	rel, off := damagedPlace(t, q, ids[1])
	wantNamed(t, "dspoolrefeed", out, rel, off)
	if !strings.Contains(out, " 0 file or article gone, 1 damaged,") {
		t.Errorf("the damaged article is not counted as damaged:\n%s", out)
	}
}

// TestD347DiloadfromspoolGzipDataError: diloadfromspool -Q -a on the same spool lists the two
// intact articles (SOUT lines for drequeue, on standard output) and reports the damaged one on
// standard error ("Failed at offset N of D.x/B.y (spool 00): cannot uncompress the article: invalid
// block type", without zlib's "<fd:N>"), so that "diloadfromspool -Q -a > queue" does not put the
// message into the queue. Before, the article was skipped without a message; then the message
// went to standard output.
func TestD347DiloadfromspoolGzipDataError(t *testing.T) {
	s, ids, q := damagedSpoolSite(t)
	cmd := exec.Command(filepath.Join(s.Bin, "diloadfromspool"), "-Q", "-a")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("diloadfromspool -Q -a: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	var sout []string
	for _, l := range strings.Split(stdout.String(), "\n") {
		if strings.Contains(l, "cannot uncompress") || strings.Contains(l, "Failed") {
			t.Errorf("standard output has %q", l)
		}
		if f := strings.Split(l, "\t"); len(f) > 3 && strings.HasSuffix(f[0], "SOUT") {
			sout = append(sout, f[3])
		}
	}
	if want := []string{ids[0], ids[2]}; !slices.Equal(sorted(sout), sorted(want)) {
		t.Errorf("SOUT lines for %q, want %q:\n%s", sout, want, stdout.String())
	}
	if e := stderr.String(); !strings.Contains(e, "cannot uncompress the article: ") || !strings.Contains(e, "invalid block type") {
		t.Errorf("the damaged article is not reported with zlib's error on standard error:\n%s", e)
	}
	rel, off := damagedPlace(t, q, ids[1])
	wantNamed(t, "diloadfromspool", stderr.String(), rel, "offset "+off+" ")
}

// TestD347DreadartGzipDataError: dreadart of the damaged article fails with "Error uncompressing
// article in <spool file> @ <offset>: invalid block type" (before: the message without zlib's
// reason, then with zlib's "<fd:N>" and no file) and exits non-zero; the intact ones are still
// printed.
func TestD347DreadartGzipDataError(t *testing.T) {
	s, ids, q := damagedSpoolSite(t)
	out, err := s.TryRun("dreadart", ids[1])
	if err == nil {
		t.Errorf("dreadart of the damaged article exits 0:\n%s", out)
	}
	if !strings.Contains(out, "Error uncompressing article") || !strings.Contains(out, "invalid block type") {
		t.Errorf("the damaged article is not reported with zlib's error:\n%s", out)
	}
	rel, off := damagedPlace(t, q, ids[1])
	wantNamed(t, "dreadart", out, rel, " @ "+off+":")
	for _, id := range []string{ids[0], ids[2]} {
		if da := s.Run(t, "dreadart", id); !strings.Contains(da, "body of "+id) {
			t.Errorf("dreadart %s:\n%s", id, da)
		}
	}
}

// TestD347DnewslinkGzipDataError: dnewslink sends the two intact articles of the queue; the
// damaged one is not sent, counted bad (as before) and logged with zlib's error ("cannot
// uncompress article: <file> @ <offset>: invalid block type", without zlib's "<fd:N>"). Before,
// nothing said why.
func TestD347DnewslinkGzipDataError(t *testing.T) {
	s, ids, q := damagedSpoolSite(t)
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	out := s.dnewslink(t, peer, OutLabel, "-d")
	if want := []string{ids[0], ids[2]}; !slices.Equal(got.list(), want) {
		t.Errorf("peer accepted %q, want %q\n%s", got.list(), want, out)
	}
	for _, l := range peer.Lines() {
		if strings.HasPrefix(strings.ToUpper(l), "TAKETHIS") && strings.Contains(l, ids[1]) {
			t.Errorf("peer got %q for the damaged article", l)
		}
	}
	if !strings.Contains(out, "cannot uncompress article: ") || !strings.Contains(out, "invalid block type") {
		t.Errorf("the damaged article is not logged with zlib's error:\n%s", out)
	}
	rel, off := damagedPlace(t, q, ids[1])
	wantNamed(t, "dnewslink", out, rel, " @ "+off+":")
	wantGoneLog(t, out, 0, 1, 0)
}

// TestD347GzipTrailerError: the gzip trailer damaged (the first byte of the CRC32 changed) in the
// middle of three articles on a compressed spool, and in the .gz of an overview data file. Each
// tool reports zlib's "incorrect data check" and handles the article as damaged: dnewslink does
// not send it and counts it bad, dreadart fails, dspoolrefeed leaves it out and counts it
// damaged, diloadfromspool reports it on standard error and lists only the other two, dreadover
// reports it (the .gz is small, so its read reaches the trailer). zlib 1.3.2 returns the data
// decoded before such an error and only records the error, so gzread() returns the whole
// article; the readers now also ask gzerror() after a full read. On zlib 1.3.1 (gzread() returns
// -1 there) this passes without that change; without it, it was shown failing on zlib 1.4 (an
// OmniOS VM run), and on 1.3.2 by reading zlib's source.
func TestD347GzipTrailerError(t *testing.T) {
	const zerr = ": incorrect data check"
	t.Run("dnewslink", func(t *testing.T) {
		s, ids, q := damagedSpoolSiteAt(t, "trailer")
		peer, got := newPeer(t, &fakeserver.PeerOptions{})
		out := s.dnewslink(t, peer, OutLabel, "-d")
		if want := []string{ids[0], ids[2]}; !slices.Equal(got.list(), want) {
			t.Errorf("peer accepted %q, want %q\n%s", got.list(), want, out)
		}
		rel, off := damagedPlace(t, q, ids[1])
		wantNamedErr(t, "dnewslink", out, rel, " @ "+off+":", zerr)
		wantGoneLog(t, out, 0, 1, 0)
	})
	t.Run("dreadart", func(t *testing.T) {
		s, ids, q := damagedSpoolSiteAt(t, "trailer")
		out, err := s.TryRun("dreadart", ids[1])
		if err == nil {
			t.Errorf("dreadart of the article with the bad CRC32 exits 0:\n%s", out)
		}
		rel, off := damagedPlace(t, q, ids[1])
		wantNamedErr(t, "dreadart", out, rel, " @ "+off+":", zerr)
	})
	t.Run("dspoolrefeed", func(t *testing.T) {
		s, ids, q := damagedSpoolSiteAt(t, "trailer")
		out := s.Run(t, "dspoolrefeed", "-o", "dqueue/refeed")
		got := refeedLines(t, s, "dqueue/refeed")
		var want []string
		for _, l := range q {
			if !strings.Contains(l, ids[1]) {
				want = append(want, l)
			}
		}
		if !slices.Equal(sorted(got), sorted(want)) {
			t.Errorf("dspoolrefeed wrote\n%q\nwant the queue lines of the two intact articles\n%q\n%s", got, want, out)
		}
		rel, off := damagedPlace(t, q, ids[1])
		wantNamedErr(t, "dspoolrefeed", out, rel, " @ "+off+":", zerr)
		if !strings.Contains(out, " 0 file or article gone, 1 damaged,") {
			t.Errorf("the article is not counted as damaged:\n%s", out)
		}
	})
	t.Run("diloadfromspool", func(t *testing.T) {
		s, ids, q := damagedSpoolSiteAt(t, "trailer")
		cmd := exec.Command(filepath.Join(s.Bin, "diloadfromspool"), "-Q", "-a")
		cmd.Dir = s.Dir
		cmd.Env = append(os.Environ(), s.Env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("diloadfromspool -Q -a: %v\n%s%s", err, stdout.String(), stderr.String())
		}
		var sout []string
		for _, l := range strings.Split(stdout.String(), "\n") {
			if f := strings.Split(l, "\t"); len(f) > 3 && strings.HasSuffix(f[0], "SOUT") {
				sout = append(sout, f[3])
			}
		}
		if want := []string{ids[0], ids[2]}; !slices.Equal(sorted(sout), sorted(want)) {
			t.Errorf("SOUT lines for %q, want %q:\n%s", sout, want, stdout.String())
		}
		rel, off := damagedPlace(t, q, ids[1])
		wantNamedErr(t, "diloadfromspool", stderr.String(), rel, "offset "+off+" ", zerr)
	})
	t.Run("dreadover", func(t *testing.T) {
		s, raw, data := overDataSite(t)
		b := gzipBytes(raw)
		b[len(b)-8] ^= 0xff // the first byte of the CRC32
		writeOver(t, data+".gz", b)
		out, err := s.TryRun("dreadover", "-v", "e2e.test:1")
		// exit 0 after the report: this pins D-359 (e)
		if err != nil {
			t.Errorf("dreadover -v: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Cannot read overview data: "+data+".gz"+zerr) {
			t.Errorf("the bad CRC32 of the .gz is not reported:\n%s", out)
		}
	})
}

// TestD359GzipMagicError (D-359 a): the first byte of the gzip magic zeroed in the middle of three
// articles on a compressed spool. dreadart, dspoolrefeed and dnewslink report "incorrect header
// check", and the peer gets only the other two. Before, zlib older than 1.3.2 read the data as plain
// text, and the reason was "the article is longer than its header says".
func TestD359GzipMagicError(t *testing.T) { damagedArticle(t, "magic", ": incorrect header check") }

// TestD604GzipFlagLost (D-604): the same with the gzip flag cleared in the spool header of the
// middle article. Its data are not taken for an uncompressed article ("damaged article header").
func TestD604GzipFlagLost(t *testing.T) { damagedArticle(t, "flag", ": damaged article header") }

func damagedArticle(t *testing.T, part, zerr string) {
	t.Helper()
	s, ids, q := damagedSpoolSiteAt(t, part)
	rel, off := damagedPlace(t, q, ids[1])
	out, err := s.TryRun("dreadart", ids[1])
	if err == nil {
		t.Errorf("dreadart of the damaged article exits 0:\n%s", out)
	}
	wantNamedErr(t, "dreadart", out, rel, " @ "+off+":", zerr)
	out = s.Run(t, "dspoolrefeed", "-o", "dqueue/refeed")
	wantNamedErr(t, "dspoolrefeed", out, rel, " @ "+off+":", zerr)
	if !strings.Contains(out, " 0 file or article gone, 1 damaged,") {
		t.Errorf("dspoolrefeed does not count the article as damaged:\n%s", out)
	}
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	out = s.dnewslink(t, peer, OutLabel, "-d")
	wantNamedErr(t, "dnewslink", out, rel, " @ "+off+":", zerr)
	if want := []string{ids[0], ids[2]}; !slices.Equal(got.list(), want) {
		t.Errorf("peer accepted %q, want %q\n%s", got.list(), want, out)
	}
	wantGoneLog(t, out, 0, 1, 0)
}

// gzChunk is the input piece of SpoolGunzip(), counted from the member's first byte. (gzread(), which
// the readers used before, has pieces of 8 KB; a multiple of 16 KB is the end of one of these too.)
const gzChunk = 16384

// nextChunkSite injects into a compressed spool object (compresslvl 6) a small article, then
// articles of about 40 KB of pseudo-random printable text (fixed seed; such text compresses to a
// predictable 3/4 or so) whose length it adjusts until one's gzip member ends 5 to 8 bytes past
// a multiple of gzChunk, then a small article after it. The member ends in CRC32 and ISIZE (4
// bytes each): its deflate data end before that piece boundary, and its CRC32 does not (inflate
// checks the CRC32 only once it has all 4 bytes). So the output is full with the whole article (32
// KB or more) before zlib has read the CRC32. It changes the
// first byte of that article's CRC32 and returns the site, the ids of all the articles, the
// changed one's id and diablo's queue lines.
func nextChunkSite(t *testing.T) (s *Site, ids []string, bad string, q []string) {
	t.Helper()
	s = NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, SpoolCtl: compressedSpoolCtl})
	ids = s.Inject(t, "e2e.test", 1)
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	// the same text each time, so that a longer body has a longer member
	body := func(n int) []string {
		rnd := rand.New(rand.NewSource(347))
		var lines []string
		for n > 0 {
			l := min(n, 76)
			b := make([]byte, l)
			for i := range b {
				b[i] = chars[rnd.Intn(len(chars))]
			}
			lines = append(lines, string(b))
			n -= l
		}
		return lines
	}
	member := func(l string) (path string, gz, m int64) {
		f := strings.Fields(l)
		off, err := strconv.ParseInt(strings.SplitN(f[2], ",", 2)[0], 10, 64)
		if err != nil {
			t.Fatalf("queue line %q: %v", l, err)
		}
		var c int64 = -1
		for _, x := range f[3:] {
			if strings.HasPrefix(x, "C") {
				c, _ = strconv.ParseInt(x[1:], 10, 64)
			}
		}
		path = filepath.Join(s.Dir, "spool", "news", f[0])
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if c <= 0 || data[off] != 0xff || data[off+1] != 0x99 {
			t.Fatalf("queue line %q: no C<size> or no spool article header", l)
		}
		hl := int64(data[off+3]) // HeadLen; C<size> is HeadLen plus the member
		gz, m = off+hl, c-hl
		if data[gz] != 0x1f || data[gz+1] != 0x8b || data[gz+m] != 0 {
			t.Fatalf("queue line %q: no gzip member of %d bytes ending at the NUL terminator", l, m)
		}
		return path, gz, m
	}
	n := 40000
	for try := 0; try < 60; try++ {
		id := msgID(t)
		p := s.Peer(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "next chunk "+strconv.Itoa(try), body(n)...)))
		p.ExpectStatus(235, "IHAVE "+id)
		p.ExpectCmd(205, "QUIT")
		ids = append(ids, id)
		q = s.waitQueue(t, OutLabel, len(ids))
		path, gz, m := member(q[len(q)-1])
		r := m % gzChunk
		if r >= 5 && r <= 8 {
			// the deflate data end before the piece boundary at m - r, the CRC32 not
			ids = append(ids, s.Inject(t, "e2e.test", 1)...)
			q = s.waitQueue(t, OutLabel, len(ids))
			t.Logf("article of %d body bytes: member of %d bytes, %d past a multiple of %d", n, m, r, gzChunk)
			if n < 32768 {
				t.Fatalf("the article is shorter than 32 KB")
			}
			fo, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			b := []byte{0}
			at := gz + m - 8 // the first byte of the CRC32
			if _, err := fo.ReadAt(b, at); err != nil {
				t.Fatal(err)
			}
			b[0] ^= 0xff
			if _, err := fo.WriteAt(b, at); err != nil {
				t.Fatal(err)
			}
			if err := fo.Close(); err != nil {
				t.Fatal(err)
			}
			return s, ids, id, q
		}
		// aim at 7 bytes past the next boundary, at the measured ratio
		d := (7 - r + gzChunk) % gzChunk
		if d > gzChunk/2 {
			d -= gzChunk
		}
		step := int(float64(d) * float64(n) / float64(m))
		if step == 0 {
			step = 1
			if d < 0 {
				step = -1
			}
		}
		n += step
	}
	t.Fatalf("no article whose member ends 5 to 8 bytes past a multiple of %d in 60 tries", gzChunk)
	return
}

// TestD347GzipTrailerNextChunk: a spool article of about 40 KB whose gzip trailer is not wholly in the
// 16 KB input piece that holds the end of its deflate data (nextChunkSite), with its CRC32
// changed. A gzread() of the article's whole length stopped when the output was full; zlib, on
// every version, checks the trailer only once it has read it, so the whole article came back and
// the bad CRC32 was not seen. The readers now go on to the end of the gzip member: dnewslink does
// not send the article and counts it bad, dreadart fails, dspoolrefeed counts it damaged,
// diloadfromspool reports it on standard error and leaves it out, each with "incorrect data check".
func TestD347GzipTrailerNextChunk(t *testing.T) {
	const zerr = ": incorrect data check"
	others := func(ids []string, bad string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == bad })
	}
	t.Run("dnewslink", func(t *testing.T) {
		s, ids, bad, q := nextChunkSite(t)
		peer, got := newPeer(t, &fakeserver.PeerOptions{})
		out := s.dnewslink(t, peer, OutLabel, "-d")
		if want := others(ids, bad); !slices.Equal(got.list(), want) {
			t.Errorf("peer accepted %q, want %q\n%s", got.list(), want, out)
		}
		rel, off := damagedPlace(t, q, bad)
		wantNamedErr(t, "dnewslink", out, rel, " @ "+off+":", zerr)
		wantGoneLog(t, out, 0, 1, 0)
	})
	t.Run("dreadart", func(t *testing.T) {
		s, _, bad, q := nextChunkSite(t)
		out, err := s.TryRun("dreadart", bad)
		if err == nil {
			t.Errorf("dreadart of the article with the bad CRC32 exits 0:\n%.300s", out)
		}
		rel, off := damagedPlace(t, q, bad)
		wantNamedErr(t, "dreadart", out, rel, " @ "+off+":", zerr)
	})
	t.Run("dspoolrefeed", func(t *testing.T) {
		s, ids, bad, q := nextChunkSite(t)
		out := s.Run(t, "dspoolrefeed", "-o", "dqueue/refeed")
		got := refeedLines(t, s, "dqueue/refeed")
		var want []string
		for _, l := range q {
			if !strings.Contains(l, bad) {
				want = append(want, l)
			}
		}
		if !slices.Equal(sorted(got), sorted(want)) {
			t.Errorf("dspoolrefeed wrote\n%q\nwant the queue lines of the %d intact articles\n%q\n%s", got, len(ids)-1, want, out)
		}
		rel, off := damagedPlace(t, q, bad)
		wantNamedErr(t, "dspoolrefeed", out, rel, " @ "+off+":", zerr)
		if !strings.Contains(out, " 0 file or article gone, 1 damaged,") {
			t.Errorf("the article is not counted as damaged:\n%s", out)
		}
	})
	t.Run("diloadfromspool", func(t *testing.T) {
		s, ids, bad, q := nextChunkSite(t)
		cmd := exec.Command(filepath.Join(s.Bin, "diloadfromspool"), "-Q", "-a")
		cmd.Dir = s.Dir
		cmd.Env = append(os.Environ(), s.Env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("diloadfromspool -Q -a: %v\n%s%s", err, stdout.String(), stderr.String())
		}
		var sout []string
		for _, l := range strings.Split(stdout.String(), "\n") {
			if f := strings.Split(l, "\t"); len(f) > 3 && strings.HasSuffix(f[0], "SOUT") {
				sout = append(sout, f[3])
			}
		}
		if want := others(ids, bad); !slices.Equal(sorted(sout), sorted(want)) {
			t.Errorf("SOUT lines for %q, want %q", sout, want)
		}
		rel, off := damagedPlace(t, q, bad)
		wantNamedErr(t, "diloadfromspool", stderr.String(), rel, "offset "+off+" ", zerr)
	})
}
