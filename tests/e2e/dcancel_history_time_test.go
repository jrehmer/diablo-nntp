package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDcancelHistoryRemember (D-633): three articles in one spool file are cancelled, the last one
// with dcancel -s, the one before with -a, the first with -h (the control, it leaves the spool
// alone). remember is 7 days. The precommit cache is off, it would hide the history's answer. Before
// that, the articles are made a day old, in the history and by the name of the spool directory.
// Expected: the records keep that time, and IHAVE of each gives 435, also after dhisexpire -a. Then
// the records are loaded into another history as if they were 30 days old: dhisexpire -a drops all
// three there.
// Fails before the fix: dcancel -s and -a set the time of the record to 0, so dhisexpire drops it
// at once and IHAVE gives 335.
func TestDcancelHistoryRemember(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"precommittime": "0", "remember": "7"}})
	ids := s.Inject(t, "e2e.test", 3)
	waitSpoolClosed(t, s)
	hist := filepath.Join(s.Dir, "dhistory")
	const day = 24 * 60 // in minutes, as gm
	gm := regexp.MustCompile(` gm=(\d+) `)
	// reload writes a history with other times, made from the one of the site, to file.
	reload := func(file string, minutes func(int64) int64) {
		t.Helper()
		dump, stderr, err := runWithStdin(s, "", "didump", hist)
		if err != nil {
			t.Fatalf("didump: %v\n%s", err, stderr)
		}
		dump = gm.ReplaceAllStringFunc(dump, func(f string) string {
			n, _ := strconv.ParseInt(gm.FindStringSubmatch(f)[1], 10, 64)
			return fmt.Sprintf(" gm=%d ", minutes(n))
		})
		if out, stderr, err := runWithStdin(s, dump, "diload", "-f", file); err != nil {
			t.Fatalf("diload: %v\n%s%s", err, out, stderr)
		}
	}
	times := func() []string {
		t.Helper()
		dump, stderr, err := runWithStdin(s, "", "didump", hist)
		if err != nil {
			t.Fatalf("didump: %v\n%s", err, stderr)
		}
		return slices.Sorted(slices.Values(gm.FindAllString(dump, -1)))
	}
	reload(hist+".new", func(n int64) int64 { return n - day })
	dir := filepath.Dir(onlySpoolFile(t, s))
	n, err := strconv.ParseInt(filepath.Ext(dir)[1:], 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(filepath.Dir(dir), fmt.Sprintf("D.%08x", n-day))); err != nil {
		t.Fatal(err)
	}
	now := times()
	if err := os.Rename(hist+".new", hist); err != nil {
		t.Fatal(err)
	}
	seeded := times()
	if len(seeded) != len(ids) || slices.Equal(seeded, now) {
		t.Fatalf("setup: times %q, before %q", seeded, now)
	}

	opts := []string{"-h", "-a", "-s"} // of ids; from the last to the first, so that no kept article moves
	for i := len(ids) - 1; i >= 0; i-- {
		t.Logf("dcancel %s:\n%s", opts[i], dcancelRun(t, s, ids[i]+"\n", opts[i]))
	}
	for i, want := range []bool{true, false, false} {
		if spoolHas(t, s, "body of "+ids[i]) != want {
			t.Fatalf("after dcancel %s: article in the spool %v, want %v", opts[i], !want, want)
		}
	}

	if got := times(); !slices.Equal(got, seeded) {
		t.Errorf("times of the records after dcancel: %q, want %q", got, seeded)
	}

	offer := func(when string) {
		t.Helper()
		for i, id := range ids {
			p := s.Peer(t) // one each: after a wrong 335 the connection waits for an article
			if code, line := p.Cmd("IHAVE %s", id); code != 435 {
				t.Errorf("%s: IHAVE of the article cancelled with %s: %d %s, want 435", when, opts[i], code, line)
			}
			p.Close()
		}
	}
	offer("before dhisexpire")
	t.Logf("dhisexpire -a:\n%s", s.Run(t, "dhisexpire", "-a", hist))
	offer("after dhisexpire")

	reload(hist+".aged", func(int64) int64 { return time.Now().Unix()/60 - 30*day })
	if out := s.Run(t, "dhisexpire", "-a", hist+".aged"); !strings.Contains(out, "3 expired entries dropped") {
		t.Errorf("no \"3 expired entries dropped\" for records older than remember:\n%s", out)
	}
}
