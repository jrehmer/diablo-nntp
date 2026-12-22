package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// Hold the third map of the selected index: getFirstArtAge and ResizeGroup
// mapped it already, and expiry is about to map it. On glibc, large-file
// builds can call mmap64 instead of mmap. The marker proves
// the synchronization point was reached; the release file bounds the pause.
const expiryMapPauseSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <fcntl.h>
#include <sys/mman.h>
/*FDPATH*/
static void pause_map(int fd) {
    static int count;
    char path[4096];
    const char *match = getenv("EXPIRY_INDEX");
    const char *ready = getenv("EXPIRY_READY");
    const char *release = getenv("EXPIRY_RELEASE");
    fdpath(fd, path, sizeof(path));
    if (match && ready && release && strcmp(path, match) == 0 && ++count == 3) {
        int f = open(ready, O_WRONLY|O_CREAT|O_EXCL, 0600);
        if (f >= 0) close(f);
        for (int n = 0; n < 3000 && access(release, F_OK) != 0; ++n) usleep(10000);
    }
}
void *mmap(void *a, size_t n, int p, int f, int fd, off_t o) {
    static void *(*real)(void *, size_t, int, int, int, off_t);
    if (!real) real = dlsym(RTLD_NEXT, "mmap");
    pause_map(fd);
    return real(a,n,p,f,fd,o);
}
#ifdef __GLIBC__
void *mmap64(void *a, size_t n, int p, int f, int fd, off64_t o) {
    static void *(*real)(void *, size_t, int, int, int, off64_t);
    if (!real) real = dlsym(RTLD_NEXT, "mmap64");
    pause_map(fd);
    return real(a,n,p,f,fd,o);
}
#endif
`

func expiryPausedRun(t *testing.T, s *Site, index string, args ...string) (release func(), wait func() (string, error)) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("map barrier currently supports Linux")
	}
	so := preloadShim(t, "expiry-map-pause", expiryMapPauseSource)
	dir := t.TempDir()
	ready, proceed := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	cmd := exec.Command(filepath.Join(s.Bin, "dexpireover"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "EXPIRY_INDEX="+index,
		"EXPIRY_READY="+ready, "EXPIRY_RELEASE="+proceed)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	release = func() { touch(t, proceed) }
	var waited sync.Once
	var waitErr error
	stop := func() {
		waited.Do(func() {
			cmd.Process.Kill()
			waitErr = cmd.Wait()
		})
	}
	t.Cleanup(stop)
	if !expiryEventually(15, func() bool { _, err := os.Stat(ready); return err == nil }) {
		stop() // reap before reading the buffer written by exec's output copier
		t.Fatalf("expiry did not reach the map barrier:\n%s", out.String())
	}
	return release, func() (string, error) {
		waited.Do(func() { waitErr = cmd.Wait() })
		return out.String(), waitErr
	}
}

func TestOverviewResizeReleasesExclusiveLock(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a512:i512\n"}})
	expiryFeed(t, s, "e2e.test", 10)
	s.Proc.Stop()
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	index := filepath.Join(home, "e2e", "o.0.e2e.test")
	head, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if len(head) < 16 || binary.NativeEndian.Uint32(head[12:16]) != 512 {
		t.Fatal("setup: initial index does not have 512 slots")
	}
	s.WriteFile(t, "dexpire.ctl", "*:x30:a512:i1000\n")
	restartReader(t, s)
	a, b := s.Reader(t), s.Reader(t)
	defer a.Close()
	defer b.Close()
	release, wait := expiryPausedRun(t, s, index, "-a", "-v")
	head, err = os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if len(head) < 16 || binary.NativeEndian.Uint32(head[12:16]) != 1000 {
		t.Fatal("setup: resized index does not have 1000 slots")
	}
	// This lock check establishes the property while expiry is paused, without
	// a timing assertion based on how quickly a large group is scanned.
	f, err := os.Open(index)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !expiryCanReadLock(f) {
		t.Error("resize retained the exclusive structural lock during expiry")
	}
	release()
	out, err := wait()
	if err != nil {
		t.Fatalf("dexpireover: %v\n%s", err, out)
	}
	if !strings.Contains(out, "resized maxArts from 512 to 1000 grp=e2e.test") {
		t.Fatalf("setup: resize completion marker missing:\n%s", out)
	}
	a.ExpectCmd(211, "GROUP e2e.test")
	b.ExpectCmd(111, "DATE")
}

func TestOverviewRewriteContinuesAfterNumberAssigned(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a400:i400:j400\n"}})
	expiryFeed(t, s, "e2e.test", 400)
	s.Proc.Stop()
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	index := filepath.Join(home, "e2e", "o.0.e2e.test")
	restartReader(t, s)
	release, wait := expiryPausedRun(t, s, index, "-a", "-R", "-v")
	p := s.dialFrom(t, PeerIP)
	id := msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "one more", "body")))
	if !expiryEventually(10, func() bool { return strings.Contains(expiryRecord(t, s, "e2e.test"), "NE=0000000401") }) {
		t.Fatal("writer did not assign article 401")
	}
	release()
	out, err := wait()
	p.ExpectStatus(235, "IHAVE "+id)
	if err != nil {
		t.Fatalf("rewrite stopped after concurrent numbering: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Rebuilt ") || !strings.Contains(out, "data file(s) for e2e.test") {
		t.Errorf("requested rewrite did not complete:\n%s", out)
	}
	if strings.Contains(out, "panic") {
		t.Errorf("rewrite panicked:\n%s", out)
	}
	_, over := expiryOver(t, s, "e2e.test", 401, 401)
	if over[401] != id {
		t.Error("accepted article 401 missing from OVER")
	}
	for _, name := range filesBelow(t, home) {
		if strings.HasPrefix(filepath.Base(name), ".") {
			t.Errorf("temporary file left: %s", name)
		}
	}
	t.Logf("rewrite completed: %s", fmt.Sprint(out))
}
