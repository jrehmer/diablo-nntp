package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// trimHold is a program that runs with the LD_PRELOAD library of trimHoldSource: it reports at
// a lock of dactive.kp that it is there, and (but for "open") waits until the test lets it go
// on.
type trimHold struct {
	t    *testing.T
	dir  string
	step string
	cmd  *exec.Cmd
	out  bytes.Buffer
	done chan error
	want int // the exit status that finish wants
}

func trimHoldEnv(so, dir, step string) []string {
	return []string{lockFaultEnv(so), "TRIMHOLD=" + step, "TRIMHOLD_DIR=" + dir}
}

func startTrimHold(t *testing.T, s *Site, so, step, name string, args ...string) *trimHold {
	t.Helper()
	h := &trimHold{t: t, dir: t.TempDir(), step: step, done: make(chan error, 1)}
	h.cmd = exec.Command(filepath.Join(s.Bin, name), args...)
	h.cmd.Dir = s.Dir
	h.cmd.Env = append(append(os.Environ(), s.Env...), trimHoldEnv(so, h.dir, step)...)
	h.cmd.Stdout, h.cmd.Stderr = &h.out, &h.out
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { h.done <- h.cmd.Wait() }()
	t.Cleanup(func() { h.cmd.Process.Kill() })
	return h
}

// reached waits until the program is at its lock (true) or has ended without it (false).
func (h *trimHold) reached() bool {
	h.t.Helper()
	at := filepath.Join(h.dir, h.step+".at")
	for deadline := time.Now().Add(testkit.Deadline()); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if fileExists(at) {
			return true
		}
		select {
		case err := <-h.done:
			h.done <- err
			return fileExists(at)
		default:
		}
	}
	h.t.Fatalf("%s is neither at the lock %q nor at its end", h.cmd.Path, h.step)
	return false
}

// finish lets the program go on and wants it to end with the status h.want.
func (h *trimHold) finish() {
	h.t.Helper()
	touch(h.t, filepath.Join(h.dir, h.step+".go"))
	select {
	case err := <-h.done:
		if got := h.cmd.ProcessState.ExitCode(); got != h.want {
			h.t.Fatalf("%s: %v, want exit status %d\n%s", strings.Join(h.cmd.Args, " "), err, h.want, h.out.String())
		}
	case <-time.After(testkit.Deadline()):
		h.t.Fatalf("%s did not end", strings.Join(h.cmd.Args, " "))
	}
}

// TestActiveTrimOpener (D-255): "dkp -t" puts a new dactive.kp in the place of the old one
// while it holds the lock that every program takes when it opens the file. The test holds the
// programs at their locks (trimHoldSource), so that each case has one order of events.
//
//   - dreaderd: e2e.test has the last number 300. "dkp -t" has the lock and dreaderd starts. Its
//     reader and its feed process have opened the old file; the first of them waits for that
//     lock, the other one for the append lock, which the first has. Then the trim goes on. An
//     article gets the number 301, and this number is in the new dactive.kp;
//   - resize: "dkp -w" for a new group has the file open while another one adds a group. Then it is
//     the only program with the file open and maps it again.
//     It keeps its lock there: "dkp -t" finds the file in use (exit status 1, with -B 0), and
//     the new group is in dactive.kp. If it gives the lock back and takes it again, the trim runs
//     between the two;
//   - swap, gone, nolock, nolock1: each time "dkp -w" asks for the shared lock, a new file has
//     come in the place of dactive.kp, or the name is gone, or the lock fails with ENOLCK (nolock1:
//     only the first time). The new group is in the file with the name, or dkp says that it
//     cannot open the file and ends with status 1 (D-660), and with nolock the file is as before;
//   - sort: "dkp -t" has put the new file in place and has not sorted it yet. "dgrpctl newgroup"
//     for a group that is there opens it: the group still has one record. The file was closed
//     a moment before the trim, so that its time stamp does not ask for a sort. The file is
//     sorted once, which the append sequence shows, by dgrpctl or, without it, by dkp;
//   - twosorts: "dkp -t" has opened and sorted the new file. "dkp -s" is in the middle of its own
//     sort, so the marker is set, when "dkp -t" goes on. That makes two sorts, not three;
//   - otherfile: no other program, and a file with neither a control line nor a newline, which is
//     no KP file. "dkp -t" leaves its text as it is.
func TestActiveTrimOpener(t *testing.T) {
	so := preloadShim(t, "trimhold", trimHoldSource)

	t.Run("dreaderd", func(t *testing.T) {
		st, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true}) // one reader, one feed process
		db := filepath.Join(s.Dir, "dactive.kp")
		s.Run(t, "dkp", "-w", db, "e2e.test", "NE=0000000300")
		trim := startTrimHold(t, s, so, "trim", "dkp", "-t", db)
		if !trim.reached() {
			t.Fatalf("setup: dkp -t ended without the lock:\n%s", trim.out.String())
		}

		dir := t.TempDir()
		base := s.Env
		s.Env = append(append([]string{}, base...), trimHoldEnv(so, dir, "open")...)
		startReaderNoWait(t, s)
		s.Env = base
		testkit.WaitFor(t, testkit.Deadline(), "both dreaderd processes at a lock", func() bool {
			b, _ := os.ReadFile(filepath.Join(dir, "open.at"))
			return bytes.Count(b, []byte("\n")) >= 2
		})
		trim.finish()

		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "trim", "body"))
		if ne := deepRevNE(t, db, "e2e.test"); ne != "0000000301" {
			t.Errorf("NE=%s of e2e.test in dactive.kp after an article, want 0000000301", ne)
		}
	})

	t.Run("resize", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		db := filepath.Join(s.Dir, "dactive.kp")
		w := startTrimHold(t, s, so, "resize", "dkp", "-w", db, "a.new", "NB=0000000001")
		w.step = "opened"
		if !w.reached() {
			t.Fatalf("setup: dkp -w ended without the lock:\n%s", w.out.String())
		}
		s.Run(t, "dkp", "-w", db, "b.new", "NB=0000000001")
		touch(t, filepath.Join(w.dir, "opened.go"))
		w.step = "resize"
		if !w.reached() {
			t.Fatalf("setup: dkp -w did not map the file again:\n%s", w.out.String())
		}
		if out, err := s.TryRun("dkp", "-t", "-B", db); err != nil || !strings.Contains(out, "is busy") {
			t.Errorf("dkp -t -B while dkp -w has the file: %v, %q, want exit status 0 and busy", err, out)
		}
		out, err := s.TryRun("dkp", "-t", db)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(out, "someone else is using it") {
			t.Errorf("dkp -t while dkp -w has the file: %v, %q, want exit status 1 and in use", err, out)
		}
		w.finish()
		if live, _, _ := kpRecords(t, db, "a.new"); len(live) != 1 {
			t.Errorf("%d records of a.new in dactive.kp after dkp -w, want 1", len(live))
		}
	})

	for _, step := range []string{"swap", "gone", "nolock", "nolock1"} {
		t.Run(step, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
			db := filepath.Join(s.Dir, "dactive.kp")
			before := mustRead(t, db)
			w := startTrimHold(t, s, so, step, "dkp", "-w", db, "a.new", "NB=0000000001")
			if step != "nolock1" {
				w.want = 1 // D-660
			}
			w.finish()
			if !w.reached() {
				t.Fatalf("setup: dkp -w did not ask for the shared lock:\n%s", w.out.String())
			}
			written := false
			if fileExists(db) {
				live, _, _ := kpRecords(t, db, "a.new")
				written = len(live) == 1
			}
			if step == "nolock" && mustRead(t, db) != before {
				t.Error("the refused dkp -w changed dactive.kp")
			}
			refused := strings.Contains(w.out.String(), "Unable to open KPDB")
			if want := step == "nolock1"; written != want || refused == want {
				t.Errorf("a.new in dactive.kp: %v, dkp -w refused: %v (%q), want %v and %v", written, refused, w.out.String(), want, !want)
			}
		})
	}

	t.Run("sort", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		db := filepath.Join(s.Dir, "dactive.kp")
		s.WriteFile(t, "dactive.kp", "")
		// Records of one length: when g.0 is gone, each offset is the start of the next record.
		for i := range 4 {
			s.Run(t, "dkp", "-w", db, fmt.Sprintf("g.%d", i), "NB=0000000001")
		}
		s.Run(t, "dkp", "-s", db)
		s.Run(t, "dkp", "-x", db, "g.0")
		stamp := fmt.Sprintf("%08x", time.Now().Unix()+int64(testkit.Deadline()/time.Second))
		kpPatch(t, db, 17, stamp)
		seq, _ := kpCounters(t, db)

		trim := startTrimHold(t, s, so, "sort", "dkp", "-t", db)
		if !trim.reached() {
			t.Fatalf("setup: dkp -t ended without the lock:\n%s", trim.out.String())
		}
		if _, dead, _ := kpRecords(t, db, "g.0"); len(dead) != 0 {
			t.Fatalf("setup: the trimmed file is not in place: %q", dead)
		}
		out := s.Run(t, "dgrpctl", "newgroup", "g.1", "y")
		if live, _, _ := kpRecords(t, db, "g.1"); len(live) != 1 {
			t.Errorf("%d records of g.1 after dgrpctl newgroup (%q), want 1:\n%s", len(live), out, strings.Join(live, "\n"))
		}
		// dgrpctl has sorted, and has written its record.
		sorted, count := kpCounters(t, db)
		if sorted <= seq || count > 128 {
			t.Errorf("append sequence %d and %d appends after dgrpctl, %d before the trim: not sorted", sorted, count, seq)
		}
		trim.finish()
		if after, _ := kpCounters(t, db); after != sorted {
			t.Errorf("append sequence %d after dkp -t, %d after dgrpctl, want no second sort", after, sorted)
		}
		s.Run(t, "dkp", "-t", db)
		if after, _ := kpCounters(t, db); after != sorted+1 {
			t.Errorf("append sequence %d after one more dkp -t, %d before, want one sort", after, sorted)
		}
	})

	t.Run("twosorts", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
		db := filepath.Join(s.Dir, "dactive.kp")
		s.Run(t, "dkp", "-s", db)
		seq, _ := kpCounters(t, db)
		trim := startTrimHold(t, s, so, "opened", "dkp", "-t", db)
		if !trim.reached() {
			t.Fatalf("setup: dkp -t ended without the lock:\n%s", trim.out.String())
		}
		sort := startTrimHold(t, s, so, "mark", "dkp", "-s", db)
		if !sort.reached() {
			t.Fatalf("setup: dkp -s ended without a sort:\n%s", sort.out.String())
		}
		touch(t, filepath.Join(trim.dir, "opened.go"))
		testkit.WaitFor(t, testkit.Deadline(), "dkp -t at its next lock", func() bool {
			b, _ := os.ReadFile(filepath.Join(trim.dir, "opened.at"))
			return bytes.Count(b, []byte("\n")) >= 2
		})
		sort.finish()
		trim.finish()
		if after, _ := kpCounters(t, db); after != seq+2 {
			t.Errorf("append sequence %d after dkp -t and dkp -s, %d before, want two sorts", after, seq)
		}
	})

	t.Run("otherfile", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "dactive.kp")
		const text = "+00000000.0000:a.group.name NB=0000000001 NE=0000000300"
		if err := os.WriteFile(db, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(filepath.Join(bin(t), "dkp"), "-t", db).CombinedOutput()
		if b, _ := os.ReadFile(db); string(b) != text {
			t.Errorf("dkp -t (%v, %q) changed the file from %q to %q", err, out, text, b)
		}
	})
}

// trimHoldSource holds a program at one of its locks of dactive.kp, once:
//
//	TRIMHOLD=trim    after the lock at offset 0 that dkp -t takes first
//	TRIMHOLD=sort    before the first lock at offset 4: for dkp -t, when it opens the new file
//	TRIMHOLD=resize  before the shared lock at offset 0 is asked for a second time, or the file
//	                 is mapped for reading a second time; before that it waits as with opened
//	TRIMHOLD=open    as sort, but it only reports, and goes on to ask for the lock
//	TRIMHOLD=opened  after the first unlock at offset 4, the end of the open; it reports each
//	                 later lock there too, without a wait
//	TRIMHOLD=mark    in a sort, after the marker is set: before the file is mapped for writing
//
// It reports with a line in TRIMHOLD_DIR/<step>.at and waits for TRIMHOLD_DIR/<step>.go. These
// do not wait, and report each time that the shared lock at offset 0 is asked for:
//
//	TRIMHOLD=swap    puts a copy of dactive.kp in its place, a new file
//	TRIMHOLD=gone    removes the name
//	TRIMHOLD=nolock  the lock fails with ENOLCK, with nolock1 only the first time
const trimHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/types.h>
#include <unistd.h>

typedef int (*fcntl_fn)(int, int, ...);
/*FDPATH*/
static void
hold(const char *step, int wait)
{
    char p[4096];
    FILE *f;
    int i;

    snprintf(p, sizeof(p), "%s/%s.at", getenv("TRIMHOLD_DIR"), step);
    if ((f = fopen(p, "a")) == NULL)
	_exit(97);
    fprintf(f, "%d\n", (int)getpid());
    fclose(f);
    if (!wait)
	return;
    snprintf(p, sizeof(p), "%s/%s.go", getenv("TRIMHOLD_DIR"), step);
    for (i = 0; access(p, F_OK) != 0; ++i) {
	if (i > 120000)
	    _exit(98);
	usleep(1000);
    }
}

static int held;

/* a new file with the same content in the place of path */
static void
swap(const char *path)
{
    char tmp[4200], buf[8192];
    size_t n;
    FILE *in, *out;

    snprintf(tmp, sizeof(tmp), "%s.swap", path);
    if ((in = fopen(path, "r")) == NULL || (out = fopen(tmp, "w")) == NULL)
	_exit(96);
    while ((n = fread(buf, 1, sizeof(buf), in)) > 0)
	fwrite(buf, 1, n, out);
    fclose(in);
    if (fclose(out) != 0 || rename(tmp, path) != 0)
	_exit(95);
}

/*
 * the program maps dactive.kp: at the second map that is only for reading it maps it again, and
 * a sort maps it for writing
 */
static void
mapped(int fd, int prot)
{
    static int maps;
    const char *step = getenv("TRIMHOLD");
    char path[4096];

    if (fd < 0 || held || step == NULL || strcmp(step, (prot & PROT_WRITE) ? "mark" : "resize") != 0)
	return;
    fdpath(fd, path, sizeof(path));
    if (strstr(path, "dactive.kp") != NULL && (++maps == 2 || (prot & PROT_WRITE))) {
	held = 1;
	hold(step, 1);
    }
}

void *
mmap(void *addr, size_t len, int prot, int flags, int fd, off_t off)
{
    static void *(*real)(void *, size_t, int, int, int, off_t);

    if (real == NULL)
	real = (void *(*)(void *, size_t, int, int, int, off_t))dlsym(RTLD_NEXT, "mmap");
    mapped(fd, prot);
    return real(addr, len, prot, flags, fd, off);
}

#ifdef __GLIBC__	/* with _FILE_OFFSET_BITS=64 the program calls mmap64 */
void *
mmap64(void *addr, size_t len, int prot, int flags, int fd, off64_t off)
{
    static void *(*real)(void *, size_t, int, int, int, off64_t);

    if (real == NULL)
	real = (void *(*)(void *, size_t, int, int, int, off64_t))dlsym(RTLD_NEXT, "mmap64");
    mapped(fd, prot);
    return real(addr, len, prot, flags, fd, off);
}
#endif

static int
call(const char *name, int fd, int cmd, void *arg)
{
    static int shared, opened;
    static char first[4096];
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);
    const char *step = getenv("TRIMHOLD");
    struct flock *fl = arg;
    char path[4096];
    int r;

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    if (step == NULL || held || (cmd != F_SETLK && cmd != F_SETLKW) || fl->l_len != 4)
	return real(fd, cmd, arg);
    fdpath(fd, path, sizeof(path));
    if (strcmp(step, "swap") == 0) {
	/* after a rename illumos can have no name for the new file */
	if (shared == 0)
	    strcpy(first, path);
	else
	    strcpy(path, first);
    }
    if (strstr(path, "dactive.kp") == NULL)
	return real(fd, cmd, arg);

    if (cmd == F_SETLKW && fl->l_type == F_RDLCK && fl->l_start == 0) {
	++shared;
	if (strcmp(step, "resize") == 0 && shared == 2) {
	    held = 1;
	    hold(step, 1);
	} else if (strcmp(step, "swap") == 0) {
	    hold(step, 0);
	    swap(path);
	} else if (strcmp(step, "gone") == 0) {
	    hold(step, 0);
	    unlink(path);
	} else if (strcmp(step, "nolock") == 0 || (strcmp(step, "nolock1") == 0 && shared == 1)) {
	    hold(step, 0);
	    errno = ENOLCK;
	    return -1;
	}
    } else if (cmd == F_SETLKW && fl->l_type == F_WRLCK && fl->l_start == 4 &&
	(strcmp(step, "sort") == 0 || strcmp(step, "open") == 0)) {
	held = 1;
	hold(step, step[0] == 's');
    }
    if (strcmp(step, "opened") == 0 && fl->l_type == F_WRLCK && fl->l_start == 4 && opened)
	hold(step, 0);
    r = real(fd, cmd, arg);
    if (r == 0 && fl->l_type == F_UNLCK && fl->l_start == 4 && !opened &&
	(strcmp(step, "opened") == 0 || strcmp(step, "resize") == 0)) {
	opened = 1;
	hold("opened", 1);
    }
    if (r == 0 && cmd == F_SETLK && fl->l_type == F_WRLCK && fl->l_start == 0 && strcmp(step, "trim") == 0) {
	held = 1;
	hold(step, 1);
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
