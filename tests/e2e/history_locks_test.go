package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	testkit "github.com/go-while/nntp-testkit"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const expfExpired = 0x4000

// waitOpenLock waits up to 10s for another process to hold a shared lock on
// bytes 0-3 of hist, the lock a history opener holds. It reports whether it
// saw one (never before the fix).
func waitOpenLock(t *testing.T, hist string) bool {
	t.Helper()
	f, err := os.Open(hist)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
		if syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk) == nil && lk.Type == syscall.F_RDLCK {
			return true
		}
	}
	return false
}

// TestHistoryFastModeRefusedWhileOpen: fast mode (diload -f -u, also
// diloadfromspool -f -u) caches the hash table and writes it back at the
// end, so it must not run on a history another process has open. Every
// opener now holds a shared lock on bytes 0-3, and fast mode asks for an
// exclusive one without waiting. Fails on main: nobody held the lock, and
// diload -f -u ran beside a feeder and a reader.
func TestHistoryFastModeRefusedWhileOpen(t *testing.T) {
	fastLoad := func(t *testing.T, s *Site, hist string) {
		t.Helper()
		saw := waitOpenLock(t, hist)
		out, err := s.TryRun("diload", "-f", "-u", hist)
		if err == nil {
			t.Fatalf("diload -f -u ran on a history that is open elsewhere (open lock seen: %v):\n%s", saw, out)
		}
		if !strings.Contains(out, "in use by another process") {
			t.Errorf("diload -f -u failed without saying the history is in use: %v\n%s", err, out)
		}
	}

	t.Run("feeder", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		ids := s.Inject(t, "e2e.test", 1)
		p := s.Peer(t)
		if code, line := p.Cmd("STAT %s", ids[0]); code != 223 {
			t.Fatalf("STAT %s: %d %s", ids[0], code, line)
		}
		fastLoad(t, s, filepath.Join(s.Dir, "dhistory"))
		// the feeder still works
		if code, line := p.Cmd("STAT %s", ids[0]); code != 223 {
			t.Errorf("STAT %s after diload -f -u: %d %s", ids[0], code, line)
		}
	})

	t.Run("reader", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		hist := newHistory(t, s)
		_, in, out, done := histCmd(t, s, nil, "dilookup", "-h", hist, "-s")
		fastLoad(t, s, hist)
		in.Close()
		if err := <-done; err != nil {
			t.Errorf("dilookup -s: %v\n%s", err, out.String())
		}
	})
}

// TestHistoryOpenWaitsForFastWriter: the other side of the lock: an opener
// waits for a fast-mode writer to finish instead of reading the hash table
// on disk, which fast mode only writes when it closes. Fails on main:
// dilookup did not wait and did not find the record diload was adding.
func TestHistoryOpenWaitsForFastWriter(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	cmd, in, out, done := histCmd(t, s, nil, "diload", "-f", "-u", hist)
	if _, err := io.WriteString(in, dumpLine(0x1234567, 0x89abcde)); err != nil {
		t.Fatal(err)
	}

	// wait until diload holds the fast-mode lock
	f, err := os.Open(hist)
	if err != nil {
		t.Fatal(err)
	}
	held := false
	for deadline := time.Now().Add(30 * time.Second); !held && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: 0, Len: 4}
		held = syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk) == nil &&
			lk.Type == syscall.F_WRLCK && int(lk.Pid) == cmd.Process.Pid
	}
	f.Close()
	if !held {
		t.Fatalf("diload -f never held the history lock\n%s", out.String())
	}

	lcmd, lin, lout, ldone := histCmd(t, s, nil, "dilookup", "-h", hist, "-s")
	if _, err := io.WriteString(lin, "01234567.089abcde\n"); err != nil {
		t.Fatal(err)
	}
	lin.Close()
	if err := waitLockWaiter(lcmd.Process.Pid, ldone); err != nil {
		t.Errorf("dilookup did not wait for the fast-mode writer: %v\n%s", err, lout.String())
	}
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("diload -f -u: %v\n%s", err, out.String())
	}
	err = <-ldone
	if err != nil || !strings.Contains(lout.String(), "ex=100") {
		t.Errorf("dilookup did not find the record of the fast-mode writer: %v\n%s", err, lout.String())
	}
}

// TestHistoryWriterWaitsForCreator: a writer that finds the history not yet
// created waits for the creator with a shared lock, like a reader. The
// creator now keeps a shared lock while it has the file open, so a wait for
// the exclusive creation lock would last until the creator closes. The test
// is the creator: it holds bytes 0-3, writes a valid history and keeps a
// shared lock; diload must then load its record.
func TestHistoryWriterWaitsForCreator(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	dir := t.TempDir()
	ref := filepath.Join(dir, "ref")
	if out, err := s.TryRun("dhisctl", ref); err != nil && !fileExists(ref) {
		t.Fatalf("dhisctl %s: %v\n%s", ref, err, out)
	}
	valid, err := os.ReadFile(ref)
	if err != nil || len(valid) == 0 {
		t.Fatalf("no history from dhisctl: %v", err)
	}
	hist := filepath.Join(dir, "dhistory")
	f, err := os.OpenFile(hist, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatalf("lock %s: %v", hist, err)
	}

	cmd, in, out, done := histCmd(t, s, nil, "diload", hist)
	io.WriteString(in, dumpLine(0x56789ab, 0xcdef012))
	in.Close()
	if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
		t.Fatalf("diload did not wait for the history creator: %v\n%s", err, out.String())
	}
	if _, err := f.WriteAt(valid, 0); err != nil {
		t.Fatal(err)
	}
	lk.Type = syscall.F_RDLCK // the creator keeps the history open
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("diload: %v\n%s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("diload still waits 20s after the creator finished\n%s", out.String())
	}
	if _, found := histExp(t, s, hist, "056789ab.0cdef012"); !found {
		t.Errorf("diload did not load its record\n%s", out.String())
	}
}

// holdHistLock takes a write lock on [start, start+n) of hist in the test
// process; n 0 means the hash chain locks (all of the hash table).
func holdHistLock(t *testing.T, hist string, start, n int64) (release func()) {
	t.Helper()
	f, err := os.OpenFile(hist, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		var hh [16]byte
		if _, err := f.ReadAt(hh[:], 0); err != nil {
			t.Fatal(err)
		}
		start = int64(binary.NativeEndian.Uint16(hh[12:])) // headSize
		n = int64(binary.NativeEndian.Uint32(hh[4:])) * 4  // hashSize entries
		if binary.NativeEndian.Uint16(hh[8:]) == 4 {
			n *= 2
		}
	}
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: start, Len: n}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatalf("lock %s at %d: %v", hist, start, err)
	}
	return func() {
		if f != nil {
			f.Close() // releases the lock
			f = nil
		}
	}
}

// TestHistoryAddDuringDhisexpire: dhisexpire copies the history, marks the
// old one dead, copies the records added since and installs the copy. An add
// that saw the old magic before it was marked dead and appends after the last
// copy is lost: its record goes to the old file. The test makes a diload
// wait in that window on a lock it holds: the append lock (bytes 4-7), or
// its hash chain lock. dhisexpire now waits for every chain lock after it
// marks the history dead, and an add re-checks the magic under its chain lock.
// Fails on main: the record is missing from the new history.
func TestHistoryAddDuringDhisexpire(t *testing.T) {
	for _, tc := range []struct {
		name     string
		start, n int64
		convert  bool
	}{
		{"append", 4, 4, false},
		{"chain", 0, 0, false},
		{"convert-append", 4, 4, true},
		{"convert-chain", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			expire := []string{"-a", hist}
			want := histMagic(t, hist)
			if tc.convert {
				width := "64"
				if want == 0xa1b2c3d6 {
					width, want = "32", 0xa1b2c3d4
				} else {
					want = 0xa1b2c3d6
				}
				s.WriteFile(t, "switch.config", s.ReadFile(t, "diablo.config")+"\nhistoryindex "+width+"\n")
				expire = append([]string{"-C", filepath.Join(s.Dir, "switch.config")}, expire...)
			}
			release := holdHistLock(t, hist, tc.start, tc.n)
			defer release()

			cmd, in, out, done := histCmd(t, s, nil, "diload", hist)
			if _, err := io.WriteString(in, dumpLine(0x2345678, 0x9abcdef)); err != nil {
				t.Fatal(err)
			}
			if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
				t.Fatalf("diload did not wait for the test's lock: %v\n%s", err, out.String())
			}

			xcmd, xin, xout, xdone := histCmd(t, s, nil, "dhisexpire", expire...)
			xin.Close()
			// main finishes at once; the fix waits for diload's chain lock
			waitErr := waitLockWaiter(xcmd.Process.Pid, xdone)
			if tc.convert && want == 0xa1b2c3d4 {
				// The outstanding add might not fit. The v4 file must
				// still be live when dhisexpire waits for the writer.
				if waitErr != nil {
					t.Fatalf("downgrade did not wait: %v", waitErr)
				}
				// Closing histMagic's descriptor also releases our lock.
				if got := histMagic(t, hist); got != 0xa1b2c3d6 {
					t.Errorf("history marked %#x before last add", got)
				}
			}

			release()
			in.Close()
			if err := <-done; err != nil {
				t.Fatalf("diload: %v\n%s", err, out.String())
			}
			if err := <-xdone; err != nil {
				t.Fatalf("dhisexpire -a: %v\n%s", err, xout.String())
			}
			if got := histMagic(t, hist); got != want {
				t.Fatalf("magic %#x, want %#x", got, want)
			}
			if _, found := histExp(t, s, hist, "02345678.09abcdef"); !found {
				t.Errorf("the record added during dhisexpire is not in the new history\ndiload:\n%s\ndhisexpire:\n%s",
					out.String(), xout.String())
			}
		})
	}
}

// TestDcancelAfterHistorySwap: dcancel -h expires records with HistoryExpire,
// which did not check the magic. After dhisexpire -a installed a new history,
// a running dcancel kept writing to the old file, so every later cancel was
// lost. Fails on main: the second article is not expired in the new history.
func TestDcancelAfterHistorySwap(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 2)
	hist := filepath.Join(s.Dir, "dhistory")

	_, in, out, done := histCmd(t, s, nil, "dcancel", "-h")
	io.WriteString(in, ids[0]+"\n")
	testkit.WaitFor(t, 30*time.Second, "the first cancel", func() bool {
		exp, _ := histExp(t, s, hist, ids[0])
		return exp&expfExpired != 0
	})
	s.Run(t, "dhisexpire", "-a", hist)
	io.WriteString(in, ids[1]+"\n")
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("dcancel -h: %v\n%s", err, out.String())
	}
	for i, id := range ids {
		if exp, found := histExp(t, s, hist, id); !found || exp&expfExpired == 0 {
			t.Errorf("article %d %s after dcancel -h: found %v, exp %#x, want expired\n%s",
				i, id, found, exp, out.String())
		}
	}
}

// renameHoldSource is an LD_PRELOAD shim: with RENAMEHOLD=dir, rename()
// creates dir/reached and waits for dir/go before it renames.
const renameHoldSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>

int
rename(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");
    const char *dir = getenv("RENAMEHOLD");
    char p[4096];
    int i, fd;

    if (dir != NULL) {
	snprintf(p, sizeof(p), "%s/reached", dir);
	if ((fd = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	    close(fd);
	snprintf(p, sizeof(p), "%s/go", dir);
	for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	    usleep(10000);
    }
    return real(from, to);
}
`

// editRecord changes the record of id in hist: the bytes at change, counted from the hash on (struct History:
// hash 0, iter 8, boffset 12). It returns where the hash is, and the new bytes from there.
func editRecord(t *testing.T, s *Site, hist, id string, change ...int) (at int, rec []byte) {
	t.Helper()
	m := regexp.MustCompile(`hv=([0-9a-f]+)\.([0-9a-f]+) `).FindStringSubmatch(s.Run(t, "dilookup", "-h", hist, id))
	if m == nil {
		t.Fatalf("no hash for %s", id)
	}
	hash := make([]byte, 8)
	for i := range 2 {
		n, _ := strconv.ParseUint(m[i+1], 16, 32)
		binary.NativeEndian.PutUint32(hash[4*i:], uint32(n))
	}
	b, err := os.ReadFile(hist)
	if at = bytes.LastIndex(b, hash); err != nil || at < 0 {
		t.Fatalf("no record of %s (%v)", id, err)
	}
	rec = bytes.Clone(b[at : at+20])
	for _, i := range change {
		rec[i] ^= 0x55
	}
	f, err := os.OpenFile(hist, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(rec, int64(at)); err != nil {
		t.Fatal(err)
	}
	return at, rec
}

// TestDcancelRewriteStoresLatestRecord: remove the last article so that
// the two retained articles keep their original offsets. The shim stops
// dcancel -s at rename, before HistoryStore updates the records.
//
//	expired  dcancel -h expires a retained article during the rewrite.
//	swapped  dhisexpire -a starts during the rewrite: it waits for it (D-269).
//	moved    the entry of the last article names another copy by then: it stays as it is.
//
// The store must preserve the concurrent expiry and mark the removed
// article expired in the current history, even after a swap.
func TestDcancelRewriteStoresLatestRecord(t *testing.T) {
	so := preloadShim(t, "renamehold", renameHoldSource)
	for _, mode := range []string{"expired", "swapped", "moved"} {
		t.Run(mode, func(t *testing.T) {
			s := NewSite(t, SiteOptions{})
			ids := s.Inject(t, "e2e.test", 3)
			waitSpoolClosed(t, s)
			hist := filepath.Join(s.Dir, "dhistory")
			hold := t.TempDir()

			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "RENAMEHOLD=" + hold}, "dcancel", "-s")
			io.WriteString(in, ids[2]+"\n")
			in.Close()
			testkit.WaitFor(t, 30*time.Second, "dcancel -s at its rename", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			xdone := make(chan error, 1)
			var moved []byte // the record of ids[2] with another place
			movedAt := 0
			switch mode {
			case "expired":
				dcancelRun(t, s, ids[0]+"\n", "-h")
				xdone <- nil
			case "moved":
				movedAt, moved = editRecord(t, s, hist, ids[2], 8, 12) // stored again at another place
				xdone <- nil
			case "swapped":
				var xcmd *exec.Cmd
				var xin io.WriteCloser
				xcmd, xin, _, xdone = histCmd(t, s, nil, "dhisexpire", "-a", hist)
				xin.Close()
				if err := waitLockWaiter(xcmd.Process.Pid, xdone); err != nil {
					t.Errorf("dhisexpire does not wait for the rewrite: %v", err)
				}
			}
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("dcancel -s: %v\n%s", err, out.String())
			}
			if err := <-xdone; err != nil {
				t.Fatalf("dhisexpire: %v", err)
			}

			if mode == "moved" {
				if b, err := os.ReadFile(hist); err != nil || !bytes.Equal(b[movedAt:movedAt+len(moved)], moved) {
					t.Errorf("the entry that names another copy has changed (%v)\n%s", err, out.String())
				}
			} else if exp, found := histExp(t, s, hist, ids[2]); !found || exp&expfExpired == 0 {
				t.Errorf("tail cancellation missing in current history: found=%t exp=%#x\n%s", found, exp, out.String())
			}
			p := s.Peer(t)
			for i, id := range ids[:2] {
				exp, found := histExp(t, s, hist, id)
				if !found {
					t.Errorf("article %d %s is not in the history", i+1, id)
					continue
				}
				if mode == "expired" && i == 0 {
					if exp&expfExpired == 0 {
						t.Errorf("article 1 %s was expired during the rewrite and is live again (exp %#x)\n%s",
							id, exp, out.String())
					}
					continue
				}
				code, line := p.Cmd("ARTICLE %s", id)
				if code != 220 {
					t.Errorf("ARTICLE %d %s after the rewrite: %d %s\n%s", i+1, id, code, line, out.String())
					continue
				}
				if body := strings.Join(p.ReadDotLines(), "\n"); !strings.Contains(body, id) {
					t.Errorf("ARTICLE %d %s after the rewrite returned a different article:\n%s", i+1, id, body)
				}
			}
		})
	}
}

// flagTurnSource: after the first rename() (the rewritten spool file), the expired flag of the record
// whose hash is at FLAGTURN_AT in the history FLAGTURN_FILE is set right before the next lock on that
// file, and cleared after the next unlock when the record still names an article.
const flagTurnSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <unistd.h>

static int step;

static void
turn(int fd, int on)
{
    off_t at = atol(getenv("FLAGTURN_AT"));
    unsigned short exp;		/* struct History: exp 10, bsize 16 from the hash on */
    int bsize;

    if (pread(fd, &exp, 2, at + 10) != 2 || pread(fd, &bsize, 4, at + 16) != 4 || bsize == 0)
	return;
    exp = on ? (exp | 0x4000) : (exp & ~0x4000);
    if (pwrite(fd, &exp, 2, at + 10) != 2)
	_exit(99);
}

int
rename(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");

    if (step == 0)
	step = 1;
    return real(from, to);
}

static int
call(const char *name, int fd, int cmd, void *arg)
{
    int (*real)(int, int, ...) = (int (*)(int, int, ...))dlsym(RTLD_NEXT, name);
    struct stat a, b;
    int r;

    if ((step != 1 && step != 2) || (cmd != F_SETLK && cmd != F_SETLKW) ||
	    fstat(fd, &a) != 0 || stat(getenv("FLAGTURN_FILE"), &b) != 0 ||
	    a.st_dev != b.st_dev || a.st_ino != b.st_ino)
	return real(fd, cmd, arg);
    if (step == 1 && ((struct flock *)arg)->l_type != F_UNLCK) {
	turn(fd, 1);
	step = 2;
    }
    r = real(fd, cmd, arg);
    if (step == 2 && ((struct flock *)arg)->l_type == F_UNLCK) {
	turn(fd, 0);
	step = 3;
    }
    return r;
}

int
fcntl(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return call("fcntl", fd, cmd, arg);
}

int
fcntl64(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return call("fcntl64", fd, cmd, arg);
}
`

// TestDcancelFlagTurnedTwice (D-269): while dcancel -s removes an article, its entry is marked expired
// and, right after dcancel has looked at it, live again. The entry must not stay live. Fails when
// dcancel compares once for each state of the flag: both comparisons miss.
func TestDcancelFlagTurnedTwice(t *testing.T) {
	so := preloadShim(t, "flagturn", flagTurnSource)
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 2)
	waitSpoolClosed(t, s)
	hist := filepath.Join(s.Dir, "dhistory")
	at, _ := editRecord(t, s, hist, ids[1]) // changes nothing
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "FLAGTURN_FILE=" + hist, "FLAGTURN_AT=" + strconv.Itoa(at)}, "dcancel", "-s")
	io.WriteString(in, ids[1]+"\n")
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("dcancel -s: %v\n%s", err, out.String())
	}
	if exp, found := histExp(t, s, hist, ids[1]); !found || exp&expfExpired == 0 {
		t.Errorf("the entry of the removed article is live: found=%t exp=%#x\n%s", found, exp, out.String())
	}
}

// lockAndCopy does what dhisexpire -a does: it takes the lock for updates and copies hist to hist.n.
// install puts the copy in place, marks the old history dead and gives the lock back. The test
// process must not open hist in between: the close would give back the lock.
func lockAndCopy(t *testing.T, hist string) (install func()) {
	t.Helper()
	b, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hist+".n", b, 0o644); err != nil {
		t.Fatal(err)
	}
	old, err := os.OpenFile(hist, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.Close() })
	release := holdHistLock(t, hist, 12, 4)
	t.Cleanup(release)
	return func() {
		t.Helper()
		setMagic(t, old, 0xDEADF5E6)
		if err := os.Rename(hist+".n", hist); err != nil {
			t.Fatal(err)
		}
		release()
	}
}

// TestHistoryUpdatesWait (D-269): dcancel -h (HistoryExpire()) and a diloadfromspool that puts a wrong
// place right (HistoryStore()) wait for the lock of dhisexpire, and their change is in the new history.
// Fails when the function does not take the lock.
func TestHistoryUpdatesWait(t *testing.T) {
	wait := func(t *testing.T, s *Site, hist, stdin, prog string, args ...string) {
		t.Helper()
		install := lockAndCopy(t, hist)
		cmd, in, out, done := histCmd(t, s, nil, prog, args...)
		io.WriteString(in, stdin)
		in.Close()
		if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
			t.Errorf("%s does not wait: %v", prog, err)
		}
		install()
		if err := <-done; err != nil {
			t.Errorf("%s: %v\n%s", prog, err, out.String())
		}
	}
	t.Run("dcancel", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		id := s.Inject(t, "e2e.test", 1)[0]
		hist := filepath.Join(s.Dir, "dhistory")
		wait(t, s, hist, id+"\n", "dcancel", "-h")
		if exp, found := histExp(t, s, hist, id); !found || exp&expfExpired == 0 {
			t.Errorf("the cancel is not in the new history (found %t, exp %#x)", found, exp)
		}
	})
	t.Run("diloadfromspool", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true, Setup: PrimeHostCache})
		ids, hist := rebuildIDs(t, 2), filepath.Join(s.Dir, "dhistory")
		dir := fmt.Sprintf("D.%08x/", rebuildSlot())
		os.Remove(hist)
		rebuildWrite(t, s, dir+"B.0001", rebuildArt(rebuildText(ids[0]), false))
		rebuildRun(t, s, s.Dir, "-a", "-q", "-F", hist)
		rebuildWrite(t, s, dir+"B.0001", rebuildArt(rebuildText(ids[1], "X-Fill: x"), false))
		rebuildWrite(t, s, dir+"B.0003", rebuildArt(rebuildText(ids[0]), false))
		in := *s // the same site, started in the spool
		in.Dir = filepath.Join(s.Dir, "spool", "news")
		wait(t, &in, hist, "", "diloadfromspool", "-q", "-F", hist, dir+"B.0003")
		if l := rebuildLookup(s, hist, ids[0]); !strings.Contains(l, "B.0003") {
			t.Errorf("the right place is not in the new history: %s", l)
		}
	})
}

// TestDcancelEntryGoneMeanwhile (D-269): dcancel -s of the last two articles of a spool file waits for the
// lock that dhisexpire has. The test holds it, and puts a new history in place that lacks the entry of one of
// them, as dhisexpire does for an old one. Both articles are removed, and the exit status is 0. Fails when dcancel
// looks the entry up again after the wait: it left the whole file as it was.
func TestDcancelEntryGoneMeanwhile(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 3)
	waitSpoolClosed(t, s)
	hist := filepath.Join(s.Dir, "dhistory")
	install := lockAndCopy(t, hist)
	editRecord(t, s, hist+".n", ids[2], 0) // another hash: no entry for this article
	cmd, in, out, done := histCmd(t, s, nil, "dcancel", "-s")
	io.WriteString(in, ids[1]+"\n"+ids[2]+"\n")
	in.Close()
	if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
		t.Errorf("dcancel does not wait: %v", err)
	}
	install()
	if err := <-done; err != nil {
		t.Errorf("dcancel -s: %v\n%s", err, out.String())
	}
	for i, id := range ids {
		if has := spoolHas(t, s, "body of "+id); has != (i == 0) {
			t.Errorf("article %d in the spool: %t\n%s", i+1, has, out.String())
		}
	}
	p := s.Peer(t)
	if code, line := p.Cmd("ARTICLE %s", ids[1]); code != 430 {
		t.Errorf("ARTICLE of the other removed article: %s, want 430", line)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDcancelSameFileAgain (D-269): dcancel -s of the last article of a spool file waits for dhisexpire. The
// new history has no entry for the article, which comes again and is stored in the same file, behind the old
// copy. To remove only the old copy would move the new one: dcancel leaves the file as it is and exits
// with 2, and the new copy is served. Fails when dcancel goes by the Message-ID alone: both copies went.
func TestDcancelSameFileAgain(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"precommittime": "0"}})
	ids := []string{msgID(t), msgID(t)}
	p := s.Peer(t) // one connection: all in one spool file, which stays open until QUIT
	for _, id := range ids {
		ihave(t, p, newArticle(id, "e2e.test", "first", "first copy"))
	}
	hist := filepath.Join(s.Dir, "dhistory")
	install := lockAndCopy(t, hist)
	editRecord(t, s, hist+".n", ids[1], 0) // another hash: no entry for this article
	cmd, in, out, done := histCmd(t, s, nil, "dcancel", "-s")
	io.WriteString(in, ids[1]+"\n")
	in.Close()
	if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
		t.Errorf("dcancel does not wait: %v", err)
	}
	release := holdHistLock(t, hist+".n", 12, 4)
	defer release()
	install()
	ihave(t, p, newArticle(ids[1], "e2e.test", "again", "second copy"))
	p.ExpectCmd(205, "QUIT")
	waitSpoolClosed(t, s)
	file := onlySpoolFile(t, s)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if got := lateExitStatus(t, <-done); got != 2 {
		t.Errorf("dcancel -s: exit status %d, want 2\n%s", got, out.String())
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the spool file has changed (%v)\n%s", err, out.String())
	}
	p = s.Peer(t)
	p.ExpectCmd(220, "ARTICLE %s", ids[1])
	if body := p.ReadDotLines(); !containsLine(body, "second copy") {
		t.Errorf("the new copy: %q", body)
	}
	p.ExpectCmd(205, "QUIT")
}

// cpuTicks is the user+system CPU time of process pid in clock ticks (Linux
// /proc), or -1.
func cpuTicks(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
	u, _ := strconv.Atoi(f[11])
	k, _ := strconv.Atoi(f[12])
	return u + k
}

// setMagic writes magic into the header of the history open as f.
func setMagic(t *testing.T, f *os.File, magic uint32) {
	t.Helper()
	var m [4]byte
	binary.NativeEndian.PutUint32(m[:], magic)
	if _, err := f.WriteAt(m[:], 0); err != nil {
		t.Fatal(err)
	}
}

// TestHistoryFirstOpenOfDeadHistory: a program that starts while dhisexpire
// has the history marked dead (dhisexpire, an idle feeder or dlockhistory
// still holding the open lock; the test also holds dhisexpire's marker lock
// on bytes 8-11) waits for the new history by name, as a reopen does,
// without using the CPU. A history with data and a wrong magic
// is refused at once. The test holds the shared open lock. Fails on main
// (dilookup exits at once on a dead history, writers wait for the lock and
// never see the history come back) and on e3f746a (writers spin).
func TestHistoryFirstOpenOfDeadHistory(t *testing.T) {
	const hdead, bad = 0xDEADF5E6, 0x12345678
	for _, tool := range []string{"diload", "dhisctl", "dilookup"} {
		for _, magic := range []uint32{hdead, bad} {
			name := tool + "/dead"
			if magic == bad {
				name = tool + "/corrupt"
			}
			t.Run(name, func(t *testing.T) {
				s := NewSite(t, SiteOptions{NoStart: true})
				hist := newHistory(t, s)
				hmagic := histMagic(t, hist)
				f, err := os.OpenFile(hist, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				setMagic(t, f, magic)
				lk := syscall.Flock_t{Type: syscall.F_RDLCK, Start: 0, Len: 4}
				if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
					t.Fatal(err)
				}
				// the lock a running dhisexpire holds while the history is dead
				mk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 8, Len: 4}
				if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &mk); err != nil {
					t.Fatal(err)
				}
				args := map[string][]string{
					"diload":   {hist},
					"dhisctl":  {"-e", hist, "<a@e2e.test>"},
					"dilookup": {"-h", hist, "<a@e2e.test>"},
				}[tool]
				cmd, in, out, done := histCmd(t, s, nil, tool, args...)
				in.Close()
				if magic == bad {
					select {
					case err := <-done:
						if err == nil || !strings.Contains(out.String(), "corrupted history file") {
							t.Errorf("%s on a corrupt history:\n%s", tool, out.String())
						}
					case <-time.After(10 * time.Second):
						t.Errorf("%s still runs 10s after it opened a corrupt history (cpu ticks %d)",
							tool, cpuTicks(cmd.Process.Pid))
					}
					return
				}
				select {
				case err := <-done:
					t.Fatalf("%s did not wait for the new history: %v\n%s", tool, err, out.String())
				case <-time.After(3 * time.Second):
				}
				if n := cpuTicks(cmd.Process.Pid); n > 50 {
					t.Errorf("%s used %d cpu ticks in 3s while it waited", tool, n)
				}
				setMagic(t, f, hmagic) // as dhisexpire -u, or the new file
				select {
				case <-done:
					if o := out.String(); strings.Contains(o, "corrupted") {
						t.Errorf("%s did not use the history once it was valid again:\n%s", tool, o)
					}
				case <-time.After(15 * time.Second):
					t.Errorf("%s still waits 15s after the history is valid again\n%s", tool, out.String())
				}
			})
		}
	}
}

// TestDhisexpireUndeadWhileRunning (D-803): dhisexpire -u on a history that a running dhisexpire
// has marked dead is refused with exit 1 and the mark stays; when that run has ended, -u removes
// the mark. The test holds the lock of the running dhisexpire (bytes 8-11).
// **Fails** without the fix: -u made the old history valid again.
func TestDhisexpireUndeadWhileRunning(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	live, dead := histMagic(t, hist), uint32(0xDEADF5E6)
	f, err := os.OpenFile(hist, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	setMagic(t, f, dead)
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 8, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
	// read through f: closing another descriptor of the file would drop the lock
	magic := func() uint32 {
		var m [4]byte
		if _, err := f.ReadAt(m[:], 0); err != nil {
			t.Fatal(err)
		}
		return binary.NativeEndian.Uint32(m[:])
	}
	if out := runRefused(t, s, "dhisexpire", "-u", hist); !strings.Contains(out, "A dhisexpire is at work on ") {
		t.Errorf("dhisexpire -u while another one is at work:\n%s", out)
	}
	if m := magic(); m != dead {
		t.Errorf("magic %08x after the refused -u, want %08x", m, dead)
	}
	lk.Type = syscall.F_UNLCK
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		t.Fatal(err)
	}
	if out, err := s.TryRun("dhisexpire", "-u", hist); err != nil {
		t.Errorf("dhisexpire -u after the other one has ended: %v\n%s", err, out)
	}
	if m := magic(); m != live {
		t.Errorf("magic %08x after -u, want %08x", m, live)
	}
}

// undeadSwapSource is an LD_PRELOAD shim: dhistory.new becomes dhistory before the first lock on
// bytes 8-11, that of the dead mark.
const undeadSwapSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#define WRAP(name) int name(int fd, int cmd, ...) { \
    static int done; \
    va_list va; \
    void *arg; \
    va_start(va, cmd); arg = va_arg(va, void *); va_end(va); \
    if (cmd == F_SETLK && ((struct flock *)arg)->l_start == 8 && !done++) \
	rename("dhistory.new", "dhistory"); \
    return ((int (*)(int, int, ...))dlsym(RTLD_NEXT, #name))(fd, cmd, arg); }
WRAP(fcntl)
#ifdef __linux__
WRAP(fcntl64)
#endif
`

// TestDhisexpireUndeadReplaced (D-803): the running dhisexpire puts the new history in place after
// -u has opened the old one and before -u has its lock: exit 1, and the old file, which programs can
// have open, stays marked dead. **Fails** without the second look at the name.
func TestDhisexpireUndeadReplaced(t *testing.T) {
	so := preloadShim(t, "undeadswap", undeadSwapSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	s.WriteFile(t, "dhistory.new", s.ReadFile(t, "dhistory"))
	f, err := os.OpenFile(hist, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	setMagic(t, f, 0xDEADF5E6)
	s.Env = append(s.Env, "LD_PRELOAD="+so)
	if out := runRefused(t, s, "dhisexpire", "-u", hist); !strings.Contains(out, "was replaced or moved away meanwhile") {
		t.Errorf("dhisexpire -u on a history that was replaced:\n%s", out)
	}
	var m [4]byte
	if _, err := f.ReadAt(m[:], 0); err != nil || binary.NativeEndian.Uint32(m[:]) != 0xDEADF5E6 {
		t.Errorf("the old history is not marked dead any more: %x (%v)", m, err)
	}
}

// pwriteHoldSource is an LD_PRELOAD shim: with PWHOLD=dir, the first 2-byte
// pwrite (an exp update) creates dir/reached and waits for dir/go, before
// the write, or after it with PWAFTER set.
const pwriteHoldSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
#include <sys/types.h>

static void
hold(size_t n)
{
    const char *dir = getenv("PWHOLD");
    char p[4096];
    int i, fd;
    static int done;

    if (dir == NULL || n != 2 || done++)
	return;
    snprintf(p, sizeof(p), "%s/reached", dir);
    if ((fd = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(fd);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	usleep(10000);
}

#ifndef __sun	/* 64-bit illumos names pwrite64 pwrite */
ssize_t
pwrite64(int fd, const void *b, size_t n, off_t o)
{
    ssize_t (*real)(int, const void *, size_t, off_t) =
	(ssize_t (*)(int, const void *, size_t, off_t))dlsym(RTLD_NEXT, "pwrite64");
    ssize_t r;

    if (getenv("PWAFTER") == NULL)
	hold(n);
    r = real(fd, b, n, o);
    if (getenv("PWAFTER") != NULL)
	hold(n);
    return r;
}
#endif

ssize_t
pwrite(int fd, const void *b, size_t n, off_t o)
{
    ssize_t (*real)(int, const void *, size_t, off_t) =
	(ssize_t (*)(int, const void *, size_t, off_t))dlsym(RTLD_NEXT, "pwrite");
    ssize_t r;

    if (getenv("PWAFTER") == NULL)
	hold(n);
    r = real(fd, b, n, o);
    if (getenv("PWAFTER") != NULL)
	hold(n);
    return r;
}
`

// TestHistoryUpdateDuringDhisexpire: dcancel -h is in HistoryExpire, under
// the chain lock, when dhisexpire -a marks the history dead. dhisexpire waits
// for the lock, but it copied the record before: the update sees the dead
// magic after its write and does it again in the new history.
//
//	expire    stopped before its write; fails on main and on e3f746a:
//	          dcancel reports the cancel and the new history lacks it
//	unexpire  dcancel -h -u stopped after its write; the redo must not
//	          expire again a record that the copy has without the flag
//	          (it did before an unexpire left live records alone)
func TestHistoryUpdateDuringDhisexpire(t *testing.T) {
	so := preloadShim(t, "pwhold", pwriteHoldSource)
	for _, unexp := range []bool{false, true} {
		name := "expire"
		if unexp {
			name = "unexpire"
		}
		t.Run(name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{})
			ids := s.Inject(t, "e2e.test", 1)
			hist := filepath.Join(s.Dir, "dhistory")
			hold := t.TempDir()
			env := []string{lockFaultEnv(so), "PWHOLD=" + hold}
			args := []string{"-h"}
			if unexp {
				dcancelRun(t, s, ids[0]+"\n", "-h")
				env = append(env, "PWAFTER=1")
				args = []string{"-h", "-u"}
			}
			_, in, out, done := histCmd(t, s, env, "dcancel", args...)
			io.WriteString(in, ids[0]+"\n")
			in.Close()
			testkit.WaitFor(t, 30*time.Second, "dcancel in its update", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			xcmd, xin, xout, xdone := histCmd(t, s, nil, "dhisexpire", "-a", hist)
			xin.Close()
			_ = waitLockWaiter(xcmd.Process.Pid, xdone) // main does not wait
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("dcancel %v: %v\n%s", args, err, out.String())
			}
			if err := <-xdone; err != nil {
				t.Fatalf("dhisexpire -a: %v\n%s", err, xout.String())
			}
			exp, found := histExp(t, s, hist, ids[0])
			if !found || (exp&expfExpired != 0) == unexp {
				t.Errorf("dcancel %v in progress during dhisexpire: found %v exp %#x in the new history\n%s",
					args, found, exp, out.String())
			}
		})
	}
}

// TestDcancelUnexpireLiveRecord: dcancel -h -u leaves a record that is not
// expired alone. Fails on main: it expired it.
func TestDcancelUnexpireLiveRecord(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 1)
	out := dcancelRun(t, s, ids[0]+"\n", "-h", "-u")
	if exp, _ := histExp(t, s, filepath.Join(s.Dir, "dhistory"), ids[0]); exp&expfExpired != 0 {
		t.Errorf("dcancel -h -u expired a live record (exp %#x)\n%s", exp, out)
	}
}

// TestHistoryDeadWithoutDhisexpire: a history left marked dead (dhisexpire
// without -a, or one that was killed) is not replaced by anyone: with no
// dhisexpire holding its marker lock, a first open and a reopen fail at once
// and say what to do, instead of waiting six minutes. Fails on 111d730 (both
// waited) and on main (the open failed without saying why, the reopen
// retried an empty name).
func TestHistoryDeadWithoutDhisexpire(t *testing.T) {
	for _, mode := range []string{"open", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			var in io.WriteCloser
			var out *bytes.Buffer
			var done chan error
			if mode == "reopen" {
				_, in, out, done = histCmd(t, s, nil, "diload", hist)
				io.WriteString(in, dumpLine(0x6789abc, 0xdef0123))
				testkit.WaitFor(t, 30*time.Second, "the first add", func() bool {
					_, found := histExp(t, s, hist, "06789abc.0def0123")
					return found
				})
			}
			f, err := os.OpenFile(hist, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			setMagic(t, f, 0xDEADF5E6)
			f.Close()
			if mode == "open" {
				_, in, out, done = histCmd(t, s, nil, "dilookup", "-h", hist, "<a@e2e.test>")
			} else {
				io.WriteString(in, dumpLine(0x789abcd, 0xef01234))
			}
			in.Close()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(out.String(), "no dhisexpire is running") {
					t.Errorf("%s of a history left dead: %v\n%s", mode, err, out.String())
				}
			case <-time.After(15 * time.Second):
				t.Errorf("%s of a history left dead still waits after 15s\n%s", mode, out.String())
			}
		})
	}
}

// TestHistoryFirstOpenDuringDhisexpire: a program that starts while a real
// dhisexpire -a has the history marked dead (here it waits for the test,
// which holds every chain lock) waits, then uses the new history: the
// marker lock keeps the wait where one is due. Fails on main (no wait).
func TestHistoryFirstOpenDuringDhisexpire(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	l := exec.Command(filepath.Join(s.Bin, "diload"), hist)
	l.Dir, l.Env = s.Dir, append(os.Environ(), s.Env...)
	l.Stdin = strings.NewReader(dumpLine(0x89abcde, 0xf012345))
	if b, err := l.CombinedOutput(); err != nil {
		t.Fatalf("diload: %v\n%s", err, b)
	}
	release := holdHistLock(t, hist, 0, 0)
	defer release()
	xcmd, xin, xout, xdone := histCmd(t, s, nil, "dhisexpire", "-a", hist)
	xin.Close()
	if err := waitLockWaiter(xcmd.Process.Pid, xdone); err != nil {
		t.Fatalf("dhisexpire did not wait for the test's chain locks: %v\n%s", err, xout.String())
	}
	_, in, out, done := histCmd(t, s, nil, "dilookup", "-h", hist, "089abcde.0f012345")
	in.Close()
	select {
	case err := <-done:
		t.Fatalf("dilookup did not wait while dhisexpire ran: %v\n%s", err, out.String())
	case <-time.After(2 * time.Second):
	}
	release()
	if err := <-xdone; err != nil {
		t.Fatalf("dhisexpire -a: %v\n%s", err, xout.String())
	}
	select {
	case err := <-done:
		if err != nil || !strings.Contains(out.String(), "ex=100") {
			t.Errorf("dilookup after dhisexpire: %v\n%s", err, out.String())
		}
	case <-time.After(15 * time.Second):
		t.Errorf("dilookup still waits 15s after dhisexpire finished\n%s", out.String())
	}
}

// TestHistoryUpdateLockFailure: a chain lock that keeps failing (ENOLCK
// from the fault shim, after the retries) is an error, not "no history
// entry" or success. Fails on main and on e3f746a: dcancel -h and dhisctl
// -e exit 0 and the record is not expired.
func TestHistoryUpdateLockFailure(t *testing.T) {
	so := lockFaultShim(t)
	s := NewSite(t, SiteOptions{})
	ids := s.Inject(t, "e2e.test", 1)
	hist := filepath.Join(s.Dir, "dhistory")
	env := []string{lockFaultEnv(so), "LOCKFAULT=enolck", "LOCKFAULT_FILE=dhistory"}
	for _, c := range []struct {
		name string
		args []string
	}{
		{"dcancel", []string{"-h"}},
		{"dhisctl", []string{"-e", hist, ids[0]}},
	} {
		_, in, out, done := histCmd(t, s, env, c.name, c.args...)
		io.WriteString(in, ids[0]+"\n")
		in.Close()
		err := <-done
		if err == nil || !strings.Contains(out.String(), "Unable to update the history entry") {
			t.Errorf("%s with a failing chain lock: %v\n%s", c.name, err, out.String())
		}
	}
	if exp, _ := histExp(t, s, hist, ids[0]); exp&expfExpired != 0 {
		t.Errorf("the record was expired without its lock (exp %#x)", exp)
	}
}

// TestDhisexpireWriterTimeout: dhisexpire waits for running writers after it
// marks the history dead, but at most -w seconds: a writer that hangs (here
// the test, holding every chain lock) must not keep the history dead. It
// gives up, marks the history valid again and removes the new one. Fails on
// main, which has no -w.
func TestDhisexpireWriterTimeout(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	release := holdHistLock(t, hist, 0, 0)
	defer release()
	_, in, out, done := histCmd(t, s, nil, "dhisexpire", "-w", "1", "-a", hist)
	in.Close()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(out.String(), "Timed out waiting for running history writers") {
			t.Errorf("dhisexpire with a hung writer: %v\n%s", err, out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("dhisexpire still waits 30s for a hung writer\n%s", out.String())
	}
	release()
	if fileExists(hist + ".new") {
		t.Errorf("dhisexpire left %s.new", hist)
	}
	// valid again: a reader opens it at once
	if o, err := s.TryRun("dilookup", "-h", hist, "<a@e2e.test>"); !strings.Contains(o, "Not Found") {
		t.Errorf("the history is not valid after the timeout: %v\n%s", err, o)
	}
}

// lseekFailSource is an LD_PRELOAD shim: with LSEEKFAIL=path, a seek to
// offset 0 (SEEK_SET) on a descriptor of that file fails with EIO.
const lseekFailSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/types.h>
#include <fcntl.h>
/*FDPATH*/
static int
fail(int fd, off_t off, int whence)
{
    const char *want = getenv("LSEEKFAIL");
    char path[4096];

    if (want == NULL || off != 0 || whence != SEEK_SET)
	return 0;
    fdpath(fd, path, sizeof(path));
    return strcmp(path, want) == 0;
}

off_t
lseek(int fd, off_t off, int whence)
{
    off_t (*real)(int, off_t, int) = (off_t (*)(int, off_t, int))dlsym(RTLD_NEXT, "lseek");

    if (fail(fd, off, whence)) {
	errno = EIO;
	return -1;
    }
    return real(fd, off, whence);
}

#ifndef __sun	/* 64-bit illumos names lseek64 lseek */
off_t
lseek64(int fd, off_t off, int whence)
{
    off_t (*real)(int, off_t, int) = (off_t (*)(int, off_t, int))dlsym(RTLD_NEXT, "lseek64");

    if (fail(fd, off, whence)) {
	errno = EIO;
	return -1;
    }
    return real(fd, off, whence);
}
#endif
`

// TestDhisexpireSeekFailureKeepsHistory: when dhisexpire cannot seek to the
// header of the old history to mark it dead, it gives up: the old history
// stays and the incomplete new one goes. Fails on main: Fail() was given
// the old history's name and removed the live dhistory.
func TestDhisexpireSeekFailureKeepsHistory(t *testing.T) {
	so := preloadShim(t, "lseekfail", lseekFailSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	l := exec.Command(filepath.Join(s.Bin, "diload"), hist)
	l.Dir, l.Env = s.Dir, append(os.Environ(), s.Env...)
	l.Stdin = strings.NewReader(dumpLine(0x9abcdef, 0x0123456))
	if b, err := l.CombinedOutput(); err != nil {
		t.Fatalf("diload: %v\n%s", err, b)
	}
	real, err := filepath.EvalSymlinks(hist)
	if err != nil {
		t.Fatal(err)
	}
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "LSEEKFAIL=" + real}, "dhisexpire", "-a", hist)
	in.Close()
	if err := <-done; err == nil || !strings.Contains(out.String(), "Unable to seek to pos 0") {
		t.Fatalf("dhisexpire with a failing seek: %v\n%s", err, out.String())
	}
	if fileExists(hist + ".new") {
		t.Errorf("dhisexpire left %s.new", hist)
	}
	if _, found := histExp(t, s, hist, "09abcdef.00123456"); !found {
		t.Errorf("the old history lost its record (or is gone)\n%s", out.String())
	}
}

// getlkSleepSource is an LD_PRELOAD shim: with GETLKSLEEP=ms, every F_GETLK
// waits that long first; with GETLKSLEEP=fail it fails, with GETLKSLEEP=once only the first one.
const getlkSleepSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <unistd.h>

typedef int (*fcntl_fn)(int, int, ...);

static int
call(const char *name, int fd, int cmd, void *arg)
{
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);
    const char *ms = getenv("GETLKSLEEP");
    static int calls;

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    if (cmd == F_GETLK && ms != NULL && (*ms == 'f' || (*ms == 'o' && calls++ == 0))) {
	errno = ENOLCK;
	return -1;
    }
    if (cmd == F_GETLK && ms != NULL)
	usleep((useconds_t)atoi(ms) * 1000);
    return real(fd, cmd, arg);
}

int
fcntl(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return call("fcntl", fd, cmd, arg);
}

int
fcntl64(int fd, int cmd, ...)
{
    va_list va;
    void *arg;

    va_start(va, cmd);
    arg = va_arg(va, void *);
    va_end(va);
    return call("fcntl64", fd, cmd, arg);
}
`

// TestHistoryOpenDuringDhisexpireFailure: an opener reads the dead magic
// while dhisexpire runs, and checks dhisexpire's marker lock only after
// dhisexpire gave up (here -w 2 while the test holds every chain lock):
// the history is valid again, the marker is gone and the name is the same
// file. The opener must look again and use the history, not report that no
// dhisexpire is running. The shim delays its marker check by 3s. Fails on
// c17003e and 1ca2241.
func TestHistoryOpenDuringDhisexpireFailure(t *testing.T) {
	so := preloadShim(t, "getlksleep", getlkSleepSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	l := exec.Command(filepath.Join(s.Bin, "diload"), hist)
	l.Dir, l.Env = s.Dir, append(os.Environ(), s.Env...)
	l.Stdin = strings.NewReader(dumpLine(0xabcdef0, 0x1234567))
	if b, err := l.CombinedOutput(); err != nil {
		t.Fatalf("diload: %v\n%s", err, b)
	}
	release := holdHistLock(t, hist, 0, 0)
	defer release()
	xcmd, xin, xout, xdone := histCmd(t, s, nil, "dhisexpire", "-w", "2", "-a", hist)
	xin.Close()
	if err := waitLockWaiter(xcmd.Process.Pid, xdone); err != nil {
		t.Fatalf("dhisexpire did not wait for the test's chain locks: %v\n%s", err, xout.String())
	}
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "GETLKSLEEP=3000"}, "dilookup", "-h", hist, "0abcdef0.01234567")
	in.Close()
	if err := <-xdone; err == nil {
		t.Fatalf("dhisexpire did not give up\n%s", xout.String())
	}
	select {
	case err := <-done:
		if err != nil || !strings.Contains(out.String(), "ex=100") {
			t.Errorf("dilookup after dhisexpire gave up: %v\n%s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Errorf("dilookup still waits 20s after dhisexpire gave up\n%s", out.String())
	}
}

// TestDhisexpireCopyMode: dhisexpire -m -a keeps the old history file
// itself as the backup (it is linked, not opened and copied: closing a
// descriptor of it would drop dhisexpire's locks on it) and renames the
// copied new history into place, leaving no temporary file. Fails on main,
// where the backup was a copy.
func TestDhisexpireCopyMode(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	l := exec.Command(filepath.Join(s.Bin, "diload"), hist)
	l.Dir, l.Env = s.Dir, append(os.Environ(), s.Env...)
	l.Stdin = strings.NewReader(dumpLine(0xbcdef01, 0x2345678))
	if b, err := l.CombinedOutput(); err != nil {
		t.Fatalf("diload: %v\n%s", err, b)
	}
	before, err := os.Stat(hist)
	if err != nil {
		t.Fatal(err)
	}
	s.Run(t, "dhisexpire", "-m", "-a", hist)
	bak, err := os.Stat(hist + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, bak) {
		t.Errorf("the backup is a copy, not the old history file")
	}
	if fileExists(hist+".tmp") || fileExists(hist+".new") {
		t.Errorf("dhisexpire -m left a temporary file")
	}
	if _, found := histExp(t, s, hist, "0bcdef01.02345678"); !found {
		t.Errorf("the record is not in the new history")
	}
}

// otherFSDir returns a new directory on another filesystem than dir (tmpfs
// /dev/shm, or the test's working directory), or skips the test.
func otherFSDir(t *testing.T, dir string) string {
	t.Helper()
	var a syscall.Stat_t
	if err := syscall.Stat(dir, &a); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	for _, base := range []string{"/dev/shm", wd} {
		var b syscall.Stat_t
		if base == "" || syscall.Stat(base, &b) != nil || b.Dev == a.Dev {
			continue
		}
		d, err := os.MkdirTemp(base, "dhb")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	t.Skip("no second filesystem for the backup")
	return ""
}

// TestDhisexpireCopyModeBackupElsewhere: dhisexpire -m -a with the backup on
// another filesystem copies the backup, but the live name keeps the old
// history until the new one is renamed over it. A writer that starts just
// before that rename (the shim stops dhisexpire at its first rename) finds
// the history dead, waits and adds to the new history. Fails on 6c6d9ec:
// the old history was moved away first, so the writer created a fresh
// history at the empty name and its add was lost with it. (main has the
// same gap, but no rename for the shim to stop at.)
func TestDhisexpireCopyModeBackupElsewhere(t *testing.T) {
	so := preloadShim(t, "renamehold", renameHoldSource)
	s := NewSite(t, SiteOptions{NoStart: true})
	hist := newHistory(t, s)
	bak := filepath.Join(otherFSDir(t, s.Dir), "dhistory.bak")
	hold := t.TempDir()
	_, xin, xout, xdone := histCmd(t, s, []string{lockFaultEnv(so), "RENAMEHOLD=" + hold},
		"dhisexpire", "-m", "-a", "-o", bak, hist)
	xin.Close()
	testkit.WaitFor(t, 30*time.Second, "dhisexpire at its first rename", func() bool {
		return fileExists(filepath.Join(hold, "reached"))
	})
	if !fileExists(hist) {
		t.Errorf("the live name is missing while dhisexpire -m installs the new history")
	}
	_, in, out, done := histCmd(t, s, nil, "diload", hist)
	io.WriteString(in, dumpLine(0x1111111, 0x2222222))
	time.Sleep(500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-xdone; err != nil {
		t.Fatalf("dhisexpire -m -a: %v\n%s", err, xout.String())
	}
	in.Close()
	if err := <-done; err != nil {
		t.Fatalf("diload: %v\n%s", err, out.String())
	}
	if _, found := histExp(t, s, hist, "01111111.02222222"); !found {
		t.Errorf("the add made during the -m install is not in the live history\n%s", out.String())
	}
	if !fileExists(bak) || fileExists(hist+".tmp") || fileExists(hist+".new") {
		t.Errorf("after dhisexpire -m: backup there %v, .tmp left %v, .new left %v",
			fileExists(bak), fileExists(hist+".tmp"), fileExists(hist+".new"))
	}
}
