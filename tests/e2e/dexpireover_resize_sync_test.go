package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// Hold map number EXPIRY_MAP of the selected index. With -a it is the third:
// getFirstArtAge and ResizeGroup mapped it already, and expiry is about to map
// it. With -a -R the expiry comes before ResizeGroup, and the fourth is the
// rewrite of the data files. On glibc, large-file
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
    const char *nth = getenv("EXPIRY_MAP");
    fdpath(fd, path, sizeof(path));
    if (match && ready && release && nth && strcmp(path, match) == 0 && ++count == atoi(nth)) {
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

// Hold the first exclusive slot lock (offset 0) of the selected index: the expiry has found an
// article to expire. The lock is not taken yet.
const expirySlotPauseSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <fcntl.h>
/*FDPATH*/
static int call(const char *name, int fd, int cmd, void *arg) {
    static int held;
    int (*real)(int, int, ...) = (int (*)(int, int, ...))dlsym(RTLD_NEXT, name);
    const struct flock *fl = arg;
    const char *match = getenv("EXPIRY_INDEX");
    const char *ready = getenv("EXPIRY_READY");
    const char *release = getenv("EXPIRY_RELEASE");
    char path[4096];
    if (!held && match && ready && release && cmd == F_SETLKW && fl->l_type == F_WRLCK && fl->l_start == 0) {
        fdpath(fd, path, sizeof(path));
        if (strcmp(path, match) == 0) {
            int f = open(ready, O_WRONLY|O_CREAT|O_EXCL, 0600);
            if (f >= 0) close(f);
            held = 1;
            for (int n = 0; n < 3000 && access(release, F_OK) != 0; ++n) usleep(10000);
        }
    }
    return real(fd, cmd, arg);
}
#define WRAP(f) int f(int fd, int cmd, ...) { \
    va_list va; void *arg; \
    va_start(va, cmd); arg = va_arg(va, void *); va_end(va); \
    return call(#f, fd, cmd, arg); \
}
WRAP(fcntl)
#ifdef __GLIBC__
WRAP(fcntl64)
#endif
`

func expiryPausedRun(t *testing.T, s *Site, index string, nth int, args ...string) (release func(), wait func() (string, error)) {
	t.Helper()
	t.Setenv("EXPIRY_MAP", strconv.Itoa(nth))
	return expiryPausedAt(t, s, expiryMapPauseSource, index, args...)
}

func expiryPausedAt(t *testing.T, s *Site, source, index string, args ...string) (release func(), wait func() (string, error)) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("map barrier currently supports Linux")
	}
	so := preloadShim(t, "expiry-pause", source)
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
		t.Fatalf("expiry did not reach the barrier:\n%s", out.String())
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
	release, wait := expiryPausedRun(t, s, index, 3, "-a", "-v")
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
	release, wait := expiryPausedRun(t, s, index, 4, "-a", "-R", "-v")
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

// TestOverviewRewriteExpiresBeforeLock (D-744): "dexpireover -a -R" is held in the expiry of a group.
// The index must not be locked exclusive then: dreaderd, whose process waits for that lock with all
// its connections, takes an article for the group and gives OVER. After the run the ten old articles
// are gone, the others and the new one are there. **Fails** on main: the lock is exclusive.
func TestOverviewRewriteExpiresBeforeLock(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a512:i512:j512\n"}})
	ids := expiryFeed(t, s, "e2e.test", 20)
	s.Proc.Stop()
	index := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "o.0.e2e.test")
	hfxAge(t, index, expiryRange(1, 10), time.Now().Add(-40*24*time.Hour))
	restartReader(t, s)

	release, wait := expiryPausedAt(t, s, expirySlotPauseSource, index, "-a", "-R", "-v", "-l60")
	f, err := os.Open(index)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !expiryCanReadLock(f) {
		t.Fatal("dexpireover -R holds the exclusive lock of the index during the expiry")
	}
	ids = append(ids, expiryFeed(t, s, "e2e.test", 1)...)
	if line, over := expiryOver(t, s, "e2e.test", 21, 21); over[21] != ids[20] {
		t.Errorf("the new article is not in OVER during the expiry: %s", line)
	}
	s.Proc.Stop() // it has the group open, and the rewrite waits for that
	release()
	out, err := wait()
	if err != nil || !strings.Contains(out, "Rebuilt 1 data file(s) for e2e.test") {
		t.Fatalf("dexpireover -a -R: %v\n%s", err, out)
	}
	restartReader(t, s)
	checkOverviewGapRange(t, s, 11, 21, out)
	line, over := expiryOver(t, s, "e2e.test", 1, 100)
	if missing, n := expiryMissing(over, 11, ids[10:]); n != 0 || len(over) != 11 {
		t.Errorf("%s, %d rows in OVER, want 11 to 21, missing: %s\n%s", line, len(over), missing, out)
	}
}

// TestOverviewRewriteShrinksPastLive (D-744): 1 and 64 are fresh, 2 to 63 are older than x30, and
// dexpire.ctl now allows 32 places. The expiry of "dexpireover -a -R" stops at 1, and the resize
// leaves 1 out: the group then begins at 64, not at 33, where nothing is left.
func TestOverviewRewriteShrinksPastLive(t *testing.T) {
	s, index := overviewGapSite(t, "*:x30:a64:i64:j64")
	feedOverviewGap(t, s, expiryRange(1, 63)...)
	id := feedOverviewGap(t, s, 64)
	s.Proc.Stop()
	hfxAge(t, index, expiryRange(2, 63), time.Now().Add(-40*24*time.Hour))
	s.WriteFile(t, "dexpire.ctl", "*:x30:a32:i32:j32\n")
	out := s.Run(t, "dexpireover", "-a", "-R", "-v")
	restartReader(t, s)
	checkOverviewGapRange(t, s, 64, 64, out)
	if line, over := expiryOver(t, s, "e2e.test", 1, 100); over[64] != id || len(over) != 1 {
		t.Errorf("%s; OVER has %v, want 64 %s\n%s", line, over, id, out)
	}
}

// TestOverviewRewriteGrowsFirst (D-744): of 64 places 1 to 63 are taken, 2 and 3 are old, and
// "dexpireover -a -R" makes the index larger. Article 65 comes during the expiry, without a 64. It
// must not take the place of 1, as it does in the old size: both are there after the run.
func TestOverviewRewriteGrowsFirst(t *testing.T) {
	s, index := overviewGapSite(t, "*:x30:a64:i64:j512")
	id1 := feedOverviewGap(t, s, 1)
	feedOverviewGap(t, s, expiryRange(2, 63)...)
	s.Proc.Stop()
	hfxAge(t, index, []int{2, 3}, time.Now().Add(-40*24*time.Hour))
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	restartReader(t, s)

	release, wait := expiryPausedAt(t, s, expirySlotPauseSource, index, "-a", "-R", "-v", "-l60")
	during, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	p, id65 := s.dialFrom(t, PeerIP), msgID(t)
	p.ExpectCmd(335, "IHAVE %s", id65)
	p.MustSend(client.Stuff(expiryXref(id65, "e2e.test", 65)))
	if during.Size() <= before.Size() { // the index is not locked: 65 is written before the resize
		p.ExpectStatus(235, "IHAVE "+id65)
		s.Proc.Stop()
		release()
	} else {
		release()
		p.ExpectStatus(235, "IHAVE "+id65)
	}
	out, err := wait()
	if err != nil || !strings.Contains(out, "resized maxArts from 64 to ") {
		t.Fatalf("dexpireover -a -R: %v\n%s", err, out)
	}
	restartReader(t, s)
	checkOverviewGapRange(t, s, 1, 65, out)
	if line, over := expiryOver(t, s, "e2e.test", 1, 100); over[1] != id1 || over[65] != id65 || len(over) != 62 {
		t.Errorf("%s; OVER has %d articles, 1 is %q and 65 is %q, want 62, %s and %s\n%s",
			line, len(over), over[1], over[65], id1, id65, out)
	}
}

// TestOverviewRewriteKeepsLateArticle (D-744): of a group on an Xref slave 1-20 are 40 days old
// (x30), 22 is two days old and 21 has not arrived. The expiry of "dexpireover -a -R" passes 21, and
// the rewrite waits for dreaderd, which has the group open. Then 21 arrives. It must be in OVER
// after the run. On main the wait comes before the expiry: the test stops at its setup check there.
func TestOverviewRewriteKeepsLateArticle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("synchronization requires Linux /proc/locks")
	}
	s, index := overviewGapSite(t, "*:x30:a512:i512:j512")
	feedOverviewGap(t, s, expiryRange(1, 20)...)
	id22 := feedOverviewGap(t, s, 22)
	s.Proc.Stop()
	hfxAge(t, index, expiryRange(1, 20), time.Now().Add(-40*24*time.Hour))
	hfxAge(t, index, []int{22}, time.Now().Add(-48*time.Hour))
	restartReader(t, s)
	expiryOver(t, s, "e2e.test", 1, 22)

	wait := expiryStart(t, s, "dexpireover", "-a", "-R", "-v", "-l60")
	if !expiryEventually(20, func() bool { return expiryWaits(t, index) }) {
		t.Fatal("dexpireover -R does not wait for the index")
	}
	id21 := feedOverviewGap(t, s, 21)
	s.Proc.Stop()
	out, err := wait()
	if err != nil || !strings.Contains(out, "Rebuilt 1 data file(s) for e2e.test") {
		t.Fatalf("dexpireover -a -R: %v\n%s", err, out)
	}
	if !strings.Contains(out, "NB += 21 ") {
		t.Fatalf("setup: the expiry has not passed article 21 before it arrived\n%s", out)
	}
	restartReader(t, s)
	checkOverviewGapRange(t, s, 21, 22, out)
	if line, over := expiryOver(t, s, "e2e.test", 1, 100); over[21] != id21 || over[22] != id22 || len(over) != 2 {
		t.Errorf("%s; OVER has %v, want 21 %s and 22 %s\n%s", line, over, id21, id22, out)
	}
}
