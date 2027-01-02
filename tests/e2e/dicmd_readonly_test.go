package e2e

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// roSite is a feeder with a label that takes articles (PeerIP) and a read-only one (127.0.0.1).
type roSite struct {
	*Site
	t *testing.T
}

func newROSite(t *testing.T) roSite {
	return roSite{NewSite(t, SiteOptions{Newsfeeds: lsFeederNewsfeeds}), t}
}

// session connects from ip and returns the connection and the pid of its diablo process.
func (s roSite) session(ip, greeting string) (*client.Conn, int) {
	s.t.Helper()
	before := sitePids(s.t, s.Site, "diablo")
	p := s.dialFrom(s.t, ip)
	if !strings.HasPrefix(p.Greeting, greeting) {
		s.t.Fatalf("greeting for %s: %q, want %s", ip, p.Greeting, greeting)
	}
	for _, pid := range sitePids(s.t, s.Site, "diablo") {
		if !slices.Contains(before, pid) {
			return p, pid
		}
	}
	s.t.Fatalf("no new diablo process for the session from %s", ip)
	return nil, 0
}

// stop stops a session process, so that it ends only when the returned function lets it go on:
// a session that takes its time to end, as one that waits for a slow disk.
func (s roSite) stop(pid int) (cont func()) {
	s.t.Helper()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		s.t.Fatalf("SIGSTOP to the session %d: %v", pid, err)
	}
	stopped := true
	cont = func() {
		if stopped {
			stopped = false
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	}
	s.t.Cleanup(cont)
	return cont
}

// forks waits until diablo counts n sessions.
func (s roSite) forks(n int) {
	s.t.Helper()
	want := fmt.Sprintf("Forks=%d ", n)
	testkit.WaitFor(s.t, testkit.Deadline(), want, func() bool {
		return strings.Contains(s.Dicmd(s.t, "status"), want)
	})
}

// roCommand is a readonly or pause whose reply may come later.
type roCommand struct {
	t    *testing.T
	name string
	c    net.Conn
	r    *bufio.Reader
}

// command sends name and returns when diablo has told its sessions: the "status" is answered
// after that.
func (s roSite) command(name, first string) roCommand {
	s.t.Helper()
	c := dialControl(s.t, s.Site)
	if _, err := io.WriteString(c, name+"\n"); err != nil {
		s.t.Fatal(err)
	}
	r := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	if line, err := r.ReadString('\n'); line != first+"\n" || err != nil {
		s.t.Fatalf("%s: %q, %v, want %q", name, line, err, first)
	}
	s.Dicmd(s.t, "status")
	return roCommand{s.t, name, c, r}
}

// waits checks that the command gets no reply within more than one pass of the main loop.
func (w roCommand) waits(why string) {
	w.t.Helper()
	w.c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	if b, err := w.r.Peek(1); !os.IsTimeout(err) {
		w.t.Errorf("%s is answered %s: %q, %v", w.name, why, b, err)
	}
}

// completes checks that the reply comes, after at least one timeout of the main loop's select().
func (w roCommand) completes(why string) {
	w.t.Helper()
	w.c.SetReadDeadline(time.Now().Add(7 * time.Second))
	if line, err := w.r.ReadString('\n'); line != "200 Operation Complete\n" || err != nil {
		w.t.Errorf("%s %s: %q, %v, want it complete", w.name, why, line, err)
	}
}

const (
	roReply    = "200 Read-only mode 1."
	pauseReply = "200 Pause, count 1."
)

// TestDicmdReadonlyEndedSessions: "dicmd readonly" is complete when no session that takes
// articles is left, whichever read-only sessions end or begin meanwhile (D-642); "dicmd pause"
// is complete when no session at all is left.
func TestDicmdReadonlyEndedSessions(t *testing.T) {
	// A read-only session ends while one that takes articles still runs: no reply yet.
	// Fails before the fix: the ended session still counts for the other one.
	t.Run("ends before the last writer", func(t *testing.T) {
		s := newROSite(t)
		_, w := s.session(PeerIP, "200")
		r, _ := s.session("127.0.0.1", "201")
		cont := s.stop(w)
		c := s.command("readonly", roReply)
		r.ExpectCmd(203, "MODE STREAM") // it has reported itself by now
		c.waits("with both sessions there")
		r.ExpectCmd(205, "QUIT")
		s.forks(1)
		c.waits("while a session that takes articles still runs")
		cont()
		c.completes("after the last session has ended")
	})

	// Both end in the same pass of the main loop: diablo is stopped meanwhile. Fails before
	// the fix: no session is left, one read-only session is counted, and readonly waits.
	t.Run("ends together with the last writer", func(t *testing.T) {
		s := newROSite(t)
		_, w := s.session(PeerIP, "200")
		r, rpid := s.session("127.0.0.1", "201")
		cont := s.stop(w)
		c := s.command("readonly", roReply)
		r.ExpectCmd(203, "MODE STREAM")
		s.forks(2)
		contMaster := s.stop(s.Proc.Pid())
		cont()
		r.ExpectCmd(205, "QUIT")
		// Off Linux a process that nobody has waited for yet does not count as gone: 2 s
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end) && !(pidGone(w) && pidGone(rpid)); {
			time.Sleep(10 * time.Millisecond)
		}
		contMaster()
		c.completes("after both sessions have ended")
	})

	// A read-only session that begins in read-only mode never took articles and stays. Fails
	// before the fix: it does not report itself, and readonly waits until it ends.
	t.Run("begins in read-only mode", func(t *testing.T) {
		s := newROSite(t)
		_, w := s.session(PeerIP, "200")
		cont := s.stop(w)
		c := s.command("readonly", roReply)
		r, _ := s.session("127.0.0.1", "201")
		s.forks(2)
		c.waits("while a session that takes articles still runs")
		cont()
		c.completes("with only a read-only session left")
		r.ExpectCmd(203, "MODE STREAM")

		// a second one counts the same session anew
		s.command("readonly", roReply).completes("again")
		r.ExpectCmd(205, "QUIT")
		s.forks(0)
		s.command("readonly", roReply).completes("without sessions")
	})

	// A read-only session reports itself late, after a pause, and ends. Fails before the fix:
	// it counts for the session that still runs, and the pause is answered too early.
	t.Run("reports after a pause", func(t *testing.T) {
		s := newROSite(t)
		_, w := s.session(PeerIP, "200")
		_, r := s.session("127.0.0.1", "201")
		contW, contR := s.stop(w), s.stop(r)
		c := s.command("readonly", roReply)
		p := s.command("pause", pauseReply)
		contR()
		s.forks(1)
		p.waits("while a session still runs")
		c.waits("while a session still runs")
		contW()
		p.completes("after the last session has ended")
		c.completes("after the last session has ended")
	})
}

// TestDicmdGoEndsWaitingReadonly: a "dicmd go" without a pause before it ends a "dicmd readonly"
// that still waits for a session, as it ends a waiting pause (TestDicmdGoEndsWaitingPause): a
// 400 line and exit status 1. Fails before the fix: the counter of pauses is 0 already, and the
// readonly waits on.
func TestDicmdGoEndsWaitingReadonly(t *testing.T) {
	s := newROSite(t)
	_, w := s.session(PeerIP, "200")
	cont := s.stop(w)
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := s.TryRun("dicmd", "readonly")
		done <- result{out, err}
	}()
	testkit.WaitFor(t, testkit.Deadline(), "read-only mode", func() bool {
		return strings.Contains(s.Dicmd(t, "info"), "Readonly mode: on")
	})
	select {
	case r := <-done:
		t.Fatalf("readonly returned while a session still runs: %q, %v", r.out, r.err)
	case <-time.After(1500 * time.Millisecond):
	}

	s.Dicmd(t, "go")
	want := roReply + "\n400 Ended by go before it was complete\n"
	select {
	case r := <-done:
		var ee *exec.ExitError
		if r.out != want || !errors.As(r.err, &ee) || ee.ExitCode() != 1 {
			t.Errorf("readonly ended by go: %q, %v, want %q and exit status 1", r.out, r.err, want)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("readonly still waits 5 s after the go that ended it")
	}
	s.session(PeerIP, "200") // it takes articles again

	cont()
	s.forks(1)
	if out := s.Dicmd(t, "readonly"); !strings.Contains(out, "200 Operation Complete") {
		t.Errorf("the next readonly: %q, want it complete", out)
	}
	s.Dicmd(t, "go")
}
