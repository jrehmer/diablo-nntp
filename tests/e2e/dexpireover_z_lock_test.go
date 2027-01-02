package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// TestDexpireoverRewriteBesideCompress (D-608): `dexpireover -R` runs while `dexpireover -z`
// compresses a data file of the same group. Setup: compressSite(), and article 1 is cancelled, so
// that -R writes a shorter first data file. A preloaded rename() holds `dexpireover -y -z -v` just
// before the compressed file gets its name; then `dexpireover -y -R -v -l1` runs, which the same
// rename() would hold when the new first data file is in place and the next one is not. The -z run
// goes on, then -R. Expected: -R leaves the group for a later run and exits 1, -z compresses the
// file and exits 0, and OVER gives articles 2 to 12 as before, also after a -R that runs alone.
func TestDexpireoverRewriteBesideCompress(t *testing.T) {
	shim := preloadShim(t, "hold-overview-rename", interruptOverviewRename)
	s, data, _, rows := compressSite(t, "hierarchy")
	if out, err := runWith(t, s, "e2e.test:1\n", nil, "dcancel", "-r"); err != nil {
		t.Fatalf("dcancel: %v\n%s", err, out)
	}
	ageFile(t, data)

	type result struct {
		out string
		err error
	}
	resume := pauseOverviewRename(t, s, shim, filepath.Base(data)+".gz", "-y", "-z", "-v")
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	rewrite, compress := make(chan result, 1), make(chan result, 1)
	go func() {
		out, err := runWith(t, s, "", []string{lockFaultEnv(shim), "OVERVIEW_RENAME_TARGET=d.4.e2e.test",
			"OVERVIEW_RENAME_READY=" + ready, "OVERVIEW_RENAME_RELEASE=" + release}, "dexpireover", "-y", "-R", "-v", "-l1")
		rewrite <- result{out, err}
	}()
	expiryEventually(30, func() bool {
		_, err := os.Stat(ready)
		return err == nil || len(rewrite) == 1
	})
	go func() {
		out, err := resume()
		compress <- result{out, err}
	}()
	expiryEventually(30, func() bool {
		_, err := os.Stat(data)
		return os.IsNotExist(err) || len(compress) == 1
	})
	writeOver(t, release, nil)
	if r := <-rewrite; r.err == nil || !strings.Contains(r.out, "file in use") {
		t.Errorf("dexpireover -R beside a compression: %v, want exit 1 and \"file in use\"\n%s", r.err, r.out)
	}
	if r := <-compress; r.err != nil || !strings.Contains(r.out, "Compressed 1 files") {
		t.Errorf("dexpireover -z beside a rewrite: %v, want exit 0 and one compressed file\n%s", r.err, r.out)
	}

	check := func(after string) {
		t.Helper()
		restartReader(t, s)
		c := s.Reader(t)
		c.ExpectCmd(211, "GROUP e2e.test")
		c.ExpectCmd(224, "OVER 1-12")
		if got := c.ReadDotLines(); !slices.Equal(got, rows[1:]) {
			t.Errorf("OVER after %s: %d rows, want articles 2 to 12:\n%q", after, len(got), got)
		}
		c.ExpectCmd(205, "QUIT")
		s.Proc.Stop()
	}
	check("both runs")
	if out, err := s.TryRun("dexpireover", "-y", "-R", "-v"); err != nil || !strings.Contains(out, "Rebuilt") {
		t.Errorf("dexpireover -R alone: %v\n%s", err, out)
	}
	check("the later -R")
}

// TestFeedBesideCompress (D-608): the index lock of a running `dexpireover -z` holds up neither
// dreaderd nor an ordinary expiry. Setup: compressSite(), and a preloaded rename() holds
// `dexpireover -z -v`. Input: dreaderd starts, is fed article 13 of the group and gives OVER;
// `dexpireover -a -v -l1` runs. Expected: the article is taken, OVER gives the 13 rows, the expiry
// leaves out only the resize of the index (exit status 1, D-762); the held run then compresses its
// file, and OVER is as before.
func TestFeedBesideCompress(t *testing.T) {
	shim := preloadShim(t, "hold-overview-rename", interruptOverviewRename)
	s, data, _, rows := compressSite(t, "hierarchy")
	resume := pauseOverviewRename(t, s, shim, filepath.Base(data)+".gz", "-z", "-v")
	restartReader(t, s)
	expiryFeed(t, s, "e2e.test", 1)
	got := readOver(t, s, "e2e.test", 13)
	if len(got) != 13 || !slices.Equal(got[:12], rows) {
		t.Fatalf("OVER beside a compression: %d rows, want the 12 of before and the new one:\n%q", len(got), got)
	}
	s.WriteFile(t, "dexpire.ctl", "*:x30:e4:i32:F1:Z1\n") // i32: -a wants a smaller index
	if out, err := s.TryRun("dexpireover", "-a", "-v", "-l1"); err == nil || !strings.Contains(out, "failed, file in use") ||
		!strings.Contains(out, "1 group(s) left out") {
		t.Errorf("dexpireover -a beside a compression: %v, want exit 1 and the resize left out\n%s", err, out)
	}
	if out, err := resume(); err != nil || !strings.Contains(out, "Compressed 1 files") {
		t.Errorf("the held compression: %v\n%s", err, out)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Errorf("the plain data file is still there: %v", err)
	}
	if after := readOver(t, s, "e2e.test", 13); !slices.Equal(after, got) {
		t.Errorf("OVER after the compression:\n%q\nbefore\n%q", after, got)
	}
}

// holdIndexAfterData makes holdMissingOpen hold another open(): the first one of the target after the
// first data file of compressSite() was opened. The target is opened only when the hold ends.
var holdIndexAfterData = strings.NewReplacer(
	"static int\nhold_open(", "static int data;\n\nstatic int\nhold_open(",
	"(fd < 0 ? e == ENOENT : (flags & O_ACCMODE) == O_RDWR)", "data",
	"            usleep(10000);\n    }\n", `            usleep(10000);
        close(fd);
        fd = real(path, flags, mode);
        e = errno;
    }
    if (strcmp(base ? base + 1 : path, "d.0.e2e.test") == 0)
        data = 1;
`).Replace(holdMissingOpen)

// TestDexpireoverCompressAfterRewrite (D-608): `dexpireover -R` changes the size of the data files
// while `dexpireover -z` looks at one of them. Setup: compressSite(), then dexpire.ctl asks for
// files of 8 numbers and F2, which leaves the file from number 0 on plain; with the old files of 4
// numbers it does not. A preloaded open() holds `dexpireover -z -v` before it opens the index again
// for that file; `dexpireover -y -R -v` runs to its end. Expected: the held run exits 0 and
// compresses nothing, the file stays plain, and OVER gives the rows of before.
func TestDexpireoverCompressAfterRewrite(t *testing.T) {
	s, data, _, rows := compressSite(t, "hierarchy")
	s.WriteFile(t, "dexpire.ctl", "*:x30:e8:F2:Z0\n")
	resume := pauseOverviewRename(t, s, preloadShim(t, "hold-index-open", holdIndexAfterData), "o.0.e2e.test", "-z", "-v")
	if out, err := s.TryRun("dexpireover", "-y", "-R", "-v"); err != nil || !strings.Contains(out, "Rebuilt") {
		t.Fatalf("dexpireover -R beside the held run: %v\n%s", err, out)
	}
	ageFile(t, data)
	out, err := resume()
	if err != nil || !strings.Contains(out, "not compressed: the group was rewritten") || strings.Contains(out, "Compressed 1 files") {
		t.Errorf("dexpireover -z after the rewrite: %v, want exit 0 and nothing compressed\n%s", err, out)
	}
	if _, err := os.Stat(data); err != nil {
		t.Errorf("the plain data file: %v", err)
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", len(rows)); !slices.Equal(got, rows) {
		t.Errorf("OVER changed:\nbefore %q\nafter  %q", rows, got)
	}
}

// TestDexpireoverCompressTwoRuns (D-608): two `dexpireover -z` meet at one data file. Setup:
// compressSite(); a preloaded open() holds the first run before it locks the file, and the second
// one compresses it. Expected: both exit 0, and the file is compressed as by one run.
func TestDexpireoverCompressTwoRuns(t *testing.T) {
	s, data, raw, rows := compressSite(t, "hierarchy")
	resume := pauseOverviewRename(t, s, preloadShim(t, "hold-data-open", holdMissingOpen), filepath.Base(data), "-z", "-v")
	if out, err := s.TryRun("dexpireover", "-z", "-v"); err != nil || !strings.Contains(out, "Compressed 1 files") {
		t.Errorf("the second run: %v\n%s", err, out)
	}
	if out, err := resume(); err != nil || strings.Contains(out, "Unable to compress") || !strings.Contains(out, "another run was here first") {
		t.Errorf("the first run: %v, want exit 0 and no failure\n%s", err, out)
	}
	checkCompressed(t, s, data, raw, rows)
}

// TestLateArticleBesideCompress (D-608): a late article whose number belongs to the data file that
// `dexpireover -z` compresses waits for that file, and is in the overview then. Setup: Xref slave,
// articles 100 to 111 without 102; a preloaded rename() holds `dexpireover -z -v` at the file of 100
// to 103, and 102 comes in. Expected: the held run compresses the file, 102 is accepted, and OVER
// lists all twelve.
func TestLateArticleBesideCompress(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxrefslavehost": PathHost, "readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4:F1:Z1\n"}})
	ids := make([]string, 12)
	p := s.dialFrom(t, PeerIP)
	for i := range ids {
		if ids[i] = msgID(t); i != 2 {
			overviewLateIhave(t, p, ids[i], overviewLateXref(ids[i], "e2e.test", 100+i))
		}
	}
	data := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "d.100.e2e.test")
	ageFile(t, data)
	resume := pauseOverviewRename(t, s, preloadShim(t, "hold-late-rename", interruptOverviewRename), filepath.Base(data)+".gz", "-z", "-v")
	p.ExpectCmd(335, "IHAVE %s", ids[2])
	p.MustSend(client.Stuff(overviewLateXref(ids[2], "e2e.test", 102)))
	time.Sleep(300 * time.Millisecond) // the feed gets to the lock of the data file
	if out, err := resume(); err != nil || !strings.Contains(out, "Compressed 1 files") {
		t.Errorf("the held compression: %v\n%s", err, out)
	}
	p.ExpectStatus(235, "IHAVE of the late article")
	_, over := overviewLateOver(t, s, "e2e.test", 100, 111)
	if missing, n := overviewLateMissing(over, 100, ids); n != 0 {
		t.Errorf("OVER does not list %s", missing)
	}
}
