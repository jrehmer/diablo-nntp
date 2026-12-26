package e2e

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDreadartShortSpoolCloses: dreadart -f closes the spool file of an uncompressed article it
// cannot read. The spool file ends before the last octet of the second of two articles; with a
// limit of 32 descriptors, 100 lines for that one are each answered, and the first article
// after them is still found and printed.
func TestDreadartShortSpoolCloses(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 2)
	file := onlySpoolFile(t, s)
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, st.Size()-1); err != nil {
		t.Fatal(err)
	}
	const lines = 100
	in := strings.Repeat(ids[1]+"\n", lines) + ids[0] + "\n"

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `ulimit -n 32 && exec "$0" -f -`, filepath.Join(s.Bin, "dreadart"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(in)
	b, err := cmd.CombinedOutput()
	out := string(b)
	short := out[max(0, len(out)-1500):]
	if err != nil { // the exit status is that of the last line, the good article
		t.Errorf("dreadart -f: %v\n%s", err, short)
	}
	if n := strings.Count(out, "Unable to read file "); n != lines {
		t.Errorf("%d lines answered \"Unable to read file\", want %d:\n%s", n, lines, short)
	}
	if strings.Contains(out, "Unable to open ") {
		t.Errorf("dreadart ran out of descriptors:\n%s", short)
	}
	if want := fmt.Sprintf("Message-ID: %s", ids[0]); !strings.Contains(out, want) {
		t.Errorf("the good article after them was not printed:\n%s", short)
	}
}

// TestDreadartShortSize: dreadart -h with a place and a size that cut the spool's article header
// reports it and prints no article, a short article without such a header prints just its own
// octets, but not with the zero behind them (D-670), 24 zeros next to it are reported (D-659), and an
// article header whose ArtHdrLen does not fit the article is reported. Before, dreadart read behind its buffer. D-665: without an article
// it ends with status 1, also when the argument or the file of -f is wrong, and with 0 when -f
// finds no article to check.
func TestDreadartShortSize(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	id := s.Inject(t, "e2e.test", 1)[0]
	file := onlySpoolFile(t, s)
	// place runs dreadart -h for a FILE:offset,size.
	place := func(arg string, status int) (stdout, stderr string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dreadart"), "-h", arg)
		cmd.Dir = s.Dir
		cmd.Env = append(os.Environ(), s.Env...)
		var o, e strings.Builder
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != status {
			t.Errorf("dreadart -h %s: %v, want exit status %d", arg, err, status)
		}
		return o.String(), e.String()
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cut := 0
	for size := 1; size < 24; size++ {
		stdout, stderr := place(fmt.Sprintf("%s:0,%d", file, size), 1)
		if stdout != "" || strings.Contains(stderr, "OK") {
			t.Errorf("size %d: a cut spool header printed as an article: stdout %q, stderr %q", size, stdout, stderr)
		}
		if size >= 2 && data[size] == 0 {
			cut++
			if !strings.Contains(stderr, "shortArtHeader") {
				t.Errorf("size %d: no shortArtHeader: %q", size, stderr)
			}
		}
	}
	if cut == 0 {
		t.Errorf("no zero octet in the spool header % x", data[:24])
	}
	old := filepath.Join(s.Dir, "old-article")
	if err := os.WriteFile(old, []byte("\x00abcde"+strings.Repeat("\x00", 26)+strings.Repeat("x", 64)), 0o644); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr := place(old+":1,5", 0); stdout != "abcde" || !strings.Contains(stderr, "(old spool) OK") {
		t.Errorf("a 5-octet article without a spool header: stdout %q, stderr %q", stdout, stderr)
	}
	// the same with the zero behind it
	if stdout, stderr := place(old+":1,6", 1); stdout != "" || !strings.Contains(stderr, "badArtHeader") {
		t.Errorf("a text that ends in a zero: stdout %q, stderr %q, want badArtHeader and no article", stdout, stderr)
	}
	// 24 zeros behind it, as long as a spool header
	if stdout, stderr := place(old+":7,24", 1); stdout != "" || !strings.Contains(stderr, "nullArtBody") {
		t.Errorf("an entry of 24 zeros: stdout %q, stderr %q, want nullArtBody and no article", stdout, stderr)
	}
	if _, stderr := place(file+":5,-1", 1); !strings.Contains(stderr, "Unable to read file ") {
		t.Errorf("size -1: no \"Unable to read file\":\n%.600s", stderr)
	}
	for want, args := range map[string][]string{"Unknown argument: ": {file}, "Unable to open ": {"-f", old + ".x"}} {
		if out, err := s.TryRun("dreadart", args...); fmt.Sprint(err) != "exit status 1" || !strings.Contains(out, want) {
			t.Errorf("dreadart %q: %v, want exit status 1 and %q:\n%.600s", args, err, want, out)
		}
	}
	if out, err := s.TryRun("dreadart", "-f", "-"); err != nil || out != "" {
		t.Errorf("dreadart -f - without input: %v, want exit status 0 and no output:\n%.600s", err, out)
	}
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteAt(binary.NativeEndian.AppendUint32(nil, 1<<20), 8); err != nil { // ArtHdrLen
		t.Fatal(err)
	}
	if out, err := s.TryRun("dreadart", "-h", id); err == nil || !strings.Contains(out, "badArtHeader") {
		t.Errorf("dreadart -h with ArtHdrLen 1 MB: %v, want an error and badArtHeader:\n%.600s", err, out)
	}
}
