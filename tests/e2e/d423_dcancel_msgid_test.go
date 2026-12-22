package e2e

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// spoolRec is one article record of a spool file: data[off:end] is its spool header, the article
// (or its gzip member) and the terminator.
type spoolRec struct{ off, end int }

// spoolRecs splits a spool file into its article records.
func spoolRecs(tb testing.TB, data []byte) []spoolRec {
	tb.Helper()
	var recs []spoolRec
	for off := 0; off < len(data); {
		if len(data)-off < 24 || data[off] != 0xff || data[off+1] != 0x99 {
			tb.Fatalf("no spool article header at %d", off)
		}
		n := int(binary.NativeEndian.Uint32(data[off+16:])) // StoreLen
		if data[off+4]&0x02 != 0 {                          // STORETYPE_GZIP: the terminator follows StoreLen
			n++
		}
		if n < 24 || off+n > len(data) {
			tb.Fatalf("spool record at %d: length %d, file %d bytes", off, n, len(data))
		}
		recs = append(recs, spoolRec{off, off + n})
		off += n
	}
	return recs
}

// recHead returns the header block of the article of record r (ArtHdrLen bytes after the spool
// header), uncompressed.
func recHead(tb testing.TB, data []byte, r spoolRec) string {
	tb.Helper()
	rec := data[r.off:r.end]
	headLen := int(rec[3])
	hdrLen := int(binary.NativeEndian.Uint32(rec[8:]))
	art := rec[headLen : len(rec)-1]
	if rec[4]&0x02 != 0 {
		zr, err := gzip.NewReader(bytes.NewReader(art))
		if err != nil {
			tb.Fatal(err)
		}
		if art, err = io.ReadAll(zr); err != nil {
			tb.Fatal(err)
		}
	}
	if hdrLen > len(art) {
		tb.Fatalf("spool record at %d: ArtHdrLen %d, article %d bytes", r.off, hdrLen, len(art))
	}
	return string(art[:hdrLen])
}

// onlySpoolFile returns the one spool article file (B.*) of the site.
func onlySpoolFile(tb testing.TB, s *Site) string {
	tb.Helper()
	var files []string
	filepath.WalkDir(filepath.Join(s.Dir, "spool"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "B.") {
			files = append(files, p)
		}
		return nil
	})
	if len(files) != 1 {
		tb.Fatalf("spool article files: %q, want one", files)
	}
	return files[0]
}

// idOfLen returns a Message-ID of n bytes, the angle brackets included.
func idOfLen(tb testing.TB, n int) string {
	tb.Helper()
	const dom = "@e2e.test>"
	if n < len(dom)+2 {
		tb.Fatalf("no Message-ID of %d bytes", n)
	}
	return "<" + strings.Repeat("m", n-len(dom)-1) + dom
}

// feedLines offers each article (its lines) to s with IHAVE from PeerIP, in one connection: the
// articles go to one spool file, in this order.
func feedLines(tb testing.TB, s *Site, ids []string, arts [][]string) {
	tb.Helper()
	p := s.Peer(tb)
	for i, id := range ids {
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(arts[i]))
		p.ExpectStatus(235, "IHAVE "+id)
	}
	p.ExpectCmd(205, "QUIT")
}

// msgIDLastArticle returns the lines of an article for e2e.test whose last header is its
// Message-ID.
func msgIDLastArticle(id, subject string) []string {
	return []string{"Path: e2e.peer!not-for-mail", "From: e2e@example.invalid", "Newsgroups: e2e.test",
		"Subject: " + subject, "Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"),
		"Message-ID: " + id, "", "body of " + id}
}

// TestDcancelSpoolMessageIDPlace (D-423): dcancel -s rewrites a spool file and reads the
// Message-ID of each article in it. Its buffer starts with the 24-byte spool header, but the scan
// was bounded by the length of the article's header block alone, from the start of the buffer:
// the last 24 bytes or so of the block were never looked at, and a header line at the start of
// the block (after the spool header's NUL padding) was not found either. With the Message-ID
// header last, a short id ended in "Cannot find Message-ID header!" and a longer one in
// "Invalid Message-ID header!" (the '>' fell after the bound); the same with the Message-ID
// header first, or followed only by a short header. The rewrite then stopped, no article of the
// file was removed and dcancel exited 1.
//
// Each case stores three articles in one spool file, the tail one with its Message-ID header
// in the place named, and removes that one with dcancel -s: exit 0, the file is the old one less
// the tail record (the others byte-identical), STAT of the tail one is no longer 223 and the
// second retained article still reads as itself. The old bound was 23 bytes of id for CRLF lines
// (wireformat on) and 24 for LF lines: both lengths and one more are cases. "gzip" is a
// compressed spool object (LF lines).
func TestDcancelSpoolMessageIDPlace(t *testing.T) {
	for _, f := range []struct {
		name string
		conf map[string]string
		ctl  string
		eol  string
	}{
		{"lf", nil, "", "\n"},
		{"crlf", map[string]string{"wireformat": "on"}, "", "\r\n"},
		{"gzip", nil, compressedSpoolCtl, "\n"},
	} {
		// the longest id the old scan missed with the Message-ID header last: its line
		// (12 + n + EOL bytes) had to be at least 38 bytes long
		bound := 26 - len(f.eol) - 1
		date := "Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700")
		for _, c := range []struct {
			name  string
			idLen int // 0: a long id from msgID
			art   func(id string) []string
		}{
			{"last-short", 12, nil},
			{"last-at-old-bound", bound, nil},
			{"last-above-old-bound", bound + 1, nil},
			{"last-long", 0, nil},
			{"first", 12, func(id string) []string {
				return []string{"Message-ID: " + id, "Path: e2e.peer!not-for-mail", "From: e2e@example.invalid",
					"Newsgroups: e2e.test", "Subject: first", date, "", "body of " + id}
			}},
			{"before-short-header", 0, func(id string) []string {
				return []string{"Path: e2e.peer!not-for-mail", "From: e2e@example.invalid", "Newsgroups: e2e.test",
					"Subject: near the end", date, "Message-ID: " + id, "Keywords: k", "", "body of " + id}
			}},
		} {
			t.Run(f.name+"/"+c.name, func(t *testing.T) {
				s := NewSite(t, SiteOptions{Config: f.conf, SpoolCtl: f.ctl})
				id := msgID(t)
				if c.idLen > 0 {
					id = idOfLen(t, c.idLen)
				}
				target := msgIDLastArticle(id, c.name)
				if c.art != nil {
					target = c.art(id)
				}
				ids := []string{msgID(t), msgID(t), id}
				feedLines(t, s, ids, [][]string{
					newArticle(ids[0], "e2e.test", "neighbour", "body of "+ids[0]),
					newArticle(ids[1], "e2e.test", "neighbour", "body of "+ids[1]),
					target,
				})

				file := onlySpoolFile(t, s)
				old, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				recs := spoolRecs(t, old)
				if len(recs) != 3 {
					t.Fatalf("%s: %d article records, want 3", file, len(recs))
				}
				// the stored header block has the Message-ID header in the place the case names
				hb := recHead(t, old, recs[2])
				line := "Message-ID: " + id + f.eol
				switch {
				case c.name == "first":
					if !strings.HasPrefix(hb, line) {
						t.Fatalf("stored header block does not start with %q:\n%q", line, hb)
					}
				case c.name == "before-short-header":
					if !strings.HasSuffix(hb, line+"Keywords: k"+f.eol) {
						t.Fatalf("stored header block does not end with %q and Keywords:\n%q", line, hb)
					}
				default:
					if !strings.HasSuffix(hb, line) {
						t.Fatalf("stored header block does not end with %q:\n%q", line, hb)
					}
				}

				out, code := dcancelStatus(t, s, id+"\n", "-s")
				t.Logf("dcancel -s %s (%d bytes; exit %d):\n%s", id, len(id), code, out)
				if code != 0 || strings.Contains(out, "Message-ID header") {
					t.Errorf("dcancel -s with the Message-ID header %s: exit %d, want 0 and no Message-ID error", c.name, code)
				}
				now, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				want := old[:recs[2].off]
				if !bytes.Equal(now, want) {
					t.Errorf("%s after dcancel -s: %d bytes, want the old file less the tail record (%d bytes; was %d)",
						file, len(now), len(want), len(old))
				}

				p := s.Peer(t)
				if code, line := p.Cmd("STAT %s", id); code == 223 {
					t.Errorf("STAT of the removed article: %d %s", code, line)
				}
				p.ExpectCmd(220, "ARTICLE %s", ids[1])
				if body := p.ReadDotLines(); !containsLine(body, "body of "+ids[1]) {
					t.Errorf("ARTICLE %s after dcancel -s: %q", ids[1], body)
				}
				p.ExpectCmd(205, "QUIT")
			})
		}
	}
}

// TestDnocemSpoolMessageIDLast (D-423): dnocem -Q -h -s for a notice that lists an article stored
// with a short Message-ID last in its header, in the final spool record: dcancel -s removes
// it without moving retained articles. dnocem reports "spool: 1 to dcancel -s", exits 0 and the notice leaves the
// queue. Before, dcancel -s stopped with "Cannot find Message-ID header!", and the notice stayed
// queued (exit 1) and was worked again on every later run.
func TestDnocemSpoolMessageIDLast(t *testing.T) {
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	id := idOfLen(t, 20)
	ids := []string{msgID(t), msgID(t), id}
	feedLines(t, s, ids, [][]string{
		newArticle(ids[0], "e2e.test", "neighbour", "body of "+ids[0]),
		newArticle(ids[1], "e2e.test", "neighbour", "body of "+ids[1]),
		msgIDLastArticle(id, "listed"),
	})
	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
		nocemText(nocemFields{}, id+" e2e.test")))), 0o640); err != nil {
		t.Fatal(err)
	}
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
	if code != 0 || !strings.Contains(out, "spool: 1 to dcancel -s") || strings.Contains(out, "Message-ID header") {
		t.Errorf("dnocem -Q -h -s: exit %d, want 0, \"spool: 1 to dcancel -s\" and no Message-ID error", code)
	}
	if exists(path) {
		t.Errorf("the notice is still queued")
	}
	if spoolHas(t, s, "body of "+id) {
		t.Errorf("the spool still has the listed article %s", id)
	}
	for _, other := range []string{ids[0], ids[1]} {
		if !spoolHas(t, s, "body of "+other) {
			t.Errorf("the spool lost %s, which the notice does not list", other)
		}
	}
}

// TestDnocemSpoolRefusalKeepsNotice: a valid queued notice targets the middle
// of a spool file. History cancellation succeeds, physical removal fails,
// and the caller returns failure and retains the notice for a later retry.
func TestDnocemSpoolRefusalKeepsNotice(t *testing.T) {
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 3)
	file := onlySpoolFile(t, s)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if recs := spoolRecs(t, before); len(recs) != 3 {
		t.Fatalf("spool has %d records, want 3", len(recs))
	}
	dir, path := queueFeederNotice(t, s, k, "feeder-refusal", "spool-refusal", ids[1])
	notice, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
	want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s, which failed (exit 1)"
	if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "Refusing to rewrite") {
		t.Errorf("middle-record removal: exit %d, want 1, offset refusal and %q:\n%s", code, want, out)
	}
	if !strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") {
		t.Errorf("refused removal reported physical changes:\n%s", out)
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, before) {
		t.Errorf("refused caller operation changed spool bytes: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, notice) {
		t.Errorf("failed operation did not retain the unchanged notice: %v", err)
	}
	if g := generalLog(s); !strings.Contains(g, want) {
		t.Errorf("general log has no failed-spool summary:\n%s", g)
	}
	expectArticle(t, s, ids[1], 430) // the successful history cancellation stays in effect
	for _, id := range []string{ids[0], ids[2]} {
		p := s.Peer(t)
		p.ExpectCmd(220, "ARTICLE %s", id)
		lines := p.ReadDotLines()
		if !containsLine(lines, "Message-ID: "+id) || !containsLine(lines, "body of "+id) {
			t.Errorf("retained article %s returned another article: %q", id, lines)
		}
		p.ExpectCmd(205, "QUIT")
	}
}

// TestDcancelSpoolHeaderLengthPastRecord (D-423): the scan for the Message-ID stays within the
// bytes dcancel read. The last article of a spool file gets a spool header whose ArtHdrLen
// (0x7fffffff) claims more than its record holds, and no Message-ID header (its name changed in
// place): dcancel -s, rewriting the file for the last article, stops at that article with
// "Cannot find Message-ID header!", exit 1, and the file stays as it was. Before, that scan was
// bounded by ArtHdrLen alone and went on past the end of the record.
func TestDcancelSpoolHeaderLengthPastRecord(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 3)
	file := onlySpoolFile(t, s)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	recs := spoolRecs(t, b)
	if len(recs) != 3 {
		t.Fatalf("%s: %d article records, want 3", file, len(recs))
	}
	r := recs[2]
	at := bytes.Index(b[r.off:r.end], []byte("\nMessage-ID: "+ids[2]))
	if at < 0 {
		t.Fatalf("no Message-ID header of %s in its record", ids[2])
	}
	copy(b[r.off+at+1:], "Message-Xx:")
	binary.NativeEndian.PutUint32(b[r.off+8:], 0x7fffffff) // ArtHdrLen
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := dcancelStatus(t, s, ids[2]+"\n", "-s")
	t.Logf("dcancel -s (exit %d):\n%s", code, out)
	if code != 1 || !strings.Contains(out, "Cannot find Message-ID header!") {
		t.Errorf("dcancel -s with an ArtHdrLen past the record and no Message-ID: exit %d, want 1 and \"Cannot find Message-ID header!\"", code)
	}
	now, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(now, b) {
		t.Errorf("%s changed though the rewrite stopped", file)
	}
}
