package e2e

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// readCRLFLine reads one reply line, which must arrive complete, ended by CRLF, within d.
// A line cut short by the close, by the time limit or ended by a bare LF is an error.
func readCRLFLine(nc net.Conn, r *bufio.Reader, d time.Duration) (string, error) {
	nc.SetReadDeadline(time.Now().Add(d))
	defer nc.SetReadDeadline(time.Time{})
	line, err := r.ReadString('\n')
	if err != nil {
		return line, fmt.Errorf("no complete line within %v (got %q): %w", d, line, err)
	}
	if !strings.HasSuffix(line, "\r\n") {
		return line, fmt.Errorf("line %q is not ended by CRLF", line)
	}
	return line, nil
}

// expectCloseOnly checks that the server closes the connection within d and sends
// nothing more before it: no further byte, then EOF.
func expectCloseOnly(nc net.Conn, r *bufio.Reader, d time.Duration) error {
	nc.SetReadDeadline(time.Now().Add(d))
	defer nc.SetReadDeadline(time.Time{})
	rest, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("no close within %v (got %q before it): %w", d, rest, err)
	}
	if len(rest) > 0 {
		return fmt.Errorf("%d more bytes before the close: %q", len(rest), rest)
	}
	return nil
}

// peerSessionQuit opens a connection from PeerIP and checks a whole session: a
// CRLF-terminated 200 greeting, a CRLF-terminated 205 to QUIT, then the close.
func peerSessionQuit(t *testing.T, s *Site) error {
	nc, r := dialPeerRaw(t, s)
	defer nc.Close()
	line, err := readCRLFLine(nc, r, 10*time.Second)
	if err != nil {
		return fmt.Errorf("greeting: %w", err)
	}
	if !strings.HasPrefix(line, "200 ") {
		return fmt.Errorf("greeting %q, want 200", line)
	}
	nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := nc.Write([]byte("QUIT\r\n")); err != nil {
		return fmt.Errorf("QUIT: %w", err)
	}
	if line, err = readCRLFLine(nc, r, 10*time.Second); err != nil {
		return fmt.Errorf("reply to QUIT: %w", err)
	}
	if !strings.HasPrefix(line, "205 ") {
		return fmt.Errorf("reply to QUIT %q, want 205", line)
	}
	if err := expectCloseOnly(nc, r, 10*time.Second); err != nil {
		return fmt.Errorf("after 205: %w", err)
	}
	return nil
}

// pipeHighSource moves the read end of the first pipe() made after the file PIPEHIGH_ON
// exists to descriptor PIPEHIGH_AT, and marks it (shim_mark).
const pipeHighSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <unistd.h>
/*MARK*/
int
pipe(int fds[2])
{
    static int (*real)(int *);
    static int done;
    const char *on = getenv("PIPEHIGH_ON");
    const char *at = getenv("PIPEHIGH_AT");
    struct rlimit rl;
    int from, to;

    if (real == NULL)
	real = (int (*)(int *))dlsym(RTLD_NEXT, "pipe");
    if (real(fds) != 0)
	return -1;
    if (done || on == NULL || at == NULL || access(on, F_OK) != 0 || (to = atoi(at)) <= fds[0])
	return 0;
    done = 1;
    from = fds[0];
    if (getrlimit(RLIMIT_NOFILE, &rl) == 0 && rl.rlim_cur <= (rlim_t)to) {
	rl.rlim_cur = to + 1;
	if (rl.rlim_max != RLIM_INFINITY && rl.rlim_max < rl.rlim_cur) {
	    shim_mark("cannot move %d to %d: hard limit %ld", from, to, (long)rl.rlim_max);
	    return 0;
	}
	(void)setrlimit(RLIMIT_NOFILE, &rl);
    }
    if (dup2(from, to) != to) {
	shim_mark("cannot move %d to %d: %s", from, to, strerror(errno));
	return 0;
    }
    close(from);
    fds[0] = to;
    shim_mark("moved %d to %d", from, to);
    return 0;
}
`

// TestFeederPipeAboveMaxFdsLogged (D-399 control): a session pipe whose read end is past
// MAXFDS (at most 3960) is still refused with "Maximum file descriptors exceeded", and
// without "fork failed", now that a failed fork no longer logs that line. A preloaded
// pipe() moves the read end of the first pipe the master makes after a marker file appears
// to descriptor 6000; the next connection gets its session.
func TestFeederPipeAboveMaxFdsLogged(t *testing.T) {
	so := preloadShim(t, "pipehigh", withMark(pipeHighSource))
	dir := t.TempDir()
	on, mark := filepath.Join(dir, "on"), filepath.Join(dir, "mark")
	s := NewSite(t, SiteOptions{Env: []string{lockFaultEnv(so), "SHIM_MARK=" + mark,
		"PIPEHIGH_ON=" + on, "PIPEHIGH_AT=6000"}})
	if err := os.WriteFile(on, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	nc, r := dialPeerRaw(t, s)
	line, err := greetingWithin(nc, r, 10*time.Second)
	nc.Close()
	if m := shimMarked(mark, "cannot move"); len(m) > 0 {
		t.Skipf("the pipe could not be moved to 6000: %s", m[0])
	}
	if len(shimMarked(mark, "to 6000")) == 0 {
		t.Fatalf("the injector did not move a pipe (marks %q); the connection got %q (%v)", shimMarks(mark), strings.TrimSpace(line), err)
	}
	if strings.HasPrefix(line, "200") {
		t.Errorf("a session was started with its pipe at descriptor 6000: %q", strings.TrimSpace(line))
	}
	testkit.WaitFor(t, 10*time.Second, "\"Maximum file descriptors exceeded\" in the log", func() bool {
		return strings.Contains(generalLog(s), "Maximum file descriptors exceeded")
	})
	if strings.Contains(generalLog(s), "fork failed") {
		t.Errorf("\"fork failed\" logged for a pipe past MAXFDS")
	}

	if err := peerSessionQuit(t, s); err != nil {
		t.Errorf("after the refused pipe: %v", err)
	}
}

// TestFeederSessionEndsWithoutMaster (D-709): four peers have a session open when the master
// is killed (SIGKILL), as when it crashed. Nobody writes queue lines then, so no session may
// answer an article with 235: each must end without a reply to the first one it stores, so
// that the peer does not go on sending to it. Four, because each takes a new highest
// descriptor of the master for its pipe, once the gaps below are used up.
func TestFeederSessionEndsWithoutMaster(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	peers := make([]*client.Conn, 4)
	for i := range peers {
		peers[i] = s.Peer(t)
		feedQueueArticle(t, peers[i])
	}
	master := s.Proc.Pid()
	if err := syscall.Kill(master, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, testkit.Deadline(), "the end of the master", func() bool {
		return errors.Is(syscall.Kill(master, 0), syscall.ESRCH)
	})
	for i, p := range peers {
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "no master", "body")))
		if line, err := p.ReadLine(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("session %d, article after the master was killed: %q, %v; want the end of the connection", i+1, line, err)
		}
	}
	if n := strings.Count(s.logOutput(), "lost backchannel to master server"); n != len(peers) {
		t.Errorf("%d of %d sessions logged the lost pipe", n, len(peers))
	}
}
