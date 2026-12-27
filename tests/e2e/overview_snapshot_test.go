package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func snapshotConfig(t *testing.T, s *Site, db string) {
	t.Helper()
	appendConfig(t, s, "\nreaderoverstore sqlite\nreaderoverdb "+db+"\n")
}

// rejectSnapshot wants the message want from dreaderd -t and from a start, and no reader.
func rejectSnapshot(t *testing.T, s *Site, want string) {
	t.Helper()
	for _, mode := range []string{"-t", "-d"} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dreaderd"), mode, "-p", PathHost, "-h", PathHost, "-P", s.Addr)
		cmd.Dir, cmd.Env, cmd.WaitDelay = s.Dir, append(os.Environ(), s.Env...), time.Second
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Errorf("dreaderd %s runs, want a rejection containing %q", mode, want)
		} else if err == nil || !strings.Contains(string(out), want) {
			t.Errorf("dreaderd %s: want a rejection containing %q, got %v %s", mode, want, err, out)
		}
		cancel()
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestSQLiteReaderDisabled(t *testing.T) {
	// this text is in ovsqlite.c alone: ask the program, not the environment, how it was built
	if b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd")); err != nil {
		t.Fatal(err)
	} else if bytes.Contains(b, []byte("SELECT application_id=")) {
		t.Skip("for a build without --with-sqlite")
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	snapshotConfig(t, s, filepath.Join(s.Dir, "missing.sqlite"))
	rejectSnapshot(t, s, "--with-sqlite")
}

// TestSQLiteReaderConfig: a wrong value of the two settings is named, in every build.
func TestSQLiteReaderConfig(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"readeroverstore sqllite", "readeroverstore must be legacy, sqlite or sqlite-live: sqllite"},
		{"readeroverdb db/overview.sqlite", "readeroverdb must be an absolute path: db/overview.sqlite"},
	} {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		appendConfig(t, s, "\n"+tc.line+"\n")
		rejectSnapshot(t, s, tc.want)
	}
}

// useSnapshot converts the stopped reader's overview and sets the reader to the database.
func useSnapshot(t *testing.T, s *Site) {
	t.Helper()
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite reader and converter")
	}
	db := filepath.Join(s.Dir, "reader.sqlite")
	out, err := exec.Command("python3", tool, "convert", "--layout", "crc", "--active", filepath.Join(s.Dir, "dactive.kp"),
		"--group-root", filepath.Join(s.Dir, "spool", "group"), "--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"),
		"--exporter", filepath.Join(s.Bin, "doverstore-export"), db).CombinedOutput()
	if err != nil {
		t.Fatalf("convert: %v %s", err, out)
	}
	snapshotConfig(t, s, db)
}

// sameFromSnapshot, in the opt-in run with the SQLite reader, compares its replies about e2e.test with
// those of the native reader of s, which runs, also after an XNUMBERING that leaves no current article,
// and those to more after a new GROUP.
func sameFromSnapshot(t *testing.T, s *Site, more ...string) {
	t.Helper()
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		return
	}
	replies := func() (got []string) {
		c := s.Reader(t)
		defer c.Close()
		for _, cmd := range append([]string{"GROUP e2e.test", "STAT", "LAST", "NEXT", "LISTGROUP e2e.test", "OVER 1-", "NEXT",
			"XNUMBERING window", "STAT", "LAST", "OVER 1-", "NEXT", "XNUMBERING rfc3977", "STAT", "NEXT", "LAST", "OVER 1-",
			"XNUMBERING rfc977", "GROUP e2e.test"}, more...) {
			code, line := c.Cmd("%s", cmd)
			got = append(got, cmd+": "+line)
			if code == 224 || code == 225 || strings.HasPrefix(cmd, "LISTGROUP") {
				got = append(got, c.ReadDotLines()...)
			}
		}
		c.ExpectCmd(205, "QUIT")
		return got
	}
	want := replies()
	s.Proc.Stop()
	useSnapshot(t, s)
	startReader(t, s, s.Addr)
	if got := replies(); !slices.Equal(got, want) {
		t.Errorf("SQLite: %q\nnative: %q", got, want)
	}
}

// TestSQLiteReaderNumbering compares NEXT and LAST with the native reader in each XNUMBERING
// mode. The groups lie above the RFC 3977 limit, on it and around it. After the command STAT
// without an argument, with rfc977 numbers, shows the current article.
func TestSQLiteReaderNumbering(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	const limit = 2147483647
	for _, first := range []int64{limit + 1, limit, limit - 1, limit - 2} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			ls := newLargeSite(t, first, 4, "")
			walk := func() []string {
				t.Helper()
				c := ls.conn(t)
				defer c.Close()
				var got []string
				for _, mode := range []string{"rfc977", "rfc3977", "window"} {
					for i := range ls.ids {
						for _, cmd := range []string{"NEXT", "LAST"} {
							c.ExpectCmd(203, "XNUMBERING rfc977")
							c.ExpectCmd(223, "STAT %d", ls.no(i))
							c.ExpectCmd(203, "XNUMBERING %s", mode)
							_, moved := c.Cmd("%s", cmd)
							c.ExpectCmd(203, "XNUMBERING rfc977")
							_, current := c.Cmd("STAT")
							got = append(got, fmt.Sprintf("%s %s from %d: %s, then STAT: %s", mode, cmd, ls.no(i), moved, current))
						}
					}
				}
				c.ExpectCmd(205, "QUIT")
				return got
			}
			want := walk()
			ls.s.Proc.Stop()
			useSnapshot(t, ls.s)
			startReader(t, ls.s, ls.s.Addr)
			for i, got := range walk() {
				if got != want[i] {
					t.Errorf("SQLite: %s\nnative: %s", got, want[i])
				}
			}
		})
	}
}

// clockSource gives gettimeofday() the second in CLOCK_FILE, always.
const clockSource = `#include <stdio.h>
#include <stdlib.h>
#include <sys/time.h>
#ifdef __FreeBSD__
#define void_tz struct timezone
#else
#define void_tz void
#endif
int
gettimeofday(struct timeval *restrict tv, void_tz *restrict tz)
{
    FILE *f = fopen(getenv("CLOCK_FILE"), "r");
    long now = 0;

    (void)tz;
    if (f == NULL || fscanf(f, "%ld", &now) != 1)
	abort();
    fclose(f);
    tv->tv_sec = now;
    tv->tv_usec = 0;
    return 0;
}
`

// TestSQLiteReaderAgeLimit: with a limit of 0.01 days (l0.01) an article goes at the same second
// as with the native reader. 0.01*86400.0 is 864, 0.01*24.0*60.0*60.0 a little less.
func TestSQLiteReaderAgeLimit(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "*:x30:l0.01\n"}})
	received := time.Now().Unix()
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "age", "body"))
	waitGroup(t, s, "211 1 1 1")
	s.Proc.Stop()
	clock := filepath.Join(s.Dir, "clock")
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "clock", clockSource)), "CLOCK_FILE="+clock)
	at := func(age int64) {
		t.Helper()
		s.WriteFile(t, "clock.new", fmt.Sprint(received+age))
		if err := os.Rename(clock+".new", clock); err != nil {
			t.Fatal(err)
		}
	}
	replies := func() (codes []int) {
		t.Helper()
		at(0)
		startReader(t, s, s.Addr)
		defer s.Proc.Stop()
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(211, "GROUP e2e.test")
		for age := int64(862); age < 875; age++ { // the feed can take some seconds
			at(age)
			code, _ := c.Cmd("STAT 1")
			codes = append(codes, code)
		}
		return codes
	}
	want := replies()
	if want[0] != 223 || want[len(want)-1] != 423 {
		t.Fatalf("native reader: %v, want 223 first and 423 last", want)
	}
	useSnapshot(t, s)
	if got := replies(); !slices.Equal(got, want) {
		t.Errorf("SQLite: %v\nnative: %v", got, want)
	}
}

// TestSQLiteReaderNocemQueue: a notice that is queued when the snapshot reader starts stays in
// the queue, and the native overview stays as it is. A start with the native reader then hides
// the article.
func TestSQLiteReaderNocemQueue(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readernocem": "on"}})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "spam", "body"))
	waitGroup(t, s, "211 1 1 1")
	s.Proc.Stop()
	_, notice := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
	config, err := os.ReadFile(filepath.Join(s.Dir, "diablo.config"))
	if err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(s.Dir, "spool", "group")
	before := overviewFileHashes(t, native)
	listed := func() bool {
		t.Helper()
		r := s.Reader(t)
		defer r.Close()
		ids, _ := readerIds(t, r, "e2e.test")
		return hasString(ids, id)
	}

	useSnapshot(t, s)
	startReader(t, s, s.Addr) // the start of dnocem comes before the first greeting
	if !listed() {
		t.Errorf("%s is not in the snapshot", id)
	}
	if strings.Contains(generalLog(s), "starting dnocem") {
		t.Error("the snapshot reader started dnocem")
	}
	s.Proc.Stop()
	if !exists(notice) {
		t.Error("the queued notice is gone after a start of the snapshot reader")
	}
	if !maps.Equal(before, overviewFileHashes(t, native)) {
		t.Error("the native overview changed under the snapshot reader")
	}

	s.WriteFile(t, "diablo.config", string(config))
	startReader(t, s, s.Addr)
	if !nocemPoll(15, func() bool { return !exists(notice) && !listed() }) {
		t.Errorf("15 s after a native start: notice queued %v, article listed %v", exists(notice), listed())
	}
}

// Use the converted CRC fixture in TestOfflineOverviewSQLite. Compare wire
// output with the original reader, including its holes and XPAT continuation.
func testSQLiteSnapshotReader(t *testing.T, s *Site, database, id, high string) {
	t.Helper()
	s.WriteFile(t, "dreader.access", strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1))
	capture := func(sql bool) map[string]string {
		t.Helper()
		startReader(t, s, s.Addr)
		defer s.Proc.Stop()
		c := s.Reader(t)
		defer c.Close()
		if sql {
			if !strings.HasPrefix(c.Greeting, "201 ") {
				t.Fatalf("snapshot greeting %q", c.Greeting)
			}
			c.ExpectCmd(440, "POST")
			peer := s.dialFrom(t, PeerIP)
			peer.Close()
			if !strings.HasPrefix(peer.Greeting, "502 ") {
				t.Fatalf("feed-only peer admitted by snapshot reader: %q", peer.Greeting)
			}
		}
		replies := map[string]string{}
		get := func(code int, cmd string, multi bool) {
			t.Helper()
			reply := c.ExpectCmd(code, "%s", cmd)
			if multi {
				reply += "\n" + string(c.RawUntilDot())
			}
			replies[cmd] = reply
		}
		get(211, "GROUP e2e.test", false)
		get(224, "OVER 1-72", true)
		rows := replies["OVER 1-72"]
		if !strings.Contains(rows, id) || !strings.Contains(rows, "e2e.other:"+high) || strings.Count(rows, "\tsnapshot article ") != 68 {
			t.Fatalf("unexpected range or crosspost, got %d overview rows", strings.Count(rows, "\tsnapshot article "))
		}
		get(224, "XOVER 1-72", true)
		get(225, "HDR Subject 1-72", true)
		get(221, "XPAT Subject 1-72 *", true)
		get(211, "LISTGROUP e2e.test", true)
		get(221, "HEAD 1", true)
		get(224, "OVER "+id, true)
		get(225, "HDR Subject "+id, true)
		for _, n := range []string{"2", "3", "4", "5"} {
			get(423, "STAT "+n, false)
		}
		get(223, "STAT 1", false)
		get(223, "NEXT", false)
		get(223, "LAST", false)
		get(230, "NEWNEWS e2e.test 000101 000000 GMT", true)
		get(223, "STAT", false)
		get(220, "ARTICLE 1", true)
		get(211, "GROUP e2e.other", false)
		get(224, "OVER "+high, true)
		get(211, "LISTGROUP e2e.other", true)
		get(211, "GROUP e2e.empty", false)
		c.ExpectCmd(205, "QUIT")
		return replies
	}
	want := capture(false)
	native := filepath.Join(s.Dir, "spool", "group")
	if err := os.Rename(native, native+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(native, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(s.Dir, "reader.sqlite")
	snapshotConfig(t, s, db)
	rejectSnapshot(t, s, "readeroverdb")
	data, err := os.ReadFile(database)
	if err != nil {
		t.Fatal(err)
	}
	writeOver(t, db, data)
	for _, sql := range []string{"DELETE FROM snapshot", "PRAGMA user_version=9", "PRAGMA application_id=0", "DROP INDEX article_by_message_id", "UPDATE newsgroup SET high=high+1"} {
		cmd := exec.Command("python3", "-c", "import sqlite3,sys; db=sqlite3.connect(sys.argv[1]); db.execute(sys.argv[2]); db.commit(); db.close()", db, sql)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		rejectSnapshot(t, s, "readeroverdb")
		writeOver(t, db, data)
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		writeOver(t, db+suffix, []byte("stale"))
		rejectSnapshot(t, s, "readeroverdb")
		if err := os.Remove(db + suffix); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(db, 0444); err != nil {
		t.Fatal(err)
	}
	if out, err := runWith(t, s, "", nil, "dreaderd", "-t", "-M", "0", "-p", PathHost, "-h", PathHost); err == nil || !strings.Contains(out, "at least one reader fork") {
		t.Fatalf("accepted feed-only configuration: %v %s", err, out)
	}
	got := capture(true)
	for cmd, w := range want {
		if got[cmd] != w {
			t.Errorf("%s: snapshot and native replies differ (%x vs %x)", cmd, sha256.Sum256([]byte(got[cmd])), sha256.Sum256([]byte(w)))
		}
	}
	if after, err := os.ReadFile(db); err != nil || !bytes.Equal(after, data) {
		t.Fatalf("reader changed the snapshot: %v", err)
	}
	t.Logf("SQLite reader matched %d native replies with the native group tree removed", len(want))
}
