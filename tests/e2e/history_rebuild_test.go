package e2e

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/proc"
)

// Tests of diloadfromspool, which makes the history again from the articles on the spool:
// D-562 (spooldirs), D-563 (what could not be written or read), D-564 (names on the command
// line), D-565 and D-566 (damaged spool files). Some use a feeder and the files it wrote,
// others write the spool files themselves (rebuildArt).

// rebuildArt is an article as diablo stores it in a spool file (SpoolArtHdr in lib/defs.h):
// the header, the article (gzipped with gz) and a NUL.
func rebuildArt(text string, gz bool) []byte {
	h := make([]byte, 24)
	h[0], h[1], h[2], h[3], h[4] = 0xff, 0x99, 1, 24, 1
	data := []byte(text)
	store := 24 + len(data) + 1
	if gz {
		h[4] |= 2
		data = gzipBytes(data)
		store = 24 + len(data) // the NUL is not counted here
	}
	o := binary.NativeEndian
	o.PutUint32(h[8:], uint32(strings.Index(text, "\n\n")+1)) // without the empty line
	o.PutUint32(h[12:], uint32(len(text)))
	o.PutUint32(h[16:], uint32(store))
	return append(append(h, data...), 0)
}

// rebuildSplit takes a spool file apart into its articles, as rebuildArt makes them.
func rebuildSplit(t *testing.T, b []byte) (arts [][]byte) {
	t.Helper()
	for len(b) > 0 {
		if len(b) < 24 || b[0] != 0xff || b[1] != 0x99 {
			t.Fatalf("setup: no spool article header after %d articles", len(arts))
		}
		n := int(binary.NativeEndian.Uint32(b[16:]))
		if b[4]&2 != 0 {
			n++
		}
		if n <= 24 || n > len(b) {
			t.Fatalf("setup: article %d has %d bytes, the file has %d more", len(arts)+1, n, len(b))
		}
		arts = append(arts, b[:n:n])
		b = b[n:]
	}
	return arts
}

// rebuildText is the text of a small article for rebuildArt, with the header lines head.
func rebuildText(id string, head ...string) string {
	h := append([]string{"Path: e2e.peer!not-for-mail", "Newsgroups: e2e.test", "Subject: rebuild", "Message-ID: " + id}, head...)
	return strings.Join(h, "\n") + "\n\nbody of " + id + "\n"
}

// rebuildIDs are n new Message-IDs.
func rebuildIDs(t *testing.T, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = msgID(t)
	}
	return ids
}

// rebuildWrite writes a spool file below the site's spool, and its directory.
func rebuildWrite(tb testing.TB, s *Site, name string, arts ...[]byte) {
	tb.Helper()
	name = filepath.Join(s.Dir, "spool", "news", name)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(name, bytes.Join(arts, nil), 0o644); err != nil {
		tb.Fatal(err)
	}
}

// rebuildSlot is the time of a spool directory (minutes, a multiple of 10) about an hour ago.
func rebuildSlot() int64 { return (time.Now().Unix()/60 - 60) / 10 * 10 }

// rebuildRun runs diloadfromspool in the directory dir and returns its standard output, its
// standard error and its exit status (-1 when a signal ended it, or it did not end).
func rebuildRun(t *testing.T, s *Site, dir string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.Bin, "diloadfromspool"), args...)
	return rebuildRunCmd(t, s, dir, cmd)
}

func rebuildRunCmd(t *testing.T, s *Site, dir string, cmd *exec.Cmd) (stdout, stderr string, exit int) {
	t.Helper()
	var o, e bytes.Buffer
	cmd.Dir, cmd.Stderr = dir, &e
	cmd.Env = append(os.Environ(), s.Env...)
	if cmd.Stdout == nil {
		cmd.Stdout = &o
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := time.AfterFunc(60*time.Second, func() { cmd.Process.Kill() })
	err := cmd.Wait()
	stop.Stop()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %v\n%s%s", strings.Join(cmd.Args[1:], " "), err, clip(o.String()), clip(e.String()))
	return o.String(), e.String(), exit
}

// clip shortens a long output for the log.
func clip(s string) string {
	if len(s) > 3000 {
		return s[:3000] + "...\n"
	}
	return s
}

// rebuildFailed are the lines of standard error that report damage.
func rebuildFailed(stderr string) (lines []string) {
	for _, l := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(l, "\tFailed ") {
			lines = append(lines, l)
		}
	}
	return lines
}

// rebuildLookup is what dilookup prints for id from the history file hist, "" if it is not there.
func rebuildLookup(s *Site, hist, id string) string {
	out, err := s.TryRun("dilookup", "-h", hist, id)
	if err != nil {
		return ""
	}
	return out
}

// rebuildStart starts the site's diablo again after shutdown().
func rebuildStart(t *testing.T, s *Site) {
	t.Helper()
	l := listenOn(t, s)
	s.Proc = startOnListener(t, l, proc.Options{
		Path: filepath.Join(s.Bin, "diablo"),
		Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "-b", listenFDArg, "server"},
		Env:  s.Env,
		Dir:  s.Dir,
	}, s)
	t.Cleanup(func() { s.shutdown(t) })
}

// rebuildServed asks the running feeder for the article id. It must come whole: with its
// Message-ID and the last line "body of <id>".
func rebuildServed(t *testing.T, s *Site, id string) (reply string, whole bool) {
	t.Helper()
	p := s.Peer(t)
	defer p.Close()
	p.Strict = false
	code, reply := p.Cmd("ARTICLE %s", id)
	if code != 220 {
		return reply, false
	}
	l := p.ReadDotLines()
	head, _ := splitArticle(l)
	return reply, headerValue(head, "Message-ID") == id && l[len(l)-1] == "body of "+id
}

// rebuildPiece is a part of a spool file: the whole article number art, or a damaged part (-1).
type rebuildPiece struct {
	b   []byte
	art int
}

// rebuildCase is a feeder's spool file whose articles are put together again with damage.
type rebuildCase struct {
	name  string
	conf  map[string]string
	spool string // more lines for spool 00
	sizes []int  // of the bodies
	parts func(arts [][]byte) []rebuildPiece
	at    bool // only the damaged article is left out, not the rest of the file
}

func rebuildWhole(arts [][]byte, from, to int) (p []rebuildPiece) {
	for i := from; i < to; i++ {
		p = append(p, rebuildPiece{arts[i], i})
	}
	return p
}

// rebuildDamage is the usual file: article n (from 0) is damaged by change, the others are whole.
func rebuildDamage(n int, change func(b []byte) []byte) func([][]byte) []rebuildPiece {
	return func(arts [][]byte) []rebuildPiece {
		p := rebuildWhole(arts, 0, len(arts))
		p[n] = rebuildPiece{change(slices.Clone(arts[n])), -1}
		return p
	}
}

func rebuildCut(less int) func([]byte) []byte {
	return func(b []byte) []byte { return b[:len(b)-less] }
}

func rebuildKeep(n int) func([]byte) []byte { return func(b []byte) []byte { return b[:n] } }

// rebuildZero clears b[from:to]; to 0 is the end, and less than 0 counts from there.
func rebuildZero(from, to int) func([]byte) []byte {
	return func(b []byte) []byte {
		if to <= 0 {
			to += len(b)
		}
		clear(b[from:to])
		return b
	}
}

// check feeds the articles to a site, stops it, damages its spool file, puts the history aside
// and makes a new one with diloadfromspool -a -f -F. The whole articles before the damage must be
// in it with the entry the feeder had made, and be served; so must an article in another spool
// file. The damaged article and all behind it (with at: only the damaged one) must have no entry:
// the feeder answers 430 for them, and takes and serves them when they are offered again. The
// damage is one line on standard error, with the file and the offset. The exit status is 0.
func (c rebuildCase) check(t *testing.T) {
	// one spool directory a day, so that a run seldom gets two
	s := NewSite(t, SiteOptions{Config: c.conf, SpoolCtl: "spool 00\n    minfree 1m\n" + c.spool +
		"end\nmetaspool trad\n    spool 00\n    reallocint 1d\nend\nexpire * trad\n"})
	rnd := rand.New(rand.NewSource(1)) // text that gzip cannot make small
	p := s.Peer(t)
	ids := rebuildIDs(t, len(c.sizes))
	sent := make([][]string, len(ids))
	for i, id := range ids {
		var body []string
		for n := 0; n < c.sizes[i]; n += 65 {
			body = append(body, fmt.Sprintf("%016x%016x%016x%016x", rnd.Uint64(), rnd.Uint64(), rnd.Uint64(), rnd.Uint64()))
		}
		p.ExpectCmd(335, "IHAVE %s", id)
		sent[i] = newArticle(id, "e2e.test", "rebuild", append(body, "body of "+id)...)
		p.MustSend(client.Stuff(sent[i]))
		p.ExpectStatus(235, "IHAVE "+id)
	}
	p.ExpectCmd(205, "QUIT")
	s.shutdown(t)
	files := filesBelow(t, filepath.Join(s.Dir, "spool", "news"))
	if len(files) != 1 {
		t.Fatalf("setup: spool files %q, want one", files)
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, "spool", "news", files[0]))
	if err != nil {
		t.Fatal(err)
	}
	arts := rebuildSplit(t, b)
	if len(arts) != len(ids) {
		t.Fatalf("setup: %d articles in the file, want %d", len(arts), len(ids))
	}

	// the new file: where the articles are that must be found, and the beginning of each report
	pieces := rebuildWhole(arts, 0, len(arts))
	if c.parts != nil {
		pieces = c.parts(arts)
	}
	var file [][]byte
	var want []string
	where := map[int]int{}
	off, rest := 0, false
	for _, p := range pieces {
		switch {
		case rest:
		case p.art >= 0:
			where[p.art] = off
		case c.at:
			want = append(want, fmt.Sprintf("\tFailed at offset %d of %s (spool 00): ", off, files[0]))
		default:
			want = append(want, fmt.Sprintf("\tFailed from offset %d of %s (spool 00), the rest of the file is not loaded: ", off, files[0]))
			rest = true
		}
		file = append(file, p.b)
		off += len(p.b)
	}
	rebuildWrite(t, s, files[0], file...)
	other := msgID(t)
	rebuildWrite(t, s, filepath.Join(filepath.Dir(files[0]), "B.7ffe"), rebuildArt(rebuildText(other), false))

	hist := filepath.Join(s.Dir, "dhistory")
	if err := os.Rename(hist, hist+".old"); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-F", hist)
	if exit != 0 {
		t.Errorf("exit status %d, want 0", exit)
	}
	if last := fmt.Sprintf("diload: %d/%d entries loaded (0 duplicate)\n", len(where)+1, len(where)+1); !strings.HasSuffix(stdout, last) {
		t.Errorf("the output does not end with %q", last)
	}
	got := rebuildFailed(stderr)
	if len(got) != len(want) {
		t.Errorf("%d damaged places reported, want %d", len(got), len(want))
	}
	for i := range min(len(got), len(want)) {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("the report is %q, want %q...", got[i], want[i])
		}
	}
	if exit < 0 {
		return
	}
	rebuildStart(t, s)
	if reply, whole := rebuildServed(t, s, other); !whole {
		t.Errorf("the article in the other spool file is not served: %s", reply)
	}
	for i, id := range ids {
		entry := rebuildLookup(s, hist, id)
		reply, whole := rebuildServed(t, s, id)
		if _, ok := where[i]; ok {
			if old := rebuildLookup(s, hist+".old", id); entry != old {
				t.Errorf("article %d: the new history has %q, want %q", i+1, entry, old)
			}
			if !whole {
				t.Errorf("article %d is not served: %s", i+1, reply)
			}
			continue
		}
		if entry != "" || !strings.HasPrefix(reply, "430") {
			t.Errorf("article %d must have no entry: ARTICLE %q, %s", i+1, reply, entry)
		}
		p := s.Peer(t)
		if code, line := p.Cmd("IHAVE %s", id); code != 335 {
			t.Errorf("IHAVE of article %d: %q, want 335", i+1, line)
			p.Close()
			continue
		}
		p.MustSend(client.Stuff(sent[i]))
		p.ExpectStatus(235, "IHAVE "+id)
		p.ExpectCmd(205, "QUIT")
		if reply, whole := rebuildServed(t, s, id); !whole {
			t.Errorf("article %d, taken again, is not served: %s", i+1, reply)
		}
	}
}

// TestHistoryRebuildDamagedArticle (D-565): an article in the middle of a spool file is damaged,
// whole articles follow it. That is so after a crash or kill during a write, when the feeder is
// started again in the same ten minutes and goes on in the same file. Nothing tells for sure where
// the whole ones start (see TestHistoryRebuildArticleInText), so they are not loaded.
func TestHistoryRebuildDamagedArticle(t *testing.T) {
	wire := map[string]string{"wireformat": "on"}
	small := []int{500, 40000, 9000, 9000, 9000}
	for _, c := range []rebuildCase{
		{name: "control", sizes: small},
		{name: "control wireformat", conf: wire, sizes: small},
		{name: "control compressed", spool: "    compresslvl 6\n", sizes: small},
		// its length leads into the next article
		{name: "cut", sizes: small, parts: rebuildDamage(1, rebuildCut(4000))},
		{name: "cut wireformat", conf: wire, sizes: small, parts: rebuildDamage(1, rebuildCut(4000))},
		{name: "cut compressed", spool: "    compresslvl 6\n", sizes: small, parts: rebuildDamage(1, rebuildCut(4000))},
		// its length leads past the end of the file
		{name: "cut early", sizes: []int{500, 200000, 6000, 6000, 6000}, parts: rebuildDamage(1, rebuildKeep(20000))},
		{name: "two cut", sizes: small, parts: func(a [][]byte) []rebuildPiece {
			return []rebuildPiece{{a[0], 0}, {a[1][:len(a[1])-4000], -1}, {a[2][:4096], -1}, {a[3], 3}, {a[4], 4}}
		}},
		{name: "zeros", sizes: small, parts: rebuildDamage(1, rebuildZero(0, 0))},
		{name: "zeros at the start of the file", sizes: small, parts: rebuildDamage(0, rebuildZero(0, 0))},
		{name: "header gone", sizes: small, parts: rebuildDamage(1, rebuildZero(0, 24))},
		{name: "wrong length", sizes: small, parts: rebuildDamage(1, func(b []byte) []byte {
			o := binary.NativeEndian
			o.PutUint32(b[12:], o.Uint32(b[12:])+1000)
			o.PutUint32(b[16:], o.Uint32(b[16:])+1000)
			return b
		})},
		{name: "no NUL", sizes: small, parts: rebuildDamage(1, func(b []byte) []byte {
			b[len(b)-1] = 'x'
			return b
		})},
		// header, length and NUL are right: only this article is left out
		{name: "zeros in the header lines", at: true, sizes: small, parts: rebuildDamage(1, rebuildZero(24, 24+200))},
		{name: "zeros at its end", at: true, sizes: small, parts: rebuildDamage(1, rebuildZero(9000, 0))},
	} {
		t.Run(c.name, c.check)
	}
}

// TestHistoryRebuildCutByFewBytes (D-565): an article lacks 1 to 60 bytes at its end, and another
// one follows, whole or cut off as well. The length of the first can then lead to one of the zeros
// in the spool header of the second and look right. Neither is loaded.
func TestHistoryRebuildCutByFewBytes(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	ids := rebuildIDs(t, 3)
	rel := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
	first := rebuildArt(rebuildText(ids[0]), false)
	next := rebuildArt(rebuildText(ids[2]), false)
	for _, gz := range []bool{false, true} {
		for _, less := range []int{0, 30} { // of the second one
			var wrong []int
			var out string
			for n := 1; n <= 60; n++ {
				art := rebuildArt(rebuildText(ids[1]), gz)
				rebuildWrite(t, s, rel, first, art[:len(art)-n], next[:len(next)-less])
				o, err := s.TryRun("diloadfromspool", "-Q", "-a")
				want := fmt.Sprintf("\tFailed from offset %d of %s (spool 00), the rest of the file is not loaded: ", len(first), rel)
				if err != nil || strings.Count(o, "SOUT\t") != 1 || !strings.Contains(o, ids[0]) || strings.Count(o, "\tFailed ") != 1 || !strings.Contains(o, want) {
					wrong = append(wrong, n)
					out = o
				}
			}
			if len(wrong) > 0 {
				t.Errorf("compressed %v, the next article lacks %d bytes: wrong when the first lacks %v bytes; the last:\n%s", gz, less, wrong, out)
			}
		}
	}
}

// TestHistoryRebuildArticleInText (D-565): the text of an article, which may hold any octet, has
// lines that look like an article of a spool file with its header. They are text, also next to
// damage: only the article around them is loaded when it is whole, and nothing when it is not.
func TestHistoryRebuildArticleInText(t *testing.T) {
	ids := rebuildIDs(t, 4) // before it, the article, the one in its text, behind it
	before := rebuildArt(rebuildText(ids[0]), false)
	behind := rebuildArt(rebuildText(ids[3]), false)
	inner := rebuildArt(rebuildText(ids[2]), false)
	// the article: its text up to the inner one, the inner one, a last line
	outer := rebuildText(ids[1], "Subject: outer")
	start := 24 + len(outer) // of the inner one
	around := rebuildArt(outer+string(inner)+"the last line\n", false)
	// the length of the inner one leads to a zero in the spool header of the next article
	long := slices.Clone(inner[:len(inner)-1])
	binary.NativeEndian.PutUint32(long[12:], uint32(len(long)-24+6))
	binary.NativeEndian.PutUint32(long[16:], uint32(len(long)+7))
	around2 := rebuildArt(outer+string(long), false)
	// the header length is too large, it takes in the inner one
	around3 := slices.Clone(around)
	copy(around3[8:12], around3[12:16])
	// a header line of a lone CR is not the empty line that ends the header in a text spool
	cr := rebuildArt(strings.Replace(rebuildText(ids[3]), "Subject:", "\r\nSubject:", 1), false)
	for _, c := range []struct {
		name  string
		parts [][]byte
		want  []int // of ids
		from  int   // the piece that is reported, -1 for none
	}{
		{"all whole", [][]byte{before, around, behind}, []int{0, 1, 3}, -1},
		{"whole, its length leads to the next", [][]byte{before, around2, behind}, []int{0, 1, 3}, -1},
		{"wrong header length", [][]byte{before, around3, behind}, []int{0, 1, 3}, -1},
		{"header line of a CR", [][]byte{before, cr}, []int{0, 3}, -1},
		{"whole, the next is cut", [][]byte{before, around2, behind[:100]}, []int{0, 1}, 2},
		{"whole, only the header of the next", [][]byte{before, around2, behind[:24]}, []int{0, 1}, 2},
		{"cut behind the inner one", [][]byte{before, around[:start+len(inner)+4], behind}, []int{0}, 1},
		{"cut behind the inner one, the last", [][]byte{before, around[:start+len(inner)]}, []int{0}, 1},
		{"spool header gone", [][]byte{before, append(make([]byte, 24), around[24:]...), behind}, []int{0}, 1},
		{"all before the inner one gone", [][]byte{before, append(make([]byte, start), around[start:]...), behind}, []int{0}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			rel := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
			rebuildWrite(t, s, rel, c.parts...)
			hist := filepath.Join(s.Dir, "new")
			_, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-F", hist)
			if exit != 0 {
				t.Errorf("exit status %d, want 0", exit)
			}
			for i, id := range ids {
				if in := rebuildLookup(s, hist, id) != ""; in != slices.Contains(c.want, i) {
					t.Errorf("article %d in the history: %v, want %v", i, in, !in)
				}
			}
			var want []string
			if c.from >= 0 {
				want = []string{fmt.Sprintf("\tFailed from offset %d of %s (spool 00), the rest of the file is not loaded: ", len(bytes.Join(c.parts[:c.from], nil)), rel)}
			}
			if got := rebuildFailed(stderr); len(got) != len(want) || len(got) == 1 && !strings.HasPrefix(got[0], want[0]) {
				t.Errorf("reported %q, want %q...", got, want)
			}
		})
	}
}

// TestHistoryRebuildCutLastArticle (D-566): the last article of a spool file has no end, as after
// a crash or kill during the write. "rest of a longer one" is a file on an active system: the
// last article was written over one that diablo took back, and it is whole.
func TestHistoryRebuildCutLastArticle(t *testing.T) {
	sizes := []int{500, 6000, 20000}
	for _, c := range []rebuildCase{
		{name: "in the body", sizes: sizes, parts: rebuildDamage(2, rebuildCut(10000))},
		{name: "in the body wireformat", conf: map[string]string{"wireformat": "on"}, sizes: sizes, parts: rebuildDamage(2, rebuildCut(10000))},
		{name: "in the body compressed", spool: "    compresslvl 6\n", sizes: sizes, parts: rebuildDamage(2, rebuildCut(5000))},
		{name: "in the header lines", sizes: sizes, parts: rebuildDamage(2, rebuildKeep(24+100))},
		{name: "in the spool header", sizes: sizes, parts: rebuildDamage(2, rebuildKeep(10))},
		{name: "only the NUL", sizes: sizes, parts: rebuildDamage(2, rebuildCut(1))},
		{name: "only the NUL compressed", spool: "    compresslvl 6\n", sizes: sizes, parts: rebuildDamage(2, rebuildCut(1))},
		// the file has its length, but the last of the data never got to the disk
		{name: "zeros at the end", at: true, sizes: sizes, parts: rebuildDamage(2, rebuildZero(9000, 0))},
		{name: "rest of a longer one", sizes: sizes, parts: rebuildLongerRest},
		{name: "rest of a longer one wireformat", conf: map[string]string{"wireformat": "on"}, sizes: sizes, parts: rebuildLongerRest},
		{name: "rest of a longer one compressed", spool: "    compresslvl 6\n", sizes: sizes, parts: rebuildLongerRest},
	} {
		t.Run(c.name, c.check)
	}
}

// TestHistoryRebuildLongerRest8Bit (D-565): as "rest of a longer one", with an article whose last
// line has the two octets that a spool header starts with, 1 to 23 octets before the NUL, or the
// four octets that every header starts with and one that is no type of a stored article. They are
// text here: the article is whole and must be listed.
func TestHistoryRebuildLongerRest8Bit(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	ids := rebuildIDs(t, 2)
	rel := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
	first := rebuildArt(rebuildText(ids[0]), false)
	ends := []string{"\xff\x99\x01\x18A\n", "\xff\x99\x01\x18\n", "\xff\x99\x01\x18 more text\n"}
	for n := range 22 {
		ends = append(ends, "\xff\x99"+strings.Repeat("a", n)+"\n")
	}
	for _, end := range ends {
		art := rebuildArt(rebuildText(ids[1])+end, false)
		rebuildWrite(t, s, rel, first, art, []byte("the rest of a longer article\n\x00"))
		out, err := s.TryRun("diloadfromspool", "-Q", "-a")
		want := fmt.Sprintf("\tFailed from offset %d of %s (spool 00), the rest of the file is not loaded: ", len(first)+len(art), rel)
		if err != nil || strings.Count(out, "SOUT\t") != 2 || !strings.Contains(out, ids[1]) || strings.Count(out, "\tFailed ") != 1 || !strings.Contains(out, want) {
			t.Errorf("an article that ends with %q: %v, want both articles and one line %q...\n%s", end, err, want, out)
		}
	}
}

// TestHistoryRebuildFeederPlaces (D-562): only a directory where the feeder looks for the articles
// of a spool object is loaded for that object. "in path_spool": spool 01 has spooldirs and the path
// of path_spool, where spool 00 always is too; its articles get entries for spool 01, without a
// duplicate, and spool 00 has nothing to say about them. "taken out" and "5 to 2": spooldirs of
// spool 01 is changed in dspool.ctl after its articles were stored. Those in a directory where the
// feeder does not look any more get no entry, there is one line for each such directory, the exit
// status is 1, and the feeder takes the articles again.
func TestHistoryRebuildFeederPlaces(t *testing.T) {
	ctl := func(path, dirs string) string {
		return "spool 00\n    minfree 1m\nend\nspool 01\n    path " + path + "\n    minfree 1m\n" + dirs +
			"end\nmetaspool m\n    spool 01\nend\nexpire * m\n"
	}
	// two times: with spooldirs 5 and 2 the first has the same N.xx, the second another one
	var slots []int64
	for s := rebuildSlot(); len(slots) < 2; s -= 10 {
		if (s/10%5 == s/10%2) == (len(slots) == 0) {
			slots = append(slots, s)
		}
	}
	for _, c := range []struct {
		name, ctl, below string
		loaded           int // of the two articles
	}{
		{"in path_spool", ctl("@home@/spool/news", "    spooldirs 5\n"), "", 2},
		{"control", ctl("P.01", "    spooldirs 5\n"), "P.01/", 2},
		{"taken out", ctl("P.01", ""), "P.01/", 0},
		{"5 to 2", ctl("P.01", "    spooldirs 2\n"), "P.01/", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ids := rebuildIDs(t, 2)
			var dirs []string // below the spool object
			for _, s := range slots {
				dirs = append(dirs, fmt.Sprintf("N.%02x/D.%08x", s/10%5, s))
			}
			s := NewSite(t, SiteOptions{NoStart: true, SpoolCtl: c.ctl, Setup: func(tb testing.TB, s *Site) {
				for i, d := range dirs {
					rebuildWrite(tb, s, c.below+d+"/B.0001", rebuildArt(rebuildText(ids[i]), false))
				}
				PrimeHostCache(tb, s)
			}})
			hist := filepath.Join(s.Dir, "dhistory")
			for _, args := range [][]string{{"-S", "1"}, {"-a", "-f", "-F", hist}} {
				os.Remove(hist)
				stdout, stderr, exit := rebuildRun(t, s, s.Dir, args...)
				if last := fmt.Sprintf("diload: %d/%d entries loaded (0 duplicate)\n", c.loaded, c.loaded); !strings.HasSuffix(stdout, last) {
					t.Errorf("%q: the output does not end with %q", args, last)
				}
				if n := strings.Count(stderr, "Unable to load "); n != 2-c.loaded || n == 0 && stderr != "" {
					t.Errorf("%q: %d directories reported, want %d: %q", args, n, 2-c.loaded, stderr)
				}
				for _, d := range dirs[c.loaded:] {
					if !strings.Contains(stderr, "Unable to load "+d+" (spool 01): no spool object in dspool.ctl has this directory") {
						t.Errorf("%q: no line for %s", args, d)
					}
				}
				if want := min(1, 2-c.loaded); exit != want {
					t.Errorf("%q: exit status %d, want %d", args, exit, want)
				}
			}
			rebuildStart(t, s)
			testkit.WaitFor(t, testkit.Deadline(), "dhosts.cache", func() bool {
				_, err := os.Stat(filepath.Join(s.Dir, "dhosts.cache"))
				return err == nil
			})
			for i, id := range ids {
				if i < c.loaded {
					if e := rebuildLookup(s, hist, id); !strings.Contains(e, " spool=01 ") {
						t.Errorf("article %d has the entry %q, want one for spool 01", i+1, e)
					}
					if reply, whole := rebuildServed(t, s, id); !whole {
						t.Errorf("article %d is not served: %s", i+1, reply)
					}
					continue
				}
				if e := rebuildLookup(s, hist, id); e != "" {
					t.Errorf("article %d has an entry: %s", i+1, e)
				}
				p := s.Peer(t)
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(client.Stuff(newArticle(id, "e2e.test", "again", "body of "+id)))
				p.ExpectStatus(235, "IHAVE "+id)
				p.ExpectCmd(205, "QUIT")
				if reply, whole := rebuildServed(t, s, id); !whole {
					t.Errorf("article %d, taken again, is not served: %s", i+1, reply)
				}
			}
		})
	}
}

// TestHistoryRebuildHeaderOnly (D-569): in a new history an article with a Bytes: line and without a body
// is header-only, as the feeder marks the articles of a header-only feed (MODE HEADFEED): it answers 430
// to ARTICLE and BODY and gives the header, and the list of -Q says so. All others are whole. That is what
// the feeder had entered, except for two kinds: a whole article with a Bytes: line and an empty body, and
// an article of a header-only feed with a body (a control message, or one empty line).
func TestHistoryRebuildHeaderOnly(t *testing.T) {
	// check asks the feeder for an article of the new history, and looks at its flag in the list of -Q.
	check := func(t *testing.T, p *client.Conn, list, id, flag string, body []string) {
		t.Helper()
		for cmd, ok := range map[string]int{"ARTICLE": 220, "BODY": 222} {
			code, line := p.Cmd("%s %s", cmd, id)
			var got []string
			if code == ok {
				got = p.ReadDotLines()
			}
			if cmd == "ARTICLE" {
				_, got = splitArticle(got)
			}
			if flag == "1" {
				ok = 430
			}
			if code != ok || !slices.Equal(got, body) {
				t.Errorf("%s: %q with the body %q, want %d with %q", cmd, line, got, ok, body)
			}
		}
		p.ExpectCmd(221, "HEAD %s", id)
		if got := headerValue(p.ReadDotLines(), "Message-ID"); got != id {
			t.Errorf("the header has the Message-ID %q, want %q", got, id)
		}
		_, line, _ := strings.Cut(list, "\t"+id+"\t") // groups, distribution, path, flag
		if f := strings.Split(line, "\t"); len(f) < 4 || f[3] != flag {
			t.Errorf("-Q has %.40q for %s, want the flag %s", line, id, flag)
		}
	}
	arts := []struct {
		mode, flag string
		tail       []string // the last header lines, the empty line, the body
	}{
		{"HEADFEED", "1", []string{"Bytes: 812", ""}}, // 11 bytes with the LF
		{"HEADFEED", "1", []string{"Bytes: 1812 20", ""}},
		{"HEADFEED", "0", []string{"Bytes: 812", "", ""}},
		{"HEADFEED", "1", []string{"Control: cancel <none@e2e.test>", "Bytes: 812", ""}},
		{"HEADFEED", "0", []string{"Control: cancel <none@e2e.test>", "Bytes: 812", "", "body"}},
		{"ARTFEED", "0", []string{"Lines: 1", "", "body"}},
		{"ARTFEED", "0", []string{"Lines: 0", ""}},
		{"ARTFEED", "0", []string{"Bytes: 812", "", "1"}},
		{"ARTFEED", "1", []string{"Bytes: 812", ""}},
	}
	for _, c := range []struct{ name, wire, spool string }{
		{"text", "off", ""},
		{"wire format", "on", ""},
		{"compressed", "off", "    compresslvl 6\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": c.wire}, SpoolCtl: "spool 00\n    minfree 1m\n" +
				c.spool + "end\nmetaspool trad\n    spool 00\n    reallocint 1d\nend\nexpire * trad\n"})
			ids := rebuildIDs(t, len(arts))
			p := s.Peer(t)
			for i, a := range arts {
				p.ExpectCmd(250, "MODE %s", a.mode)
				p.ExpectCmd(335, "IHAVE %s", ids[i])
				head, _ := splitArticle(newArticle(ids[i], "e2e.test", "rebuild"))
				p.MustSend(client.Stuff(append(head, a.tail...)))
				p.ExpectStatus(235, "IHAVE "+ids[i])
			}
			p.ExpectCmd(205, "QUIT")
			s.shutdown(t)
			hist := filepath.Join(s.Dir, "dhistory")
			if err := os.Rename(hist, hist+".old"); err != nil {
				t.Fatal(err)
			}
			if _, _, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-F", hist); exit != 0 {
				t.Errorf("exit status %d, want 0", exit)
			}
			list, _, _ := rebuildRun(t, s, s.Dir, "-Q", "-a")
			rebuildStart(t, s)
			p = s.Peer(t)
			p.Strict = false
			for i, a := range arts {
				entry, want := rebuildLookup(s, hist, ids[i]), rebuildLookup(s, hist+".old", ids[i])
				if (a.mode == "HEADFEED") != (a.flag == "1") { // not what the feeder had entered
					want = strings.NewReplacer("ex=32868", "ex=100", "f=H]", "f=]", "ex=100", "ex=32868", "f=]", "f=H]").Replace(want)
				}
				if entry == "" || entry != want {
					t.Errorf("article %d: the new history has %q, want %q", i+1, entry, want)
				}
				_, body := splitArticle(a.tail)
				check(t, p, list, ids[i], a.flag, body)
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
	// What only versions before 7.0 stored: in wire format a bare LF as the empty line, without a body and
	// with one empty line as the body, and in text format CR LF as the empty line (CR CR LF from the peer).
	t.Run("older versions", func(t *testing.T) {
		ends := []struct {
			format    byte // 1: text, 4: wire format
			end, flag string
			body      []string
		}{{4, "\n.\r\n", "1", nil}, {4, "\n\n.\r\n", "0", []string{""}}, {1, "\r\n", "1", nil}}
		s := NewSite(t, SiteOptions{})
		hist, name := filepath.Join(s.Dir, "dhistory"), fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
		ids := rebuildIDs(t, 2*len(ends)) // each plain and gzipped
		arts := make([][]byte, len(ids))
		for i, id := range ids {
			e := ends[i/2]
			head, _, _ := strings.Cut(rebuildText(id, "Bytes: 812"), "\nbody of ")
			if e.format == 4 {
				head = strings.ReplaceAll(head, "\n", "\r\n")
			}
			arts[i] = rebuildArt(head+e.end, i%2 == 1)
			arts[i][4] = arts[i][4]&^1 | e.format
			binary.NativeEndian.PutUint32(arts[i][8:], uint32(len(head)))
		}
		rebuildWrite(t, s, name, arts...)
		rebuildRun(t, s, filepath.Join(s.Dir, "spool", "news"), "-q", "-F", hist, name)
		list, _, _ := rebuildRun(t, s, s.Dir, "-Q", "-a")
		p := s.Peer(t)
		p.Strict = false
		for i, id := range ids {
			e := ends[i/2]
			if l := rebuildLookup(s, hist, id); l == "" || strings.Contains(l, "f=H]") != (e.flag == "1") {
				t.Errorf("article %d: the entry is %q, want the flag %s", i+1, l, e.flag)
			}
			check(t, p, list, id, e.flag, e.body)
		}
		p.ExpectCmd(205, "QUIT")
	})
	// The body is in a bad block of the disk from its first byte on (spoolReadSource), and only the end can be read.
	t.Run("unreadable body", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		id, so := msgID(t), spoolReadShim(t)
		text := rebuildText(id, "Bytes: 812")
		rebuildWrite(t, s, fmt.Sprintf("D.%08x/B.0001", rebuildSlot()), rebuildArt(text, false))
		s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+filepath.Join(t.TempDir(), "mark"),
			fmt.Sprintf("SHIM_AT=%d", 24+strings.Index(text, "\n\n")+1)) // the empty line
		list, stderr, exit := rebuildRun(t, s, s.Dir, "-Q", "-a")
		if exit != 0 || stderr != "" || !strings.Contains(list, "\t"+id+"\te2e.test\t \t \t0\t") {
			t.Errorf("exit status %d, standard error %q, listed %q, want the article as a whole one", exit, stderr, list)
		}
	})
}

// rebuildLongerRest is a file whose last article is followed by the end of a longer one that was in
// its place before.
func rebuildLongerRest(a [][]byte) []rebuildPiece {
	return []rebuildPiece{{a[0], 0}, {a[1], 1}, {a[2][len(a[1]):], -1}}
}

// spoolReadShim builds spoolReadSource, for an AddressSanitizer build with NO_GUARD: a program with
// the malloc() of both ends with a segmentation fault at its start, and AddressSanitizer itself
// finds a read past the end of a buffer.
func spoolReadShim(t *testing.T) string {
	t.Helper()
	if asanBuild() {
		return preloadShim(t, "spoolread", withMark("#define NO_GUARD\n"+spoolReadSource))
	}
	return preloadShim(t, "spoolread", withMark(spoolReadSource))
}

// spoolReadSource is an LD_PRELOAD library: a buffer whose size is a multiple of the page size gets
// a page behind it that cannot be read, so a read past its end ends the program. When a spool file
// (/B.xxxx) is read into such a buffer, it marks that (SHIM_MARK). With NO_GUARD defined it leaves the
// buffers alone, for programs that call realloc().
//
// When byte SHIM_AT of the spool file B.0001 is read, it first cuts the file to SHIM_CUT bytes, as the
// feeder cuts off an article that it has taken back. Without SHIM_CUT that byte is in a bad block of
// the disk: each read over it (SHIM_ONCE: the first) gives EIO, nothing of the bytes before it (as on
// ZFS and FreeBSD). The first is marked.
const spoolReadSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/mman.h>
#include <sys/types.h>
/*FDPATH*/
/*MARK*/
#ifndef MAP_ANON
#define MAP_ANON MAP_ANONYMOUS
#endif
#define SLOTS 64
static char *base[SLOTS];
static size_t size[SLOTS];

#ifndef NO_GUARD
void *
malloc(size_t len)
{
    static void *(*real)(size_t);
    size_t page = (size_t)getpagesize();
    int i;

    for (i = 0; len >= page && len % page == 0 && i < SLOTS; ++i) {
	char *p;

	if (base[i] != NULL)
	    continue;
	p = mmap(NULL, len + page, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANON, -1, 0);
	if (p == (char *)MAP_FAILED || mprotect(p + len, page, PROT_NONE) != 0)
	    return NULL;
	size[i] = len;
	return base[i] = p;
    }
    if (real == NULL)
	real = (void *(*)(size_t))dlsym(RTLD_NEXT, "malloc");
    return real(len);
}

void
free(void *p)
{
    static void (*real)(void *);
    int i;

    for (i = 0; p != NULL && i < SLOTS; ++i) {
	if (base[i] == p) {
	    base[i] = NULL;
	    munmap(p, size[i] + (size_t)getpagesize());
	    return;
	}
    }
    if (real == NULL)
	real = (void (*)(void *))dlsym(RTLD_NEXT, "free");
    real(p);
}
#endif

static void
guarded(int fd, char *buf)
{
    char path[4096];
    int i;

    for (i = 0; i < SLOTS; ++i) {
	if (base[i] == NULL || buf < base[i] || buf >= base[i] + size[i])
	    continue;
	path[0] = 0;
	fdpath(fd, path, sizeof(path));
	if (strstr(path, "/B.") != NULL)
	    shim_mark("guard page behind %s", path);
	return;
    }
}

static int
bad(int fd, long long off, size_t len)
{
    static int done;
    const char *at = getenv("SHIM_AT");
    const char *cut = getenv("SHIM_CUT");
    const char *run = getenv("SHIM_RUN");
    char path[4096];

    if (at == NULL || off > atoll(at) || off + (long long)len <= atoll(at))
	return 0;
    fdpath(fd, path, sizeof(path));
    if (strstr(path, "/B.0001") == NULL)
	return 0;
    if (!done++)
	shim_mark("bad place: %d", cut ? truncate(path, (off_t)atoll(cut)) : run ? system(run) : 0);
    else if (getenv("SHIM_ONCE") != NULL)
	return 0;
    errno = EIO;
    return cut == NULL && run == NULL;
}

ssize_t
read(int fd, void *buf, size_t len)
{
    ssize_t (*real)(int, void *, size_t) = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");

    return bad(fd, (long long)lseek(fd, 0, SEEK_CUR), len) ? -1 : real(fd, buf, len);
}

ssize_t
pread(int fd, void *buf, size_t len, off_t off)
{
    ssize_t (*real)(int, void *, size_t, off_t) =
	(ssize_t (*)(int, void *, size_t, off_t))dlsym(RTLD_NEXT, "pread");

    guarded(fd, buf);
    return bad(fd, (long long)off, len) ? -1 : real(fd, buf, len, off);
}

#ifdef __GLIBC__
ssize_t
pread64(int fd, void *buf, size_t len, off64_t off)
{
    ssize_t (*real)(int, void *, size_t, off64_t) =
	(ssize_t (*)(int, void *, size_t, off64_t))dlsym(RTLD_NEXT, "pread64");

    guarded(fd, buf);
    return bad(fd, (long long)off, len) ? -1 : real(fd, buf, len, off);
}

/* called instead of the two above with _FORTIFY_SOURCE=3 (Ubuntu's default) */
ssize_t
__pread_chk(int fd, void *buf, size_t len, off_t off, size_t buflen)
{
    (void)buflen;
    return pread(fd, buf, len, off);
}

ssize_t
__pread64_chk(int fd, void *buf, size_t len, off64_t off, size_t buflen)
{
    (void)buflen;
    return pread64(fd, buf, len, off);
}
#endif
`

// TestHistoryRebuildReadsInsideFile (D-566): a spool file that ends with the last byte of a page,
// in the middle of an article. Nothing after the end of the file may be read. A file of the old
// format is read whole, and a read past that buffer ends the program (spoolReadSource). Of the
// present format only parts are read, and asking for one past the end of the file gives exit
// status 1. The article before the cut one is found, the cut one is reported.
func TestHistoryRebuildReadsInsideFile(t *testing.T) {
	so := spoolReadShim(t)
	page := os.Getpagesize()
	long := []string{"X-Long: " + strings.Repeat("x", 3000), "X-Longer: " + strings.Repeat("y", 3000)}
	old := func(id string, head ...string) []byte { return append([]byte(rebuildText(id, head...)), 0) }
	for _, c := range []struct {
		name   string
		art    func(id string, head ...string) []byte
		keep   func(b []byte) int // of the second article
		oldFmt bool
	}{
		{"1 byte of the spool header", func(id string, h ...string) []byte { return rebuildArt(rebuildText(id, h...), false) },
			func(b []byte) int { return 1 }, false},
		{"23 bytes of the spool header", func(id string, h ...string) []byte { return rebuildArt(rebuildText(id, h...), false) },
			func(b []byte) int { return 23 }, false},
		{"header lines", func(id string, h ...string) []byte { return rebuildArt(rebuildText(id, h...), false) },
			func(b []byte) int { return bytes.Index(b, []byte("X-Long: ")) + 20 }, false},
		{"compressed", func(id string, h ...string) []byte { return rebuildArt(rebuildText(id, h...), true) },
			func(b []byte) int { return 40 }, false},
		{"old format, body", old, func(b []byte) int { return len(b) - 5 }, true},
		{"old format, Message-ID", old, func(b []byte) int { return bytes.Index(b, []byte("Message-ID:")) + 9 }, true},
		{"old format, Newsgroups", old, func(b []byte) int { return bytes.Index(b, []byte("Newsgroups:")) + 11 }, true},
		{"old format, Lines", old, func(b []byte) int { return bytes.Index(b, []byte("Lines: 1")) + 8 }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			mark := filepath.Join(t.TempDir(), "mark")
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark)
			ids := rebuildIDs(t, 2)
			second := c.art(ids[1], append([]string{"Lines: 1"}, long...)...)
			second = second[:c.keep(second)]
			// the first article is as long as it takes for the file to end with a page
			fill := func(n int) []byte {
				text := strings.TrimSuffix(rebuildText(ids[0]), "\n") + strings.Repeat("z", n) + "\n"
				if c.oldFmt {
					return append([]byte(text), 0)
				}
				return rebuildArt(text, false)
			}
			rest := (len(fill(0)) + len(second)) % page
			first := fill((page - rest) % page)
			rel := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
			rebuildWrite(t, s, rel, first, second)
			if n := len(first) + len(second); n%page != 0 {
				t.Fatalf("setup: the file has %d bytes, not whole pages", n)
			}
			stdout, stderr, exit := rebuildRun(t, s, s.Dir, "-Q", "-a")
			if c.oldFmt && !asanBuild() && len(shimMarked(mark, "guard page behind ")) == 0 {
				t.Fatalf("setup: no page that cannot be read was put behind %s", rel)
			}
			if exit != 0 {
				t.Fatalf("exit status %d, want 0", exit)
			}
			if !strings.Contains(stdout, fmt.Sprintf("SOUT\t%s\t0,%d\t%s\t", rel, len(first)-1, ids[0])) || strings.Count(stdout, "SOUT\t") != 1 {
				t.Errorf("the first article is not listed, or not alone")
			}
			want := fmt.Sprintf("\tFailed from offset %d of %s (spool 00), the rest of the file is not loaded: ", len(first), rel)
			if c.oldFmt {
				want = fmt.Sprintf("\tFailed at offset %d of %s (spool 00): ", len(first), rel)
			}
			if f := rebuildFailed(stderr); len(f) != 1 || !strings.HasPrefix(f[0], want) {
				t.Errorf("reported %q, want one line %q...", f, want)
			}
		})
	}
}

// TestHistoryRebuildFileCut (D-570): while diloadfromspool reads a spool file, the feeder cuts its
// last article off, or a bad block of the disk is found there (spoolReadSource). The article before it
// and the one of the next file are found. The last one is not: one line says so, and the exit status
// is 1. In front of a bad block, an article that ends as a cut one can (TestHistoryRebuildCutAndReadError)
// is not loaded either. When only one read ahead fails, every article is found and the exit status is 0.
func TestHistoryRebuildFileCut(t *testing.T) {
	so := spoolReadShim(t)
	fill := make([]byte, 2000)
	rand.New(rand.NewSource(1)).Read(fill) // text that gzip cannot make small
	long := []string{fmt.Sprintf("X-Fill: %x", fill)}
	for _, c := range []struct {
		name string
		head []string // more header lines
		gz   bool
		data bool   // it happens at the text of the last article, not at its spool header
		end  string // more text
	}{
		{"behind a short article", nil, false, false, ""},
		{"behind a short compressed article", nil, true, false, ""},
		{"behind a long article", long, false, false, ""},
		{"behind a long compressed article", long, true, false, ""},
		{"behind text like a spool header", nil, false, false, "\xff\x99\x01\x18\x01\n"},
		{"behind such text after a NUL", nil, false, false, "\x00\xff\x99\x01\x18\x01\n"},
		{"behind text without a newline at the end", nil, false, false, "x"},
		{"in the header lines", nil, false, true, ""},
		{"in the compressed data", nil, true, true, ""},
	} {
		for _, how := range []string{"cut", "read error"} {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				s := NewSite(t, SiteOptions{NoStart: true})
				mark := filepath.Join(t.TempDir(), "mark")
				ids := rebuildIDs(t, 3)
				dir := fmt.Sprintf("D.%08x/", rebuildSlot())
				var arts [][]byte
				var size []int
				for _, id := range ids {
					text := rebuildText(id, c.head...) + c.end
					arts, size = append(arts, rebuildArt(text, c.gz)), append(size, 24+len(text))
				}
				at, from, what := len(arts[0]), len(arts[0]), "cannot read the article header: "
				found := map[int]string{0: "B.0001", 2: "B.0002"}
				if how == "read error" && c.end != "" {
					from, what, found = 0, "cannot tell whether the article is whole: ", map[int]string{2: "B.0002"}
				}
				failed := fmt.Sprintf("\tFailed from offset %d of %sB.0001 (spool 00), the rest of the file is not loaded: %s", from, dir, what)
				if c.data {
					failed = fmt.Sprintf("\tFailed at offset %d of %sB.0001 (spool 00): cannot read the article: ", at, dir)
					at += 24
				}
				s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, fmt.Sprintf("SHIM_AT=%d", at))
				why := " error" // "Input/output error" or "I/O error"
				if how == "cut" {
					s.Env = append(s.Env, fmt.Sprintf("SHIM_CUT=%d", len(arts[0])))
					why = ": the file got shorter"
				}
				hist := filepath.Join(s.Dir, "new")
				for i, args := range [][]string{{"-Q", "-a"}, {"-a", "-F", hist}} {
					rebuildWrite(t, s, dir+"B.0001", arts[0], arts[1])
					rebuildWrite(t, s, dir+"B.0002", arts[2])
					stdout, stderr, exit := rebuildRun(t, s, s.Dir, args...)
					if n := len(shimMarked(mark, "bad place: 0")); n != i+1 {
						t.Fatalf("setup: the place was read in %d runs, want %d", n, i+1)
					}
					if exit != 1 {
						t.Errorf("%s: exit status %d, want 1", args[0], exit)
					}
					if f := rebuildFailed(stderr); len(f) != 1 || !strings.HasPrefix(f[0], failed) || !strings.HasSuffix(f[0], why) {
						t.Errorf("%s: reported %q, want one line %q...%q", args[0], f, failed, why)
					}
					if i == 0 {
						for j, name := range found {
							if l := fmt.Sprintf("SOUT\t%s%s\t0,%d\t%s\t", dir, name, size[j], ids[j]); !strings.Contains(stdout, l) {
								t.Errorf("article %d is not listed as %q", j+1, l)
							}
						}
						if n := strings.Count(stdout, "SOUT\t"); n != len(found) {
							t.Errorf("%d articles are listed, want %d", n, len(found))
						}
					}
				}
				for i, id := range ids {
					entry := rebuildLookup(s, hist, id)
					if found[i] == "" {
						if entry != "" {
							t.Errorf("article %d is in the history: %s", i+1, entry)
						}
					} else if e := fmt.Sprintf(" off=0 len=%d ", size[i]); !strings.Contains(entry, e) {
						t.Errorf("article %d: the history has %q, want %q", i+1, entry, e)
					}
				}
				if how == "read error" && !c.data {
					s.Env = append(s.Env, "SHIM_ONCE=1")
					if stdout, stderr, exit := rebuildRun(t, s, s.Dir, "-Q", "-a"); strings.Count(stdout, "SOUT\t") != 3 || exit != 0 || stderr != "" || len(shimMarked(mark, "bad place: 0")) != 3 {
						t.Errorf("one read error: exit status %d, standard error %q, listed %q, want all three", exit, stderr, stdout)
					}
				}
			})
		}
	}
}

// TestHistoryRebuildCutAndReadError (D-565, D-570): the length of an article that lacks 1 to 24 bytes leads
// into the spool header of the next one, and a read there fails, once or each time, or the file is cut one
// byte behind that place (spoolReadSource). As without it (TestHistoryRebuildCutByFewBytes) neither is
// loaded, which one line says. When the read fails each time and a NUL stands where the first one should
// end, the line has the error, and the exit status is 1, else 0.
func TestHistoryRebuildCutAndReadError(t *testing.T) {
	so := spoolReadShim(t)
	for _, how := range []string{"SHIM_ONCE", "SHIM_ALWAYS", "SHIM_CUT"} {
		t.Run(how, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			mark := filepath.Join(t.TempDir(), "mark")
			ids := rebuildIDs(t, 3)
			dir := fmt.Sprintf("D.%08x/", rebuildSlot())
			first := rebuildArt(rebuildText(ids[0]), false)
			next := rebuildArt(rebuildText(ids[1], "X-Fill: "+strings.Repeat("x", 2500)), false) // a newline before a zero in each of its lengths
			rebuildWrite(t, s, dir+"B.0002", rebuildArt(rebuildText(ids[2]), false))
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, fmt.Sprintf("SHIM_AT=%d", len(first)), fmt.Sprintf("%s=%d", how, len(first)+1))
			failed := fmt.Sprintf("\tFailed from offset 0 of %sB.0001 (spool 00), the rest of the file is not loaded: ", dir)
			for n := 1; n <= 24; n++ {
				copy(next[5:], map[bool]string{true: "x\n"}[n > 6]) // 6-CUR did not clear these bytes
				want, what, end := 0, "the article is cut off", "the article is cut off"
				if next[n-1] != 0 {
					what, end = "no NUL after the article", "no NUL after the article"
				} else if how == "SHIM_ALWAYS" {
					want, what, end = 1, "cannot tell whether the article is whole: ", " error"
				}
				hist := filepath.Join(s.Dir, fmt.Sprint("new", n))
				for i, args := range [][]string{{"-Q", "-a"}, {"-a", "-F", hist}} {
					rebuildWrite(t, s, dir+"B.0001", first[:len(first)-n], next)
					stdout, stderr, exit := rebuildRun(t, s, s.Dir, args...)
					if f := rebuildFailed(stderr); exit != want || len(f) != 1 || !strings.HasPrefix(f[0], failed+what) || !strings.HasSuffix(f[0], end) {
						t.Errorf("%d bytes less, %s: exit status %d, reported %q, want %d and one line %q...%q", n, args[0], exit, f, want, failed+what, end)
					}
					if m := len(shimMarked(mark, "bad place: 0")); m != 2*n-1+i {
						t.Fatalf("setup: the place was read in %d runs, want %d", m, 2*n-1+i)
					}
					if i == 0 && (strings.Count(stdout, "SOUT\t") != 1 || !strings.Contains(stdout, ids[2])) {
						t.Errorf("%d bytes less: listed %q, want only %s", n, stdout, ids[2])
					}
				}
				for i, id := range ids {
					if entry := rebuildLookup(s, hist, id); (entry != "") != (i == 2) {
						t.Errorf("%d bytes less: the new history has %q for article %d", n, entry, i+1)
					}
				}
			}
		})
	}
}

// TestHistoryRebuildArticleTakenBack (D-570): when two peers send the same article at the same time,
// the feeder takes the second copy back, and writes the next article over it or cuts the file off
// there. A history that diloadfromspool makes before that can get the entry of this copy. The next
// run finds the other copy and must put its place into the entry: the feeder does not find the article
// at the old one. The same when the length of an entry is wrong, or when the copy has lost its end.
// An entry whose article is still at its place stays (it has a NUL in a line before its Message-ID),
// also in a file of the old format, without spool headers. The article is not at its place when
// another one there has its Message-ID in a line of the body.
func TestHistoryRebuildArticleTakenBack(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, later []string // the articles in B.0001 at the first run and after it
	}{
		{"longer article there", []string{"first", "back"}, []string{"first", "longer"}},
		{"article of the same length there", []string{"first", "back"}, []string{"first", "same"}},
		{"cut off", []string{"first", "back"}, []string{"first"}},
		{"file gone", []string{"first", "back"}, nil},
		{"still there", []string{"first", "back"}, []string{"first", "back"}},
		{"old format, still there", []string{"old"}, []string{"old"}},
		{"old format, its ID in a body there", []string{"old"}, []string{"quote"}},
		{"its ID in a body there, header length too large", []string{"first", "back"}, []string{"first", "long"}},
		{"end lost", []string{"first", "back"}, []string{"first", "lost"}},
		{"wrong length", []string{"first", "longer"}, []string{"first", "same"}},
	} {
		for _, gz := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gzip %v", c.name, gz), func(t *testing.T) {
				ids := rebuildIDs(t, 3)
				id := map[string]string{"first": ids[0], "back": ids[1], "old": ids[1], "good": ids[1], "lost": ids[1],
					"same": ids[2], "longer": ids[2], "quote": ids[2], "long": ids[2]}
				text := map[string]string{
					"back":  strings.Replace(rebuildText(ids[1]), "Subject: r", "Subject: \x00", 1),
					"old":   "Message-ID: " + ids[1] + "\nLines: 1\n\nbody of " + ids[1] + "\n",
					"quote": "Message-ID: " + ids[2] + "\nLines: 2\n\nMessage-ID: " + ids[1] + "\nbody of " + ids[2] + "\n",
					"long":  strings.Replace(rebuildText(ids[2]), "\n\n", "\n\nMessage-ID: "+ids[1]+"\n", 1),
				}
				for name := range id { // all have the same length, but these two
					n := 1000 + map[string]int{"good": 50, "longer": 100}[name]
					if text[name] == "" {
						text[name] = rebuildText(id[name])
					}
					text[name] = strings.Replace(text[name], "\n\n", "\nX-Fill: "+strings.Repeat("x", n-9-len(text[name]))+"\n\n", 1)
				}
				s := NewSite(t, SiteOptions{NoStart: true, Setup: PrimeHostCache})
				dir := fmt.Sprintf("D.%08x/", rebuildSlot())
				hist := filepath.Join(s.Dir, "dhistory")
				os.Remove(hist)
				var want map[string]string // the entries of the articles that are in the spool
				run := func(loaded string, args []string, files ...[]string) {
					t.Helper()
					want = make(map[string]string)
					lost := 0                              // articles without their end, reported with two lines
					for i := len(files) - 1; i >= 0; i-- { // the entry of the first file counts
						name, off := fmt.Sprintf("%sB.%04x", dir, i+1), 0
						var arts [][]byte
						for _, a := range files[i] {
							b, size := rebuildArt(text[a], gz), 24+len(text[a])
							switch a {
							case "old", "quote":
								b, size = append([]byte(text[a]), 0), len(text[a])
							case "long":
								binary.NativeEndian.PutUint32(b[8:], uint32(len(text[a])-1))
							}
							if a == "lost" {
								clear(b[len(b)-20:])
								lost++
							} else {
								want[id[a]] = fmt.Sprintf("[%s off=%d len=%d", name, off, size)
							}
							arts = append(arts, b)
							off += len(b)
						}
						rebuildWrite(t, s, name, arts...)
						if arts == nil {
							os.Remove(filepath.Join(s.Dir, "spool", "news", name))
						}
					}
					stdout, stderr, exit := rebuildRun(t, s, s.Dir, append(args, "-a", "-q", "-F", hist)...)
					if exit != 0 || strings.Count(stderr, "\n") != 2*lost || !strings.Contains(stdout, "diload: "+loaded) {
						t.Errorf("exit status %d, %q, %q, want %d lines and %q", exit, stderr, stdout, 2*lost, loaded)
					}
					for id, w := range want {
						f := strings.Fields(rebuildLookup(s, hist, id) + " x x x x x x x")
						if e := strings.Join([]string{f[0], f[5], f[6]}, " "); e != w {
							t.Errorf("%s has the entry %q, want %q", id, e, w)
						}
					}
				}
				run("", []string{"-f"}, c.before)
				again := []string{"-f", "-u"}
				if gz {
					again = nil // on a history as diablo has it open
				}
				run("", again, c.later, []string{"good"})
				run("0/", again, c.later, []string{"good"})
				rebuildStart(t, s)
				for id := range want {
					if reply, whole := rebuildServed(t, s, id); !whole {
						t.Errorf("%s is not served: %s", id, reply)
					}
				}
			})
		}
	}
}

// TestHistoryRebuildCommentBeforeID (D-570): the feeder takes the Message-ID of an article from the
// first "<" of its line on, so also behind a comment. A run that finds a second copy of such an
// article, one without a body from a header-only feed, leaves the entry of the first copy as it is,
// and the feeder still serves that one with its body.
func TestHistoryRebuildCommentBeforeID(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	id, hist := msgID(t), filepath.Join(s.Dir, "dhistory")
	p := s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle("(a comment) "+id, "e2e.test", "comment", "body of "+id)))
	p.ExpectStatus(235, "IHAVE "+id)
	p.ExpectCmd(205, "QUIT")
	s.shutdown(t)
	entry := rebuildLookup(s, hist, id)
	head, _, _ := strings.Cut(rebuildText(id, "Bytes: 812"), "body of ")
	name := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
	rebuildWrite(t, s, name, rebuildArt(head, false))
	stdout, stderr, exit := rebuildRun(t, s, filepath.Join(s.Dir, "spool", "news"), "-q", "-F", hist, name)
	if exit != 0 || stderr != "" || !strings.Contains(stdout, "diload: 0/1 entries loaded (1 duplicate)") {
		t.Errorf("exit status %d, %q, %q, want one duplicate", exit, stderr, stdout)
	}
	if e := rebuildLookup(s, hist, id); e == "" || e != entry {
		t.Errorf("the entry is %q, want %q", e, entry)
	}
	rebuildStart(t, s)
	p = s.Peer(t)
	p.ExpectCmd(220, "ARTICLE %s", id)
	if l := p.ReadDotLines(); l[len(l)-1] != "body of "+id {
		t.Errorf("the article is served without its body: %q", l)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestHistoryRebuildEntryChanged (D-570): while a run looks at the place of an entry whose article was
// taken back, another program changes the history (spoolReadSource). When another run has given the
// entry the place of its copy, that one stays, and this run counts a duplicate. When the entry is
// gone, this run adds one. Before, it took the place of the other run, or counted an entry that it
// had not written.
func TestHistoryRebuildEntryChanged(t *testing.T) {
	so := preloadShim(t, "changed", withMark("#define NO_GUARD\n"+spoolReadSource))
	for _, c := range []struct {
		name, run, last string
		file            int // the entry in the end
	}{
		{"by another run", "LD_PRELOAD= LD_PRELOAD_64= %[1]s/diloadfromspool -q -F %[2]s %[3]sB.0002 >/dev/null", "0/1 entries loaded (1 duplicate)", 2},
		{"gone", "cat %[2]s.empty 1<>%[2]s", "1/1 entries loaded (0 duplicate)", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Setup: PrimeHostCache})
			ids := rebuildIDs(t, 2)
			dir, hist := fmt.Sprintf("D.%08x/", rebuildSlot()), filepath.Join(s.Dir, "dhistory")
			os.Remove(hist)
			rebuildRun(t, s, s.Dir, "-a", "-q", "-F", hist+".empty")
			rebuildWrite(t, s, dir+"B.0001", rebuildArt(rebuildText(ids[0]), false))
			rebuildRun(t, s, s.Dir, "-a", "-q", "-F", hist)
			rebuildWrite(t, s, dir+"B.0001", rebuildArt(rebuildText(ids[1], "X-Fill: x"), false))
			for i := 2; i <= 3; i++ {
				rebuildWrite(t, s, fmt.Sprintf("%sB.%04x", dir, i), rebuildArt(rebuildText(ids[0]), false))
			}
			mark, env := filepath.Join(t.TempDir(), "mark"), s.Env
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, "SHIM_AT=0", "SHIM_RUN="+fmt.Sprintf(c.run, s.Bin, hist, dir))
			stdout, stderr, exit := rebuildRun(t, s, filepath.Join(s.Dir, "spool", "news"), "-q", "-F", hist, dir+"B.0003")
			s.Env = env
			if n := len(shimMarked(mark, "bad place: 0")); n != 1 {
				t.Fatalf("setup: the other program has run %d times, want 1", n)
			}
			if exit != 0 || stderr != "" || !strings.HasSuffix(stdout, "diload: "+c.last+"\n") {
				t.Errorf("exit status %d, %q, %q, want %q", exit, stderr, stdout, c.last)
			}
			if entry, want := rebuildLookup(s, hist, ids[0]), fmt.Sprintf("[%sB.%04x ", dir, c.file); !strings.Contains(entry, want) {
				t.Errorf("the entry is %q, want %q in it", entry, want)
			}
			rebuildStart(t, s)
			if reply, whole := rebuildServed(t, s, ids[0]); !whole {
				t.Errorf("the article is not served: %s", reply)
			}
		})
	}
}

// TestHistoryRebuildOldFormat (D-565, D-566): a spool file of the old format has no headers, only
// a NUL after each article. Its whole articles are found as before, also behind zeros or a damaged
// one, and the zeros are one damaged place and not an article each. A file that begins with zeros
// is not taken for one of the old format, and nothing of it is loaded. One that begins with a header
// name as long as the first read of the program (24 bytes), or longer, is.
func TestHistoryRebuildOldFormat(t *testing.T) {
	art := func(id string) []byte { return append([]byte(rebuildText(id, "Lines: 1")), 0) }
	zeros := make([]byte, 5000)
	name := func(n int) func([][]byte) []rebuildPiece {
		return func(a [][]byte) []rebuildPiece {
			a[0] = append([]byte(strings.Repeat("X", n)+": 1\n"), a[0]...)
			return rebuildWhole(a, 0, 2)
		}
	}
	for _, c := range []struct {
		name  string
		parts func(a [][]byte) []rebuildPiece
	}{
		{"control", func(a [][]byte) []rebuildPiece { return rebuildWhole(a, 0, 3) }},
		{"zeros between", func(a [][]byte) []rebuildPiece {
			return []rebuildPiece{{a[0], 0}, {zeros, -1}, {a[1], 1}, {a[2], 2}}
		}},
		{"31 tabs before the number of Lines", func(a [][]byte) []rebuildPiece {
			return []rebuildPiece{{a[0], 0}, {bytes.Replace(a[1], []byte("Lines: 1"), []byte("Lines:"+strings.Repeat("\t", 31)+"1"), 1), 1}, {a[2], 2}}
		}},
		{"fewer lines than Lines says", func(a [][]byte) []rebuildPiece {
			return []rebuildPiece{{a[0], 0}, {bytes.Replace(a[1], []byte("Lines: 1"), []byte("Lines: 2"), 1), 1}, {a[2], 2}}
		}},
		{"more lines than Lines says", rebuildDamage(1, func(b []byte) []byte { return append(b[:len(b)-1], "one more\n\x00"...) })},
		{"no Message-ID", rebuildDamage(1, func(b []byte) []byte { return bytes.Replace(b, []byte("Message-ID"), []byte("Message-XX"), 1) })},
		{"cut", rebuildDamage(2, rebuildCut(5))},
		{"only zeros", func(a [][]byte) []rebuildPiece { return []rebuildPiece{{zeros, -1}} }},
		{"zeros first", func(a [][]byte) []rebuildPiece { return []rebuildPiece{{zeros, -1}, {a[0], -1}, {a[1], -1}} }},
		{"first header name of 23 characters", name(23)},
		{"first header name of 24 characters", name(24)},
		{"first header name of 1024 characters", name(1024)},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			ids := rebuildIDs(t, 3)
			rel := fmt.Sprintf("D.%08x/B.0001", rebuildSlot())
			var file [][]byte
			var want []string
			where := map[int]int{}
			off := 0
			size := map[int]int{}
			for _, p := range c.parts([][]byte{art(ids[0]), art(ids[1]), art(ids[2])}) {
				if p.art >= 0 {
					where[p.art] = off
					size[p.art] = len(p.b) - 1
				} else if p.b[0] == 0 && off == 0 {
					want = append(want, fmt.Sprintf("\tFailed from offset 0 of %s (spool 00), the rest of the file is not loaded: ", rel))
				} else if file == nil || file[0][0] != 0 {
					want = append(want, fmt.Sprintf("\tFailed at offset %d of %s (spool 00): ", off, rel))
				}
				file = append(file, p.b)
				off += len(p.b)
			}
			rebuildWrite(t, s, rel, file...)
			hist := filepath.Join(s.Dir, "new")
			stdout, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-F", hist)
			if exit != 0 {
				t.Errorf("exit status %d, want 0", exit)
			}
			if last := fmt.Sprintf("diload: %d/%d entries loaded (0 duplicate)\n", len(where), len(where)); !strings.HasSuffix(stdout, last) {
				t.Errorf("the output does not end with %q", last)
			}
			got := rebuildFailed(stderr)
			if len(got) != len(want) || (len(want) == 1 && !strings.HasPrefix(got[0], want[0])) {
				t.Errorf("reported %q, want %q...", got, want)
			}
			for i, id := range ids {
				entry := rebuildLookup(s, hist, id)
				at, ok := where[i]
				if e := fmt.Sprintf(" off=%d len=%d f=]", at, size[i]); ok && !strings.Contains(entry, e) {
					t.Errorf("article %d: the history has %q, want %q", i+1, entry, e)
				} else if !ok && entry != "" {
					t.Errorf("article %d is in the history: %s", i+1, entry)
				}
			}
		})
	}
}

// rebuildSpools has the spool objects 00, 03 (in P.03) and 04 (in P.04, with spooldirs 5).
const rebuildSpools = `spool 00
    minfree 1m
end
spool 03
    path P.03
    minfree 1m
end
spool 04
    path P.04
    spooldirs 5
    minfree 1m
end
metaspool m0
    spool 00
end
metaspool m3
    spool 03
end
metaspool m4
    spool 04
end
expire e2e.three m3
expire e2e.four m4
expire * m0
`

// rebuildSpoolsSite is a site with rebuildSpools, not started, and one article in each spool
// object; spool 04 has a second one in the directory of ten minutes before, below another
// N.xx. It returns the Message-IDs and the names of the spool files, by "00", "03", "04", "04b".
func rebuildSpoolsSite(t *testing.T) (s *Site, ids, files map[string]string) {
	t.Helper()
	slot := rebuildSlot()
	dir := fmt.Sprintf("D.%08x", slot)
	files = map[string]string{
		"00":  dir + "/B.0001",
		"03":  "P.03/" + dir + "/B.0003",
		"04":  fmt.Sprintf("P.04/N.%02x/%s/B.0004", slot/10%5, dir),
		"04b": fmt.Sprintf("P.04/N.%02x/D.%08x/B.0005", (slot/10-1)%5, slot-10),
	}
	ids = map[string]string{}
	s = NewSite(t, SiteOptions{NoStart: true, SpoolCtl: rebuildSpools, Setup: func(tb testing.TB, s *Site) {
		for k, f := range files {
			ids[k] = msgID(tb)
			rebuildWrite(tb, s, f, rebuildArt(rebuildText(ids[k]), false))
		}
	}})
	return s, ids, files
}

// TestHistoryRebuildSpooldirs (D-562): a spool object with spooldirs has its directories below
// N.xx. diloadfromspool -a, -S and -Q -a find the articles there, and -tb and -te apply to
// them; dreadart then finds each article through the new history.
func TestHistoryRebuildSpooldirs(t *testing.T) {
	s, ids, files := rebuildSpoolsSite(t)
	hist := filepath.Join(s.Dir, "dhistory")
	day := filepath.Base(filepath.Dir(files["04"]))
	for _, c := range []struct {
		name string
		args []string
		want []string
	}{
		{"all", []string{"-a", "-f", "-F", hist}, []string{"00", "03", "04", "04b"}},
		{"one object", []string{"-S", "4"}, []string{"04", "04b"}},
		{"one object without spooldirs", []string{"-S", "3"}, []string{"03"}},
		{"a time", []string{"-S", "4", "-tb", day, "-te", day}, []string{"04"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(hist)
			stdout, stderr, exit := rebuildRun(t, s, s.Dir, c.args...)
			if exit != 0 || stderr != "" {
				t.Errorf("exit status %d, standard error %q", exit, stderr)
			}
			if last := fmt.Sprintf("diload: %d/%d entries loaded (0 duplicate)\n", len(c.want), len(c.want)); !strings.HasSuffix(stdout, last) {
				t.Errorf("the output does not end with %q", last)
			}
			for k, id := range ids {
				out, err := s.TryRun("dreadart", id)
				if found := err == nil && strings.Contains(out, "body of "+id); found != slices.Contains(c.want, k) {
					t.Errorf("article in %s found: %v, want %v: %s", files[k], found, !found, rebuildLookup(s, hist, id))
				}
			}
		})
	}
	stdout, _, exit := rebuildRun(t, s, s.Dir, "-Q", "-a")
	for k, id := range ids {
		if want := fmt.Sprintf("SOUT\t%s\t0,", files[k]); exit != 0 || !strings.Contains(stdout, want) || !strings.Contains(stdout, id) {
			t.Errorf("diloadfromspool -Q -a (exit status %d) has no line %q...", exit, want)
		}
	}
}

// TestHistoryRebuildTimes (D-603): the spool directories that -tb and -te take for a time. It is
// local time; of an hour that comes twice, -tb takes the first one and -te the last. -tb then goes
// back by two times the longest reallocint, that of m1 or the 10 minutes of m0, and 9 minutes. With
// a time that does not exist, or a start after the end, nothing is listed and no history is made.
func TestHistoryRebuildTimes(t *testing.T) {
	const chicago, noon = "CST6CDT,M3.2.0,M11.1.0", "-tb 202612251210 -te 202612251210"
	ctl := func(reallocint string) string {
		return "spool 00\n    minfree 1m\nend\nmetaspool m0\n    spool 00\nend\nmetaspool m1\n    spool 00\n    reallocint " + reallocint + "\nend\nexpire * m0\n"
	}
	s := NewSite(t, SiteOptions{NoStart: true, SpoolCtl: ctl("10m"), Setup: func(tb testing.TB, s *Site) {
		for _, d := range strings.Fields("07011630 07011640 07011700 07011710 11010550 11010640 11010720 11010740 12251000 12251010 12251140 12251150 12251210 12251220") {
			at, err := time.Parse("200601021504", "2026"+d)
			if err != nil {
				tb.Fatal(err)
			}
			rebuildWrite(tb, s, fmt.Sprintf("D.%08x/B.0001", at.Unix()/60), rebuildArt(rebuildText(msgID(tb)), false))
		}
	}})
	for _, c := range []struct{ name, zone, reallocint, args, want string }{
		{"summer time", chicago, "10m", "-tb 202607011205 -te 202607011205", "07011640 07011700"},
		{"winter time in Dublin", "IST-1GMT0,M10.5.0,M3.5.0/1", "10m", noon, "12251150 12251210"},
		{"summer time 25 hours ahead", "XST11XDT-14,M3.2.0,M11.1.0", "10m", "-tb 202607020705 -te 202607020705", "07011640 07011700"},
		{"an hour that comes twice", chicago, "10m", "-tb 202611010130 -te 202611010130", "11010640 11010720"},
		{"the same in the east", "EST-10EDT,M3.2.0,M11.1.0/18", "10m", "-tb 202611011730 -te 202611011730", "11010640 11010720"},
		{"a day that comes twice", "XST11XDT-14,M3.2.0,M11.1.0", "10m", "-tb 202610312020 -te 202610312020", "11010550 11010640 11010720"},
		{"a skipped start", chicago, "10m", "-tb 202603080230", "There is no such local time: 202603080230\n"},
		{"a skipped end", "CST6CDT,M3.1.0,M11.1.0", "10m", "-te 202603010230", "There is no such local time: 202603010230\n"},
		{"30 February", "UTC0", "10m", "-tb 202602301210", "There is no such local time: 202602301210\n"},
		{"start after the end", "UTC0", "10m", "-tb 202612251220 -te 202612251210", "The time of -tb is after the time of -te\n"},
		{"start after an end of 0", "UTC0", "10m", "-tb D.00000010 -te D.00000000", "The time of -tb is after the time of -te\n"},
		{"an end of 0", "UTC0", "10m", "-v -te 197001010000", "earliest to D.00000000"},
		{"reallocint 5m", "UTC0", "5m", noon, "12251150 12251210"},
		{"reallocint 1h", "UTC0", "1h", noon, "12251010 12251140 12251150 12251210"},
		{"reallocint 12500d", "UTC0", "12500d", noon, "07011630 07011640 07011700 07011710 11010550 11010640 11010720 11010740 12251000 12251010 12251140 12251150 12251210"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.WriteFile(t, "dspool.ctl", ctl(c.reallocint))
			env := s.Env
			defer func() { s.Env = env }()
			s.Env = append(s.Env[:len(env):len(env)], "TZ="+c.zone)
			args := append(strings.Fields(c.args), "-a")
			stdout, got, exit := rebuildRun(t, s, s.Dir, append(args, "-Q")...)
			failed := got != ""
			for _, l := range strings.Split(stdout, "\n") {
				var d int64
				if _, err := fmt.Sscanf(l, "SOUT D.%x/", &d); err == nil {
					got += " " + time.Unix(d*60, 0).UTC().Format("01021504")
				} else if _, dirs, ok := strings.Cut(l, "Scanning directories from "); ok {
					got += " " + dirs
				}
			}
			if got = strings.TrimPrefix(got, " "); got != c.want || exit != map[bool]int{false: 0, true: 1}[failed] {
				t.Errorf("exit status %d, got %q, want %q", exit, got, c.want)
			}
			if failed {
				_, _, exit = rebuildRun(t, s, s.Dir, args...)
				if _, err := os.Stat(filepath.Join(s.Dir, "dhistory")); exit != 1 || err == nil {
					t.Errorf("without -Q: exit status %d, want 1 and no history", exit)
				}
			}
		})
	}
}

// TestHistoryRebuildNamedDirectory (D-564): a spool directory or file named on the command line,
// without -S. The entry must have the spool object that the directory belongs to, so that
// dreadart finds the article. When no spool object has the directory, or not the one of -S, or -S
// does not name one that is in dspool.ctl, nothing is written, also not for the good names before.
func TestHistoryRebuildNamedDirectory(t *testing.T) {
	s, ids, files := rebuildSpoolsSite(t)
	hist := filepath.Join(s.Dir, "dhistory")
	spool := filepath.Join(s.Dir, "spool", "news")
	dir := func(k string) string { return filepath.Dir(files[k]) }
	below := func(k, top string) string { return strings.TrimPrefix(files[k], top+"/") }
	dbelow := func(k, top string) string { return strings.TrimPrefix(dir(k), top+"/") }
	for _, c := range []struct {
		name string
		cwd  string // below the spool
		args []string
		want []string
	}{
		{"spool 00 directory", "", []string{dir("00")}, []string{"00"}},
		{"spool 00 file", "", []string{files["00"]}, []string{"00"}},
		{"spool 03 with -S 3", "P.03", []string{"-S", "3", dbelow("03", "P.03")}, []string{"03"}},
		{"spool 03 with -S 3 and times", "", []string{"-S", "3", "-tb", dbelow("03", "P.03"), "-te", dbelow("03", "P.03")}, []string{"03"}},
		{"spool 03 directory", "P.03", []string{dbelow("03", "P.03")}, []string{"03"}},
		{"spool 03 file", "P.03", []string{below("03", "P.03")}, []string{"03"}},
		{"spooldirs directories", "P.04", []string{dbelow("04", "P.04"), dbelow("04b", "P.04")}, []string{"04", "04b"}},
		{"spooldirs file", "P.04", []string{below("04b", "P.04")}, []string{"04b"}},
		{"spooldirs, in N.xx", filepath.Dir(dir("04")), []string{filepath.Base(dir("04"))}, []string{"04"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(hist)
			_, stderr, exit := rebuildRun(t, s, filepath.Join(spool, c.cwd), c.args...)
			if exit != 0 || stderr != "" {
				t.Errorf("exit status %d, standard error %q", exit, stderr)
			}
			for k, id := range ids {
				out, err := s.TryRun("dreadart", id)
				if found := err == nil && strings.Contains(out, "body of "+id); found != slices.Contains(c.want, k) {
					t.Errorf("article in %s found: %v, want %v: %s", files[k], found, !found, rebuildLookup(s, hist, id))
				}
			}
		})
	}

	// a copy of a spool directory that is not where a spool object has it
	name := filepath.Base(dir("03"))
	other := filepath.Join(s.Dir, "copy")
	if err := os.MkdirAll(filepath.Join(other, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, name, "B.0003"), rebuildArt(rebuildText(ids["03"]), false), 0o644); err != nil {
		t.Fatal(err)
	}
	wrong := "N.07/" + name // spool 00 has no spooldirs, the feeder never looks there
	if err := os.MkdirAll(filepath.Join(spool, wrong), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, cwd string
		args      []string
		want      []string // in the one line on standard error
	}{
		{"no object has it", other, []string{name}, []string{"Unable to load " + name + ": no spool object", "-S <object> -tb " + name + " -te " + name}},
		{"no object has the file", other, []string{name + "/B.0003"}, []string{"Unable to load " + name + "/B.0003: no spool object", "-S <object> -tb " + name + " -te " + name}},
		{"the second name", spool, []string{dir("00"), wrong}, []string{"Unable to load " + wrong + ": no spool object"}},
		{"-S of another object", spool, []string{"-S", "3", dir("00")}, []string{"Unable to load " + dir("00") + ": spool object 03 in dspool.ctl does not have this directory."}},
		{"-S of no object", spool, []string{"-S", "7", dir("00")}, []string{"no spool object 7 in dspool.ctl"}},
		{"-S 65539", spool, []string{"-S", "65539", dir("00")}, []string{`-S needs the number of a spool object`, `"65539"`}},
		{"-S99999999999999999999", spool, []string{"-S99999999999999999999"}, []string{`-S needs the number of a spool object`}},
		{"-S x", spool, []string{"-S", "x", dir("00")}, []string{`-S needs the number of a spool object`, `"x"`}},
		{"-S 3x", spool, []string{"-S", "3x", dir("00")}, []string{`-S needs the number of a spool object`, `"3x"`}},
		{"-S -1", spool, []string{"-S", "-1", dir("00")}, []string{`-S needs the number of a spool object`, `"-1"`}},
		{"-S with an empty argument", spool, []string{"-a", "-S", ""}, []string{`-S needs the number of a spool object`}},
		{"-S without an argument", spool, []string{"-a", "-S"}, []string{`-S needs the number of a spool object`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(hist)
			_, stderr, exit := rebuildRun(t, s, c.cwd, c.args...)
			if exit != 1 {
				t.Errorf("exit status %d, want 1", exit)
			}
			for _, w := range c.want {
				if !strings.Contains(stderr, w) {
					t.Errorf("standard error does not say %q", w)
				}
			}
			if strings.Count(stderr, "\n") != 1 {
				t.Errorf("standard error has not one line: %q", stderr)
			}
			if _, err := os.Stat(hist); err == nil {
				t.Errorf("a history was written: %s", rebuildLookup(s, hist, ids["03"]))
			}
		})
	}
}

// TestHistoryRebuildHistoryNotWritten (D-563): the new history cannot be written. The run must say
// which file and why, and exit 1; it must not say that all entries are loaded. "no room for the
// entries" is a file size limit in place of a full disk. "hash table" is an error when the table
// of a -f run is written at the end. "list" is -Q with its output on a full device: the run stops
// at the first write that fails.
func TestHistoryRebuildHistoryNotWritten(t *testing.T) {
	const n = 1500 // more than the limit below takes, also in a shell that counts it in 1024-byte blocks
	slot := rebuildSlot()
	s := NewSite(t, SiteOptions{NoStart: true, Setup: func(tb testing.TB, s *Site) {
		var arts [][]byte
		for range n {
			arts = append(arts, rebuildArt(rebuildText(msgID(tb)), false))
		}
		rebuildWrite(tb, s, fmt.Sprintf("D.%08x/B.0001", slot), arts...)
	}})
	hist := filepath.Join(s.Dir, "new")
	done := fmt.Sprintf("diload: %d/%d entries loaded (0 duplicate)", n, n)
	prog := filepath.Join(s.Bin, "diloadfromspool")
	// Keep the table at 16 KiB so the limit stops a record, not the table.
	hsize := "4k"
	if os.Getenv("E2E_HISTORYINDEX") == "64" {
		hsize = "2k"
	}
	limited := func(blocks string, args ...string) *exec.Cmd { // blocks of 512 bytes
		return exec.Command("sh", append([]string{"-c", `trap '' XFSZ; ulimit -f "$0" || exit 99; exec "$@"`, blocks, prog}, args...)...)
	}
	for _, c := range []struct {
		name, blocks, reason string
		args                 []string
	}{
		{"control", "2048", "", []string{"-f"}},
		{"no room for the entries", "48", "File too large", []string{"-f"}},
		{"no room for the entries without -f", "48", "File too large", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(hist)
			stdout, stderr, exit := rebuildRunCmd(t, s, s.Dir, limited(c.blocks, append(c.args, "-a", "-q", "-h", hsize, "-F", hist)...))
			if c.reason == "" {
				if exit != 0 || !strings.Contains(stdout, done) {
					t.Fatalf("exit status %d", exit)
				}
				return
			}
			if exit != 1 {
				t.Errorf("exit status %d, want 1", exit)
			}
			if strings.Contains(stdout, "entries loaded") {
				t.Errorf("the run says that the entries are loaded")
			}
			if !strings.Contains(stderr, " to "+hist+": "+c.reason) {
				t.Errorf("standard error does not name %s and %q", hist, c.reason)
			}
		})
	}
	t.Run("hash table", func(t *testing.T) {
		so := preloadShim(t, "fsyncfail", fsyncFailSource)
		os.Remove(hist)
		if _, _, exit := rebuildRun(t, s, s.Dir, "-n", "-a", "-q", "-F", hist); exit != 0 {
			t.Fatalf("setup: exit status %d", exit)
		}
		env := s.Env
		defer func() { s.Env = env }()
		s.Env = append(slices.Clone(env), lockFaultEnv(so), "FSYNCFAIL_FILE="+hist)
		_, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-q", "-f", "-u", "-F", hist)
		if low := strings.ToLower(stderr); exit != 1 || !strings.Contains(stderr, "hash table of "+hist+": ") ||
			!strings.Contains(low, "i/o error") && !strings.Contains(low, "input/output error") {
			t.Errorf("exit status %d, want 1 and the file and the error on standard error", exit)
		}
	})
	t.Run("list", func(t *testing.T) {
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skip("no /dev/full")
		}
		defer full.Close()
		// a damaged file in the next directory: its report shows that the run got there
		later := fmt.Sprintf("D.%08x", slot+10)
		rebuildWrite(t, s, later+"/B.0002", rebuildArt(rebuildText(msgID(t)), false)[:100])
		if _, stderr, exit := rebuildRun(t, s, s.Dir, "-Q", "-a"); exit != 0 || !strings.Contains(stderr, later) {
			t.Fatalf("setup: exit status %d, and no report of %s", exit, later)
		}
		cmd := exec.Command(prog, "-Q", "-a")
		cmd.Stdout = full
		_, stderr, exit := rebuildRunCmd(t, s, s.Dir, cmd)
		if exit != 1 || !strings.Contains(stderr, "No space left on device") {
			t.Errorf("exit status %d, want 1 and the error on standard error", exit)
		}
		if strings.Contains(stderr, later) {
			t.Errorf("the run goes on after the first failed write")
		}
	})
}

// TestHistoryRebuildUnreadable (D-563): a part of the spool cannot be read. The rest is loaded, the
// run says what is missing, and exits 1. A directory that is gone (dexpire may run at the same
// time) is no error. "names" are names on the command line that cannot be loaded.
func TestHistoryRebuildUnreadable(t *testing.T) {
	s, ids, files := rebuildSpoolsSite(t)
	hist := filepath.Join(s.Dir, "new")
	spool := filepath.Join(s.Dir, "spool", "news")
	dir03 := filepath.Base(filepath.Dir(files["03"]))
	check := func(t *testing.T, stderr string, exit, want int, say string, loaded ...string) {
		t.Helper()
		if exit != want {
			t.Errorf("exit status %d, want %d", exit, want)
		}
		if !strings.Contains(stderr, say) {
			t.Errorf("standard error does not say %q", say)
		}
		for k, id := range ids {
			if in := rebuildLookup(s, hist, id) != ""; in != slices.Contains(loaded, k) {
				t.Errorf("article in %s loaded: %v, want %v", files[k], in, !in)
			}
		}
	}
	for _, c := range []struct {
		name, mode, fail string
		extra            []string
		exit             int
		say              string
	}{
		{"opendir of a spool directory", "open", dir03, nil, 1, "Unable to read " + dir03 + " (spool 03): "},
		{"readdir of a spool directory", "read", dir03, nil, 1, "Unable to read " + dir03 + " (spool 03): "},
		{"spool directory gone", "open", dir03, []string{"DIRFAIL_ERRNO=ENOENT"}, 0, dir03 + " (spool 03)"},
		{"opendir of the spool object", "open", ".", nil, 1, "P.03 (spool 03): "},
	} {
		t.Run(c.name, func(t *testing.T) {
			so := preloadShim(t, "dirfail", dirFailSource)
			os.Remove(hist)
			env := s.Env
			defer func() { s.Env = env }()
			mark := filepath.Join(t.TempDir(), "dirfail")
			s.Env = dirFailEnv(env, so, mark, c.mode, c.fail, c.extra...)
			_, stderr, exit := rebuildRun(t, s, s.Dir, "-S", "3", "-F", hist)
			s.Env = env
			if b, err := os.ReadFile(mark); err != nil || len(b) == 0 {
				t.Fatalf("the fault was never hit (%v)", err)
			}
			check(t, stderr, exit, c.exit, c.say)
		})
	}
	t.Run("spool file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read every file")
		}
		f := filepath.Join(spool, files["04"])
		if err := os.Chmod(f, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(f, 0o644)
		os.Remove(hist)
		_, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-F", hist)
		check(t, stderr, exit, 1, "Unable to read "+strings.TrimPrefix(files["04"], "P.04/")+" (spool 04): ", "00", "03", "04b")
	})
	t.Run("spool object", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can enter every directory")
		}
		f := filepath.Join(spool, "P.03")
		if err := os.Chmod(f, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(f, 0o755)
		os.Remove(hist)
		_, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-F", hist)
		check(t, stderr, exit, 1, "Unable to read P.03 (spool 03): ", "00", "04", "04b")
	})
	t.Run("empty spool file", func(t *testing.T) { // no error: a file is new until its first article is written
		empty := filepath.Join(filepath.Dir(files["00"]), "B.0009")
		rebuildWrite(t, s, empty)
		defer os.Remove(filepath.Join(spool, empty))
		os.Remove(hist)
		_, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-F", hist)
		check(t, stderr, exit, 0, "", "00", "03", "04", "04b")
		if stderr != "" {
			t.Errorf("standard error: %q", stderr)
		}
	})
	t.Run("names", func(t *testing.T) {
		os.Remove(hist)
		_, stderr, exit := rebuildRun(t, s, spool, "-F", hist, "D.00000010", "P.03", filepath.Dir(files["00"]))
		check(t, stderr, exit, 1, "D.00000010", "00")
		if !strings.Contains(stderr, "P.03") {
			t.Errorf("standard error does not name P.03")
		}
	})
}
