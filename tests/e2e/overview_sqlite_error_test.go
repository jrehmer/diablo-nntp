package e2e

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// While the file SQL_FAIL exists ("<n> <text>"), a statement with text in its SQL fails after n more steps,
// as with a damaged page; sqlite3_reset() then gives the error again.
const sqliteFault = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
typedef struct sqlite3_stmt sqlite3_stmt;
enum { SQLITE_CORRUPT = 11 };
static sqlite3_stmt *bad;

int sqlite3_step(sqlite3_stmt *s) {
    static int (*real)(sqlite3_stmt *);
    static const char *(*sql)(sqlite3_stmt *);
    static int steps;
    char what[64];
    int n;
    FILE *f = fopen(getenv("SQL_FAIL"), "r");

    if (!real) {
        real = (int (*)(sqlite3_stmt *))dlsym(RTLD_NEXT, "sqlite3_step");
        sql = (const char *(*)(sqlite3_stmt *))dlsym(RTLD_NEXT, "sqlite3_sql");
    }
    if (!f) {
        steps = 0;
    } else {
        int ok = fscanf(f, "%d %63[^\n]", &n, what) == 2;
        fclose(f);
        if (ok && strstr(sql(s), what) && steps++ >= n) {
            bad = s;
            return SQLITE_CORRUPT;
        }
    }
    return real(s);
}

int sqlite3_reset(sqlite3_stmt *s) {
    static int (*real)(sqlite3_stmt *);
    int rc;

    if (!real) real = (int (*)(sqlite3_stmt *))dlsym(RTLD_NEXT, "sqlite3_reset");
    rc = real(s);
    if (s != bad) return rc;
    bad = NULL;
    return SQLITE_CORRUPT;
}
`

// TestSQLiteReaderError: a read of the snapshot that fails is no missing group or article and no end of a
// list. Before the status line the client gets 403 and keeps its group and article; after it the connection
// ends without the "." line (XZVER: within the stream). general.log has one line, with the group.
func TestSQLiteReaderError(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	const rows = 66 // a page is 64
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"path_generallog": "%s/general.log"},
		Access: strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)})
	id := msgID(t)
	arts := [][]string{newArticle(id, "e2e.test", "item 1", "body")}
	for i := 2; i <= rows; i++ {
		arts = append(arts, newArticle(msgID(t), "e2e.test", fmt.Sprintf("item %d", i), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	largeGroupHigh(t, s, rows)
	s.Proc.Stop()
	useSnapshot(t, s)
	fail := filepath.Join(t.TempDir(), "fail")
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "sqlitefault", sqliteFault)), "SQL_FAIL="+fail)
	startReader(t, s, s.Addr)

	const bounds, seek, find, row = "SELECT first", "SELECT number,received", "a.message_id=", "m.article_size"
	for _, tc := range []struct {
		cmd   string
		steps int
		sql   string
		code  int
		part  bool // some lines come before the end, not all: a pass ends with the page or the output buffer
	}{
		{"GROUP e2e.test", 0, bounds, 403, false},
		{"LISTGROUP e2e.test", 0, bounds, 403, false},
		{"STAT 3", 0, row, 403, false},
		{"STAT", 0, row, 403, false},
		{"ARTICLE 2", 1, row, 403, false}, // read again after the answer of the spool server
		{"NEXT", 0, seek, 403, false},
		{"LAST", 0, seek, 403, false},
		{"NEXT", 0, row, 403, false},
		{"OVER 1", 0, row, 403, false},
		{"OVER " + id, 0, find, 403, false},
		{"XHDR Subject " + id, 0, find, 403, false},
		{"OVER " + id, 0, row, 403, false}, // the record is read before the answer starts (D-772)
		{"HDR Subject " + id, 0, row, 403, false},
		{"OVER 1-", 64, row, 224, true},
		{"XOVER 1-", 0, row, 224, false},
		{"HDR Subject 1-", 64, row, 225, true},
		{"XPAT Subject 1- *", 64, row, 221, true},
		{"XZVER 1-", 64, row, 224, false},
		{"LISTGROUP e2e.test", 64, row, 211, true},
		{"NEWNEWS e2e.test 19700101 000000 GMT", 64, row, 230, true},
	} {
		t.Run(fmt.Sprintf("%s after %d of %s", strings.Fields(tc.cmd)[0], tc.steps, tc.sql), func(t *testing.T) {
			c := s.Reader(t)
			defer c.Close()
			c.ExpectCmd(211, "GROUP e2e.test")
			current := c.ExpectCmd(223, "STAT 2")
			logged := strings.Count(generalLog(s), "readeroverdb: ")
			writeOver(t, fail, fmt.Appendf(nil, "%d %s\n", tc.steps, tc.sql))
			defer os.Remove(fail)
			c.ExpectCmd(tc.code, "%s", tc.cmd)
			if strings.HasPrefix(tc.cmd, "XZVER") {
				if b, err := inflate(t, c); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("the stream ends with %v after %d bytes, want it cut short", err, len(b))
				}
			} else if tc.code != 403 {
				lines, err := c.TryReadDotLines()
				if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) || len(lines) >= rows || (len(lines) > 0) != tc.part {
					t.Errorf("%d lines, then %v, want a closed connection (after some of the lines: %v)", len(lines), err, tc.part)
				}
			}
			if l := generalLog(s); strings.Count(l, "readeroverdb: ") != logged+1 || !strings.HasPrefix(l[strings.LastIndex(l, "readeroverdb: "):], "readeroverdb: e2e.test: ") {
				t.Errorf("want one more line about e2e.test after %d:\n%s", logged, l)
			}
			if tc.code == 403 {
				if err := os.Remove(fail); err != nil {
					t.Fatal(err)
				}
				if got := c.ExpectCmd(223, "STAT"); got != current {
					t.Errorf("STAT: %q, want still %q", got, current)
				}
			}
		})
	}
}

// TestSQLiteLiveError: the same with the live store, whose numbers and headers come from statements of
// their own. LIST ACTIVE does not leave out a group it could not read, and a failed command leaves
// nothing behind for the next one.
func TestSQLiteLiveError(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"path_generallog": "%s/general.log",
		"readerfeedforks": "1", "readerautoaddtoactive": "off"}})
	var arts [][]string
	for i := 1; i <= 3; i++ {
		arts = append(arts, newArticle(msgID(t), "e2e.test", fmt.Sprintf("item %d", i), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	largeGroupHigh(t, s, 3)
	s.Proc.Stop()
	useSnapshot(t, s)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "live")
	s.Run(t, "doverwriter", "init", filepath.Join(s.Dir, "reader.sqlite"), db)
	appendConfig(t, s, "\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n")
	fail := filepath.Join(t.TempDir(), "fail")
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "sqlitefault", sqliteFault)), "SQL_FAIL="+fail)
	startReader(t, s, s.Addr)

	const numbers, row, block = "SELECT low,high,first", "m.article_size", "SELECT first_num"
	for _, tc := range []struct {
		cmd, sql string
		code     int
	}{
		// first: the reader keeps the last block it read
		{"OVER 1-", block, 224},
		{"STAT 3", block, 403},
		{"GROUP e2e.test", numbers, 403},
		{"LISTGROUP e2e.test", numbers, 403},
		{"STAT 3", numbers, 403},
		{"NEXT", numbers, 403},
		{"LAST", numbers, 403},
		{"OVER 1-", numbers, 403},
		{"STAT 3", row, 403},
		{"LIST ACTIVE", numbers, 215},
		{"OVER 1-", row, 224},
	} {
		t.Run(tc.cmd+" "+tc.sql, func(t *testing.T) {
			c := s.Reader(t)
			defer c.Close()
			c.ExpectCmd(211, "GROUP e2e.test")
			var current string
			if tc.sql != block {
				current = c.ExpectCmd(223, "STAT 2")
			}
			writeOver(t, fail, fmt.Appendf(nil, "0 %s\n", tc.sql))
			defer os.Remove(fail)
			c.ExpectCmd(tc.code, "%s", tc.cmd)
			if tc.code != 403 {
				if lines, err := c.TryReadDotLines(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) || len(lines) > 0 {
					t.Errorf("%q, then %v, want a closed connection", lines, err)
				}
				return
			}
			if err := os.Remove(fail); err != nil {
				t.Fatal(err)
			}
			if got := c.ExpectCmd(223, "STAT"); current != "" && got != current {
				t.Errorf("STAT: %q, want still %q", got, current)
			}
			c.ExpectCmd(423, "STAT 9")
		})
	}
}
