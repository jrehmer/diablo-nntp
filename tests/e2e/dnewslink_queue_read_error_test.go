package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-579: read() of a queue file fails. dnewslink took that for the end of the file.
//
// The error comes from a preloaded read() (readFailSource): EIO on a call for the queue file.
// dnewslink reads 8 KB at a time, which is about 170 of the lines used here.

// queueReadShim builds the preloaded read(): every call from the first failing one on fails,
// or only that one.
func queueReadShim(t *testing.T, lasting bool) string {
	t.Helper()
	src := readFailSource
	if !lasting {
		src = strings.Replace(src, "if (++calls < atoi(at))", "if (++calls != atoi(at))", 1)
		if src == readFailSource {
			t.Fatal("readFailSource has changed: the call that fails is not found in it")
		}
	}
	return preloadShim(t, "readfail", src)
}

// queueReadRotateSource is a preloaded stat() that rotates a queue file as dspoolout does. After
// the read error (READFAIL_MARK is there) dnewslink looks at the name of the file twice: for its
// log line, and after its wait. The second call gets its answer, and then the file is renamed to
// <name>.S00000 and a new empty one is made.
const queueReadRotateSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static void
rotate(const char *path)
{
    static int calls;
    const char *suffix = getenv("READFAIL_PATH");
    const char *mark = getenv("READFAIL_MARK");
    size_t n = strlen(path);
    char to[4096];
    int fd;

    if (suffix == NULL || mark == NULL || n < strlen(suffix) ||
	strcmp(path + n - strlen(suffix), suffix) != 0 ||
	access(mark, F_OK) != 0 || ++calls != 2)
	return;
    snprintf(to, sizeof(to), "%s.S00000", path);
    if (rename(path, to) == 0 && (fd = open(path, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(fd);
}

int
stat(const char *path, struct stat *st)
{
    static int (*real)(const char *, struct stat *);
    int r;

    if (real == NULL)
	real = (int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, "stat");
    r = real(path, st);
    rotate(path);
    return r;
}

#ifdef __GLIBC__	/* the name stat() has with _FILE_OFFSET_BITS=64 */
int
stat64(const char *path, struct stat64 *st)
{
    static int (*real)(const char *, struct stat64 *);
    int r;

    if (real == NULL)
	real = (int (*)(const char *, struct stat64 *))dlsym(RTLD_NEXT, "stat64");
    r = real(path, st);
    rotate(path);
    return r;
}
#endif
`

// queueReadEnv is the environment for the shim so: the call-th read() of the file whose path
// ends in path fails, and mark gets a line for it.
func queueReadEnv(so, path string, call int, mark string) []string {
	return []string{lockFaultEnv(so), "READFAIL_PATH=" + path, "READFAIL_CALL=" + strconv.Itoa(call), "READFAIL_MARK=" + mark}
}

// queueReadLines writes a queue file with the articles from..to and returns their message-ids.
func queueReadLines(t *testing.T, file string, from, to int) []string {
	t.Helper()
	var b strings.Builder
	var ids []string
	for i := from; i <= to; i++ {
		id := fmt.Sprintf("<qre%d@e2e.test>", i)
		ids = append(ids, id)
		fmt.Fprintf(&b, "D.00000001/B.0001 %s %d,99\n", id, i*100)
	}
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return ids
}

// queueReadKept fails the test unless the queue file still is what it was, queue.
func queueReadKept(t *testing.T, file, queue string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Errorf("the queue file did not stay after the read error: %v", err)
	} else if string(b) != queue {
		t.Errorf("the queue file had %d lines before the read error and has %d now", strings.Count(queue, "\n"), strings.Count(string(b), "\n"))
	}
}

// queueReadMarked is queueReadKept for the queue file of a realtime dnewslink, which marks the
// line of a sent article with a # over its first byte (D-757): it takes a marked line for the
// line it was. sent is how many lines must be marked, -1: some of them, not all.
func queueReadMarked(t *testing.T, s *Site, name, queue string, sent int) {
	t.Helper()
	if !exists(filepath.Join(s.Dir, "dqueue", name)) {
		t.Errorf("the queue file %s did not stay after the read error", name)
		return
	}
	var n int
	if !outqWithin(5*time.Second, func() bool {
		n = strings.Count(marks(t, s, name, queue), "#")
		return n == sent || sent < 0 && n > 0 && n < strings.Count(queue, "\n")
	}) {
		t.Errorf("%d of %d lines of %s are marked, want %d (-1: some)", n, strings.Count(queue, "\n"), name, sent)
	}
	// marks checks only the original prefix. Nothing appends to these files.
	if size := len(dnlQueue(t, s, name)); size != len(queue) {
		t.Errorf("dqueue/%s has %d bytes after the read error, want %d", name, size, len(queue))
	}
}

// queueReadInode returns the inode number of the file, as ls -i shows it.
func queueReadInode(t *testing.T, file string) uint64 {
	t.Helper()
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(st.Sys().(*syscall.Stat_t).Ino)
}

// queueReadLog returns the lines about the read error in the general log, and fails the test
// unless there are want of them, each with the system error.
func queueReadLog(t *testing.T, s *Site, want int) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "Cannot read the queue file") || strings.Contains(l, "Cannot read a queue file") {
			lines = append(lines, l)
			// the second text is that of musl and illumos
			if !strings.Contains(l, "Input/output error") && !strings.Contains(l, "I/O error") {
				t.Errorf("the log line does not have the system error (EIO): %s", l)
			}
		}
	}
	if len(lines) != want {
		t.Errorf("%d log lines about the read error, want %d:\n%s", len(lines), want, generalLog(s))
	}
	return lines
}

// queueReadCount fails the test unless the peers took every article of ids once. The articles
// that are neither taken nor in a queue file are counted as lost.
func queueReadCount(t *testing.T, s *Site, ids []string, got ...*collector) {
	t.Helper()
	taken := map[string]int{}
	for _, g := range got {
		for _, id := range g.list() {
			taken[id]++
		}
	}
	sent, lost, twice := 0, 0, 0
	for _, id := range ids {
		switch {
		case taken[id] > 1:
			twice++
		case taken[id] == 1:
			sent++
		case len(outqFilesWith(t, s, id)) == 0:
			lost++
		}
	}
	if sent != len(ids) {
		t.Errorf("%d of %d articles were taken once, %d more than once; %d were not sent and are in no queue file",
			sent, len(ids), twice, lost)
	}
}

// TestDnewslinkQueueReadError (D-579): a read error on a queue file is logged once, with the
// file and the system error, and the file stays as it was. dnewslink goes on with the next
// queue file, and the next run sends the rest: the peer takes every article once.
//
// dnewslink runs as dspoolout starts it (-S 0 -N 2 -D) on fake.S00000 and fake.S00001. The
// read of fake.S00000 fails
//   - "in the batch": from the second read on, after about 170 of 300 articles;
//   - "one error that passes": only at the second read;
//   - "while the rest is copied": the peer ends the session after 20 articles, and the second
//     read, for the new file with the entries that were not sent, fails;
//   - "at the end": a file with 5 articles, the read after them fails;
//   - "after the end": the same file over IHAVE, where no reply is open at the end of the file.
//     The second read finds the end, and the third one, which looks once more before the file
//     is removed, fails.
//
// The controls are the same without an error. Fails on main: the file is removed ("in the
// batch", "at the end", "after the end") or replaced by a copy without the entries that were not read ("while the
// rest is copied"), and nothing is logged.
func TestDnewslinkQueueReadError(t *testing.T) {
	for _, c := range []struct {
		name    string
		fail    bool
		lasting bool
		n       int
		drop    int    // the peer answers the CHECK after so many with 400, 0: never
		call    int    // the read that fails
		opt     string // a further option
	}{
		{"control", false, false, 300, 0, 0, "-nop"},
		{"control, the rest is copied", false, false, 300, 20, 0, "-nop"},
		{"in the batch", true, true, 300, 0, 2, "-nop"},
		{"one error that passes", true, false, 300, 0, 2, "-nop"},
		{"while the rest is copied", true, true, 300, 20, 2, "-nop"},
		{"at the end", true, true, 5, 0, 2, "-nop"},
		{"after the end", true, true, 5, 0, 3, "-i"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			file := filepath.Join(s.Dir, "dqueue", OutLabel+".S00000")
			next := filepath.Join(s.Dir, "dqueue", OutLabel+".S00001")
			ids := queueReadLines(t, file, 1, c.n)
			queue := dnlQueue(t, s, OutLabel+".S00000")
			ids = append(ids, queueReadLines(t, next, c.n+1, c.n+3)...)
			mark := filepath.Join(s.Dir, "readfail.mark")
			have := map[string]bool{}

			run := func(drop int, env ...string) *collector {
				t.Helper()
				peer, got := newPeer(t, &fakeserver.PeerOptions{Have: have, DropAfterChecks: drop})
				ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
				defer cancel()
				cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dnewslink"), "-h", "127.0.0.1",
					"-b", OutLabel+".S%05d", "-S", "0", "-N", "2", "-P", strconv.Itoa(peer.Port()), "-D", c.opt)
				cmd.Dir = filepath.Join(s.Dir, "dqueue")
				cmd.Env = append(append(os.Environ(), s.Env...), env...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("dnewslink: %v\n%s", err, out)
				}
				peer.Close()
				return got
			}

			var env []string
			if c.fail {
				env = queueReadEnv(queueReadShim(t, c.lasting), "/"+OutLabel+".S00000", c.call, mark)
			}
			first := run(c.drop, env...)
			if exists(file + ".tmp") {
				t.Errorf("%s.S00000.tmp is left behind", OutLabel)
			}
			if c.fail {
				if !exists(mark) {
					t.Fatal("the read error was not raised")
				}
				queueReadKept(t, file, queue)
				for _, l := range queueReadLog(t, s, 1) {
					if want := fmt.Sprintf("%s Cannot read the queue file (inode %d): ", file, queueReadInode(t, file)); !strings.Contains(l, want) {
						t.Errorf("the log line does not have %q: %s", want, l)
					}
				}
			} else {
				queueReadLog(t, s, 0)
			}
			if c.drop == 0 && (exists(next) || !outqTaken(first, ids[c.n:]...)) {
				t.Errorf("the next queue file was not sent (still there: %v)", exists(next))
			}

			second := run(0)
			queueReadCount(t, s, ids, first, second)
			if exists(file) || exists(next) {
				t.Errorf("queue files left after the second run: %v, %v", exists(file), exists(next))
			}
		})
	}
}

// TestDspooloutQueueReadError (D-579): the same through dspoolout. The first run starts a
// dnewslink that cannot read all of fake.S00000: the file stays, with one line in the log. The
// run after it starts one again, which can read it: every article reaches the peer once and
// the file is gone.
func TestDspooloutQueueReadError(t *testing.T) {
	so := queueReadShim(t, true)
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s, dir := d425Site(t, peer, "    maxparallel 1\n")
	dnlSpool(t, s)
	file := filepath.Join(dir, OutLabel+".S00000")
	ids := queueReadLines(t, file, 1, 300)
	queue := dnlQueue(t, s, OutLabel+".S00000")
	d425Seq(t, dir, 0, 1)

	idle := func() {
		t.Helper()
		testkit.WaitFor(t, testkit.Deadline(), "the end of dnewslink", func() bool {
			return len(sitePids(t, s, "dnewslink")) == 0 && len(sitePids(t, s, "dspoolout")) == 0
		})
	}
	env, mark := s.Env, filepath.Join(s.Dir, "readfail.mark")
	s.Env = append(append([]string{}, env...), queueReadEnv(so, "/"+OutLabel+".S00000", 2, mark)...)
	out := s.Run(t, "dspoolout")
	idle()
	s.Env = env
	if !exists(mark) {
		t.Fatalf("the read error was not raised; dspoolout:\n%s", out)
	}
	queueReadKept(t, file, queue)
	queueReadLog(t, s, 1)

	out = s.Run(t, "dspoolout")
	if want := d425RunBatch + "00000\n"; !strings.Contains(out, want) {
		t.Errorf("the next dspoolout run did not start a dnewslink for the file, want %q:\n%s", want, out)
	}
	idle()
	queueReadCount(t, s, ids, got)
	if exists(file) {
		t.Error("the queue file is still there after a run without a read error")
	}
	queueReadLog(t, s, 1)
}

// TestDnewslinkRealtimeQueueReadError (D-579): the same for a realtime dnewslink (-r).
//   - "rotated": dspoolout has renamed the active file. dnewslink has sent all it has read and
//     looks once more for lines that diablo still wrote, and that read fails: the renamed file
//     stays for a batch run, and dnewslink goes on with the new active file. The log line gives
//     the inode number of the renamed file.
//   - "rotated during the wait": a read of the active file fails, and dspoolout renames it while
//     dnewslink waits before it reads the file again. dnewslink reads the renamed file once
//     more: with nobatch nobody else does. If the error lasts, it leaves the file and goes on
//     with the new active one, also when -N has only one pass left.
//   - "rotated after the wait": the same, but dspoolout renames the file just after dnewslink has
//     looked at its name (a preloaded stat() does it).
//   - "active": every read of the active file but the first one fails. dnewslink ends its pass
//     and reads the same file again until its -N is used up, but waits for the time of -w before
//     that, one second at least; the file stays, and the log has one line, not one for each pass.
//   - "active, connlife": the same with -K, which has no end: no more than a connection a
//     second. The lock on the file is held between two passes, so that dspoolout does not
//     start a second dnewslink.
//
// Linux only: the preloaded read() has to see the present name of a renamed file. Fails on main:
// the renamed file is removed, nothing is logged, and there is no pause.
func TestDnewslinkRealtimeQueueReadError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the preloaded read() finds a renamed file through /proc/self/fd")
	}
	start := func(t *testing.T, s *Site, port int, env []string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(filepath.Join(s.Bin, "dnewslink"), append([]string{"-h", "127.0.0.1", "-b", "rt",
			"-P", strconv.Itoa(port)}, args...)...)
		cmd.Dir = filepath.Join(s.Dir, "dqueue")
		cmd.Env = append(append(os.Environ(), s.Env...), env...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}

	// call 1: the first read after the rename fails, before dnewslink has seen the new active file
	for _, call := range []int{2, 1} {
		t.Run("rotated, read "+strconv.Itoa(call), func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{NoStart: true})
			q := newRtQueue(t, s)
			ids := []string{q.add("B.0001"), q.add("B.0001")}
			old := dnlQueue(t, s, "rt")
			mark := filepath.Join(s.Dir, "readfail.mark")
			// -r2: dnewslink looks at the file every two seconds. Its first read after the rename is
			// at the end of the file and finds the new active file; the second one looks for more.
			cmd := start(t, s, peer.Port(), queueReadEnv(queueReadShim(t, true), "/rt.S00000", call, mark), "-r2", "-w", "1", "-N", "100")
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			})
			taken := func(what string, ids ...string) {
				t.Helper()
				if !outqWithin(30*time.Second, func() bool { return outqTaken(got, ids...) }) {
					t.Fatalf("%s did not reach the peer, which has %q\n%s", what, got.list(), generalLog(s))
				}
			}
			taken("an article of the first file", ids...)
			q.rotate()
			later := q.add("B.0001")
			taken("the article of the new active file", later)
			if !exists(mark) {
				t.Fatal("the read error was not raised")
			}
			queueReadMarked(t, s, "rt.S00000", old, len(ids))
			queueReadMarked(t, s, "rt", "D.00000001/B.0001 "+later+" 300,99\n", 1)
			// the line begins with the name of the new active file, so it has to tell the file by its inode
			want := fmt.Sprintf("Cannot read a queue file whose name has changed or cannot be checked (inode %d): ", queueReadInode(t, filepath.Join(q.dir, "rt.S00000")))
			for _, l := range queueReadLog(t, s, 1) {
				if !strings.Contains(l, want) {
					t.Errorf("the log line does not have %q: %s", want, l)
				}
			}
		})
	}

	// The error comes before the rename, dspoolout rotates while dnewslink waits.
	for _, lasting := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotated during the wait, lasting error %v", lasting), func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s := NewSite(t, SiteOptions{NoStart: true})
			q := newRtQueue(t, s)
			ids := queueReadLines(t, filepath.Join(q.dir, "rt"), 1, 300)
			old := dnlQueue(t, s, "rt")
			// The lasting error has to follow the file to its new name and leave the new active
			// file alone: it is for a file of more than 5000 bytes, whatever its name ends in.
			so := queueReadShim(t, false)
			if lasting {
				src := strings.Replace(readFailSource, "strcmp(path + n - m, suffix) != 0",
					"strstr(path, suffix) == NULL || fstat(fd, &st) != 0 || st.st_size < 5000", 1)
				src = strings.Replace(src, "    size_t n, m;\n", "    size_t n, m;\n    struct stat st;\n", 1)
				src = strings.Replace(src, "#include <sys/types.h>\n", "#include <sys/types.h>\n#include <sys/stat.h>\n", 1)
				if strings.Count(src, "struct stat st;") != 1 || !strings.Contains(src, "st_size < 5000") || !strings.Contains(src, "<sys/stat.h>") {
					t.Fatal("readFailSource has changed: the check of the path is not found in it")
				}
				so = preloadShim(t, "readfail", src)
			}
			mark := filepath.Join(s.Dir, "readfail.mark")
			cmd := start(t, s, peer.Port(), queueReadEnv(so, "/rt", 2, mark), "-r", "-w", "3", "-N", "2")
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			})
			if !outqWithin(30*time.Second, func() bool { return strings.Contains(generalLog(s), "Cannot read the queue file") }) {
				t.Fatalf("no read error in the log\n%s", generalLog(s))
			}
			q.rotate()
			q.n = 1000
			later := q.add("B.0001")
			if !outqWithin(60*time.Second, func() bool { return outqTaken(got, later) }) {
				t.Fatalf("the article of the new active file did not reach the peer\n%s", generalLog(s))
			}
			numbered := filepath.Join(q.dir, "rt.S00000")
			if lasting {
				queueReadMarked(t, s, "rt.S00000", old, -1)
				// logged before the rename: the inode number still leads to the file
				if want := fmt.Sprintf(" Cannot read the queue file (inode %d): ", queueReadInode(t, numbered)); !strings.Contains(generalLog(s), want) {
					t.Errorf("the log does not have %q\n%s", want, generalLog(s))
				}
			} else {
				queueReadCount(t, s, ids, got)
				if exists(numbered) {
					t.Error("rt.S00000 was read to its end and is still there")
				}
			}
			queueReadLog(t, s, 1)
		})
	}

	t.Run("rotated after the wait", func(t *testing.T) {
		if glibcBefore(2, 33) {
			t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
		}
		peer, got := newPeer(t, &fakeserver.PeerOptions{})
		s := NewSite(t, SiteOptions{NoStart: true})
		q := newRtQueue(t, s)
		ids := queueReadLines(t, filepath.Join(q.dir, "rt"), 1, 300)
		active := filepath.Join(q.dir, "rt")
		old, err := os.Stat(active)
		if err != nil {
			t.Fatal(err)
		}
		mark := filepath.Join(s.Dir, "readfail.mark")
		env := queueReadEnv(queueReadShim(t, false), "/rt", 2, mark)
		env[0] += ":" + preloadShim(t, "rotate", queueReadRotateSource)
		cmd := start(t, s, peer.Port(), env, "-r", "-w", "1", "-N", "100")
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		renamed := func() bool {
			st, err := os.Stat(active)
			return err == nil && !os.SameFile(st, old)
		}
		if !outqWithin(30*time.Second, renamed) {
			t.Fatalf("the queue file was not renamed\n%s", generalLog(s))
		}
		q.n = 1000
		later := q.add("B.0001")
		if !outqWithin(30*time.Second, func() bool { return outqTaken(got, later) }) {
			t.Fatalf("the article of the new active file did not reach the peer\n%s", generalLog(s))
		}
		queueReadCount(t, s, append(ids, later), got)
		if exists(active + ".S00000") {
			t.Error("rt.S00000 was read to its end and is still there")
		}
	})

	for _, c := range []struct {
		delay  string
		passes int
	}{{"1", 5}, {"0", 3}} {
		t.Run("active, -w "+c.delay, func(t *testing.T) {
			have := map[string]bool{}
			peer, got := newPeer(t, &fakeserver.PeerOptions{Have: have})
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			ids := queueReadLines(t, filepath.Join(s.Dir, "dqueue", "rt"), 1, 300)
			queue := dnlQueue(t, s, "rt")
			mark := filepath.Join(s.Dir, "readfail.mark")
			begin := time.Now()
			cmd := start(t, s, peer.Port(), queueReadEnv(queueReadShim(t, true), "/rt", 2, mark),
				"-r", "-N", strconv.Itoa(c.passes), "-w", c.delay)
			watch := time.AfterFunc(testkit.Deadline(), func() { _ = cmd.Process.Kill() })
			err := cmd.Wait()
			watch.Stop()
			if err != nil {
				t.Fatalf("dnewslink: %v\n%s", err, generalLog(s))
			}
			if !exists(mark) {
				t.Fatal("the read error was not raised")
			}
			if n := peer.Accepted(); n != c.passes {
				t.Errorf("%d connections, want %d: one for each pass of -N", n, c.passes)
			}
			if d, want := time.Since(begin), time.Duration(c.passes-1)*time.Second; d < want {
				t.Errorf("%d connections within %v, want a second between two of them", c.passes, d)
			}
			queueReadMarked(t, s, "rt", queue, -1)
			queueReadLog(t, s, 1)
			peer.Close()

			// without the error, as a batch
			peer, rest := newPeer(t, &fakeserver.PeerOptions{Have: have})
			s.dnewslink(t, peer, "rt")
			queueReadCount(t, s, ids, got, rest)
		})
	}

	t.Run("active, connlife", func(t *testing.T) {
		peer, _ := newPeer(t, &fakeserver.PeerOptions{})
		s := NewSite(t, SiteOptions{NoStart: true})
		dnlSpool(t, s)
		file := filepath.Join(s.Dir, "dqueue", "rt")
		queueReadLines(t, file, 1, 300)
		mark := filepath.Join(s.Dir, "readfail.mark")
		begin := time.Now()
		cmd := start(t, s, peer.Port(), queueReadEnv(queueReadShim(t, true), "/rt", 2, mark), "-r", "-K", "3600", "-w", "2")
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		testkit.WaitFor(t, testkit.Deadline(), "three connections", func() bool { return peer.Accepted() >= 3 })
		if d := time.Since(begin); d < 4*time.Second {
			t.Errorf("three connections within %v, want two seconds between two of them", d)
		}
		// a pass is over in a moment, so nearly all of the time is between two
		held, looks := 0, 20
		for range looks {
			f, err := os.OpenFile(file, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			lock := syscall.Flock_t{Type: syscall.F_WRLCK}
			if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock); err != nil {
				t.Fatal(err)
			}
			if lock.Type != syscall.F_UNLCK {
				held++
			}
			f.Close()
			time.Sleep(100 * time.Millisecond)
		}
		if held < looks/2 {
			t.Errorf("the queue file was locked %d times of %d", held, looks)
		}
		queueReadLog(t, s, 1)
	})
}
