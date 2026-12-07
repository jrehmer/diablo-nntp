package e2e

// F-04, #538 council r3: an overview data file that cannot be read is an error for dnocem -r,
// not a header it may leave alone.

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDnocemQueueDataFileError (r3 finding 1): the overview data file of e2e.test (which holds
// the stored header dnocem compares) is made mode 0, its index stays readable. dnocem -Q -r on a
// queued notice for the article: exit 1, the error logged, the notice still queued, and (seen
// with mode 0644 again, as dreaderd needs the data file too) the article still listed. Then the
// next run cancels it and removes the notice. Skipped as
// root (the file would open all the same).
func TestDnocemQueueDataFileError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens the data file all the same")
	}
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	over := overFile(t, s, "e2e.test")
	data := filepath.Join(filepath.Dir(over), "data."+strings.TrimPrefix(filepath.Base(over), "over."))
	if _, err := os.Stat(data); err != nil {
		t.Fatalf("no data file next to %s: %v", over, err)
	}
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(data, 0o644) })
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))

	// dreaderd cannot read the data file either now: its LISTGROUP is looked at after the
	// mode is back
	listed := func() bool {
		_, numbers := readerIds(t, c, "e2e.test")
		return hasString(numbers, "1")
	}
	out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r")
	if code != 1 || !strings.Contains(out, "cannot open the overview data of e2e.test") {
		t.Errorf("dnocem -Q with the data file unreadable: exit %d, want 1 and the error logged", code)
	}
	if !exists(path) {
		t.Errorf("the notice was removed from the queue")
	}
	if err := os.Chmod(data, 0o644); err != nil {
		t.Fatal(err)
	}
	if !listed() {
		t.Errorf("the article was cancelled without its header checked")
	}
	if out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 0 || !strings.Contains(out, "reader: 1 cancelled") {
		t.Errorf("second run: exit %d, want 0 and 1 cancelled", code)
	}
	if exists(path) {
		t.Errorf("the notice is still queued")
	}
	if listed() {
		t.Errorf("the article is still listed")
	}
}

// TestDnocemQueueGzipDataError (#538): the overview data file of e2e.test compressed by hand into
// its .gz (as dexpireover -z leaves it) with its deflate stream broken (the first block header
// made a reserved block type): gzread() fails with a zlib data error, which sets no errno. dnocem
// -Q -r exits 1, keeps the notice, and the log line names zlib's own error ("invalid block
// type"), not an unrelated strerror(errno). Skipped without zlib.
func TestDnocemQueueGzipDataError(t *testing.T) {
	skipWithoutZlib(t)
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	over := overFile(t, s, "e2e.test")
	data := filepath.Join(filepath.Dir(over), "data."+strings.TrimPrefix(filepath.Base(over), "over."))
	plain, err := os.ReadFile(data)
	if err != nil {
		t.Fatal(err)
	}
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	w.Write(plain)
	w.Close()
	b := z.Bytes()
	b[10] = 0xff // after the 10-byte gzip header: BFINAL 1, BTYPE 11 (reserved)
	if err := os.WriteFile(data+".gz", b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	// -d1: how the data file is read (zlib, gzseek, gzread, gzerror) shows in a failure's log
	out, code := runQueue(t, s, "-G", k.gpgv, "-d1", "-Q", dir, "-r")
	if code != 1 {
		t.Errorf("dnocem -Q: exit %d, want 1", code)
	}
	// zlib's text names the file: "<path>.gz: invalid block type"
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "cannot read the overview data of e2e.test for article 1: ") {
			line = l
		}
	}
	if !strings.HasSuffix(line, ".gz: invalid block type") || strings.Contains(line, "Success") {
		t.Errorf("the log line %q does not name zlib's error", line)
	}
	if !exists(path) {
		t.Errorf("the notice was removed from the queue")
	}
}
