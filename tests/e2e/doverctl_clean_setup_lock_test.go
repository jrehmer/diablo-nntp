package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// overHoldSource holds dreaderd while it sets up a new over file (D-310), and doverctl at
// its remove() of one. All of it is off unless OVERHOLD_DIR (the marker directory) is set.
//
// In dreaderd (OVERHOLD_AT, OVERHOLD_FILE): the first blocking fcntl() lock of an empty file
// whose path contains OVERHOLD_FILE, of the kind OVERHOLD_AT names, waits until the marker
// "go" exists (60 s at most), once in all processes (the marker "claim", O_EXCL):
//   - "sh": the shared lock at offset 4 that OpenOverInfo() takes right after its open(),
//     held before it is asked for (the file is created, nothing is locked yet);
//   - "ex-before": the exclusive lock at offset 0, held before it is asked for (offset 4 is
//     held shared);
//   - "ex-after": the same lock, held after it was given (offsets 4 and 0 are held; next come
//     ftruncate(), FileAllocSpace(), fsync() and the header).
//
// The marker "held" is made when the hold begins, "got" when the lock call has returned.
//
// In doverctl (OVERHOLD_RM): the first remove() of a path containing OVERHOLD_RM makes the
// marker "rmheld" and waits until "rmgo" exists (60 s at most), then removes.
//
// In doverctl (OVERHOLD_LOCKERR): the exclusive F_SETLK lock at offset 4 of a file whose
// path contains OVERHOLD_LOCKERR fails with ENOLCK (as on an NFS mount without a lock
// manager).
const overHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

typedef int (*fcntl_fn)(int, int, ...);
/*FDPATH*/

static void
markpath(const char *name, char *p, size_t size)
{
    snprintf(p, size, "%s/%s", getenv("OVERHOLD_DIR"), name);
}

static void
mark(const char *name)
{
    char p[4096];
    int fd;

    markpath(name, p, sizeof(p));
    if ((fd = open(p, O_WRONLY | O_CREAT, 0644)) >= 0)
	close(fd);
}

/* the first caller of all processes gets 1 */
static int
claim(const char *name)
{
    char p[4096];
    int fd;

    markpath(name, p, sizeof(p));
    if ((fd = open(p, O_WRONLY | O_CREAT | O_EXCL, 0644)) < 0)
	return 0;
    close(fd);
    return 1;
}

static void
waitfor(const char *name)
{
    char p[4096];
    struct stat st;
    int i;

    markpath(name, p, sizeof(p));
    for (i = 0; i < 12000 && stat(p, &st) != 0; ++i)
	usleep(5000);
}

static int
call(const char *name, int fd, int cmd, void *arg)
{
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);
    const char *at = getenv("OVERHOLD_AT");
    const char *file = getenv("OVERHOLD_FILE");
    struct flock *fl = arg;
    int hold = 0, after = 0, r, e;

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    if (getenv("OVERHOLD_DIR") && getenv("OVERHOLD_LOCKERR") && cmd == F_SETLK &&
	fl->l_type == F_WRLCK && fl->l_start == 4) {
	char path[4096];

	fdpath(fd, path, sizeof(path));
	if (strstr(path, getenv("OVERHOLD_LOCKERR")) != NULL) {
	    errno = ENOLCK;
	    return -1;
	}
    }
    if (getenv("OVERHOLD_DIR") && at && file && cmd == F_SETLKW && fl->l_type != F_UNLCK) {
	int want;

	if (strcmp(at, "sh") == 0)
	    want = (fl->l_type == F_RDLCK && fl->l_start == 4);
	else
	    want = (fl->l_type == F_WRLCK && fl->l_start == 0);
	after = (strcmp(at, "ex-after") == 0);
	if (want) {
	    char path[4096];
	    struct stat st;

	    fdpath(fd, path, sizeof(path));
	    if (strstr(path, file) != NULL && fstat(fd, &st) == 0 &&
		st.st_size == 0 && claim("claim"))
		hold = 1;
	}
    }
    if (hold && !after) {
	mark("held");
	waitfor("go");
    }
    r = real(fd, cmd, arg);
    e = errno;
    if (hold && after) {
	mark("held");
	waitfor("go");
    }
    if (hold)
	mark("got");
    errno = e;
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

int
remove(const char *path)
{
    static int (*real)(const char *);
    const char *file = getenv("OVERHOLD_RM");

    if (real == NULL)
	real = (int (*)(const char *))dlsym(RTLD_NEXT, "remove");
    if (getenv("OVERHOLD_DIR") && file && strstr(path, file) != NULL && claim("rmclaim")) {
	mark("rmheld");
	waitfor("rmgo");
    }
    return real(path);
}
`

// waitMarker waits up to d for the file p; it reports whether it exists.
func waitMarker(p string, d time.Duration) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(p); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// overHeadOK reports whether the file p starts with an over file header (dreaderd/defs.h
// OverHead) of version 4, this host's byte order and group, and says what is wrong if not.
func overHeadOK(p, group string) (bool, string) {
	b, err := os.ReadFile(p)
	if err != nil {
		return false, err.Error()
	}
	if len(b) < 16+256+4 {
		return false, fmt.Sprintf("%d bytes, shorter than the header", len(b))
	}
	o := binary.NativeEndian
	name, _, _ := bytes.Cut(b[16:16+256], []byte{0})
	if o.Uint32(b[0:]) != 4 || o.Uint32(b[4:]) != 0xF1E2D3C4 || string(name) != group {
		return false, "not a version 4 header of " + group
	}
	return true, ""
}

// TestDoverctlCleanOverFileSetUp (D-310): doverctl clean removed an over file with a bad header
// (empty, shorter than the header, zero-filled). dreaderd creates the over file of a group
// empty and writes the header only after ftruncate(), FileAllocSpace() and fsync(), under the
// shared lock at offset 4 (taken right after the open()) and the exclusive one at offset 0;
// a clean in that window removed the file of a live group, and dreaderd went on with the
// unlinked file, so the overview of the group was lost. Now clean takes the lock at offset 4
// exclusive without waiting before it removes such a file, keeps the file when someone has
// it ("bad file header, in use - kept" with -v), and removes it under that lock otherwise.
//
// A preloaded shim holds dreaderd's feed in OpenOverInfo() at the first article of e2e.test
// while `doverctl -v clean` runs (overHoldSource):
//   - header_write ("ex-after"): offsets 4 and 0 held, the file empty. Clean keeps it.
//   - before_slot_lock ("ex-before"): offset 4 held, 0 not yet. Clean keeps it. A clean that
//     tested the lock at offset 0 only would remove it.
//   - before_shared_lock ("sh"): the file is created and nothing is locked. Clean removes
//     it; doverctl is held at its remove(), dreaderd is let go: it must wait for clean's lock
//     (no "got" while clean holds the file) and then find the file removed and make it again.
//     A clean that let its lock go before remove() lets dreaderd set up the file it then
//     removes.
//
// In every case the over file of e2e.test is there afterwards with its header and OVER 1
// gives the article. Fails on main: the file is removed ("bad file header - removing") and
// is gone afterwards.
func TestDoverctlCleanOverFileSetUp(t *testing.T) {
	so := preloadShim(t, "overhold", overHoldSource)
	for _, tc := range []struct {
		name, at string
		kept     bool // clean keeps the file (else it removes it, and dreaderd makes it again)
	}{
		{"header_write", "ex-after", true},
		{"before_slot_lock", "ex-before", true},
		{"before_shared_lock", "sh", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold := t.TempDir()
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: []string{"e2e.test"},
				Config: map[string]string{"readergrouphash": "hierarchy"},
				Env: []string{lockFaultEnv(so), "OVERHOLD_DIR=" + hold,
					"OVERHOLD_AT=" + tc.at, "OVERHOLD_FILE=o.0.e2e.test"},
			})
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			over := filepath.Join(home, "e2e", "o.0.e2e.test")
			marker := func(n string) string { return filepath.Join(hold, n) }
			// whatever happens, nothing stays held
			defer os.WriteFile(marker("go"), nil, 0o644)
			defer os.WriteFile(marker("rmgo"), nil, 0o644)

			type result struct {
				out        string
				err        error
				setup      string // what went wrong in the test setup, "" = nothing
				gotWhileRm bool   // dreaderd got its lock while clean was held at remove()
				heldAtRm   bool
			}
			res := make(chan result, 1)
			go func() {
				var r result
				defer func() {
					os.WriteFile(marker("go"), nil, 0o644)
					os.WriteFile(marker("rmgo"), nil, 0o644)
					res <- r
				}()
				if !waitMarker(marker("held"), 30*time.Second) {
					r.setup = "dreaderd was not held setting up the over file (the shim does not load or match)"
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
				defer cancel()
				cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean")
				cmd.Dir = s.Dir
				cmd.Env = append(append(os.Environ(), s.Env...), "OVERHOLD_RM=o.0.e2e.test")
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				if tc.at != "sh" {
					// clean does not wait for dreaderd: the remove() hold is not reached
					// with the fix, and on main it is let go at once
					os.WriteFile(marker("rmgo"), nil, 0o644)
					r.err = cmd.Run()
					r.out = out.String()
					return
				}
				if err := cmd.Start(); err != nil {
					r.err = err
					return
				}
				done := make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				for deadline := time.Now().Add(30 * time.Second); !r.heldAtRm; time.Sleep(5 * time.Millisecond) {
					if _, err := os.Stat(marker("rmheld")); err == nil {
						r.heldAtRm = true
						break
					}
					select {
					case r.err = <-done:
						r.out = out.String()
						return
					default:
					}
					if time.Now().After(deadline) {
						r.setup = "doverctl did not reach its remove() of the over file"
						break
					}
				}
				if r.heldAtRm {
					// dreaderd asks for its shared lock now; it must wait for clean
					os.WriteFile(marker("go"), nil, 0o644)
					r.gotWhileRm = waitMarker(marker("got"), time.Second)
					if r.gotWhileRm {
						// let it set up the file, as it would before clean's remove()
						for i := 0; i < 200; i++ {
							if ok, _ := overHeadOK(over, "e2e.test"); ok {
								break
							}
							time.Sleep(10 * time.Millisecond)
						}
					}
				}
				os.WriteFile(marker("rmgo"), nil, 0o644)
				r.err = <-done
				r.out = out.String()
			}()

			// the first article of e2e.test, from the feed peer; dreaderd replies once the
			// overview is written (a failure is reported below, not fatal here)
			id := msgID(t)
			art := newArticle(id, "e2e.test", "over file set-up", "body")
			head, body := splitArticle(art)
			st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
			p := s.dialFrom(t, PeerIP)
			code, line, _, ferr := p.TryIhave(id, []byte(strings.Join(art, "\r\n")+"\r\n"))
			p.TryCmd("QUIT") // dreaderd may have closed the feed after an error
			var r result
			select {
			case r = <-res:
			case <-time.After(90 * time.Second):
				t.Fatal("doverctl clean did not finish")
			}
			if r.setup != "" {
				t.Fatalf("test setup: %s\n%s", r.setup, r.out)
			}
			if r.err != nil {
				t.Fatalf("doverctl -v clean: %v\n%s", r.err, r.out)
			}

			if ferr != nil || code != 235 {
				t.Errorf("IHAVE of the first article: %d %s %v, want 235", code, line, ferr)
			}
			if ok, why := overHeadOK(over, "e2e.test"); !ok {
				t.Errorf("over file of e2e.test after clean: %s", why)
			}
			if tc.kept {
				if !strings.Contains(r.out, "bad file header, in use - kept") {
					t.Errorf("clean did not report the over file being set up as kept")
				}
				if strings.Contains(r.out, "bad file header - removing") {
					t.Errorf("clean removed the over file that dreaderd was setting up")
				}
			} else {
				if !strings.Contains(r.out, "bad file header - removing") {
					t.Errorf("clean did not remove the empty over file nobody had locked yet")
				}
				if r.gotWhileRm {
					t.Errorf("dreaderd got its shared lock at offset 4 while clean was removing the file")
				}
			}

			c := s.Reader(t)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				_, line := c.Cmd("GROUP e2e.test")
				if f := strings.Fields(line); len(f) > 1 && f[0] == "211" && f[1] != "0" || time.Now().After(deadline) {
					break
				}
			}
			if code, line := c.Cmd("OVER 1"); code != 224 {
				t.Errorf("OVER 1: %s, want 224 and the article", line)
			} else if lines := c.ReadDotLines(); len(lines) != 1 || !strings.Contains(lines[0], id) {
				t.Errorf("OVER 1: %q, want one line with %s", lines, id)
			}
			c.ExpectCmd(205, "QUIT")
			if t.Failed() {
				t.Logf("doverctl -v clean:\n%s", r.out)
			}
		})
	}
}

// TestDoverctlCleanOverFileLocked (D-310): an empty over file of a known group that another
// process holds the shared lock at offset 4 of (as dreaderd does from its open() on) is kept
// by clean, with -n and without, and reported with -v; once the lock is gone it is removed as
// a bad header. A zero-filled over file nobody holds is removed as before (control). Fails on
// main: the held file is removed.
func TestDoverctlCleanOverFileLocked(t *testing.T) {
	t.Run("held_shared", func(t *testing.T) {
		s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
		over := filepath.Join(home, "e2e", "o.0.e2e.test")
		writeOver(t, over, nil)
		f, err := os.OpenFile(over, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: 4, Len: 4}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"-v", "-n", "clean"}, {"-v", "clean"}} {
			out := s.Run(t, "doverctl", args...)
			if !strings.Contains(out, "bad file header, in use - kept") ||
				strings.Contains(out, "bad file header - removing") {
				t.Errorf("doverctl %s: the held over file is not reported as kept:\n%s", strings.Join(args, " "), out)
			}
			if _, err := os.Stat(over); err != nil {
				t.Fatalf("doverctl %s removed the held over file: %v", strings.Join(args, " "), err)
			}
		}
		f.Close() // drops the lock
		out := s.Run(t, "doverctl", "-v", "clean")
		if !strings.Contains(out, "bad file header - removing") {
			t.Errorf("doverctl -v clean: the over file nobody holds any more is not removed:\n%s", out)
		}
		if _, err := os.Stat(over); err == nil {
			t.Errorf("the over file nobody holds any more is still there")
		}
	})
	t.Run("zero_filled_unused", func(t *testing.T) {
		s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
		over := filepath.Join(home, "e2e", "o.0.e2e.test")
		writeOver(t, over, make([]byte, 16+256+4+32*10))
		out := s.Run(t, "doverctl", "-v", "clean")
		if !strings.Contains(out, "group e2e.test, file") || !strings.Contains(out, "bad file header - removing") {
			t.Errorf("doverctl -v clean did not report the zero-filled over file:\n%s", out)
		}
		if strings.Contains(out, "kept") {
			t.Errorf("doverctl -v clean kept the zero-filled over file:\n%s", out)
		}
		if _, err := os.Stat(over); err == nil {
			t.Errorf("the zero-filled over file nobody holds is still there")
		}
	})
}

// TestDoverctlCleanOverFileOtherNames (D-310, #536 council): an over file with a bad header
// that has a second name was removed. A dreaderd that opened the file just before waits for
// clean's lock and then checks st_nlink 0 to see that the file was removed; with a hard link
// st_nlink is still 1 after the remove(), so dreaderd would set up a file no reader path
// reaches. Now such a file is kept ("other names").
//
// Input: readergrouphash hierarchy; an empty over file of e2e.test (range 1..300) with a hard
// link outside the group home (as a cp -al snapshot makes); no dreaderd; `doverctl -v -n
// clean`, then `doverctl -v clean`. Expected: both report `group e2e.test, file "<path>" bad
// file header, other names - kept` and no "removing", exit 0, the file stays. Once the link
// is gone, `doverctl -v clean` removes it (control). **Fails** on 9cb59c27: `bad file header
// - removing` and the file is gone.
func TestDoverctlCleanOverFileOtherNames(t *testing.T) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	writeOver(t, over, nil)
	snap := filepath.Join(s.Dir, "o.0.e2e.test.snapshot")
	if err := os.Link(over, snap); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-v", "-n", "clean"}, {"-v", "clean"}} {
		cmd := strings.Join(args, " ")
		out, err := s.TryRun("doverctl", args...)
		if err != nil {
			t.Errorf("doverctl %s: %v", cmd, err)
		}
		if !strings.Contains(out, `e2e/o.0.e2e.test" bad file header, other names - kept`) ||
			strings.Contains(out, "bad file header - removing") {
			t.Errorf("doverctl %s: the over file with a hard link is not reported as kept:\n%s", cmd, out)
		}
		if _, err := os.Stat(over); err != nil {
			t.Fatalf("doverctl %s removed the over file with a hard link: %v", cmd, err)
		}
	}
	if err := os.Remove(snap); err != nil {
		t.Fatal(err)
	}
	out := s.Run(t, "doverctl", "-v", "clean")
	if !strings.Contains(out, "bad file header - removing") {
		t.Errorf("doverctl -v clean: the over file with one name is not removed:\n%s", out)
	}
	if _, err := os.Stat(over); err == nil {
		t.Errorf("the over file with one name is still there")
	}
}

// TestDoverctlCleanOverFileLockError (D-310, #536 council): a lock error other than
// EAGAIN/EACCES at clean's lock of an over file with a bad header kept the file but was
// printed only with -v and did not count as a failure (exit 0).
//
// Input: readergrouphash hierarchy; an empty over file of e2e.test; the preloaded shim makes
// doverctl's exclusive F_SETLK at offset 4 of that file fail with ENOLCK; `doverctl clean`
// (no -v). Expected: `group e2e.test, file "<path>" bad file header, lock failed (<ENOLCK
// text>) - kept`, `1 file operations failed`, exit status 1, the file stays. **Fails** on
// 9cb59c27: nothing printed, exit 0.
func TestDoverctlCleanOverFileLockError(t *testing.T) {
	so := preloadShim(t, "overhold", overHoldSource)
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	writeOver(t, over, nil)
	s.Env = append(s.Env, lockFaultEnv(so), "OVERHOLD_DIR="+t.TempDir(), "OVERHOLD_LOCKERR=o.0.e2e.test")
	out, err := s.TryRun("doverctl", "clean")
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		t.Errorf("doverctl clean: %v, want exit status 1", err)
	}
	if !strings.Contains(out, `e2e/o.0.e2e.test" bad file header, lock failed (`) ||
		!strings.Contains(out, ") - kept") || !strings.Contains(out, "1 file operations failed") {
		t.Errorf("doverctl clean: the lock error is not reported:\n%s", out)
	}
	if _, err := os.Stat(over); err != nil {
		t.Errorf("doverctl clean removed the over file it could not lock: %v", err)
	}
}

// stdoutHoldSource stands in for a stalled stdout (#536 review F1): the first printf() of all
// processes whose format has "bad file header" makes the marker "held" in STDOUTHOLD_DIR and
// waits until "go" exists (60 s at most), then prints. Off unless STDOUTHOLD_DIR is set.
// __printf_chk() is printf() in a program built with _FORTIFY_SOURCE (glibc).
const stdoutHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#undef _FORTIFY_SOURCE	/* printf() is defined here */
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static void
hold(const char *fmt)
{
    const char *dir = getenv("STDOUTHOLD_DIR");
    char p[4096];
    struct stat st;
    int fd, i;

    if (dir == NULL || fmt == NULL || strstr(fmt, "bad file header") == NULL)
	return;
    snprintf(p, sizeof(p), "%s/claim", dir);
    if ((fd = open(p, O_WRONLY | O_CREAT | O_EXCL, 0644)) < 0)
	return;
    close(fd);
    snprintf(p, sizeof(p), "%s/held", dir);
    if ((fd = open(p, O_WRONLY | O_CREAT, 0644)) >= 0)
	close(fd);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 12000 && stat(p, &st) != 0; ++i)
	usleep(5000);
}

int
printf(const char *fmt, ...)
{
    va_list ap;
    int r;

    hold(fmt);
    va_start(ap, fmt);
    r = vprintf(fmt, ap);
    va_end(ap);
    return r;
}

int __printf_chk(int flag, const char *fmt, ...);

int
__printf_chk(int flag, const char *fmt, ...)
{
    va_list ap;
    int r;

    (void)flag;
    hold(fmt);
    va_start(ap, fmt);
    r = vprintf(fmt, ap);
    va_end(ap);
    return r;
}
`

// TestDoverctlCleanOverFileStdoutStalled (D-310, #536 review F1): clean printed `bad file
// header - removing` while it held the exclusive lock at offset 4 of the over file and closed
// the file only after that. A printf() blocks while stdout is stalled (`doverctl -v clean |
// less` waiting on a full screen, a stopped terminal), and a dreaderd that opens the over file
// of that group asks for the lock shared and waits (F_SETLKW): it hung as long, with all its
// connections. Now the file is removed under the lock and printed about after close().
//
// Input: readergrouphash hierarchy; an empty over file of e2e.test, which the test has open (no
// lock); a preloaded printf() holds doverctl at its line about the bad header
// (stdoutHoldSource); `doverctl clean`, and `doverctl -n clean`. While doverctl is held the test
// asks for the shared lock at offset 4 of the file without waiting. Expected: the lock is given;
// then `bad file header - removing`, exit 0, the file gone (with -n: still there). **Fails** on
// c5de1d87: the lock is refused (EAGAIN) while doverctl prints.
func TestDoverctlCleanOverFileStdoutStalled(t *testing.T) {
	so := preloadShim(t, "stdouthold", stdoutHoldSource)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"remove", []string{"clean"}},
		{"dry_run", []string{"-n", "clean"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dry := tc.args[0] == "-n"
			s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
			over := filepath.Join(home, "e2e", "o.0.e2e.test")
			writeOver(t, over, nil)
			f, err := os.OpenFile(over, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			hold := t.TempDir()
			// whatever happens, nothing stays held
			defer os.WriteFile(filepath.Join(hold, "go"), nil, 0o644)

			name := "doverctl " + strings.Join(tc.args, " ")
			ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), tc.args...)
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "STDOUTHOLD_DIR="+hold)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(hold, "held")); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("test setup: %s ended before its line about the bad header (%v, or the shim does not load):\n%s",
						name, err, out.String())
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("test setup: %s did not reach its line about the bad header", name)
				}
			}
			// doverctl is held at its printf(), as at a stalled stdout: a reader asks for the
			// shared lock now (dreaderd's OpenOverInfo() would wait for it)
			lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: 4, Len: 4}
			lockErr := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk)
			if lockErr == nil {
				lk.Type = syscall.F_UNLCK
				syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk)
			}
			os.WriteFile(filepath.Join(hold, "go"), nil, 0o644)
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s did not finish", name)
			}

			if lockErr != nil {
				t.Errorf("shared lock at offset 4 of the over file while %s printed about it: %v, want it given (clean holds its exclusive lock while stdout is stalled)",
					name, lockErr)
			}
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if !strings.Contains(out.String(), `e2e/o.0.e2e.test" bad file header - removing`) {
				t.Errorf("%s did not report the over file as removed", name)
			}
			_, serr := os.Stat(over)
			if dry && serr != nil {
				t.Errorf("%s removed the over file: %v", name, serr)
			}
			if !dry && serr == nil {
				t.Errorf("%s did not remove the over file", name)
			}
			if t.Failed() {
				t.Logf("%s:\n%s", name, out.String())
			}
		})
	}
}

// TestDoverctlCleanOverFileSymlink (D-310, review of #536, #536 council): in the trees where
// the scan follows symlinks (a top-level directory whose name starts with two alphanumerics,
// D-326), the over file name of a live group may be a link to an over file; open() follows
// it, so the fd is the target. Removing the link leaves the target's st_nlink 1, so a dreaderd
// waiting for clean's lock would find it not removed and set up a file no reader path reaches
// once the name is gone; such a name is kept ("other names").
//
// Input: readergrouphash hierarchy-full, hierarchy or crc; the over file name of e2e.test (range
// 1..300, from `dgrpctl listgrouphashfile`) a symlink to an over file outside the group home
// whose header names e2e.other (idle: nobody has it open); no dreaderd; `doverctl -v -n clean`,
// then `doverctl -v clean`. Expected: both report `group e2e.test, file "<path>" bad file
// header, other names - kept` and no "removing"; the link stays; the target is unchanged;
// exit 0. **Fails** on 9cb59c27: `bad file header - removing` and the link is removed (on
// 52abc5ca, which compared with lstat(): `replaced meanwhile - kept`).
func TestDoverctlCleanOverFileSymlink(t *testing.T) {
	for _, layout := range []string{"hierarchy-full", "hierarchy", "crc"} {
		t.Run(layout, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": layout})
			rel := cleanDirsOver(t, s, "e2e.test")
			link := filepath.Join(home, rel)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			target := []hierFile{{filepath.Join(t.TempDir(), "over"),
				append(overHead("e2e.other"), make([]byte, 32*10)...)}}
			hierWrite(t, target)
			if err := os.Symlink(target[0].path, link); err != nil {
				t.Fatal(err)
			}
			kept := rel + `" bad file header, other names - kept`
			for _, args := range [][]string{{"-v", "-n", "clean"}, {"-v", "clean"}} {
				cmd := strings.Join(args, " ")
				out, err := s.TryRun("doverctl", args...)
				if err != nil {
					t.Errorf("doverctl %s: %v", cmd, err)
				}
				if !strings.Contains(out, `group e2e.test, file "`) || !strings.Contains(out, kept) ||
					strings.Contains(out, "bad file header - removing") {
					t.Errorf("doverctl %s: the link with a bad header is not reported as kept:\n%s", cmd, out)
				}
				if _, err := os.Lstat(link); err != nil {
					t.Errorf("doverctl %s: link %s removed: %v", cmd, rel, err)
				}
				hierCheckKept(t, home, target)
			}
		})
	}
}
