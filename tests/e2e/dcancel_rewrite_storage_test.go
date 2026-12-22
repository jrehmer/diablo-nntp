package e2e

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// The copy is closed by the time rename runs. A feeder could open any
// unlocked B.* file there, even if dcancel held a lock while writing it.
func TestDcancelPrivateRewriteCopy(t *testing.T) {
	so := preloadShim(t, "renamehold", renameHoldSource)
	s, ids, path, old := cancelOffsetSite(t, false, false)
	want := old[:spoolRecs(t, old)[2].off]
	hold := t.TempDir()
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "RENAMEHOLD=" + hold}, "dcancel", "-s")
	if _, err := io.WriteString(in, ids[2]+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 30*time.Second, "dcancel before rename", func() bool {
		return fileExists(filepath.Join(hold, "reached"))
	})
	if files := spoolFiles(t, s); len(files) != 1 || files[0] != path {
		t.Errorf("feeder can see a rewrite copy among the article files: %v", files)
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, old) {
		t.Errorf("original changed before rename: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("dcancel: %v\n%s", err, out.String())
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, want) {
		t.Fatalf("wrong spool contents after rename: %v", err)
	}
}

// Model a Message-ID offered again after its history record aged out.
// The old copy is at offset zero. History names a later copy in a
// different file, after another article.
func TestDcancelKeepsNewerCopy(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := []string{"<old@e2e.test>", "<end@e2e.test>", "<pad@e2e.test>", "<new@e2e.test>"}
	// Keep the first spool file locked until the second peer has written
	// its pair. A later connection could otherwise append to the first file.
	first, second := s.Peer(t), s.Peer(t)
	ihave(t, first, newArticle(ids[0], "e2e.test", "first", "first record"))
	ihave(t, first, newArticle(ids[1], "e2e.test", "second", "second record"))
	ihave(t, second, newArticle(ids[2], "e2e.test", "first", "first record"))
	ihave(t, second, newArticle(ids[3], "e2e.test", "second", "second record"))
	first.ExpectCmd(205, "QUIT")
	second.ExpectCmd(205, "QUIT")
	s.shutdown(t)
	path := spoolFileOf(t, s, ids[1])
	newer := spoolFileOf(t, s, ids[3])
	if path == newer || spoolFileOf(t, s, ids[2]) != newer {
		t.Fatal("expected two separate batches of articles")
	}
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recs := spoolRecs(t, old)
	if len(recs) != 2 || !strings.Contains(recHead(t, old, recs[0]), ids[0]) {
		t.Fatal("expected the old copy first and the cancellation target last")
	}
	// Give the old record the same ID without moving the tail or changing
	// the history entry for the newer copy.
	old = bytes.Replace(old, []byte(ids[0]), []byte(ids[3]), 1)
	if !strings.Contains(recHead(t, old, recs[0]), "Message-ID: "+ids[3]) {
		t.Fatal("old copy has the wrong Message-ID")
	}
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	before := s.Run(t, "dreadart", ids[3])
	if !strings.Contains(before, "Message-ID: "+ids[3]) || !strings.Contains(before, "second record") {
		t.Fatal("history did not select the new copy before cancellation")
	}
	out, code := dcancelStatus(t, s, ids[1]+"\n", "-s")
	if code != 0 || !strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
		t.Fatalf("dcancel -s (exit %d):\n%s", code, out)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, old[:recs[1].off]) {
		t.Fatalf("the old copy should remain alone at offset zero: %v", err)
	}
	if after := s.Run(t, "dreadart", ids[3]); after != before {
		t.Fatalf("history no longer selects the newer copy:\n%s", after)
	}
}
