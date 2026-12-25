package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// restoreHoldSource holds dreaderd while it unpacks a compressed overview data file: once in
// all processes, right after the mkstemp() of the .over-restore file, before its fsync() or
// before its link() (RESTORE_AT). It makes the file RESTORE_HELD and waits (at most 60 s) until
// RESTORE_GO exists.
const restoreHoldSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int restore_fd = -1;

static void
hold(const char *at)
{
    const char *want = getenv("RESTORE_AT");
    const char *held = getenv("RESTORE_HELD");
    const char *go = getenv("RESTORE_GO");
    int fd, i;

    if (want == NULL || held == NULL || go == NULL || strcmp(at, want) != 0 ||
	(fd = open(held, O_WRONLY | O_CREAT | O_EXCL, 0600)) < 0)
	return;
    close(fd);
    for (i = 0; i < 12000 && access(go, F_OK) != 0; ++i)
	usleep(5000);
}

static int
made(const char *name, char *path)
{
    int (*real)(char *) = (int (*)(char *))dlsym(RTLD_NEXT, name);
    int fd = real(path);

    if (fd >= 0 && strstr(path, "/.over-restore.") != NULL) {
	restore_fd = fd;
	hold("mkstemp");
    }
    return fd;
}

int
mkstemp(char *path)
{
    return made("mkstemp", path);
}

#if defined(__GLIBC__)
int
mkstemp64(char *path)
{
    return made("mkstemp64", path);
}
#endif

int
fsync(int fd)
{
    int (*real)(int) = (int (*)(int))dlsym(RTLD_NEXT, "fsync");

    if (fd >= 0 && fd == restore_fd)
	hold("fsync");
    return real(fd);
}

int
link(const char *from, const char *to)
{
    int (*real)(const char *, const char *) =
	(int (*)(const char *, const char *))dlsym(RTLD_NEXT, "link");

    if (strstr(from, "/.over-restore.") != NULL)
	hold("link");
    return real(from, to);
}
`

// TestDoverctlCleanKeepsRestoreFile (D-592): e2e.test holds the articles 100 to 111 without 102,
// four per data file, and dexpireover -z has compressed d.100. The late article 102 makes
// dreaderd unpack that file into .over-restore.XXXXXX. A preloaded library holds it there while
// doverctl clean runs: before the new file is synced, before it gets its plain name, and right
// after it was made, when it is not locked yet. An abandoned .over-restore file is beside it.
// Expected: clean exits 0, removes the abandoned file and leaves the locked one alone. One that
// is not locked yet goes too, and dreaderd makes a new one. The feed gets 235, OVER lists all
// twelve articles, and no .over-restore file and no .gz file is left.
func TestDoverctlCleanKeepsRestoreFile(t *testing.T) {
	so := preloadShim(t, "restorehold", restoreHoldSource)
	for _, at := range []string{"fsync", "link", "mkstemp"} {
		t.Run(at, func(t *testing.T) {
			s, dir, ids := cleanLateSite(t, "*:x30:e4:F1:Z1\n", 100, 101, 103, 104, 105, 106, 107, 108, 109, 110, 111)
			s.Proc.Stop()
			data := filepath.Join(dir, "d.100.e2e.test")
			old := time.Now().Add(-24 * time.Hour)
			if err := os.Chtimes(data, old, old); err != nil {
				t.Fatal(err)
			}
			if out := s.Run(t, "dexpireover", "-y", "-z", "-v"); !hfxExists(data+".gz") || hfxExists(data) {
				t.Fatalf("setup: %s was not compressed:\n%s", data, out)
			}
			abandoned := filepath.Join(dir, ".over-restore.abcdef")
			writeOver(t, abandoned, []byte("abandoned"))

			gates := t.TempDir()
			held, resume := filepath.Join(gates, "held"), filepath.Join(gates, "go")
			defer os.WriteFile(resume, nil, 0o600)
			env := s.Env
			s.Env = append(slices.Clone(env), lockFaultEnv(so),
				"RESTORE_AT="+at, "RESTORE_HELD="+held, "RESTORE_GO="+resume)
			restartReader(t, s)
			s.Env = env

			ids[102] = msgID(t)
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", ids[102])
			p.MustSend(client.Stuff(overviewLateXref(ids[102], "e2e.test", 102)))
			if !waitMarker(held, testkit.Deadline()) {
				t.Fatal("dreaderd was not held while it unpacked the data file")
			}
			var live string
			for _, f := range filesBelow(t, dir) {
				if strings.HasPrefix(f, ".over-restore.") && f != filepath.Base(abandoned) {
					live = filepath.Join(dir, f)
				}
			}
			if live == "" {
				t.Fatal("setup: no .over-restore file of dreaderd")
			}
			out, err := s.TryRun("doverctl", "-v", "clean")
			if err != nil {
				t.Errorf("doverctl clean: %v\n%s", err, out)
			}
			if at != "mkstemp" && !hfxExists(live) {
				t.Errorf("clean removed the file dreaderd is unpacking into:\n%s", out)
			}
			if at == "mkstemp" && hfxExists(live) {
				t.Errorf("setup: clean kept the file that is not locked yet:\n%s", out)
			}
			if hfxExists(abandoned) {
				t.Errorf("clean kept the abandoned file:\n%s", out)
			}
			if err := os.WriteFile(resume, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			p.ExpectStatus(235, "IHAVE "+ids[102])

			line, over := overviewLateOver(t, s, "e2e.test", 100, 111)
			for n, id := range ids {
				if over[n] != id {
					t.Errorf("OVER does not list article %d: %q %v", n, line, over)
				}
			}
			for _, f := range filesBelow(t, dir) {
				if strings.HasPrefix(f, ".over-restore.") || strings.HasSuffix(f, ".gz") {
					t.Errorf("%s is left after the article was taken", f)
				}
			}
		})
	}
}
