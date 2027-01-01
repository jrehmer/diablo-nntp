package e2e

import (
	"bufio"
	"compress/flate"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// termArticleSource is an LD_PRELOAD shim. fsync() takes a second: dnewslink calls it when it writes the
// queue file again, between the end of the feed and its QUIT, time for the peer to read on. write() to a
// socket takes 512 octets at most, so that a full socket cuts small articles too, as on a slow network.
const termArticleSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <sys/types.h>
#include <sys/stat.h>
#include <unistd.h>
ssize_t write(int fd, const void *buf, size_t len)
{
	static ssize_t (*real)(int, const void *, size_t);
	struct stat st;
	if (real == NULL)
		real = (ssize_t (*)(int, const void *, size_t))dlsym(RTLD_NEXT, "write");
	if (len > 512 && fstat(fd, &st) == 0 && S_ISSOCK(st.st_mode))
		len = 512;
	return real(fd, buf, len);
}
int fsync(int fd)
{
	int (*real)(int) = (int (*)(int))dlsym(RTLD_NEXT, "fsync");
	sleep(1);
	return real(fd);
}
`

type termArticle struct {
	name  string
	args  string
	lines int  // of 64 octets in every second body; more than 32 KB goes out with writeLarge()
	ihave bool // the peer knows no streaming
}

// TestDnewslinkTermInArticle (D-692): SIGTERM while a peer that does not read has only a part of an
// article. When the peer reads on, nothing may follow that part: before D-692 it could be the rest of
// another article with its final dot, and the peer stored that under the Message-ID of the first one.
// Each article is whole at the peer or in the queue file, and the next run sends the rest.
func TestDnewslinkTermInArticle(t *testing.T) {
	shim := preloadShim(t, "termarticle", termArticleSource)
	for _, tc := range []termArticle{
		{name: "small articles", lines: 430},
		{name: "small articles, takethis only", args: "-I", lines: 430},
		{name: "small articles, compressed", args: "-Z 1", lines: 430},
		{name: "large articles", lines: 8000},
		{name: "large articles, compressed", args: "-Z 1", lines: 8000},
		{name: "large articles, ihave", lines: 8000, ihave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// by chance the socket can be full just between two articles
			for try := 1; !testTermInArticle(t, shim, tc) && !t.Failed(); try++ {
				if try == 3 {
					t.Fatal("the scenario did not develop: no article was cut")
				}
			}
		})
	}
}

// testTermInArticle reports whether an article was cut.
func testTermInArticle(t *testing.T, shim string, tc termArticle) bool {
	const total = 60
	s := NewSite(t, SiteOptions{NoStart: true})
	s.Env = append(s.Env, lockFaultEnv(shim))
	if err := os.WriteFile(filepath.Join(s.Dir, "diablo.config"), []byte("version 2.0\npath_home "+s.Dir+
		"\npath_generallog %s/general.log\nactive off\nwireformat on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Dir, "spool", "news", "D.00000001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{} // as it goes over the line, without the final dot
	var spool, q strings.Builder
	rng := rand.New(rand.NewSource(692))
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("<t%02d@e2e.test>", i)
		var a strings.Builder
		fmt.Fprintf(&a, "Path: e2e.test\r\nMessage-ID: %s\r\nNewsgroups: e2e.test\r\n\r\n", id)
		line := make([]byte, 62)
		lines := tc.lines
		if i%2 == 1 {
			lines = 20 // fits behind a part of the one before
		}
		for l := 0; l < lines; l++ {
			for k := range line {
				line[k] = byte('0' + rng.Intn(75))
			}
			a.Write(line)
			a.WriteString("\r\n")
		}
		want[id] = a.String()
		// a spool entry in wire format: magic, version, header length, type, two flags, sizes
		text := a.String() + ".\r\n"
		le := func(n int) string { return string([]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}) }
		entry := "\xff\x99\x01\x18\x04\x00\x00\x00" + le(strings.Index(text, "\r\n\r\n")+4) + le(len(text)) +
			le(24+len(text)+1) + "\x00\x00\x00\x00" + text
		fmt.Fprintf(&q, "D.00000001/B.0001 %s %d,%d\n", id, spool.Len(), len(entry))
		spool.WriteString(entry + "\x00")
	}
	if err := os.WriteFile(filepath.Join(dir, "B.0001"), []byte(spool.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", "out.S00000"), []byte(q.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var mu sync.Mutex
	stored := map[string]string{}
	halfID, half := "", ""
	var broken error // of the compressed stream; a cut one is allowed
	have := func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		_, ok := stored[id]
		return ok
	}
	full, readOn, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(readOn) })
	// slow: it stops reading once, in the middle of the first articles
	serve := func(c net.Conn, slow bool) {
		defer c.Close()
		_ = c.(*net.TCPConn).SetReadBuffer(65536)
		raw := bufio.NewReaderSize(c, 4096)
		var r = raw
		say := func(l string) { fmt.Fprintf(c, "%s\r\n", l) }
		say("200 peer")
		var checks []string
		stop := !slow // it has stopped reading once
		pause := func() {
			if !stop {
				stop = true
				close(full)
				<-readOn
			}
		}
		read := func() (string, error) {
			l, err := r.ReadString('\n')
			var corrupt flate.CorruptInputError
			if errors.As(err, &corrupt) || errors.Is(err, zlib.ErrChecksum) {
				mu.Lock()
				broken = err
				mu.Unlock()
			}
			return l, err
		}
		for {
			line, err := read()
			f := strings.Fields(line)
			if err != nil || len(f) == 0 {
				return
			}
			switch cmd := strings.ToUpper(f[0]); {
			case cmd == "MODE" && strings.EqualFold(f[1], "compress"):
				say("207 compress")
				z, err := zlib.NewReader(raw)
				if err != nil {
					return
				}
				r = bufio.NewReaderSize(z, 4096)
			case cmd == "MODE" && tc.ihave:
				say("500 no")
			case cmd == "MODE":
				say("203 streaming")
			case cmd == "CHECK":
				if !slow {
					say(map[bool]string{true: "438 ", false: "238 "}[have(f[1])] + f[1])
					continue
				}
				// all 16 at once, so that the answers for the next articles are there
				if checks = append(checks, "238 "+f[1]); len(checks) == 16 {
					say(strings.Join(checks, "\r\n"))
					pause()
				} else if len(checks) > 16 {
					say(checks[len(checks)-1])
				}
			case cmd == "TAKETHIS" || cmd == "IHAVE":
				had := have(f[1])
				if cmd == "IHAVE" {
					if had {
						say("435 " + f[1])
						continue
					}
					say("335 send")
				}
				if len(checks) == 0 {
					pause()
				}
				var b strings.Builder
				for {
					l, err := read()
					if l == ".\r\n" {
						break
					}
					b.WriteString(l)
					if err != nil {
						mu.Lock()
						halfID, half = f[1], b.String()
						mu.Unlock()
						if err != io.EOF && err != io.ErrUnexpectedEOF {
							t.Logf("the peer got: %v", err)
						}
						return
					}
				}
				if had {
					say("439 " + f[1])
					continue
				}
				mu.Lock()
				stored[f[1]] = b.String()
				mu.Unlock()
				say(map[string]string{"TAKETHIS": "239 " + f[1], "IHAVE": "235 " + f[1]}[cmd])
			case cmd == "QUIT":
				say("205 bye")
				return
			}
		}
	}
	accept := func(slow bool) {
		if c, err := ln.Accept(); err == nil {
			serve(c, slow)
		}
	}
	go func() { defer close(ended); accept(true) }()
	t.Cleanup(func() { release(); <-ended }) // after the kill of startDnewslink()
	args := append([]string{"-N", "1", "-S", "0", "-b", "out.S%05d",
		"-h", "127.0.0.1", "-P", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), "-t", "20", "-w", "1", "-T", "8192"},
		strings.Fields(tc.args)...)
	cmd, out, done := startDnewslink(t, s, nil, args...)
	wait := func(c chan struct{}, what string) {
		select {
		case <-c:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: not after 20 s\n%s", what, out.String())
		}
	}
	select {
	case <-done:
		t.Fatalf("dnewslink ended before the signal\n%s", out.String())
	case <-full:
	case <-time.After(20 * time.Second):
		t.Fatalf("the peer did not stop reading in 20 s\n%s", out.String())
	}
	time.Sleep(700 * time.Millisecond) // the buffers fill up, dnewslink waits
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	release()
	wait(done, "the end of dnewslink")
	wait(ended, "the end of the connection")
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("dnewslink ended with exit code %d", code)
	}

	mu.Lock()
	left := map[string]int{}
	for _, l := range strings.Split(dnlQueue(t, s, "out.S00000"), "\n") {
		if f := strings.Fields(l); len(f) > 1 {
			left[f[1]]++
		}
	}
	for id, a := range want {
		if got, ok := stored[id]; ok && got != a {
			k := 0
			for k < len(got) && k < len(a) && got[k] == a[k] {
				k++
			}
			t.Errorf("%s is damaged at the peer: %d octets, %d sent, other text from %d on", id, len(got), len(a), k)
		} else if !ok && left[id] != 1 || left[id] > 1 {
			t.Errorf("%s is %d times in the queue, whole at the peer: %v", id, left[id], ok)
		}
	}
	for id := range stored {
		if want[id] == "" {
			t.Errorf("the peer has an article %q", id)
		}
	}
	if halfID != "" && !strings.HasPrefix(want[halfID]+".\r\n", half) {
		t.Errorf("something follows the first part of %s: %d octets, the last are %q", halfID, len(half), half[max(0, len(half)-60):])
	}
	if broken != nil {
		t.Errorf("the compressed stream is broken: %v", broken)
	}
	t.Logf("%d articles at the peer, %d in the queue, %d octets of %s", len(stored), len(left), len(half), halfID)
	mu.Unlock()
	if halfID == "" || t.Failed() {
		return halfID != ""
	}

	// the next run sends the rest, the cut article too
	next := make(chan struct{})
	go func() { defer close(next); accept(false) }()
	if out, err := s.TryRun("dnewslink", args...); err != nil {
		t.Errorf("the next run: %v\n%s", err, out)
	}
	wait(next, "the end of the connection of the next run")
	mu.Lock()
	defer mu.Unlock()
	if broken != nil {
		t.Errorf("the compressed stream of the next run is broken: %v", broken)
	}
	for id, a := range want {
		if stored[id] != a {
			t.Errorf("after the next run %s is not whole at the peer: %d of %d octets", id, len(stored[id]), len(a))
		}
	}
	if q := dnlQueue(t, s, "out.S00000"); !strings.HasPrefix(q, "<missing") {
		t.Errorf("left in the queue after the next run: %.200q", q)
	}
	return true
}
