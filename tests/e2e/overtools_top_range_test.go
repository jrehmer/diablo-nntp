package e2e

// D-343: doverctl clean and dexpireover at the top of the article number range. artno_t is
// long long (LL_MAX 9223372036854775807); with 256 entries per data file the last data block
// of the range starts at 9223372036854775552, and the block after it would be above LL_MAX.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

const (
	topRangeBase  int64 = math.MaxInt64 &^ 255 // 9223372036854775552: the last data block
	topRangeStale int64 = topRangeBase - 4*256 // a data block below NB: stale
	topRangeWait        = 20 * time.Second     // a run that loops forever is killed after this
)

// topRangeNs are the cases of NB = NE: LL_MAX - 1 and LL_MAX.
var topRangeNs = []int64{math.MaxInt64 - 1, math.MaxInt64}

// topRangeSite is a reader site (dreaderd stopped) whose group e2e.test has NB = NE = n and
// the one article n, fed through dreaderd, so its over file and the data file of the top block
// are dreaderd's own; plus stale, the data file of a block below NB (the control).
type topRangeSite struct {
	s      *Site
	n      int64
	home   string
	id     string   // Message-ID of article n
	over   string   // the over file
	data   string   // the data file of the top block
	stale  string   // a data file below NB, "stale data"
	before []string // OVER n before (nil for LL_MAX, see readable)
}

// newTopRangeSite makes the site with readergrouphash layout and dexpire.ctl ctl.
func newTopRangeSite(t *testing.T, layout string, n int64, ctl string) *topRangeSite {
	t.Helper()
	ts := &topRangeSite{n: n}
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "top of the article number range")
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	ts.s = NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Config: map[string]string{"readergrouphash": layout},
		Files:  map[string]string{"dexpire.ctl": ctl}})
	ts.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.FormatInt(n-1, 10))
	ts.s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.FormatInt(n, 10))
	ts.id = msgID(t)
	feedReader(t, ts.s, st, "e2e.test", newArticle(ts.id, "e2e.test", "top of the range", "body"))
	c := ts.s.Reader(t)
	want := fmt.Sprintf("211 1 %d %d e2e.test", n, n)
	testkit.WaitFor(t, 10*time.Second, "article "+strconv.FormatInt(n, 10)+" in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		return strings.HasPrefix(line, want)
	})
	if n != math.MaxInt64 {
		c.ExpectCmd(224, "OVER %d", n)
		if ts.before = c.ReadDotLines(); len(ts.before) != 1 || !strings.Contains(ts.before[0], ts.id) {
			t.Fatalf("test setup: OVER %d: %q, want one line with %s", n, ts.before, ts.id)
		}
	}
	c.ExpectCmd(205, "QUIT")
	ts.s.Proc.Stop()

	ts.home = strings.TrimSpace(ts.s.Run(t, "dpath", "group"))
	f := strings.Fields(ts.s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.test"))
	if len(f) != 2 {
		t.Fatalf("dgrpctl listgrouphashfile e2e.test: %q", f)
	}
	ts.over = filepath.Join(ts.home, f[0])
	ts.data = topRangeData(t, ts.over, topRangeBase)
	ts.stale = topRangeData(t, ts.over, topRangeStale)
	for _, p := range []string{ts.over, ts.data} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("test setup: after the feed: %v", err)
		}
	}
	writeOver(t, ts.stale, []byte("stale data\x00"))
	return ts
}

// topRangeData is the plain data file name of the block base, next to the over file over
// (crc: over.0.<hash> -> data.<base>.<hash>; hierarchy: o.0.<group> -> d.<base>.<group>).
func topRangeData(t *testing.T, over string, base int64) string {
	t.Helper()
	dir, b := filepath.Split(over)
	if h, ok := strings.CutPrefix(b, "over.0."); ok {
		return fmt.Sprintf("%sdata.%d.%s", dir, base, h)
	}
	if g, ok := strings.CutPrefix(b, "o.0."); ok {
		return fmt.Sprintf("%sd.%d.%s", dir, base, g)
	}
	t.Fatalf("%s is no crc or hierarchy over file", over)
	return ""
}

func (ts *topRangeSite) rel(p string) string { return strings.TrimPrefix(p, ts.home+"/") }

// run runs a program of the site, killed after topRangeWait; a run that is killed fails the
// test at once (the base revision loops forever), any other failure is reported.
func (ts *topRangeSite) run(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), topRangeWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(ts.s.Bin, name), args...)
	cmd.Dir = ts.s.Dir
	cmd.Env = append(os.Environ(), ts.s.Env...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	cmd.WaitDelay = 3 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		// a loop that does not end can print a line each time round: the start and the end
		out := b.String()
		if len(out) > 6000 {
			out = out[:4000] + "\n[...]\n" + out[len(out)-2000:]
		}
		t.Fatalf("%s %s did not end within %v (killed, %d bytes of output):\n%s", name, strings.Join(args, " "), topRangeWait, b.Len(), out)
	}
	if err != nil {
		t.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, b.String())
	}
	return b.String()
}

// kept reports each file of snap that is gone or changed.
func (ts *topRangeSite) kept(t *testing.T, when string, snap map[string][]byte) {
	t.Helper()
	for f, want := range snap {
		got, err := os.ReadFile(f)
		if err != nil {
			t.Errorf("%s: %s is gone: %v", when, ts.rel(f), err)
		} else if !bytes.Equal(got, want) {
			t.Errorf("%s: %s was changed", when, ts.rel(f))
		}
	}
}

// staleGone checks that the control file is removed and out says so with prefix; and that
// out names no other file as stale.
func (ts *topRangeSite) staleGone(t *testing.T, out, prefix string) {
	t.Helper()
	if _, err := os.Lstat(ts.stale); err == nil {
		t.Errorf("the stale data file %s (below NB) is still there", ts.rel(ts.stale))
	}
	said := false
	for _, l := range strings.Split(out, "\n") {
		if !strings.HasPrefix(l, prefix) {
			continue
		}
		if strings.HasSuffix(l, ts.stale) || strings.Contains(l, ts.stale+" (artBase=") {
			said = true
		} else {
			t.Errorf("reported as stale: %s", l)
		}
	}
	if !said {
		t.Errorf("no %q line for %s", prefix, ts.rel(ts.stale))
	}
}

// readable starts dreaderd again: GROUP e2e.test must give 211 1 n n, and OVER n the line of
// before; for n = LL_MAX, STAT n gives 223 with the Message-ID instead (dreaderd's own OVER
// loop does not end at LL_MAX, not part of D-343). dreaderd is stopped again.
func (ts *topRangeSite) readable(t *testing.T, when string) {
	t.Helper()
	restartReader(t, ts.s)
	defer ts.s.Proc.Stop()
	c := ts.s.Reader(t)
	defer c.Close()
	want := fmt.Sprintf("211 1 %d %d e2e.test", ts.n, ts.n)
	if _, line := c.Cmd("GROUP e2e.test"); !strings.HasPrefix(line, want) {
		t.Errorf("%s: GROUP e2e.test: %q, want %q", when, line, want)
		return
	}
	if ts.before == nil {
		want := fmt.Sprintf("223 %d %s", ts.n, ts.id)
		if _, line := c.Cmd("STAT %d", ts.n); !strings.HasPrefix(line, want) {
			t.Errorf("%s: STAT %d: %q, want %q", when, ts.n, line, want)
		}
		return
	}
	if code, line := c.Cmd("OVER %d", ts.n); code != 224 {
		t.Errorf("%s: OVER %d: %q", when, ts.n, line)
		return
	}
	if got := c.ReadDotLines(); !slices.Equal(got, ts.before) {
		t.Errorf("%s: OVER %d: %q, want %q", when, ts.n, got, ts.before)
	}
}

// topRangeCases runs f for crc and hierarchy and each of topRangeNs.
func topRangeCases(t *testing.T, f func(t *testing.T, layout string, n int64)) {
	for _, layout := range []string{"crc", "hierarchy"} {
		for _, n := range topRangeNs {
			t.Run(fmt.Sprintf("%s/%d", layout, n), func(t *testing.T) { f(t, layout, n) })
		}
	}
}

// TestDoverctlCleanTopRange (D-343): DataFileStale() took a data file for stale when
// artBase + dataEntries <= NB or artBase >= NE + dataEntries; for the top block both sums
// wrapped negative (-fwrapv), both held, and clean removed the live data file.
//
// Input: e2e.test with NB = NE = n and the article n fed through dreaderd (its over file and
// the data file of the block 9223372036854775552), a data file of the block 4 below (stale,
// the control); readergrouphash crc and hierarchy; n 9223372036854775806 and LL_MAX;
// `doverctl -v clean`, killed after 20 s. Expected: exit 0, the over file and the top data file
// as they were, the control removed with "Deleting stale overview data e2e.test: <path>" and
// nothing else named stale; after a restart GROUP gives 211 1 n n and OVER n (STAT n for
// LL_MAX) the article. **Fails** on 058c0ce3: the top data file is removed as stale.
func TestDoverctlCleanTopRange(t *testing.T) {
	topRangeCases(t, func(t *testing.T, layout string, n int64) {
		ts := newTopRangeSite(t, layout, n, "e2e.*:x30\n")
		snap := hfxSnapshot(t, []string{ts.over, ts.data})
		out := ts.run(t, "doverctl", "-v", "clean")
		ts.kept(t, "after doverctl clean", snap)
		ts.staleGone(t, out, "Deleting stale overview data ")
		if t.Failed() {
			t.Logf("doverctl -v clean:\n%s", out)
		}
		ts.readable(t, "after doverctl clean")
	})
}

// TestDexpireoverTopRange (D-343): dataFileStale() had the sums of TestDoverctlCleanTopRange,
// and dexpireover removed the top data file as stale.
//
// Input: as TestDoverctlCleanTopRange, `dexpireover -a -v` (dexpire.ctl "e2e.*:x30", the article
// is new), killed after 20 s. Expected: exit 0, the top data file as it was, the
// control removed with "Deleting stale overview data for e2e.test: <path> (artBase=...)", nothing
// else named stale, nothing expired; GROUP and OVER n (STAT n) after a restart as before. The
// over file is there (-a resizes it: "resized maxArts from 512 to 342").
// **Fails** on 058c0ce3: the top data file is removed as stale.
func TestDexpireoverTopRange(t *testing.T) {
	topRangeCases(t, func(t *testing.T, layout string, n int64) {
		ts := newTopRangeSite(t, layout, n, "e2e.*:x30\n")
		snap := hfxSnapshot(t, []string{ts.data})
		out := ts.run(t, "dexpireover", "-a", "-v")
		ts.kept(t, "after dexpireover -a", snap)
		if _, err := os.Stat(ts.over); err != nil {
			t.Errorf("after dexpireover -a: the over file: %v", err)
		}
		ts.staleGone(t, out, "Deleting stale overview data for ")
		if strings.Contains(out, "expired ") {
			t.Errorf("dexpireover -a expired something")
		}
		if t.Failed() {
			t.Logf("dexpireover -a -v:\n%s", out)
		}
		ts.readable(t, "after dexpireover -a")
	})
}

// topRangeAge sets the receive time of article n in the over file path to rcvd.
func topRangeAge(t *testing.T, path string, n int64, rcvd time.Time) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 16 {
		t.Fatalf("over file %s: %v (%d bytes)", path, err, len(b))
	}
	o := binary.NativeEndian
	head := int(o.Uint32(b[8:]))
	slots := int64(o.Uint32(b[12:])) // oh_MaxArts: dreaderd's slot is artNo % MaxArts
	if head <= 0 || slots <= 0 || int64(len(b)) < int64(head)+slots*32 {
		t.Fatalf("over file %s: header %d, %d slots, %d bytes", path, head, slots, len(b))
	}
	p := head + int(n%slots)*32 // sizeof(OverArt), dreaderd/defs.h
	if a := int32(o.Uint32(b[p:])); a != int32(n&0x7FFFFFFF) {
		t.Fatalf("over file %s: the slot of article %d holds %d", path, n, a)
	}
	o.PutUint32(b[p+24:], uint32(rcvd.Unix())) // oa_TimeRcvd
	writeOver(t, path, b)
}

// TestDexpireoverExpireTopRange (D-343): when the first article is expired, dexpireover moves
// NB up by one until it finds an article (or passes NE). With NE = LL_MAX and the article
// LL_MAX expired, NB + 1 wrapped to LL_MIN, which is <= NE, and the loop went on there until a
// slot matched (here at once: slot 0 is empty, and LL_MIN has the low bits 0), so NB was set to
// LL_MIN. NB now stays at LL_MAX there: NE + 1 is no article number.
//
// Input: as TestDexpireoverTopRange, the article made 40 days old in the over file (dexpire.ctl
// "e2e.*:x30"); `dexpireover -a -v`, killed after 20 s. Expected: exit 0, an "expired 1 NB += k"
// line with k = 1 and NB = NE + 1 = LL_MAX in dactive.kp for n = 9223372036854775806 (as
// before), k = 0 and NB = LL_MAX kept for n = LL_MAX. **Fails** on 058c0ce3 for LL_MAX: killed
// after 20 s in the copy loop of ResizeGroup() (-a resizes first); with that loop fixed and the
// NB loop not, no "expired 1 NB += 0" line and the record has "NB=%2d922337203685477580" (LL_MIN,
// cut to the field). The case LL_MAX - 1 is the control that NB still reaches NE + 1.
func TestDexpireoverExpireTopRange(t *testing.T) {
	topRangeCases(t, func(t *testing.T, layout string, n int64) {
		ts := newTopRangeSite(t, layout, n, "e2e.*:x30\n")
		topRangeAge(t, ts.over, n, time.Now().Add(-40*24*time.Hour))
		out := ts.run(t, "dexpireover", "-a", "-v")
		k, nb := 1, int64(math.MaxInt64)
		if n == math.MaxInt64 {
			k = 0
		}
		re := regexp.MustCompile(fmt.Sprintf(`(?m)^expired 1 +NB \+= %d .* grp=e2e\.test$`, k))
		if !re.MatchString(out) {
			t.Errorf("no \"expired 1 NB += %d\" line for e2e.test", k)
		}
		live, _, _ := kpRecords(t, filepath.Join(ts.s.Dir, "dactive.kp"), "e2e.test")
		if want := "NB=" + strconv.FormatInt(nb, 10); len(live) != 1 || !strings.Contains(live[0], want) {
			t.Errorf("the record of e2e.test is %q, want %s", live, want)
		}
		if t.Failed() {
			t.Logf("dexpireover -a -v:\n%s", out)
		}
	})
}

// TestDexpireoverRewriteTopRange (D-343): -R ran block loops "artNo <= endNo; artNo +=
// dataEntries" (dataRegular(), the removal and the renames of RewriteData()), which do not end
// when endNo is in the last block below LL_MAX: the next base wrapped to LL_MIN. With NE =
// LL_MAX the article loops of RewriteData() and ResizeGroup() ("++artNo") did not end either.
//
// Input: as TestDexpireoverTopRange, `dexpireover -a -R -v`, killed after 20 s. Expected: exit
// 0, "Rebuilt 1 data file(s) for e2e.test", nothing failed or lost, no temporary '.' file left,
// the over file and the top data file there (the data file with the article's Message-ID), the
// control removed; GROUP and OVER n (STAT n) after a restart as before. **Fails** on 058c0ce3:
// killed after 20 s (dataRegular()).
func TestDexpireoverRewriteTopRange(t *testing.T) {
	topRangeCases(t, func(t *testing.T, layout string, n int64) {
		ts := newTopRangeSite(t, layout, n, "e2e.*:x30\n")
		out := ts.run(t, "dexpireover", "-a", "-R", "-v")
		ts.rewritten(t, out, "after dexpireover -a -R")
		ts.staleGone(t, out, "Deleting stale overview data for ")
		if t.Failed() {
			t.Logf("dexpireover -a -R -v:\n%s", out)
		}
		ts.readable(t, "after dexpireover -a -R")
	})
}

// rewritten checks the result of a -R run: one data file rebuilt, the plain top data file with
// the article's Message-ID, no .gz one, no failure, no '.' file left in the group's directory.
func (ts *topRangeSite) rewritten(t *testing.T, out, when string) {
	t.Helper()
	if !strings.Contains(out, "Rebuilt 1 data file(s) for e2e.test\n") {
		t.Errorf("%s: no \"Rebuilt 1 data file(s) for e2e.test\"", when)
	}
	for _, bad := range []string{"failed", "lost", "Unable", "Error", "entry removed", "copy failed", "not rewritten"} {
		if strings.Contains(out, bad) {
			t.Errorf("%s: the output has %q", when, bad)
		}
	}
	if b, err := os.ReadFile(ts.data); err != nil || !bytes.Contains(b, []byte(ts.id)) {
		t.Errorf("%s: %s: %v, %d bytes, want the overview of %s", when, ts.rel(ts.data), err, len(b), ts.id)
	}
	if _, err := os.Lstat(ts.data + ".gz"); err == nil {
		t.Errorf("%s: %s.gz is still there", when, ts.rel(ts.data))
	}
	if _, err := os.Stat(ts.over); err != nil {
		t.Errorf("%s: the over file: %v", when, err)
	}
	ents, err := os.ReadDir(filepath.Dir(ts.over))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("%s: %s is left in %s", when, e.Name(), ts.rel(filepath.Dir(ts.over)))
		}
	}
}

// TestDexpireoverCompressTopRange (D-343): -z compresses the data file of the top block (the
// stale test came first and removed it), and -R then reads the compressed file back.
//
// Input: as TestDexpireoverTopRange with dexpire.ctl "e2e.*:x30:Z0:F0" (no block protected
// from compression, no minimum age), the top data file made two hours old; `dexpireover -a -z
// -v`, then `dexpireover -a -R -v`, each killed after 20 s. Expected: after -z "Overview <path>
// compressing", the plain file replaced by <path>.gz, whose content is the plain file's, the
// control removed; GROUP and OVER n (STAT n) after a restart as before (dreaderd reads the .gz
// file); after -R as in TestDexpireoverRewriteTopRange (the plain file rebuilt from the .gz
// one), readable again. Skipped without zlib. **Fails** on 058c0ce3: the top data file is removed
// as stale by -z.
func TestDexpireoverCompressTopRange(t *testing.T) {
	skipWithoutZlib(t)
	topRangeCases(t, func(t *testing.T, layout string, n int64) {
		ts := newTopRangeSite(t, layout, n, "e2e.*:x30:Z0:F0\n")
		plain, err := os.ReadFile(ts.data)
		if err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(ts.data, old, old); err != nil {
			t.Fatal(err)
		}
		out := ts.run(t, "dexpireover", "-a", "-z", "-v")
		if !strings.Contains(out, "Overview "+ts.data+" compressing\n") {
			t.Errorf("-z: no \"Overview %s compressing\"", ts.rel(ts.data))
		}
		if _, err := os.Lstat(ts.data); err == nil {
			t.Errorf("-z: the plain %s is still there", ts.rel(ts.data))
		}
		if got := topRangeGunzip(t, ts.data+".gz"); !bytes.Equal(got, plain) {
			t.Errorf("-z: %s.gz holds %q, want %q", ts.rel(ts.data), got, plain)
		}
		ts.staleGone(t, out, "Deleting stale overview data for ")
		if t.Failed() {
			t.Fatalf("dexpireover -a -z -v:\n%s", out)
		}
		ts.readable(t, "after dexpireover -a -z")

		out = ts.run(t, "dexpireover", "-a", "-R", "-v")
		ts.rewritten(t, out, "after dexpireover -a -R")
		if t.Failed() {
			t.Logf("dexpireover -a -R -v:\n%s", out)
		}
		ts.readable(t, "after dexpireover -a -R")
	})
}

// topRangeGunzip returns the uncompressed content of the gzip file path (nil when it cannot
// be read, with an error reported).
func topRangeGunzip(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Errorf("%v", err)
		return nil
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Errorf("%s: %v", path, err)
		return nil
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Errorf("%s: %v", path, err)
	}
	return b
}
