package e2e

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// transitConfig is what the feeder needs to read a wire format body directly into the article
// buffer; the article limit is 1 MiB.
var transitConfig = map[string]string{
	"wireformat":       "on",
	"feederarttypes":   "off",
	"feederbuffersize": "1m",
	"feedermaxartsize": "1m",
}

// TestTransitWireBuffer pipelines large and small articles over one feeder connection, which
// keeps its article buffer between them. A duplicate is read without a buffer and an article
// over the limit is refused after buffering. Neither may affect the articles after it. Checked
// are the replies, the bodies and the line counts in the queue.
func TestTransitWireBuffer(t *testing.T) {
	t.Run("near-1m", testTransitWireBufferSize)
	for _, size := range []string{"1m", "128k", "256k", "512k"} {
		t.Run(size, func(t *testing.T) {
			cfg := maps.Clone(transitConfig)
			cfg["feederbuffersize"] = size
			testTransitWireBuffer(t, cfg)
		})
	}
	t.Run("outgrow-1m", func(t *testing.T) {
		cfg := maps.Clone(transitConfig)
		cfg["feederbuffersize"] = "256k"
		cfg["feedermaxartsize"] = "2m"
		testTransitWireBuffer(t, cfg)
	})
}

// A small article after a large one needs no extension. Any new 1 MiB
// mapping for it is the new base buffer. Reuse the pool mapping counter.
func testTransitWireBufferSize(t *testing.T) {
	src := strings.ReplaceAll(poolMapSource, "len == 65536", "len == 1048576")
	so := preloadShim(t, "articlemap", withMark(src))
	mark := filepath.Join(t.TempDir(), "maps")
	cfg := maps.Clone(transitConfig)
	cfg["feederbuffersize"] = "128k"
	cfg["feedermaxartsize"] = "2m"
	s := NewSite(t, SiteOptions{
		Config: cfg,
		Setup: func(tb testing.TB, s *Site) {
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark)
		},
	})
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	send := func(size int) int {
		t.Helper()
		id := msgID(t)
		header := strings.Join(newArticle(id, "e2e.test", "buffer"), "\r\n") + "\r\n"
		fill := size - len(header) - len("\r\n.\r\n")
		line := strings.Repeat("x", 126) + "\r\n"
		body := strings.Repeat(line, fill/len(line)) + strings.Repeat("z", fill%len(line)) + "\r\n"
		before := len(shimMarked(mark, "pool"))
		p.MustSend("TAKETHIS " + id + "\r\n" + header + body + ".\r\n")
		p.ExpectStatus(239, "stored article")
		return len(shimMarked(mark, "pool")) - before
	}
	const near = (1 << 20) - 512 // fits, including the local Path and buffer bookkeeping
	if send(near) == 0 {
		t.Fatal("did not observe the first extension to 1 MiB")
	}
	if send(2048) == 0 {
		t.Fatal("no 1 MiB article buffer allocated after a fitting article")
	}
	if send(near) != 0 {
		t.Fatal("another fitting article needed a new allocation")
	}
	send(1100 << 10)
	if send(near) == 0 {
		t.Fatal("no extension after outgrowing 1 MiB and returning to 128k")
	}
	p.ExpectCmd(205, "QUIT")
}

func testTransitWireBuffer(t *testing.T, cfg map[string]string) {
	s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: cfg})
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")

	// At 128 wire bytes per line, 8192 lines alone fill 1 MiB.
	lines := make([]string, 8192)
	for i := range lines {
		lines[i] = fmt.Sprintf("%04d", i) + strings.Repeat("x", 122)
	}
	large := append(lines[:6184:6184], ".", "..last", "")
	tooBig := lines
	if cfg["feedermaxartsize"] == "2m" {
		tooBig = append(lines, lines...)
	}
	first := msgID(t)
	type offer struct {
		id   string
		body []string
		code int
	}
	offers := []offer{
		{first, large, 239},
		{msgID(t), lines[200:6000], 239},
		{msgID(t), []string{".", "", ".short"}, 239},
		{first, []string{"duplicate", ".", "discard"}, 439},
		{msgID(t), tooBig, 439},
		{msgID(t), nil, 239},
		{msgID(t), lines[100:5100], 239},
		{msgID(t), []string{"after", "..", "", "last"}, 239},
	}
	if cfg["feedermaxartsize"] == "2m" {
		// Outgrow the larger buffer, then store a fitting article again.
		offers = append(offers, offer{msgID(t), lines, 239}, offer{msgID(t), large, 239})
	}
	var batch strings.Builder
	var accepted []offer
	for _, o := range offers {
		fmt.Fprintf(&batch, "TAKETHIS %s\r\n", o.id)
		batch.WriteString(client.Stuff(newArticle(o.id, "e2e.test", "transit", o.body...)))
		if o.code == 239 {
			accepted = append(accepted, o)
		}
	}
	p.MustSend(batch.String())
	for _, o := range offers {
		code, line, err := p.ReadStatus()
		fields := strings.Fields(line)
		if err != nil || code != o.code || len(fields) < 2 || fields[1] != o.id {
			t.Fatalf("TAKETHIS %s: %q (%v), want %d and matching ID", o.id, line, err, o.code)
		}
		if o.code == 439 && o.id != first && !strings.HasSuffix(line, " TooBig") {
			t.Fatalf("oversized article: %q, want TooBig", line)
		}
	}

	for _, o := range accepted {
		p.ExpectCmd(222, "BODY %s", o.id)
		got, want := p.RawUntilDot(), client.Stuff(o.body)
		if string(got) != want {
			t.Errorf("BODY %s differs on wire: got %d bytes, want %d", o.id, len(got), len(want))
		}
	}
	p.ExpectCmd(205, "QUIT")

	for i, line := range s.waitQueue(t, OutLabel, len(accepted)) {
		o := accepted[i]
		want := fmt.Sprintf("L%d", len(o.body))
		if fields := strings.Fields(line); len(fields) < 4 || fields[1] != o.id || fields[3] != want {
			t.Errorf("queue entry %d: %q, want %s and %s", i, line, o.id, want)
		}
	}
}

// TestTransitWireLimit sends articles of a given wire size, the LF of the final "." line and the
// next command after a pause. At 300 KiB the feeder then waits in a direct read with the "." CR
// at the end of what it has. Near the 1 MiB limit it reads through the input buffer again: a size
// up to the limit is stored, one byte more is refused, and no part of the next command is taken.
func TestTransitWireLimit(t *testing.T) {
	const limit = 1 << 20
	s := NewSite(t, SiteOptions{Config: transitConfig})
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	line := strings.Repeat("x", 126) + "\r\n"
	for _, size := range []int{300 << 10, limit, limit + 1, limit - 1} {
		id, next := msgID(t), msgID(t)
		header := strings.Join(newArticle(id, "e2e.test", "limit"), "\r\n") + "\r\n"
		fill := size - len(header) - len("\r\n.\r\n")
		body := strings.Repeat(line, fill/len(line)) + strings.Repeat("z", fill%len(line)) + "\r\n"
		p.MustSend("TAKETHIS " + id + "\r\n" + header + body + ".\r")
		time.Sleep(200 * time.Millisecond)
		p.MustSend("\nTAKETHIS " + next + "\r\n" + client.Stuff(newArticle(next, "e2e.test", "after", "ok")))
		for _, want := range []string{id, next} {
			code, line, err := p.ReadStatus()
			fields := strings.Fields(line)
			expect := 239
			if want == id && size > limit {
				expect = 439
			}
			if err != nil || code != expect || len(fields) < 2 || fields[1] != want || (expect == 439 && !strings.HasSuffix(line, " TooBig")) {
				t.Fatalf("size %d, want %d %s, got %q (%v)", size, expect, want, line, err)
			}
		}
		if size <= limit {
			p.ExpectCmd(222, "BODY %s", id)
			if got := p.RawUntilDot(); string(got) != body+".\r\n" {
				t.Fatalf("size %d, stored body differs (%d bytes)", size, len(got))
			}
		}
		p.ExpectCmd(222, "BODY %s", next)
		if string(p.RawUntilDot()) != "ok\r\n.\r\n" {
			t.Fatal("wrong body after limit")
		}
	}
	p.ExpectCmd(205, "QUIT")
}

// TestTransitWireDisconnect closes the connection in the middle of a large body, while the feeder
// waits in a direct read. The part must not be stored, and the article can be sent again.
func TestTransitWireDisconnect(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: transitConfig})
	id := msgID(t)
	raw := client.Stuff(newArticle(id, "e2e.test", "cut", strings.Repeat("x", 126), "half a line"))
	header, body, _ := strings.Cut(raw, "\r\n\r\n")
	header += "\r\n\r\n"
	body = strings.Repeat(strings.Repeat("y", 126)+"\r\n", 2400) + body

	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	p.MustSend("TAKETHIS " + id + "\r\n" + header + strings.TrimSuffix(body, " a line\r\n.\r\n"))
	time.Sleep(200 * time.Millisecond)
	p.Close()
	testkit.WaitFor(t, 10*time.Second, "ArtIncomplete in the log", func() bool {
		return strings.Contains(feederLogs(s), "ArtIncomplete")
	})

	p = s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	p.ExpectCmd(238, "CHECK %s", id)
	p.MustSend("TAKETHIS " + id + "\r\n" + header + body)
	p.ExpectStatus(239, "the whole article")
	p.ExpectCmd(222, "BODY %s", id)
	if got := p.RawUntilDot(); string(got) != body {
		t.Errorf("stored body differs: %d bytes, want %d", len(got), len(body))
	}
	p.ExpectCmd(205, "QUIT")
}
