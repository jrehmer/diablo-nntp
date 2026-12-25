package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-586: a queue file that stays keeps the first sequence number of its label, while the files
// after it are sent and removed. The numbers in use then grow with every rotation, and
// dspoolout took them for the number of queue files.

// queueGapStatEnv is the environment that makes every stat() of the label's first queue file,
// fake.S00000, fail with an I/O error. The file can still be opened.
func queueGapStatEnv(t *testing.T, s *Site) []string {
	t.Helper()
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	return []string{lockFaultEnv(preloadShim(t, "statfail", statFailSource)),
		"STATFAIL_PATH=" + OutLabel + ".S00000", "STATFAIL_MARK=" + filepath.Join(s.Dir, "stat")}
}

// queueGapHold locks the queue file as a dnewslink that sends it does, until the test ends or
// calls the function returned.
func queueGapHold(t *testing.T, file string) func() {
	t.Helper()
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK}); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

// TestDspooloutQueueGap (D-586): fake.S00000 has stayed and the next queue files are fake.S00040
// to fake.S00042. One dspoolout run must send them.
//   - "cannot be read": the read of fake.S00000 fails (as in TestDspooloutQueueReadError). With
//     maxparallel 1 there is one dnewslink, which starts with that file and has to go on over
//     the numbers without a file; with maxparallel 2 the second one starts at fake.S00040.
//   - "being sent": another dnewslink has fake.S00000 locked. With maxparallel 2 one is started
//     at fake.S00040. The control: with maxparallel 1 none is, the busy one is the one allowed.
//     That holds too when stat() of fake.S00000 fails with another error than "no such file".
//
// Fails on main but for the control: dspoolout looked at 32 numbers from the first file on, and
// gave each dnewslink 32 numbers at most.
func TestDspooloutQueueGap(t *testing.T) {
	for _, c := range []struct {
		name  string
		par   int
		fault bool
		stat  bool // stat() of the first file fails
		sent  bool
	}{
		{"cannot be read, maxparallel 1", 1, true, false, true},
		{"cannot be read, maxparallel 2", 2, true, false, true},
		{"being sent, maxparallel 2", 2, false, false, true},
		{"control: being sent, maxparallel 1", 1, false, false, false},
		{"being sent, stat() fails, maxparallel 1", 1, false, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var so string
			if c.fault {
				so = queueReadShim(t, true)
			}
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s, dir := d425Site(t, peer, fmt.Sprintf("    maxparallel %d\n", c.par))
			dnlSpool(t, s)
			first := filepath.Join(dir, OutLabel+".S00000")
			queueReadLines(t, first, 1, 300)
			if c.fault {
				s.Env = append(s.Env, queueReadEnv(so, "/"+OutLabel+".S00000", 2, filepath.Join(s.Dir, "readfail.mark"))...)
			} else {
				queueGapHold(t, first)
			}
			if c.stat {
				s.Env = append(s.Env, queueGapStatEnv(t, s)...)
			}
			var ids []string
			for n := 40; n <= 42; n++ {
				ids = append(ids, queueReadLines(t, filepath.Join(dir, fmt.Sprintf("%s.S%05d", OutLabel, n)), 1000+n, 1000+n)...)
			}
			d425Seq(t, dir, 0, 43)
			out := s.Run(t, "dspoolout")
			testkit.WaitFor(t, testkit.Deadline(), "the end of dnewslink", func() bool {
				return len(sitePids(t, s, "dnewslink")) == 0 && len(sitePids(t, s, "dspoolout")) == 0
			})
			if c.stat && !exists(filepath.Join(s.Dir, "stat")) {
				t.Fatal("the error of stat() was not raised")
			}
			if !c.sent {
				if outqTaken(got, ids[0]) || strings.Contains(out, d425RunBatch) {
					t.Errorf("a second dnewslink was started with maxparallel 1:\n%s", out)
				}
				return
			}
			for _, id := range ids {
				if n := len(slices.DeleteFunc(got.list(), func(h string) bool { return h != id })); n != 1 {
					t.Errorf("%s was taken %d times, want once; it is in the queue files %q", id, n, outqFilesWith(t, s, id))
				}
			}
			if q := d425Queue(t, dir); !slices.Equal(q, []int{0}) {
				t.Errorf("queue files left: %d, want the first one only\n%s", q, out)
			}
		})
	}
}

// TestDspooloutFirstQueueFileStat (D-586): in three dspoolout runs stat() of fake.S00000, the
// first queue file, fails with an I/O error, while a dnewslink still has it locked. The file is
// there, so its number has to stay the first one, and the queue file of each run is sent. The
// run after them, without the error and the lock, sends fake.S00000. Fails on main: the first number went up, and no run looked at the file again.
func TestDspooloutFirstQueueFileStat(t *testing.T) {
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s, dir := d425Site(t, peer, "    maxparallel 2\n")
	dnlSpool(t, s)
	first := queueReadLines(t, filepath.Join(dir, OutLabel+".S00000"), 1, 3)
	d425Seq(t, dir, 0, 1)
	run := func() string {
		t.Helper()
		out := s.Run(t, "dspoolout")
		testkit.WaitFor(t, testkit.Deadline(), "the end of dnewslink", func() bool {
			return len(sitePids(t, s, "dnewslink")) == 0 && len(sitePids(t, s, "dspoolout")) == 0
		})
		return out
	}
	env := s.Env
	s.Env = append(slices.Clone(env), queueGapStatEnv(t, s)...)
	release := queueGapHold(t, filepath.Join(dir, OutLabel+".S00000"))
	for n := 1; n <= 3; n++ {
		ids := queueReadLines(t, filepath.Join(dir, OutLabel), 10*n, 10*n)
		out := run()
		if !outqTaken(got, ids...) {
			t.Errorf("run %d did not send the queue file it made:\n%s", n, out)
		}
		var beg, end int
		b, err := os.ReadFile(filepath.Join(dir, "."+OutLabel+".seq"))
		if _, serr := fmt.Sscanf(string(b), "%d %d", &beg, &end); err != nil || serr != nil {
			t.Fatalf("the sequence file: %v, %v: %q", err, serr, b)
		}
		if beg != 0 || end != n+1 {
			t.Errorf("after run %d the sequence numbers are %d to %d, want 0 to %d", n, beg, end, n+1)
		}
	}
	if !exists(filepath.Join(s.Dir, "stat")) {
		t.Fatal("the error of stat() was not raised")
	}
	s.Env = env
	release()
	out := run()
	if !outqTaken(got, first...) || exists(filepath.Join(dir, OutLabel+".S00000")) {
		t.Errorf("the run after the error did not send %s.S00000:\n%s", OutLabel, out)
	}
}

// TestDspooloutQueueStatMaxqueue (D-586): stat() of the first queue file always fails, and with
// maxqueue 5 that file is too old. dspoolout does not stay with its number then, so the last five
// of 21 queue files are left. -n: no dnewslink sends them.
func TestDspooloutQueueStatMaxqueue(t *testing.T) {
	peer, _ := newPeer(t, &fakeserver.PeerOptions{})
	s, dir := d425Site(t, peer, "    maxqueue 5\n")
	for n := range 21 {
		queueReadLines(t, filepath.Join(dir, fmt.Sprintf("%s.S%05d", OutLabel, n)), n+1, n+1)
	}
	d425Seq(t, dir, 0, 21)
	s.Env = append(s.Env, queueGapStatEnv(t, s)...)
	out := s.Run(t, "dspoolout", "-n")
	if !exists(filepath.Join(s.Dir, "stat")) {
		t.Fatal("the error of stat() was not raised")
	}
	if q := d425Queue(t, dir); !slices.Equal(q, d425Span(16, 20)) {
		t.Errorf("queue files left: %d, want 16 to 20\n%s", q, out)
	}
}

// TestDspooloutQueueGapRealtime (D-586): a realtime feed whose dnewslink has ended, for example
// with the server. fake.S00000 has stayed, 40 numbers are in use: the realtime dnewslink must
// be started again. The control: with three queue files it is not, the feed is behind. A file
// whose stat() fails with another error than "no such file" counts too: the feed is behind, and
// the two connections of maxparallel are left for the queue files.
// Fails on main but for the control: more than two numbers in use counted as behind.
func TestDspooloutQueueGapRealtime(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []int
		held  []int // those that a dnewslink still sends
		stat  bool  // stat() of the first file fails
		want  bool
	}{
		{"one file stays", []int{0}, []int{0}, false, true},
		{"control: three files", []int{0, 38, 39}, []int{0, 38, 39}, false, false},
		{"three files, stat() fails", []int{0, 38, 39}, []int{38}, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s, dir := d425Site(t, peer, "    realtime on\n    maxparallel 2\n")
			dnlSpool(t, s)
			for _, n := range c.files {
				file := filepath.Join(dir, fmt.Sprintf("%s.S%05d", OutLabel, n))
				queueReadLines(t, file, 1000+n, 1000+n)
				if slices.Contains(c.held, n) {
					queueGapHold(t, file)
				}
			}
			d425Seq(t, dir, 0, 40)
			if c.stat {
				s.Env = append(s.Env, queueGapStatEnv(t, s)...)
			}
			out := s.Run(t, "dspoolout")
			if strings.Contains(out, d425RunRealtime) != c.want {
				t.Fatalf("realtime dnewslink started: %v, want %v\n%s", !c.want, c.want, out)
			}
			if c.stat && !outqWithin(30*time.Second, func() bool { return outqTaken(got, "<qre1000@e2e.test>", "<qre1039@e2e.test>") }) {
				t.Errorf("the free queue files were not sent, the peer has %q", got.list())
			}
			if !c.want {
				return
			}
			// it sends what comes into the active file, without another dspoolout run
			f, err := os.OpenFile(filepath.Join(dir, OutLabel), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString("D.00000001/B.0001 <gap@e2e.test> 100,100\n")
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			if !outqWithin(30*time.Second, func() bool { return outqTaken(got, "<gap@e2e.test>") }) {
				t.Errorf("the article of the active file did not reach the peer\n%s", generalLog(s))
			}
		})
	}
}
