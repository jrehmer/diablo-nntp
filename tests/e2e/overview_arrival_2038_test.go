package e2e

// Articles that arrive after 2038-01-19 03:14:07, from where on the arrival time in an
// overview record (oa_TimeRcvd) is negative when it is read as a signed 32-bit number (D-794).

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// clockAt gives the environment that sets the clock of time() to at, which can be moved with
// the function it returns.
func clockAt(t *testing.T, at time.Time) (env []string, set func(time.Time)) {
	t.Helper()
	if dreaderdTime32(t) {
		t.Skip("a 32-bit time_t has no time after 2038-01-19 03:14:07")
	}
	so := preloadShim(t, "timeshift", withMark(timeShiftSource))
	shift := filepath.Join(t.TempDir(), "shift")
	set = func(at time.Time) {
		t.Helper()
		if err := os.WriteFile(shift, fmt.Appendf(nil, "%d\n", at.Unix()-time.Now().Unix()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	set(at)
	return []string{lockFaultEnv(so), "TIMESHIFT_FILE=" + shift}, set
}

// A reader whose clock says 2040 gets an article. NEWNEWS lists it by its arrival time, and a
// spool server with retention= is asked for it until it is older than that.
func TestReaderArrivalAfter2038(t *testing.T) {
	arrival := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	env, setClock := clockAt(t, arrival)
	st, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	hosts := "127.0.0.1\ts1p" + strings.TrimPrefix(spool.Addr(), "127.0.0.1:") + "\tretention=864000\n" // 10 days
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Env: env,
		Files: map[string]string{"dserver.hosts": hosts}})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "arrives in 2040", "body"))

	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	for _, q := range []struct {
		date string
		want []string
	}{
		{"20000101 000000", []string{id}},
		{"20380119 031408", []string{id}},
		{"20400101 120000", []string{id}},
		{"20400102 120000", nil},
	} {
		c.ExpectCmd(230, "NEWNEWS e2e.test %s GMT", q.date)
		if got := c.ReadDotLines(); !slices.Equal(got, q.want) {
			t.Errorf("NEWNEWS %s GMT: %q, want %q", q.date, got, q.want)
		}
	}

	c.ExpectCmd(211, "GROUP e2e.test")
	for _, age := range []int{0, 9, 11} {
		setClock(arrival.AddDate(0, 0, age))
		code, line := c.Cmd("ARTICLE 1")
		if code == 220 {
			c.ReadDotLines()
		}
		if (code == 220) != (age < 10) {
			t.Errorf("ARTICLE 1 after %d days, retention= of 10 days: %d %s", age, code, line)
		}
	}
}

// cacheabletime=: an article that arrived in 2040 goes into the reader's cache until it is
// older than that.
func TestReaderCacheableTimeAfter2038(t *testing.T) {
	arrival := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	env, setClock := clockAt(t, arrival)
	st, spool := spoolStore(t)
	hosts := "127.0.0.1\ts1p" + strings.TrimPrefix(spool.Addr(), "127.0.0.1:") + "\tcache=on cacheabletime=864000\n" // 10 days
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Env: env, Config: map[string]string{"readercache": "on"},
		Files: map[string]string{"dserver.hosts": hosts}})
	for range 2 {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "arrives in 2040", "body"))
	}

	// article 1 when it is too old for the cache, then article 2 when it is not
	for i, age := range []int{11, 9} {
		setClock(arrival.AddDate(0, 0, age))
		if ok, d := readArticleOnce(t, s, "e2e.test", i+1); !ok {
			t.Fatalf("article %d after %d days: %s", i+1, age, d)
		}
	}
	testkit.WaitFor(t, 10*time.Second, "article 2 in the cache", func() bool { return cacheFiles(t, s) > 0 })
	if n := cacheFiles(t, s); n != 1 {
		t.Errorf("%d files in the cache, want only article 2", n)
	}
}

// dexpireover in 2040: article 2 never came, and articles 1 and 3 expire. The arrival time of
// article 3 shows that the gap is older than a day, so the first number goes on to 4.
func TestOverviewExpiryGapAfter2038(t *testing.T) {
	arrival := time.Date(2040, 1, 1, 12, 0, 0, 0, time.UTC)
	env, setClock := clockAt(t, arrival)
	s, _ := overviewGapSite(t, "*:x30:a512:i512:j512")
	s.Proc.Stop()
	s.Env = append(s.Env, env...)
	restartReader(t, s)
	feedOverviewGap(t, s, 1, 3)
	s.Proc.Stop()

	for _, step := range []struct {
		days int
		nb   string
	}{{29, "NB=0000000001"}, {31, "NB=0000000004"}} {
		setClock(arrival.AddDate(0, 0, step.days))
		out := s.Run(t, "dexpireover", "-y", "-NB")
		if rec := expiryRecord(t, s, "e2e.test"); !strings.Contains(rec, step.nb) {
			t.Errorf("after %d days: %s, want %s\n%s", step.days, rec, step.nb, out)
		}
	}
}
