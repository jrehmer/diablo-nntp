package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDcancelReaderNumber (D-345, the part of dcancel -r): the index of e2e.test holds article 1.
// Each refused line names another number, or none, and must cancel nothing: the over.* file stays
// byte for byte the same and dcancel says why. 2147483649 is 1 + 2^31, which the index cannot tell
// from 1; later that number has the record of article 1. Its own number cancels it.
// Fails before the fix: "1x", "2147483649" and both times 1 cancel the article, and "abc" and an
// empty number are taken for 0.
func TestDcancelReaderNumber(t *testing.T) {
	s, _, over := overReaderSite(t)
	before := mustRead(t, over)
	refused := func(line, want string) {
		t.Helper()
		out, code := dcancelStatus(t, s, line+"\n", "-r")
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("dcancel -r %q: exit %d, want 0 and %q:\n%s", line, code, want, out)
		}
		if mustRead(t, over) != before {
			t.Errorf("dcancel -r %q changed the index:\n%s", line, out)
			// for the next line; not truncated, dreaderd has the file mapped
			f, err := os.OpenFile(over, os.O_WRONLY, 0)
			if err == nil {
				_, err = f.WriteAt([]byte(before), 0)
				err = errors.Join(err, f.Close())
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, n := range []string{"1x", "abc", "", "-1", "0x1", "1\rjunk", "18446744073709551617"} {
		refused("e2e.test:"+n, "Invalid article number in e2e.test:"+n+"\n")
	}
	long := strings.Repeat(" ", 32767-len("e2e.test:1")) + "e2e.test:1x"
	refused(long, "Invalid article number in e2e.test:1x\n")
	refused("e2e.test:1\x00x", "Invalid line, a NUL byte follows e2e.test:1\n")
	refused("e2e.test:0", "Unable to cancel 0 in e2e.test: not in the group's range 1-1\n")
	refused("e2e.test:2147483649", "Unable to cancel 2147483649 in e2e.test: not in the group's range 1-1\n")

	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=-9223372036854775808")
	refused("e2e.test:1", "Unable to cancel 1 in e2e.test: not in the group's range 1--9223372036854775808\n")

	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=2147483649")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=2147483649")
	refused("e2e.test:1", "Unable to cancel 1 in e2e.test: not in the group's range 2147483649-2147483649\n")

	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=1")
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=2147483648")
	id := msgID(t)
	feedRaw(t, s, []string{id}, [][]string{newArticle(id, "e2e.test", "high number", "body")}, false)
	largeGroupHigh(t, s, 2147483649)
	old := before
	if before = mustRead(t, over); before == old {
		t.Fatal("setup: the index has no new record")
	}
	refused("e2e.test:1", "Unable to cancel 1 in e2e.test: not in the group's range 2-2147483649\n")
	refused("e2e.test:2147483648", "Unable to cancel 2147483648 in e2e.test\n")

	out, code := dcancelStatus(t, s, long+"\ne2e.test:0002147483649\r\n", "-r")
	if code != 0 || !strings.Contains(out, "Invalid article number in e2e.test:1x\n") ||
		!strings.Contains(out, "2147483649 in e2e.test cancelled") {
		t.Errorf("dcancel -r of the article's own number: exit %d:\n%s", code, out)
	}
	if mustRead(t, over) == before {
		t.Error("the article is still in the index")
	}
}

// TestDcancelReaderNewArticle (D-345): e2e.test holds article 1, and NE is 2147483648. dcancel -r 1
// has opened the group (the shim holds it at its first lock on the over.* file) when the article
// 2147483649 comes and takes the record of article 1. Expected: dcancel refuses 1, which is below the
// range now. Fails when dcancel goes by the range of its first look: it cancels the new article.
func TestDcancelReaderNewArticle(t *testing.T) {
	s, _, over := overReaderSite(t)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=2147483648")
	dir := t.TempDir()
	hold, log := filepath.Join(dir, "hold"), filepath.Join(dir, "log")
	touch(t, hold)
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(lockFaultShim(t)), "LOCKFAULT=hold",
		"LOCKFAULT_FILE=" + filepath.Base(over), "LOCKFAULT_ON=" + hold, "LOCKFAULT_LOG=" + log}, "dcancel", "-r")
	if _, err := in.Write([]byte("e2e.test:1\n")); err != nil {
		t.Fatal(err)
	}
	in.Close()
	testkit.WaitFor(t, 30*time.Second, "dcancel at its first lock on the index", func() bool { return fileExists(log) })
	id := msgID(t)
	feedRaw(t, s, []string{id}, [][]string{newArticle(id, "e2e.test", "new", "body")}, false)
	largeGroupHigh(t, s, 2147483649)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !strings.Contains(out.String(), "Unable to cancel 1 in e2e.test: not in the group's range 2-2147483649\n") {
		t.Errorf("dcancel -r 1: %v:\n%s", err, out)
	}
	r := s.Reader(t)
	r.ExpectCmd(211, "GROUP e2e.test")
	r.ExpectCmd(223, "STAT 2147483649")
}

// TestDcancelReaderStaleRecord (D-345): in the group of newStaleSite the number S was never given, but
// the record of article 1, 2^31 below, is still on its place in the index. dreaderd answers 423 for S.
// Expected: dcancel -r S cancels nothing and changes no file, also when the overview data is
// compressed; the article N, whose data file is the same, is cancelled then. Fails when the
// 31 bits of the number alone decide.
func TestDcancelReaderStaleRecord(t *testing.T) {
	s, g, _, idN := newStaleSite(t, staleOpts{})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	cancel := func(n int64, want string, change bool) {
		t.Helper()
		before := treeSnapshot(t, home)
		out, code := dcancelStatus(t, s, fmt.Sprintf("%s:%d\n", g, n), "-r")
		if code != 0 || !strings.Contains(out, fmt.Sprintf(want, n, g)) {
			t.Errorf("dcancel -r %d: exit %d, want 0 and %q:\n%s", n, code, want, out)
		}
		if maps.Equal(before, treeSnapshot(t, home)) == change {
			t.Errorf("dcancel -r %d: overview files changed: %v, want %v", n, !change, change)
		}
	}
	cancel(staleS, "Unable to cancel %d in %s\n", false)
	gz := 0
	for p, data := range treeSnapshot(t, home) {
		if strings.Contains(data, idN) {
			gz += gzipOverviewFixture(t, home+p)
		}
	}
	if gz == 0 {
		t.Fatal("setup: no data file holds the new article")
	}
	cancel(staleS, "Unable to cancel %d in %s\n", false)
	cancel(staleN, "%d in %s cancelled\n", true)
}

// TestDcancelInputReadError (D-345): the input is a connection that is reset after one whole line and
// a part, "e2e.test:1". Expected: only the whole line is done, dcancel says why and exits 1.
func TestDcancelInputReadError(t *testing.T) {
	s, _, over := overReaderSite(t)
	other := filepath.Join(filepath.Dir(over), "o.0.e2e.other")
	before, beforeOther := mustRead(t, over), mustRead(t, other)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer ln.Close()
	peer, err := net.Dial("tcp", ln.Addr().String())
	must(err)
	defer peer.Close()
	c, err := ln.Accept()
	must(err)
	defer c.Close()
	in, err := c.(*net.TCPConn).File()
	must(err)
	defer in.Close()
	// All is there before dcancel starts, so its first read gets the whole line and the part.
	const text = "e2e.other:1\ne2e.test:1"
	_, err = peer.Write([]byte(text))
	must(err)
	for n := 0; n < len(text); must(err) {
		n, _, err = syscall.Recvfrom(int(in.Fd()), make([]byte, 64), syscall.MSG_PEEK)
	}
	var out bytes.Buffer
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dcancel"), "-r")
	cmd.Dir, cmd.Env = s.Dir, append(os.Environ(), s.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &out, &out
	must(cmd.Start())
	defer func() { stop(); _ = cmd.Wait() }() // also when the test ends early
	testkit.WaitFor(t, 30*time.Second, "the first line to be done", func() bool { return mustRead(t, other) != beforeOther })
	must(errors.Join(peer.(*net.TCPConn).SetLinger(0), peer.Close()))
	var ee *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(out.String(), "Cannot read the input: ") {
		t.Errorf("dcancel -r: %v, want exit status 1 and \"Cannot read the input\":\n%s", err, &out)
	}
	if mustRead(t, over) != before {
		t.Errorf("the part of a line changed the index:\n%s", &out)
	}
}
