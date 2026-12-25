package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// endedHoldSource is preloaded into diablo: a session process that ends while the file named
// by SHIM_HOLD exists closes its descriptors, the pipe to the master among them, writes the
// mark "HELD", and is gone only when that file is (or after 60 s). The master itself and the
// programs it starts end as usual.
const endedHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/types.h>
/*MARK*/
static pid_t started;

__attribute__((constructor)) static void
hold_start(void)
{
    started = getpid();
}

__attribute__((destructor)) static void
hold_end(void)
{
    const char *hold = getenv("SHIM_HOLD");
    int i;

    if (hold == NULL || getpid() == started || access(hold, F_OK) != 0)
	return;
    fflush(NULL);
    for (i = 255; i > 2; --i)
	close(i);
    shim_mark("HELD %d", (int)getpid());
    for (i = 0; i < 1200 && access(hold, F_OK) == 0; ++i)
	usleep(50000);
}
`

// TestFeederMaxconnectEndedSession (D-623): one connection for each address is allowed, by
// maxconnect in diablo.config or by maxconnect of the label in dnewsfeeds. A peer has a session
// open, and a second connection from its address gets the 502. It ends the session with QUIT;
// a preloaded library keeps the process, which has closed its pipe to the master, from being
// gone (on a real host that is a moment). When dicmd status says Forks=0, the master has seen
// the end of the session. The next connection must get 200, and one beside it the 502 again.
//
// Fails on 9ba175c8 in both cases: the ended session is counted until its process has been
// waited for, and the connection after it gets the 502.
func TestFeederMaxconnectEndedSession(t *testing.T) {
	for _, c := range []struct{ name, global, label, refusal string }{
		{"diablo.config", "1", "", "502 " + PathHost + ": parallel connection limit is 1"},
		{"dnewsfeeds", "0", "    maxconnect 1\n", "502 " + PathHost + " DIABLO parallel connection limit is 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			so := preloadShim(t, "endedhold", withMark(endedHoldSource))
			dir := t.TempDir()
			mark, hold := filepath.Join(dir, "mark"), filepath.Join(dir, "hold")
			s := NewSite(t, SiteOptions{
				Config:    map[string]string{"maxconnect": c.global},
				Newsfeeds: GlobalLabel + "label peer\n    inhost " + PeerIP + "\n    addgroup *\n" + c.label + "end\n",
				Env:       []string{lockFaultEnv(so), "SHIM_MARK=" + mark, "SHIM_HOLD=" + hold},
			})
			t.Cleanup(func() { os.Remove(hold) }) // before diablo is stopped

			refused := func(when string) {
				t.Helper()
				p := s.Peer(t)
				defer p.Close()
				if strings.TrimRight(p.Greeting, "\r\n") != c.refusal {
					t.Fatalf("a second connection %s: %q, want %q", when, p.Greeting, c.refusal)
				}
			}

			first := s.Peer(t)
			defer first.Close()
			if !strings.HasPrefix(first.Greeting, "200 ") {
				t.Fatalf("the first connection: %q, want 200", first.Greeting)
			}
			refused("while the first is open")

			if err := os.WriteFile(hold, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			first.ExpectCmd(205, "QUIT")
			testkit.WaitFor(t, testkit.Deadline(), "the master has seen the end of the session", func() bool {
				return len(shimMarked(mark, "HELD ")) > 0 && strings.Contains(s.Dicmd(t, "status"), " Forks=0 ")
			})

			next := s.Peer(t)
			defer next.Close()
			if !strings.HasPrefix(next.Greeting, "200 ") {
				t.Fatalf("a connection after the session has ended: %q, want 200", next.Greeting)
			}
			refused("while the next is open")
		})
	}
}
