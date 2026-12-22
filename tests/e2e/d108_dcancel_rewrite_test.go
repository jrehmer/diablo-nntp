package e2e

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// spoolFileOf returns the spool article file (B.xxxx) of the site that holds the article id.
func spoolFileOf(tb testing.TB, s *Site, id string) string {
	tb.Helper()
	var found string
	err := filepath.WalkDir(filepath.Join(s.Dir, "spool"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if found == "" && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "B.") {
			if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(id)) {
				found = p
			}
		}
		return nil
	})
	if err != nil || found == "" {
		tb.Fatalf("no spool file holds %s: %v", id, err)
	}
	return found
}

// D-108: a spool rewrite that fails must not store a pending history change. The third
// article's header is corrupted and dcancel -s is asked to remove the second (-s, as -a
// changes the history first by design): it copies the first, queues the second's history
// entry as expired, then stops at the damaged header. History and spool file must keep
// their bytes, and the first two articles must still be served.
func TestDcancelFailedRewriteKeepsHistory(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 3)

	// Articles are ASCII, so the magic bytes of a spool header (0xff 0x99) occur only in headers.
	spool := spoolFileOf(t, s, ids[2])
	if spoolFileOf(t, s, ids[1]) != spool {
		t.Fatal("fixture needs the second and third article in one spool file")
	}
	b, err := os.ReadFile(spool)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(b, []byte(ids[2]))
	start := bytes.LastIndex(b[:at], []byte{0xff, 0x99})
	if start < 0 {
		t.Fatalf("no spool header before %s in %s", ids[2], spool)
	}
	b[start] = 0 // Magic1: dcancel stops with "Invalid article header"
	if err := os.WriteFile(spool, b, 0o644); err != nil {
		t.Fatal(err)
	}
	// diablo writes a history record before it accepts the article, and gets no more here
	hist := filepath.Join(s.Dir, "dhistory")
	history, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}

	// the failed rewrite is an error: exit 1 (#538; dnocem -s keeps its notice then)
	out, code := dcancelStatus(t, s, ids[1]+"\n", "-s")
	t.Logf("dcancel -s (exit %d):\n%s", code, out)
	if code != 1 {
		t.Errorf("dcancel -s with a failed spool rewrite: exit %d, want 1", code)
	}
	if !strings.Contains(out, "Invalid article header") {
		t.Fatalf("the spool rewrite did not stop at the corrupt header:\n%s", out)
	}
	if now, err := os.ReadFile(hist); err != nil || !bytes.Equal(now, history) {
		t.Errorf("the failed rewrite changed the history: %v", err)
	}
	if now, err := os.ReadFile(spool); err != nil || !bytes.Equal(now, b) {
		t.Errorf("the failed rewrite changed the spool file: %v", err)
	}

	p := s.Peer(t)
	for i, id := range ids[:2] {
		code, line := p.Cmd("STAT %s", id)
		t.Logf("STAT %d -> %d %s", i+1, code, line)
		if code != 223 {
			t.Errorf("article %d (%s) after the failed rewrite: %d %s", i+1, id, code, line)
		}
		code, line = p.Cmd("ARTICLE %s", id)
		t.Logf("ARTICLE %d -> %d %s", i+1, code, line)
		if code != 220 {
			t.Errorf("ARTICLE %s after the failed rewrite: %d %s", id, code, line)
			continue
		}
		if body := strings.Join(p.ReadDotLines(), "\n"); !strings.Contains(body, id) {
			t.Errorf("ARTICLE %s after the failed rewrite returned a different article:\n%s", id, body)
		}
	}
}
