package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// replySignalSource is an LD_PRELOAD shim: a read() that gets the reply 435 raises SIGTERM
// before it returns, so the signal comes while dnewslink works and not while it waits.
const replySignalSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <signal.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

ssize_t
read(int fd, void *buf, size_t len)
{
    static ssize_t (*real)(int, void *, size_t);
    ssize_t n;

    if (real == NULL)
	real = (ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read");
    n = real(fd, buf, len);
    if (n > 4 && memcmp(buf, "435 ", 4) == 0)
	raise(SIGTERM);
    return n;
}

#ifdef __GLIBC__
ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}
#endif
`

// TestDnewslinkStopKeepsRetries (D-674): a batch dnewslink writes the entries that wait for
// another try back into the queue file when it ends between two of them.
//
// Input: a queue file with six or eight articles and a window of six (-M 6). The peer refuses
// the first article (438), gives no answer to the next four CHECKs and closes the connection
// at the sixth. On the new connection it answers MODE STREAM with 500, so dnewslink offers the
// five again with IHAVE, one after the other, and the peer refuses what it is offered (435).
//   - "stopped": dnewslink gets SIGTERM at the first 435;
//   - "stopped, all lines read": the same without lines behind the window;
//   - "stopped, -p": the same with the lines on standard input;
//   - "no new connection": after two offers (-c 2) dnewslink closes the connection and opens a
//     new one, which the peer refuses (400).
//
// Expected: the queue file has each article that the peer has not refused, once, with its
// place and its L field.
// Fails on main 2d462d72: the entries that wait for another try are gone, and in "all lines
// read" and "-p" there is no queue file.
func TestDnewslinkStopKeepsRetries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total int
		pipe  bool
		stop  bool // SIGTERM at the first 435, otherwise -c 2
		again int  // articles offered again before the end
	}{
		{"stopped", 8, false, true, 1},
		{"stopped, all lines read", 6, false, true, 1},
		{"stopped, -p", 6, true, true, 1},
		{"no new connection", 8, false, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := os.Environ()
			if tc.stop {
				env = append(env, lockFaultEnv(preloadShim(t, "replysignal", replySignalSource)))
			}
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)

			var mu sync.Mutex
			checks := 0
			refused := map[string]bool{}
			lines := fakeserver.LineHandler(func(c *fakeserver.Conn, line string) ([]string, bool) {
				f := strings.Fields(strings.ToLower(line))
				mu.Lock()
				defer mu.Unlock()
				switch {
				case len(f) == 1 && f[0] == "quit":
					return []string{"205 bye"}, true
				case len(f) < 2:
				case f[0] == "mode" && c.ID() == 1:
					return []string{"203 stream ok"}, false
				case f[0] == "mode":
					return []string{"500 no streaming here"}, false
				case f[0] == "check":
					checks++
					if checks == 1 {
						refused[f[1]] = true
						return []string{"438 " + f[1]}, false
					}
					return nil, checks == 6
				case f[0] == "ihave":
					refused[f[1]] = true
					return []string{"435 not wanted"}, false
				}
				return nil, false
			})
			srv := fakeserver.New(t, fakeserver.Options{NoGreeting: true, Handler: func(c *fakeserver.Conn) {
				if c.ID() > 2 {
					_ = c.WriteLines("400 not now")
				} else if c.WriteLines("200 fake") == nil {
					lines(c)
				}
			}})

			var entries []string
			for i := 1; i <= tc.total; i++ {
				entries = append(entries, fmt.Sprintf("D.00000001/B.0001 <d674-%d@e2e.test> %d,99 L%d", i, i*100, i))
			}
			queue := strings.Join(entries, "\n") + "\n"
			args := []string{"-d", "-N", "1", "-S", "0", "-b", "out.S%05d", "-h", "127.0.0.1",
				"-P", strconv.Itoa(srv.Port()), "-t", "10", "-M", "6"}
			if !tc.stop {
				args = append(args, "-c", "2")
			}
			out := &outBuffer{}
			cmd := exec.Command(filepath.Join(s.Bin, "dnewslink"), args...)
			if tc.pipe {
				cmd.Args = append(cmd.Args, "-p")
				cmd.Stdin = strings.NewReader(queue)
			} else if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", "out.S00000"), []byte(queue), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd.Dir, cmd.Env = s.Dir, append(env, s.Env...)
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Fatalf("dnewslink has not ended\n%s", out.String())
			}
			if n := srv.Count("IHAVE"); n != tc.again {
				t.Fatalf("the scenario did not develop: %d IHAVE, want %d\n%s", n, tc.again, out.String())
			}

			mu.Lock()
			defer mu.Unlock()
			var got, want []string
			for _, l := range entries {
				if !refused[strings.Fields(l)[1]] {
					want = append(want, l)
				}
			}
			for _, l := range strings.Split(strings.TrimSpace(dnlQueue(t, s, "out.S00000")), "\n") {
				got = append(got, strings.Join(strings.Fields(l), " "))
			}
			sort.Strings(got) // the order may change
			if !reflect.DeepEqual(got, want) {
				t.Errorf("queue file after the end of dnewslink:\n%s\nwant:\n%s\ndnewslink:\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"), out.String())
			}
		})
	}
}
