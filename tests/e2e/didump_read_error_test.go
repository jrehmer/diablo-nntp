package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// readFailSource is an LD_PRELOAD shim: read() of a descriptor whose path ends in
// READFAIL_PATH fails with EIO on its READFAIL_CALL-th call (counted over those descriptors
// only) and every call after it, and appends a line to the file READFAIL_MARK when it does.
// With READFAIL_EOF set such a call returns 0, as at the end of the file, instead of the error.
// With READFAIL_SHORT set the second call gives 10 bytes only.  With READFAIL_ONCE set the calls
// after the failing one are passed on again (the short second call is still short).
// __read_chk is read() as a build with _FORTIFY_SOURCE calls it for a buffer of known size.
const readFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
static int
fail(int fd)
{
    static int calls;
    const char *suffix = getenv("READFAIL_PATH");
    const char *at = getenv("READFAIL_CALL");
    const char *mark = getenv("READFAIL_MARK");
    char path[4096];
    size_t n, m;
    FILE *f;

    if (suffix == NULL || at == NULL)
	return 0;
    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    m = strlen(suffix);
    if (n < m || strcmp(path + n - m, suffix) != 0)
	return 0;
    if (calls == 1 && getenv("READFAIL_SHORT") != NULL) {
	++calls;
	if (mark != NULL && (f = fopen(mark, "a")) != NULL) {
	    fprintf(f, "short read\n");
	    fclose(f);
	}
	return 2;
    }
    if (++calls < atoi(at))
	return 0;
    if (calls > atoi(at) && getenv("READFAIL_ONCE") != NULL)
	return 0;
    if (mark != NULL && (f = fopen(mark, "a")) != NULL) {
	fprintf(f, "read %d of %s\n", calls, path);
	fclose(f);
    }
    errno = EIO;
    return 1;
}

ssize_t
read(int fd, void *buf, size_t len)
{
    static ssize_t (*real)(int, void *, size_t);

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    switch (fail(fd)) {
    case 2:
	return real(fd, buf, len > 10 ? 10 : len);
    case 1:
	return getenv("READFAIL_EOF") != NULL ? 0 : -1;
    }
    return real(fd, buf, len);
}

#ifdef __GLIBC__
ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}
#endif
`

// TestDidumpReadError (D-287): when read() of the history failed in the
// middle of a dump, didump printed "Error reading file" on stderr but still ended the dump
// with the "." line and exit status 0, so a didump | diload could take a cut dump for the
// whole history. Now the dump has no "." line after a read error and didump
// exits 1.
//
// A preloaded library makes the third read() of dhistory fail with EIO: the header and the
// first block of records are read, so entries are printed before the error. A history cut
// short (a truncated file) does not reach this path: read() returns the last whole block and
// then 0, and didump dumps the whole records there are. The same history dumped without the
// fault ends with "." and exit status 0. Fails on main: "." and exit status 0 after the error.
func TestDidumpReadError(t *testing.T) {
	so := preloadShim(t, "readfail", readFailSource)
	s := NewSite(t, SiteOptions{})
	s.Inject(t, "e2e.test", 3)
	hist := filepath.Join(s.Dir, "dhistory")

	didump := func(env ...string) (stdout, stderr string, err error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "didump"), hist)
		cmd.Dir = s.Dir
		cmd.Env = append(append(os.Environ(), s.Env...), env...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err = cmd.Run()
		return out.String(), errOut.String(), err
	}
	lastLine := func(s string) string {
		lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
		return lines[len(lines)-1]
	}
	dumpLines := func(s string) (n int) {
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(line, "DUMP ") {
				n++
			}
		}
		return n
	}

	// without the fault: the whole dump and its end line
	out, errOut, err := didump()
	if err != nil || lastLine(out) != "." || dumpLines(out) != 3 {
		t.Fatalf("didump of the good history: %v, want 3 DUMP lines and \".\" last\n%s\n%s", err, out, errOut)
	}

	// The first data read gives ten bytes. The next read supplies the
	// rest or fails. Neither case is a successful empty dump.
	for _, at := range []string{"100", "3"} {
		marker := filepath.Join(t.TempDir(), "short")
		got, diag, e := didump(lockFaultEnv(so), "READFAIL_PATH=/dhistory", "READFAIL_CALL="+at,
			"READFAIL_SHORT=1", "READFAIL_MARK="+marker)
		b, readErr := os.ReadFile(marker)
		if readErr != nil || !strings.Contains(string(b), "short read\n") {
			t.Fatalf("short read not seen: %v, %s", readErr, diag)
		}
		if at == "100" {
			if e != nil || got != out {
				t.Errorf("short read lost data: %v\n%s\n%s", e, got, diag)
			}
		} else {
			var exit *exec.ExitError
			if !strings.Contains(string(b), "read 3 of ") || !errors.As(e, &exit) || exit.ExitCode() != 1 ||
				lastLine(got) == "." || !strings.Contains(diag, "Error reading file") {
				t.Errorf("short read then EIO: %v, want exit 1 without dot\n%s\n%s", e, got, diag)
			}
		}
	}

	mark := filepath.Join(t.TempDir(), "readfail")
	out, errOut, err = didump(lockFaultEnv(so), "READFAIL_PATH=/dhistory", "READFAIL_CALL=3", "READFAIL_MARK="+mark)
	if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
		t.Fatalf("the read fault was never hit (%v):\n%s\n%s", rerr, out, errOut)
	}
	if !strings.Contains(errOut, "Error reading file") {
		t.Errorf("didump did not report the read error:\n%s", errOut)
	}
	if dumpLines(out) == 0 {
		t.Errorf("no entries dumped before the read error (the fault came too early):\n%s\n%s", out, errOut)
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "." {
			t.Errorf("didump ended a cut dump with the \".\" line:\n%s", out)
			break
		}
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("didump after a read error: %v, want exit status 1\n%s", err, errOut)
	}
}

// TestDidumpFollowReadError (D-287): didump -f waits at the end of the
// history for new entries. A read error there went back to waiting, printed "Error reading file"
// every 100 ms and never ended. Now it ends like the plain dump: no "." line, exit status 1.
// With -f the dump starts at the end: the header is read (call 1), the first read is at the end
// of the file (call 2, 0 bytes: didump keeps waiting, as before), and the next one fails (call 3).
// Fails on main: didump is still running when the 10 s limit stops it.
func TestDidumpFollowReadError(t *testing.T) {
	so := preloadShim(t, "readfail", readFailSource)
	s := NewSite(t, SiteOptions{})
	s.Inject(t, "e2e.test", 1)
	mark := filepath.Join(t.TempDir(), "readfail")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "didump"), "-f", filepath.Join(s.Dir, "dhistory"))
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
		"READFAIL_PATH=/dhistory", "READFAIL_CALL=3", "READFAIL_MARK="+mark)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	short := errOut.String()
	if len(short) > 1500 {
		short = short[:1500] + " ..."
	}
	if b, rerr := os.ReadFile(mark); rerr != nil || len(b) == 0 {
		t.Fatalf("the read fault was never hit (%v):\n%s", rerr, short)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("didump -f after a read error: %v, want exit status 1 (ctx: %v)\n%s", err, ctx.Err(), short)
	}
	if n := strings.Count(errOut.String(), "Error reading file"); n != 1 {
		t.Errorf("the read error was reported %d times, want once:\n%s", n, short)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if line == "." {
			t.Errorf("didump -f printed the \".\" line after a read error:\n%s", out.String())
			break
		}
	}
}

// TestDidumpHashTable (D-697): didump -H finds the entry of a hash in a history with a hash table
// of hsize 512m (a sparse file with one table entry), and didump -t reads the whole table (of
// hsize 256k here) also when each read gives only a part, as Linux does for the 2 GB of hsize
// 512m. didump -N with more records than there are begins with the first one, not in the table.
// Fails before the fix: "Bad hash size" and exit status 0 for hsize 128m and more, "Unable to
// read hash table array" for -t, and thousands of entries for -N.
func TestDidumpHashTable(t *testing.T) {
	so := preloadShim(t, "shortread", withMark(shortReadSource))
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "32"}})
	hist := tableHistory(t, s)
	b, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}

	// HistHead: hmagic, hashSize (4 bytes each) and 8 bytes more; the table; the records
	const head, small, big = 16, 256 << 10, 512 << 20
	r := tableRecords[1]
	index := int(r.h1 ^ r.h2)
	sparse := filepath.Join(t.TempDir(), "dhistory")
	f, err := os.Create(sparse)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	binary.NativeEndian.PutUint32(b[4:], big)
	for _, w := range []struct {
		data []byte
		off  int64
	}{
		{b[:head], 0},
		{b[head+4*(index%small):][:4], head + 4*int64(index%big)},
		{b[head+4*small:], head + 4*big},
	} {
		if _, err := f.WriteAt(w.data, w.off); err != nil {
			t.Fatal(err)
		}
	}
	out, err := s.TryRun("didump", "-H", r.id, sparse)
	if err != nil || !strings.Contains(out, " "+r.id+".") {
		t.Errorf("didump -H with hsize 512m: %v, want the record %s\n%s", err, r.id, out)
	}
	if out = s.Run(t, "dhisctl", "-h", sparse); !strings.Contains(out, "Hash Table Size : 2147483648 Bytes") {
		t.Errorf("dhisctl -h with hsize 512m: %s", out)
	}

	// -z exposes a dump starting at the reserved record. 100000000
	// records of 28 bytes exceed the signed 32-bit range.
	want := s.Run(t, "didump", "-q", "-e", "-z", hist)
	if !strings.Contains(want, "ENTRIES 3\n") || strings.Count(want, "DUMP ") != len(tableRecords) {
		t.Fatalf("unexpected plain dump: %s", want)
	}
	for _, count := range []string{"-30000", "-100000", "-100000000"} {
		out, err = s.TryRun("didump", "-q", "-e", "-z", count, hist)
		if err != nil || out != want {
			t.Errorf("didump %s: %v, want the plain dump\n%s", count, err, out)
		}
	}

	mark := filepath.Join(t.TempDir(), "mark")
	s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark)
	out, err = s.TryRun("didump", "-t", hist)
	if len(shimMarked(mark, "short")) == 0 {
		t.Fatalf("no read was cut short: %v\n%s", err, out)
	}
	if n := strings.Count(out, "Index "); err != nil || n != len(tableRecords) {
		t.Errorf("didump -t: %v and %d table entries, want %d\n%s", err, n, len(tableRecords), out)
	}
}

// TestDidumpFollowPartialRecord (D-697): didump -f reads at the end of the history while a writer
// has added only 10 of the 28 bytes of a record; the rest and two more records follow. Once didump
// is at the end before the record begins, once it is started when a part of it is there. Expected:
// all three records are printed. Fails before the fix: didump went on inside the record, and read
// every later one from the wrong place. A plain dump of the cut history ends as before,
// with the whole records and the "." line.
func TestDidumpFollowPartialRecord(t *testing.T) {
	// A failed append can be rolled back, or its prefix cleared after a
	// crash. Hold the dump between reads while a different record arrives.
	for _, mode := range []string{"rollback", "repair"} {
		t.Run(mode, func(t *testing.T) {
			so := preloadShim(t, "partial", partialReadSource)
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "32"}})
			hist := newHistory(t, s)
			st, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			// First 16 bytes of a record, through both halves of the hash.
			var prefix [16]byte
			binary.NativeEndian.PutUint32(prefix[4:], uint32(time.Now().Unix()/60))
			binary.NativeEndian.PutUint32(prefix[8:], 0x1111111)
			binary.NativeEndian.PutUint32(prefix[12:], 1)
			f, err := os.OpenFile(hist, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt(prefix[:], st.Size()); err != nil {
				t.Fatal(err)
			}

			hold := t.TempDir()
			env := []string{lockFaultEnv(so), "PARTIAL_HOLD=" + hold}
			_, in, out, done := histCmd(t, s, env, "didump", "-q", hist)
			in.Close()
			testkit.WaitFor(t, 30*time.Second, "didump to read the prefix", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			if mode == "rollback" {
				if err := f.Truncate(st.Size()); err != nil {
					t.Fatal(err)
				}
			}
			id := addRecord(t, s, hist)
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("didump: %v\n%s", err, out.String())
			}
			want := s.Run(t, "didump", "-q", hist)
			if out.String() != want || strings.Count(want, "DUMP ") != 1 || !strings.Contains(want, "DUMP "+id) {
				t.Errorf("dump between writes: %q, want only the new record as in %q", out.String(), want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		cut  bool // didump is started when the part of the record is there
		flag string
	}{
		{"cut while it follows", false, "-f"},
		{"cut at the start", true, "-f"},
		{"large count at the start", true, "-f100000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "32"}})
			hist := tableHistory(t, s)
			whole, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(hist, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			write := func(from, to int) {
				t.Helper()
				if _, err := f.WriteAt(whole[from:to], int64(from)); err != nil {
					t.Fatal(err)
				}
			}
			begin := len(whole) - 28
			cut := func() {
				t.Helper()
				write(begin, begin+10)
				if out, err := s.TryRun("didump", hist); err != nil || strings.Count(out, "DUMP ") != 2 || !strings.Contains(out, "\n.\n") {
					t.Errorf("didump of the cut history: %v, want 2 DUMP lines and the \".\" line\n%s", err, out)
				}
			}
			if err := f.Truncate(int64(begin)); err != nil {
				t.Fatal(err)
			}
			if tc.cut {
				cut()
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dump, err := os.Create(filepath.Join(t.TempDir(), "dump"))
			if err != nil {
				t.Fatal(err)
			}
			defer dump.Close()
			cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "didump"), tc.flag, "-l", hist)
			cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
			cmd.Stdout, cmd.Stderr = dump, dump
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); cmd.Wait() }()
			has := func(what string) func() bool {
				return func() bool {
					b, _ := os.ReadFile(dump.Name())
					return strings.Contains(string(b), what)
				}
			}
			testkit.WaitFor(t, 30*time.Second, "didump to be at the end", has("\n@"))
			if tc.flag != "-f" {
				testkit.WaitFor(t, testkit.Deadline(), "both earlier records", func() bool {
					return has("DUMP "+tableRecords[0].id)() && has("DUMP "+tableRecords[1].id)()
				})
			}
			if !tc.cut {
				cut()
			}
			time.Sleep(time.Second) // didump reads the end ten times a second
			write(begin+10, len(whole))
			_, in, out, done := histCmd(t, s, nil, "diload", hist)
			io.WriteString(in, dumpLine(0x4444444, 4)+dumpLine(0x5555555, 5))
			in.Close()
			if err := <-done; err != nil {
				t.Fatalf("diload: %v\n%s", err, out.String())
			}
			ok := testkit.Poll(10*time.Second, func() bool {
				return has("DUMP "+tableRecords[2].id)() && has("DUMP 04444444.00000004")() && has("DUMP 05555555.00000005")()
			})
			if !ok {
				b, _ := os.ReadFile(dump.Name())
				t.Errorf("didump -f did not print the three records:\n%s", b)
			}
		})
	}
}
