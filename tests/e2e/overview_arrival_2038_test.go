package e2e

// Articles that arrive after 2038-01-19 03:14:07, from where on the arrival time in an
// overview record (oa_TimeRcvd) is negative when it is read as a signed 32-bit number (D-794).

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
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
	ids := []string{msgID(t), msgID(t)}
	for _, id := range ids {
		feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "arrives in 2040", "body"))
	}

	// article 1 when it is too old for the cache, then article 2 when it is not
	for i, age := range []int{11, 9} {
		setClock(arrival.AddDate(0, 0, age))
		if ok, d := readArticleOnce(t, s, "e2e.test", i+1); !ok {
			t.Fatalf("article %d after %d days: %s", i+1, age, d)
		}
	}
	cached := func(id string) bool {
		for path := range cacheDirState(t, s).files {
			if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), id) {
				return true
			}
		}
		return false
	}
	testkit.WaitFor(t, 10*time.Second, "article 2 in the cache", func() bool { return cached(ids[1]) })
	if cached(ids[0]) {
		t.Errorf("article 1 is in the cache, 11 days after its arrival")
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

// dreadover, dgrpctl groupinfo and doverstore-export print an arrival time of 2^31 as it is. The
// export needs DIABLO_OVERVIEW_TOOL: the converter stores the time, its age limit goes by it, and
// with E2E_SQLITE_READER=1 a reader lists the article from the SQLite snapshot by that time.
func TestOverviewToolsArrivalAfter2038(t *testing.T) {
	const arrival = 1 << 31 // 2038-01-19 03:14:08 UTC
	st, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "after 2038", "body"))
	s.Proc.Stop()

	index := overFilePath(t, s)
	b, err := os.ReadFile(index)
	if err != nil || len(b) < 16 {
		t.Fatalf("read overview index: %v (%d bytes)", err, len(b))
	}
	o := binary.NativeEndian
	p := int(o.Uint32(b[8:])) + 32 // slot 1, sizeof(OverArt) in dreaderd/defs.h
	if p+64 > len(b) || o.Uint32(b[p:]) != 1 {
		t.Fatalf("no record of article 1 at %d of %d", p, len(b))
	}
	o.PutUint32(b[p+24:], arrival) // oa_TimeRcvd
	// slot 2: a record of readerxover trackonly, which has no data
	o.PutUint32(b[p+32:], 2)         // oa_ArtNo
	o.PutUint32(b[p+36:], 1<<32-1)   // oa_SeekPos -1
	o.PutUint32(b[p+52:], 1<<31)     // oa_ArtSize INT_MIN
	o.PutUint32(b[p+56:], arrival+1) // oa_TimeRcvd
	writeOver(t, index, b)

	date := " 2038\n"
	if dreaderdTime32(t) {
		date = " = ?\n" // no such date in a 32-bit time_t
	}
	for _, c := range []struct{ name, arg1, arg2, want string }{
		{"dreadover", "-v", "e2e.test:1", "\treceived=2147483648\t"},
		{"dreadover", "-v", "e2e.test:2", "\t(trackonly)\treceived=2147483649\t"},
		{"dgrpctl", "groupinfo", "e2e.test", "Time received: 2147483648 = "},
	} {
		out := s.Run(t, c.name, c.arg1, c.arg2)
		if _, after, ok := strings.Cut(out, c.want); !ok {
			t.Errorf("%s %s %s: no %q in %q", c.name, c.arg1, c.arg2, c.want, out)
		} else if c.name == "dgrpctl" && !strings.HasSuffix(c.want+after, date) {
			t.Errorf("dgrpctl groupinfo: the arrival time does not end with %q: %q", date, after)
		}
	}

	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if tool == "" {
		return
	}
	convert := func(command, db, expire string, more ...string) string {
		t.Helper()
		ctl := db + ".ctl"
		if err := os.WriteFile(ctl, []byte(expire), 0o644); err != nil {
			t.Fatal(err)
		}
		args := append([]string{tool, command, "--layout", "crc", "--active", filepath.Join(s.Dir, "dactive.kp"),
			"--group-root", filepath.Join(s.Dir, "spool", "group"), "--expire-ctl", ctl,
			"--exporter", filepath.Join(s.Bin, "doverstore-export")}, append(more, db)...)
		out, err := exec.Command("python3", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", command, err, out)
		}
		return string(out)
	}
	db := filepath.Join(s.Dir, "reader.sqlite")
	convert("convert", db, "*:x3650\n")
	convert("verify", db, "*:x3650\n")
	out, err := exec.Command("python3", "-c", "import sqlite3,sys; "+
		"print(sqlite3.connect(sys.argv[1]).execute('SELECT number,received FROM membership').fetchall())", db).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "[(1, 2147483648)]" {
		t.Errorf("the SQLite snapshot has %s (%v), want article 1 with the time 2147483648", out, err)
	}
	for _, c := range []struct{ hours, rows int }{{23, 1}, {25, 0}} { // an age limit of one day
		out := convert("convert", fmt.Sprintf("%s.%d", db, c.hours), "*:x3650:l1\n", "--as-of", fmt.Sprint(arrival+int64(c.hours)*3600))
		if want := fmt.Sprintf("converted 2 groups and %d rows", c.rows); !strings.Contains(out, want) {
			t.Errorf("age limit of a day, %d hours after the arrival: %q, want %q", c.hours, out, want)
		}
	}

	if os.Getenv("E2E_SQLITE_READER") != "1" || dreaderdTime32(t) {
		return
	}
	snapshotConfig(t, s, db)
	restartReader(t, s)
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	for date, want := range map[string][]string{"20380119 031408": {id}, "20380119 031409": nil} {
		c.ExpectCmd(230, "NEWNEWS e2e.test %s GMT", date)
		if got := c.ReadDotLines(); !slices.Equal(got, want) {
			t.Errorf("NEWNEWS %s GMT from the SQLite snapshot: %q, want %q", date, got, want)
		}
	}
}
