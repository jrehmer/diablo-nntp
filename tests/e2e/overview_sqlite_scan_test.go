package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Count work, not elapsed time. A single sqlite3_step must not scan the
// hidden prefix. Navigation must not issue a point query per missing number.
const sqliteWork = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/select.h>
#include <unistd.h>
/* from sqlite3.h, which is not on the default path everywhere */
typedef struct sqlite3_stmt sqlite3_stmt;
enum { SQLITE_ROW = 100, SQLITE_DONE = 101, SQLITE_STMTSTATUS_VM_STEP = 4 };
/*MARK*/
/* rows that NEXT or LAST read since the event loop last looked at the clients */
static int passrows;
/* and the work of these and of the search for a Message-ID */
static int passwork;

int select(int n, fd_set *r, fd_set *w, fd_set *e, struct timeval *tv) {
    static int (*real)(int, fd_set *, fd_set *, fd_set *, struct timeval *);

#ifdef __NetBSD__
    if (!real) real = dlsym(RTLD_NEXT, "__select50");	/* <sys/select.h> renames select() to it */
#else
    if (!real) real = dlsym(RTLD_NEXT, "select");
#endif
    passrows = passwork = 0;
    return real(n, r, w, e, tv);
}

int sqlite3_step(sqlite3_stmt *s) {
    static int (*step)(sqlite3_stmt *);
    static int (*status)(sqlite3_stmt *, int, int);
    static int (*cols)(sqlite3_stmt *);
    static int probes, longstep, longsearch;
    int before, rc;

    if (!step) {
        step = dlsym(RTLD_NEXT, "sqlite3_step");
        status = dlsym(RTLD_NEXT, "sqlite3_stmt_status");
        cols = dlsym(RTLD_NEXT, "sqlite3_column_count");
    }
    before = status(s, SQLITE_STMTSTATUS_VM_STEP, 0);
    rc = step(s);
    if (cols(s) == 7) {
        if (rc == SQLITE_DONE && ++probes == 1) shim_mark("observed");
        if (probes == 3000 && rc == SQLITE_DONE) shim_mark("walked holes");
        if (status(s, SQLITE_STMTSTATUS_VM_STEP, 0)-before > 5000 && !longstep++)
            shim_mark("unbounded step");
    }
    if (cols(s) == 1 || cols(s) == 2) {
        passwork += status(s, SQLITE_STMTSTATUS_VM_STEP, 0)-before;
        if (passwork > 20000 && !longsearch++) shim_mark("unbounded search");
    }
    if (cols(s) == 2 && rc == SQLITE_ROW && ++passrows == 1000)
        shim_mark("no pause");
    return rc;
}
`

func TestSQLiteReaderScan(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite reader and converter")
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{NoStart: true, Spool: spool, Groups: []string{"e2e.test", "e2e.other"}, Files: map[string]string{"dexpire.ctl": "*:x30:l1:a60000\n"}})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=60000")
	s.Run(t, "dgrpctl", "adjust", "e2e.other", "NE", "=1")
	db := filepath.Join(s.Dir, "aged.db")
	snapshotConfig(t, s, db)
	t.Run("missing", func(t *testing.T) { rejectSnapshot(t, s, "No such file") })
	// Aged rows 1 and 3..14000, a large hole, two readable endpoints. The aged rows have two
	// Message-IDs, each with 7000 headers. e2e.other has an article with one of the two.
	const seed = `import sys,sqlite3,time
sys.path.insert(0,sys.argv[1])
from doverstore import SCHEMA,store_article
now=int(time.time())
with sqlite3.connect(sys.argv[2]) as d:
 d.executescript(SCHEMA)
 d.execute("INSERT INTO snapshot VALUES (1,?)",(now-172800,))
 d.execute("INSERT INTO newsgroup VALUES (1,?,1,60000,1,0),(2,?,1,1,1,0)",(b'e2e.test',b'e2e.other'))
 for i in [*range(1,14001),60000,0]:
  a=store_article(d,b"Subject: item %d\r\nMessage-ID: <%s@test.invalid>\r\nFrom: a@test.invalid\r\nDate: Tue, 1 Jan 2019 00:00:00 GMT\r\n"%(i,b"ab"[i%2:i%2+1]))
  d.execute("INSERT INTO membership VALUES(?,?,?,?,128,1)",(1 if i else 2,i or 1,a,now if i in (0,2,60000) else now-172800))
`
	if out, err := exec.Command("python3", "-B", "-c", seed, filepath.Dir(tool), db).CombinedOutput(); err != nil {
		t.Fatalf("prepare: %v %s", err, out)
	}
	t.Run("bounds", func(t *testing.T) {
		s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=59999")
		defer s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=60000")
		rejectSnapshot(t, s, "groups or bounds differ")
	})
	// e2e.test has two records and e2e.other none: as many records as groups in the snapshot
	t.Run("duplicate", func(t *testing.T) {
		path := filepath.Join(s.Dir, "dactive.kp")
		active, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		defer writeOver(t, path, active)
		var lines []string
		for _, line := range strings.SplitAfter(string(active), "\n") {
			if strings.HasPrefix(line, "+") && strings.Contains(line, ":e2e.other ") {
				continue
			}
			lines = append(lines, line)
			if strings.HasPrefix(line, "+") {
				lines = append(lines, line)
			}
		}
		writeOver(t, path, []byte(strings.Join(lines, "")))
		rejectSnapshot(t, s, "group e2e.test has two records")
	})
	t.Run("readonly", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write a file of mode 0444")
		}
		if err := os.Chmod(db, 0o444); err != nil {
			t.Fatal(err)
		}
		if out, err := runWith(t, s, "", nil, "dreaderd", "-t", "-p", PathHost, "-h", PathHost); err != nil {
			t.Errorf("a read-only database was refused: %v %s", err, out)
		}
		path := filepath.Join(s.Dir, "dactive.kp")
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(path, 0o644)
		rejectSnapshot(t, s, "cannot open "+path+" read-write: ")
	})
	t.Run("lock", func(t *testing.T) {
		env, dir := s.Env, t.TempDir()
		defer func() { s.Env = env }()
		on, log := filepath.Join(dir, "on"), filepath.Join(dir, "log")
		writeOver(t, on, nil)
		s.Env = append(slices.Clip(env), lockFaultEnv(lockFaultShim(t)), "LOCKFAULT=enolck", "LOCKFAULT_FILE=dactive.kp", "LOCKFAULT_ON="+on, "LOCKFAULT_LOG="+log)
		rejectSnapshot(t, s, "cannot lock ")
		os.Remove(log)
		go func() { // the lock works after the first failure
			for i := 0; i < 1000 && !exists(log); i++ {
				time.Sleep(10 * time.Millisecond)
			}
			os.Remove(on)
		}()
		if out, err := runWith(t, s, "", nil, "dreaderd", "-t", "-p", PathHost, "-h", PathHost); err != nil || !exists(log) {
			t.Errorf("one failed lock: %v %s", err, out)
		}
	})
	// started with the read-only database
	mark := filepath.Join(t.TempDir(), "work")
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "sqlitework", withMark(sqliteWork))), "SHIM_MARK="+mark)
	startReader(t, s, s.Addr)
	defer s.Proc.Stop()
	c, other := s.Reader(t), s.Reader(t)
	defer c.Close()
	defer other.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(224, "OVER 1-60000")
	rows := c.ReadDotLines()
	if len(rows) != 2 || !strings.HasPrefix(rows[0], "2\t") || !strings.HasPrefix(rows[1], "60000\t") {
		t.Fatalf("age filter: %d rows", len(rows))
	}
	if len(shimMarked(mark, "observed")) == 0 {
		t.Fatal("did not observe SQLite scan")
	}
	if len(shimMarked(mark, "unbounded step")) != 0 {
		t.Error("one step scanned the hidden rows")
	}
	c.ExpectCmd(423, "STAT 1")
	c.ExpectCmd(211, "GROUP e2e.test")
	if line := c.ExpectCmd(223, "NEXT"); !strings.HasPrefix(line, "223 2 ") {
		t.Fatal(line)
	}
	c.MustSend("NEXT\r\nLAST\r\n")
	other.ExpectCmd(111, "DATE")
	for _, prefix := range []string{"223 60000 ", "223 2 "} {
		line := c.ExpectStatus(223, "navigation across the gap")
		if !strings.HasPrefix(line, prefix) {
			t.Fatalf("%s, want %s", line, prefix)
		}
	}
	c.ExpectCmd(422, "LAST")
	c.ExpectCmd(223, "STAT 60000")
	c.ExpectCmd(421, "NEXT")
	byID := func(group, id, subject string) {
		t.Helper()
		c.ExpectCmd(211, "GROUP %s", group)
		if subject == "" {
			c.ExpectCmd(430, "OVER %s", id)
			return
		}
		c.ExpectCmd(224, "OVER %s", id)
		if rows := c.ReadDotLines(); len(rows) != 1 || !strings.HasPrefix(rows[0], "0\t"+subject+"\t") {
			t.Errorf("OVER %s in %s: %.200q, want the article %q", id, group, rows, subject)
		}
	}
	byID("e2e.other", "<a@test.invalid>", "item 0")
	byID("e2e.other", "<b@test.invalid>", "")
	if len(shimMarked(mark, "unbounded search")) != 0 {
		t.Error("a Message-ID search in a group of one article read all headers with the Message-ID")
	}
	if len(shimMarked(mark, "walked holes")) != 0 {
		t.Error("navigation probed each missing number")
	}
	if len(shimMarked(mark, "no pause")) != 0 {
		t.Error("navigation over hidden rows did not let other clients in")
	}
	// a group with more numbers than headers, after the checks: this search reads 7000 rows
	byID("e2e.test", "<a@test.invalid>", "item 60000")
	byID("e2e.test", "<b@test.invalid>", "") // all of them have aged out
}
