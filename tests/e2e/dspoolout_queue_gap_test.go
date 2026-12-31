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
// the two connections of maxparallel are left for the queue files. "no file" (D-699): nothing is
// queued at all, and the dnewslink must be there before the first article.
// Before D-586, more than two numbers in use counted as behind. Before D-699, only the no-file
// case still failed: a label with nothing in its queue was left out.
func TestDspooloutQueueGapRealtime(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []int
		held  []int // those that a dnewslink still sends
		stat  bool  // stat() of the first file fails
		want  bool
	}{
		{"one file stays", []int{0}, []int{0}, false, true},
		{"no file", nil, nil, false, true},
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
			_, err = f.WriteString("D.00000001/B.0001 <gap@e2e.test> 100,99\n")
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

// TestDspooloutSequenceFile (D-696): queue files in the way of the number that dspoolout wants to
// give the active file. rename() must not replace one of them, so every article is still in one
// queue file afterwards unless maxqueue removes it.
//   - "lost": the sequence file is gone, and there are 100 queue files from fake.S00000 on. The
//     active file becomes fake.S00100, and pass 2 starts with fake.S00000 (-n: only said).
//   - "lost, stat() fails": stat() of fake.S00000 fails with an I/O error: it may be there.
//   - "cannot be read": read() of the sequence file fails. It counted as 0 0, which was written back.
//
// On error dspoolout starts no sender, reports the error once and exits with status 1.
// The last two cases fail one read only, on an idle label and with maxqueue set.
// Fails on main: fake.S00099, or fake.S00000, is replaced, or the sequence starts
// again at 0.
func TestDspooloutSequenceFile(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []int
		seq   string // before
		after string // the first two numbers after it
		want  []int
		fail  string // the error
	}{
		{"lost", d425Span(0, 99), "", "    0   101 ", d425Span(0, 100), ""},
		{"lost, stat() fails", []int{0}, "", "", []int{0}, "stat " + OutLabel + ".S00000"},
		{"cannot be read", []int{7, 8}, "    7     9 00000000 0 0\n", "    7     9 ", []int{7, 8}, "read ." + OutLabel + ".seq"},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, _ := newPeer(t, &fakeserver.PeerOptions{})
			s, dir := d425Site(t, peer, "")
			ids := queueReadLines(t, filepath.Join(dir, OutLabel), 1000, 1000)
			for _, n := range c.files {
				ids = append(ids, queueReadLines(t, filepath.Join(dir, fmt.Sprintf("%s.S%05d", OutLabel, n)), n, n)...)
			}
			mark := filepath.Join(s.Dir, "stat")
			if c.seq != "" {
				s.WriteFile(t, "dqueue/."+OutLabel+".seq", c.seq)
				s.Env = append(s.Env, queueReadEnv(queueReadShim(t, true), "/."+OutLabel+".seq", 1, mark)...)
			} else if c.fail != "" {
				s.Env = append(s.Env, queueGapStatEnv(t, s)...)
			}
			out, err := s.TryRun("dspoolout", "-n")
			noSanitizerReport(t, out)
			if c.fail == "" {
				if err != nil || !strings.Contains(out, d425RunBatch+"00000\n") {
					t.Errorf("dspoolout: %v, want no error and a dnewslink for the first queue file\n%s", err, out)
				}
			} else {
				if !exists(mark) {
					t.Fatal("the error was not raised")
				}
				if err == nil || err.Error() != "exit status 1" || strings.Count(out, "dspoolout: unable to "+c.fail+": ") != 1 {
					t.Errorf("dspoolout: %v, want exit status 1 and one line \"unable to %s\"\n%s", err, c.fail, out)
				}
				if l := generalLog(s); strings.Count(l, "label "+OutLabel+": cannot "+c.fail+": ") != 1 {
					t.Errorf("the log does not have one line \"cannot %s\":\n%s", c.fail, l)
				}
			}
			for _, id := range ids {
				if f := outqFilesWith(t, s, id); len(f) != 1 {
					t.Errorf("%s is in the queue files %q, want one", id, f)
				}
			}
			if q := d425Queue(t, dir); !slices.Equal(q, c.want) {
				t.Errorf("queue files %d, want %d", q, c.want)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "."+OutLabel+".seq"))
			if !strings.HasPrefix(string(b), c.after) || (c.after == "" && len(b) != 0) {
				t.Errorf("the sequence file is %q, want %q at its start", b, c.after)
			}
		})
	}

	// Pass 1 lists the idle label without an error. Report a failure on pass 2.
	// Conversely a failed first read does not turn off maxqueue on pass 2.
	for _, c := range []struct {
		name string
		opts string
		call int
	}{
		{"idle, second read fails", "", 2},
		{"maxqueue, first read fails once", "    maxqueue 2\n", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, _ := newPeer(t, &fakeserver.PeerOptions{})
			s, dir := d425Site(t, peer, c.opts)
			if c.call == 2 {
				d425Seq(t, dir, 0, 0)
				s.WriteFile(t, "dqueue/"+OutLabel, "")
			} else {
				d425Backlog(t, dir, 3)
			}
			mark := filepath.Join(s.Dir, "readfail.mark")
			seq := "." + OutLabel + ".seq"
			s.Env = append(s.Env, queueReadEnv(queueReadShim(t, false), "/"+seq, c.call, mark)...)
			out, err := s.TryRun("dspoolout", "-n")
			noSanitizerReport(t, out)
			if !exists(mark) {
				t.Fatal("the read error was not raised")
			}
			if err == nil || err.Error() != "exit status 1" || strings.Contains(out, d425RunBatch) ||
				strings.Count(out, "dspoolout: unable to read "+seq+": ") != 1 {
				t.Errorf("want exit 1, no sender and one read error, got %v\n%s", err, out)
			}
			if l := generalLog(s); strings.Count(l, "label "+OutLabel+": cannot read "+seq+": ") != 1 {
				t.Errorf("want one read error in the log:\n%s", l)
			}
			if c.call == 2 {
				queueReadKept(t, filepath.Join(dir, OutLabel), "")
			} else {
				if q := d425Queue(t, dir); !slices.Equal(q, []int{1, 2}) {
					t.Errorf("queue files %d, want [1 2]", q)
				}
				queueReadKept(t, filepath.Join(dir, OutLabel), string(d425Entry(3)))
			}
		})
	}
}

// TestDspooloutNoDnewslink (D-696): dbin/dnewslink is missing. The queue file stays, and dspoolout
// says that no dnewslink was started for it, as it does for a realtime one. Fails on main: not a word.
func TestDspooloutNoDnewslink(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: d425Feeds(9, "", ""), NoStart: true})
	id := queueReadLines(t, filepath.Join(s.Dir, "dqueue", OutLabel), 1, 1)[0]
	out := s.Run(t, "dspoolout")
	noSanitizerReport(t, out)
	if want := "dspoolout: label " + OutLabel + ": dnewslink not started: "; strings.Count(out, want) != 1 {
		t.Errorf("want one line %q:\n%s", want, out)
	}
	if f := outqFilesWith(t, s, id); !slices.Equal(f, []string{OutLabel + ".S00000"}) {
		t.Errorf("the article is in the queue files %q", f)
	}
}
