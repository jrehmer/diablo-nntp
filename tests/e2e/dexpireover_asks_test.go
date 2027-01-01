package e2e

// dexpireover asks dreaderd for a group it cannot lock (D-762): lockIndexAlone() in
// util/dexpireover.c, YieldOverCache() in dreaderd/group.c.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// indexLock is a lock at an offset of an over.* index (OVLOCK_ASK is 8), as hflock() takes it.
func indexLock(f *os.File, cmd int, typ int16, offset int64) (syscall.Flock_t, error) {
	lk := syscall.Flock_t{Type: typ, Start: offset, Len: 4}
	err := syscall.FcntlFlock(f.Fd(), cmd, &lk)
	return lk, err
}

// indexAsked tells whether a dexpireover waits for the index and asks dreaderd for it.
func indexAsked(t *testing.T, f *os.File) bool {
	t.Helper()
	lk, err := indexLock(f, syscall.F_GETLK, syscall.F_WRLCK, 8)
	if err != nil {
		t.Fatal(err)
	}
	return lk.Type != syscall.F_UNLCK
}

// holdIndex opens an index and locks it, shared (F_RDLCK) as a program does that uses the group,
// or exclusively (F_WRLCK) as a dexpireover does that rewrites it.
func holdIndex(t *testing.T, path string, typ int16) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := indexLock(f, syscall.F_SETLK, typ, 4); err != nil {
		t.Fatal(err)
	}
	return f
}

// askFeed sends an article to e2e.test and returns the time it took.
func askFeed(p *client.Conn, id string) (time.Duration, error) {
	start := time.Now()
	if code, line := p.Cmd("IHAVE %s", id); code != 335 {
		return 0, errors.New(line)
	}
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "busy group", "body")))
	code, line, err := p.ReadStatus()
	if err == nil && code != 235 {
		err = errors.New(line)
	}
	return time.Since(start), err
}

// TestDexpireoverBusyGroup: two feed processes get articles for a group all the time and a
// client reads it. dexpireover resizes its index (-s) and rewrites it (-R), and every article
// that was accepted is in the overview. Before, dreaderd kept the group open, and dexpireover
// left it out.
func TestDexpireoverBusyGroup(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "*:x30:a4096:i4096:j4096\n"},
		Config: map[string]string{"readerfeedforks": "2", "readerthreads": "2"}}) // two of the four feeds in each
	stop := make(chan struct{})
	var feeds sync.WaitGroup
	var fed atomic.Int64
	for i := range 4 {
		p := s.dialFrom(t, PeerIP)
		feeds.Add(1)
		go func() {
			defer feeds.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
				if _, err := askFeed(p, fmt.Sprintf("<busy.%d.%d@e2e.test>", i, n)); err != nil {
					t.Errorf("article %d of feed %d: %v", n, i, err)
					return
				}
				fed.Add(1)
			}
		}()
	}
	reader := s.Reader(t)
	feeds.Add(1)
	go func() {
		defer feeds.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if code, line := reader.Cmd("GROUP e2e.test"); code != 211 {
				t.Errorf("GROUP: %s", line)
				return
			}
		}
	}()
	expiryEventually(30, func() bool { return fed.Load() > 40 })

	s.WriteFile(t, "dexpire.ctl", "*:x30:a8192:i8192:j8192\n")
	out, err := s.TryRun("dexpireover", "-s", "-v", "-l20")
	if err != nil || !strings.Contains(out, "resized maxArts from 4096 to 8192 grp=e2e.test") {
		t.Errorf("dexpireover -s: %v\n%s", err, out)
	}
	out, err = s.TryRun("dexpireover", "-R", "-v", "-l20")
	if err != nil || !strings.Contains(out, "Rebuilt ") {
		t.Errorf("dexpireover -R: %v\n%s", err, out)
	}
	close(stop)
	feeds.Wait()

	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(224, "OVER 1-")
	if got := int64(len(c.ReadDotLines())); got != fed.Load() {
		t.Errorf("OVER lists %d articles, %d were accepted", got, fed.Load())
	}
}

// TestDexpireoverIndexInUse: another program (here the test) has the index of a group open, as
// dcancel or a dreaderd of an older version. dreaderd goes on meanwhile. dexpireover waits once
// for the group, says how many groups it left out and ends with exit status 1, also with -v0
// and with -p. A dexpireover that is killed while it waits leaves no lock. A dry run (-n) does
// not wait and does not ask, and ends with exit status 0.
func TestDexpireoverIndexInUse(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	p := s.dialFrom(t, PeerIP)
	n := 0
	feed := func() {
		t.Helper()
		n++
		if took, err := askFeed(p, fmt.Sprintf("<inuse.%d@e2e.test>", n)); err != nil || took > 3*time.Second {
			t.Errorf("article %d: %v, %v; dreaderd must not wait for dexpireover", n, took, err)
		}
	}
	feed()
	index := holdIndex(t, overFile(t, s, "e2e.test"), syscall.F_RDLCK)
	asked := func() bool { return indexAsked(t, index) }
	// start runs dexpireover and returns when it asks for the group
	start := func(args ...string) (*exec.Cmd, *strings.Builder) {
		t.Helper()
		cmd := exec.Command(filepath.Join(s.Bin, "dexpireover"), args...)
		cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
		out := new(strings.Builder)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if !expiryEventually(30, asked) {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("dexpireover %v does not ask for the group:\n%s", args, out)
		}
		return cmd, out
	}

	cmd, _ := start("-R", "-l600")
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		feed()
	}
	cmd.Process.Kill()
	cmd.Wait()
	if asked() {
		t.Error("the lock of a killed dexpireover is still there")
	}

	for _, args := range [][]string{{"-R", "-v", "-l4"}, {"-R", "-v0", "-l1"}, {"-R", "-p2", "-l1"}} {
		begin := time.Now()
		cmd, out := start(args...)
		feed()
		err := cmd.Wait()
		if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(out.String(), "\n1 group(s) left out, index in use") ||
			strings.Contains(out.String(), "did not") {
			t.Errorf("dexpireover %v: %v, want exit status 1 and one group left out\n%s", args, err, out)
		}
		if took := time.Since(begin); args[2] == "-l4" && took >= 8*time.Second {
			t.Errorf("dexpireover %v took %v: it waited twice for one group", args, took)
		}
	}

	begin := time.Now()
	out, err := s.TryRun("dexpireover", "-n", "-R", "-l20")
	if took := time.Since(begin); err != nil || took >= 10*time.Second || !strings.Contains(out, "failed, file in use") ||
		strings.Contains(out, "left out") {
		t.Errorf("dexpireover -n took %v: %v, want exit status 0 without a wait\n%s", took, err, out)
	}

	if _, err := indexLock(index, syscall.F_SETLK, syscall.F_UNLCK, 4); err != nil {
		t.Fatal(err)
	}
	feed()
	if out := s.Run(t, "dexpireover", "-R", "-v"); !strings.Contains(out, "Rebuilt ") {
		t.Errorf("dexpireover -R after the index was closed:\n%s", out)
	}
	feed()
	line, over := expiryOver(t, s, "e2e.test", 1, n)
	if len(over) != n {
		t.Errorf("%q: %d of %d articles in OVER", line, len(over), n)
	}
}

// startExpiry starts dexpireover and returns a function that waits for its end. The time limit is
// its own, as -l0 has none: a hang fails here.
func startExpiry(t *testing.T, s *Site, args ...string) func() (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dexpireover"), args...)
	cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
	// the workers of -p too
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := new(strings.Builder)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return func() (string, int) {
		t.Helper()
		defer cancel()
		cmd.Wait()
		if ctx.Err() != nil {
			t.Errorf("dexpireover %v did not end within 20 s", args)
		}
		return out.String(), cmd.ProcessState.ExitCode()
	}
}

// TestDexpireoverIndexLocked: another dexpireover rewrites a group (here the test has its index
// locked exclusively) and does not end. dexpireover waits once for the group, for -l seconds, and
// leaves it out; its pass over the data files does not wait again. Before, that pass waited until
// the other one was done, whatever -l said.
func TestDexpireoverIndexLocked(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	ids := expiryFeed(t, s, "e2e.test", 10)
	s.Proc.Stop()
	index := holdIndex(t, overFile(t, s, "e2e.test"), syscall.F_WRLCK)
	for _, args := range [][]string{{"-R", "-v", "-l1"}, {"-a", "-R", "-z", "-v", "-l1"}} {
		out, code := startExpiry(t, s, args...)()
		if code != 1 || !strings.Contains(out, "\n1 group(s) left out, index in use") {
			t.Errorf("dexpireover %v: exit status %d, want 1 and one group left out\n%s", args, code, out)
		}
	}
	index.Close()
	restartReader(t, s)
	line, over := expiryOver(t, s, "e2e.test", 1, len(ids))
	if miss, n := expiryMissing(over, 1, ids); n != 0 {
		t.Errorf("%q, not in OVER: %s", line, miss)
	}
}

// twoRuns is a site without dreaderd whose n groups have an article each, for dexpireover -R, one
// or two at once. The names come from formats, by turns. check starts dreaderd again and looks for
// the articles.
func twoRuns(t *testing.T, n int, config map[string]string, formats ...string) (s *Site, groups []string, check func()) {
	t.Helper()
	for i := range n {
		groups = append(groups, fmt.Sprintf(formats[i%len(formats)], i))
	}
	_, spool := spoolStore(t)
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups, Config: config})
	p := s.dialFrom(t, PeerIP)
	ids := map[string]string{}
	for i := 0; i < n; i += 10 {
		id := msgID(t)
		some := groups[i:min(i+10, n)]
		expiryIhave(t, p, id, newArticle(id, strings.Join(some, ","), "two runs", "body"))
		for _, g := range some {
			ids[g] = id
		}
	}
	p.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
	return s, groups, func() {
		t.Helper()
		restartReader(t, s)
		for _, g := range groups {
			if line, over := expiryOver(t, s, g, 1, 1); over[1] != ids[g] {
				t.Errorf("%s: %q, OVER has %v, want %s", g, line, over, ids[g])
			}
		}
	}
}

// TestDexpireoverEveryGroupOnce (D-764): dexpireover -R of 300 groups, many in each directory, rebuilds
// each of them once, while it renames their new files into the directory. On tmpfs of NetBSD the listing
// ended early before the fix: 198 of them were left out, with exit status 0. With -p2 worker 0 renames
// files at the top of the group home, where the other worker finds the directories b<n> or c<n>.
func TestDexpireoverEveryGroupOnce(t *testing.T) {
	run := func(t *testing.T, config map[string]string, args []string, formats ...string) {
		s, groups, check := twoRuns(t, 300, config, formats...)
		out, code := startExpiry(t, s, args...)()
		if code != 0 {
			t.Errorf("exit status %d, want 0\n%s", code, out)
		}
		for _, g := range groups {
			if n := strings.Count(out, " data file(s) for "+g+"\n"); n != 1 {
				t.Errorf("%s was rebuilt %d times, want once", g, n)
			}
		}
		check()
	}
	t.Run("one", func(t *testing.T) { run(t, nil, []string{"-R", "-v"}, "e2e.two%02d") })
	t.Run("workers", func(t *testing.T) {
		run(t, map[string]string{"readergrouphash": "hierarchy"}, []string{"-R", "-v", "-p2"},
			"x.two%03d", "b%03d.two", "c%03d.two")
	})
}

// TestDexpireoverDirReadError (D-764): a directory cannot be opened or read to the end (dirFailSource).
// dexpireover names it and exits 1, also with -p2. Before, it ended with exit status 0 and no message.
func TestDexpireoverDirReadError(t *testing.T) {
	so := preloadShim(t, "dirfail", dirFailSource)
	s, _, _ := twoRuns(t, 3, nil, "e2e.two%02d")
	home := filepath.Dir(filepath.Dir(overFile(t, s, "e2e.two00")))
	env := s.Env
	for _, name := range []string{filepath.Base(home), "."} {
		for _, fail := range [][]string{{"DIRFAIL_MODE=open"}, {"DIRFAIL_MODE=read", "DIRFAIL_AFTER=2"}} {
			for _, args := range [][]string{{"-a"}, {"-a", "-p2"}} {
				s.Env = append(append(slices.Clone(env), lockFaultEnv(so), "DIRFAIL_NAME="+name), fail...)
				out, code := startExpiry(t, s, args...)()
				if code != 1 || !strings.Contains(out, "Unable to read all of directory "+home) {
					t.Errorf("%s of %s, %v: exit status %d, want 1 and a message\n%s", fail, name, args, code, out)
				}
			}
		}
	}
	// a directory that cannot be entered: before, "Unable to chdir" on standard output and exit status 0
	if os.Getuid() == 0 {
		return
	}
	s.Env = env
	if err := os.Chmod(home, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(home, 0o755)
	if out, code := startExpiry(t, s, "-a")(); code != 1 || !strings.Contains(out, "Unable to chdir("+home+"): ") {
		t.Errorf("a directory that cannot be entered: exit status %d, want 1 and a message\n%s", code, out)
	}
}

// TestDexpireoverTwoRuns: two dexpireover -R need the same group. Each has the shared lock that
// the other one waits for, so the second one leaves the group out at once (exit status 1) and
// the first one rewrites it. With -l0 they waited for each other for ever.
func TestDexpireoverTwoRuns(t *testing.T) {
	// the test holds the index until the first run asks for it and the second one has met it
	t.Run("one after the other", func(t *testing.T) {
		s, groups, check := twoRuns(t, 1, nil, "e2e.two%02d")
		index := holdIndex(t, overFile(t, s, groups[0]), syscall.F_RDLCK)
		first := startExpiry(t, s, "-R", "-v", "-l0")
		if !expiryEventually(15, func() bool { return indexAsked(t, index) }) {
			t.Error("the first dexpireover does not ask for the group")
		}
		out, code := startExpiry(t, s, "-R", "-v", "-l0")()
		if code != 1 || !strings.Contains(out, "\n1 group(s) left out, index in use") {
			t.Errorf("the second run: exit status %d, want 1 and one group left out\n%s", code, out)
		}
		index.Close()
		if out, code := first(); code != 0 || !strings.Contains(out, "Rebuilt ") {
			t.Errorf("the first run: exit status %d, want 0 and the group rebuilt\n%s", code, out)
		}
		check()
	})
	t.Run("together", func(t *testing.T) {
		s, groups, check := twoRuns(t, 60, nil, "e2e.two%02d")
		for round := 0; round < 10 && !t.Failed(); round++ {
			a, b := startExpiry(t, s, "-R", "-v", "-l0"), startExpiry(t, s, "-R", "-v", "-l0")
			var all string
			for _, wait := range []func() (string, int){a, b} {
				out, code := wait()
				all += out
				want := 0
				if strings.Contains(out, " group(s) left out, index in use") {
					want = 1
				}
				// "Rebuilt" comes after a failed rewrite too
				if code != want || strings.Contains(out, "Rewrite ") {
					t.Errorf("round %d: exit status %d, want %d and no failed rewrite\n%s", round, code, want, out)
				}
			}
			for _, g := range groups {
				if !strings.Contains(all, " for "+g+"\n") {
					t.Errorf("round %d: neither run rebuilt %s", round, g)
				}
			}
		}
		check()
	})
}
