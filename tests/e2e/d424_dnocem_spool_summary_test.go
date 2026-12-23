package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDnocemSpoolFailureSummary (D-424): when dcancel -s fails, dnocem's summary line says how
// many Message-IDs it handed to dcancel and that dcancel failed, with its exit status:
// "spool: 1 to dcancel -s, which failed (exit 1)". The history part reports the history
// alone. Before, the line said "spool: 0 to dcancel -s" (as if nothing had been handed over) and
// "history: ..., errors" though every history update had worked. Here dcancel -s stops at a
// damaged spool header of the second article in the file (as in D-108's test), after it left the
// listed first article out of its copy; the notice stays queued (exit 1), as before.
func TestDnocemSpoolFailureSummary(t *testing.T) {
	k := newNocemKeys(t)
	s := nocemFeeder(t, k, nil)
	ids := s.Inject(t, "e2e.test", 3)

	// Articles are ASCII, so the magic bytes of a spool header (0xff 0x99) occur only in headers.
	spool := spoolFileOf(t, s, ids[1])
	b, err := os.ReadFile(spool)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(b, []byte(ids[1]))
	start := bytes.LastIndex(b[:at], []byte{0xff, 0x99})
	if start <= 0 {
		t.Fatalf("no spool header of a later article before %s in %s", ids[1], spool)
	}
	b[start] = 0 // Magic1: dcancel stops with "Invalid article header"
	if err := os.WriteFile(spool, b, 0o644); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(s.Dir, "nocem", "feeder")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "0000000001.0000000001.0000000001")
	if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
		nocemText(nocemFields{}, ids[0]+" e2e.test")))), 0o640); err != nil {
		t.Fatal(err)
	}
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
	if !strings.Contains(out, "Invalid article header") {
		t.Fatalf("dcancel -s did not stop at the damaged spool header")
	}
	want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s, which failed (exit 1)"
	if code != 1 || !strings.Contains(out, want) {
		t.Errorf("dnocem -Q -h -s with dcancel -s failing: exit %d, want 1 and %q", code, want)
	}
	if g := generalLog(s); !strings.Contains(g, want) {
		t.Errorf("general log has no summary line with %q", want)
	}
	if !exists(path) {
		t.Errorf("the notice left the queue though dcancel -s failed")
	}
}
