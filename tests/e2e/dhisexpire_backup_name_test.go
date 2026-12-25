package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// backupTmpSource is an LD_PRELOAD shim for dhisexpire and the unfinished backup $BAKTMP.
//
//	BAKTMP_HOLD=dir    the step BAKTMP_AT makes dir/reached and waits for dir/go (at most 60 s)
//	BAKTMP_AT=step     link: after the first link() to $BAKTMP; rename: after the rename() from it
const backupTmpSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int
istmp(const char *path)
{
    const char *tmp = getenv("BAKTMP");

    return tmp != NULL && strcmp(path, tmp) == 0;
}

static void
hold(const char *step)
{
    static int held;
    const char *dir = getenv("BAKTMP_HOLD");
    const char *at = getenv("BAKTMP_AT");
    char p[4096];
    int i, f;

    if (dir == NULL || at == NULL || strcmp(step, at) != 0 || held++)
	return;
    snprintf(p, sizeof(p), "%s/reached", dir);
    if ((f = open(p, O_WRONLY|O_CREAT, 0644)) >= 0)
	close(f);
    snprintf(p, sizeof(p), "%s/go", dir);
    for (i = 0; i < 6000 && access(p, F_OK) != 0; i++)
	usleep(10000);
}

int
link(const char *from, const char *to)
{
    int r = ((int (*)(const char *, const char *))dlsym(RTLD_NEXT, "link"))(from, to);

    if (r == 0 && istmp(to))
	hold("link");
    return r;
}

int
rename(const char *from, const char *to)
{
    int r = ((int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename"))(from, to);

    if (r == 0 && istmp(from))
	hold("rename");
    return r;
}
`

// TestDhisexpireBackupNameShared (D-577): two histories have the same backup name (-o), on the
// filesystem of the first one and on another one for the second. The first dhisexpire -a is held
// after its trial link to the temporary name, or after it has renamed its link to the backup name. A
// dhisexpire -a -m of the second history begins to copy its backup under the temporary name, and
// the first run goes on. Expected: it leaves the file of the other run alone, which ends with exit
// status 0 and a whole backup. After the trial link the first run ends with exit status 1 and its
// old history stays in use, as the name is taken; after the rename it ends with 0. Fails before
// the fix: the first run removed the file, and the second one ended without a backup.
func TestDhisexpireBackupNameShared(t *testing.T) {
	so := preloadShim(t, "backuptmp", backupTmpSource)
	late := preloadShim(t, "latebackup", lateBackupSource)
	for _, at := range []string{"link", "rename"} {
		t.Run(at, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			keep := keepHistory(t, hist)
			bak := filepath.Join(s.Dir, "shared.bak")
			other := NewSite(t, SiteOptions{NoStart: true})
			otherHist := newHistory(t, other)
			record := addRecord(t, other, otherHist)

			hold := t.TempDir()
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "BAKTMP=" + bak + ".tmp",
				"BAKTMP_AT=" + at, "BAKTMP_HOLD=" + hold}, "dhisexpire", "-a", "-o", bak, hist)
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "the first dhisexpire to reach the "+at, func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			run := holdLateBackup(t, other, late, otherHist, bak)
			file, err := os.Stat(bak + ".tmp")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if now, err := os.Stat(bak + ".tmp"); err != nil || !os.SameFile(file, now) {
				t.Errorf("the first run has removed the unfinished backup of the other one (%v)", err)
			}
			if at == "link" {
				if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out.String(), "Unable to make the history backup") {
					t.Errorf("the first dhisexpire: exit status %d, want 1 and the reason\n%s", got, out)
				}
				old, errOld := os.Stat(keep)
				if now, err := os.Stat(hist); err != nil || errOld != nil || !os.SameFile(old, now) || markedDead(t, hist) {
					t.Errorf("the first history is not in use as before (%v, %v)", err, errOld)
				}
			} else {
				if err != nil {
					t.Errorf("the first dhisexpire: %v\n%s", err, out)
				}
				wantNewHistory(t, hist, keep)
			}

			run.release(t)
			if out, err := run.wait(t); err != nil {
				t.Fatalf("the other dhisexpire: %v\n%s", err, out)
			}
			wantNewHistory(t, otherHist, run.keep)
			wantWholeBackup(t, other, bak, run.keep, record, "")
		})
	}
}
