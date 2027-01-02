package e2e

import (
	"fmt"
	"github.com/go-while/nntp-testkit/client"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFeederFullDiskTryAgain: when no spool file can be created because the disk is full
// (ENOSPC from open() or mkdir(), as on a full ZFS pool), the article is not stored and not
// put in history, and the peer is told to try again later: 436 to IHAVE and 431 to TAKETHIS.
// Before, both got a reject (437 / 439, "IOError/Missing-dir") and the peer dropped the
// article. Once there is room again, the same articles are taken.
//
// A preloaded shim fails the creation of spool files (B.*) and directories (D.*) with ENOSPC
// while the file FULLDISK_FLAG exists.
func TestFeederFullDiskTryAgain(t *testing.T) {
	so := preloadShim(t, "fulldisk", fullDiskSource)
	flag := filepath.Join(t.TempDir(), "full")
	s := NewSite(t, SiteOptions{
		Config: map[string]string{"path_generallog": "%s/general.log"},
		Setup: func(tb testing.TB, s *Site) {
			s.Env = append(s.Env, lockFaultEnv(so), "FULLDISK_FLAG="+flag)
		},
	})
	p := s.Peer(t)
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	ihave := msgID(t)
	art := newArticle(ihave, "e2e.test", "full disk ihave", "body")
	p.ExpectCmd(335, "IHAVE %s", ihave)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(436, "IHAVE on a full disk")

	p.ExpectCmd(203, "MODE STREAM")
	take := msgID(t)
	takeArt := client.Stuff(newArticle(take, "e2e.test", "full disk takethis", "body"))
	if err := p.Send(fmt.Sprintf("TAKETHIS %s\r\n%s", take, takeArt)); err != nil {
		t.Fatal(err)
	}
	p.ExpectStatus(431, "TAKETHIS on a full disk")

	logged, _ := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
	if !strings.Contains(string(logged)+s.Proc.Stderr(), "No space left on device") {
		t.Errorf("no log line about the full disk in log/general.log or stderr:\n%s", logged)
	}

	// Room again: the same articles are taken (they are not in history).
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	p.ExpectCmd(335, "IHAVE %s", ihave)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(235, "IHAVE after room was made")
	if err := p.Send(fmt.Sprintf("TAKETHIS %s\r\n%s", take, takeArt)); err != nil {
		t.Fatal(err)
	}
	p.ExpectStatus(239, "TAKETHIS after room was made")
	p.ExpectCmd(223, "STAT %s", ihave)
	p.ExpectCmd(223, "STAT %s", take)
	p.ExpectCmd(205, "QUIT")
}

// TestFeederFullDiskBacksOff: after 10 articles in a row whose spool file could not be created
// (each answered 431), the session answers 400 and ends, so the peer backs off and reconnects
// later instead of offering article after article that cannot be stored. Before, every
// article got its own 431 for as long as the peer kept sending. Once
// there is room again, a new connection takes articles.
func TestFeederFullDiskBacksOff(t *testing.T) {
	so := preloadShim(t, "fulldisk", fullDiskSource)
	flag := filepath.Join(t.TempDir(), "full")
	s := NewSite(t, SiteOptions{
		Config: map[string]string{"path_generallog": "%s/general.log"},
		Setup: func(tb testing.TB, s *Site) {
			s.Env = append(s.Env, lockFaultEnv(so), "FULLDISK_FLAG="+flag)
		},
	})
	p := s.Peer(t)
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p.ExpectCmd(203, "MODE STREAM")
	for i := 0; i < 10; i++ {
		id := msgID(t)
		if err := p.Send(fmt.Sprintf("TAKETHIS %s\r\n%s", id, client.Stuff(newArticle(id, "e2e.test", "full disk backoff", "body")))); err != nil {
			t.Fatal(err)
		}
		p.ExpectStatus(431, fmt.Sprintf("TAKETHIS %d on a full disk", i+1))
	}
	fullSpoolEnded(t, p)
	logged, _ := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
	if !strings.Contains(string(logged)+s.Proc.Stderr(), "asking the peer to back off") {
		t.Errorf("no back-off line in log/general.log or stderr:\n%s", logged)
	}

	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	q := s.Peer(t)
	id := msgID(t)
	q.ExpectCmd(335, "IHAVE %s", id)
	q.MustSend(client.Stuff(newArticle(id, "e2e.test", "after the back-off", "body")))
	q.ExpectStatus(235, "IHAVE after room was made")
	q.ExpectCmd(205, "QUIT")
}

// noSpoolDirSource moves the clock (timeShiftSource) and fails with EROFS, as on a disk that was
// remounted read-only, each mkdir() of an article directory in spool object 01 while the file
// NODIR_FLAG exists.
const noSpoolDirSource = timeShiftSource + `
#include <errno.h>
#include <sys/stat.h>
#include <sys/types.h>

int
mkdir(const char *path, mode_t mode)
{
    static int (*real)(const char *, mode_t);
    const char *flag = getenv("NODIR_FLAG");

    if (flag != NULL && strstr(path, "P.01/D.") != NULL && access(flag, F_OK) == 0) {
	errno = EROFS;
	return(-1);
    }
    if (real == NULL)
	real = (int (*)(const char *, mode_t))dlsym(RTLD_NEXT, "mkdir");
    return(real(path, mode));
}
`

// TestFeederNoSpoolDirectory (D-796): a new reallocint slot begins, and the directory for it
// cannot be made in one of two spool objects. A connection that comes then is served: it reads
// a stored article, and an article for the other spool object, or for a metaspool that stores
// nothing, is taken. An article for the failing one gets 431 with the reason, and is taken on
// the same connection once the directory can be made. The same for a connection that was open
// before the slot began, whose next article allocates the spools again. Refused articles do not hold
// up the others. In the next slot the directory of the spool object itself is missing: the same.
func TestFeederNoSpoolDirectory(t *testing.T) {
	so := preloadShim(t, "nospooldir", withMark(noSpoolDirSource))
	for _, open := range []bool{false, true} {
		name := "new connection"
		if open {
			name = "open connection"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			shift, flag := filepath.Join(dir, "shift"), filepath.Join(dir, "nodir")
			s := NewSite(t, SiteOptions{
				Env: []string{lockFaultEnv(so), "TIMESHIFT_FILE=" + shift, "NODIR_FLAG=" + flag, "SHIM_MARK=" + filepath.Join(dir, "mark")},
				SpoolCtl: "spool 01\n    minfree 1m\nend\nspool 02\n    minfree 1m\nend\n" +
					"metaspool bad\n    spool 01\nend\nmetaspool good\n    spool 02\nend\nmetaspool none\n    dontstore yes\nend\n" +
					"expire e2e.bad bad\nexpire e2e.good good\nexpire e2e.none none\n",
				Setup: func(tb testing.TB, s *Site) {
					for _, name := range []string{"P.01", "P.02"} {
						if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", name), 0o755); err != nil {
							tb.Fatal(err)
						}
					}
				},
			})
			take := func(p *client.Conn, want int, group, why string) (id string, art []string) {
				t.Helper()
				id = msgID(t)
				art = newArticle(id, group, "no directory", "body")
				fullSpoolTake(t, p, want, id, art, why, "TAKETHIS for "+group)
				return id, art
			}

			p := s.Peer(t)
			p.ExpectCmd(203, "MODE STREAM")
			stored, _ := take(p, 239, "e2e.bad", "")
			for file, content := range map[string]string{flag: "", shift: "600"} { // the default reallocint
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if !open {
				p.ExpectCmd(205, "QUIT")
				p = s.Peer(t)
				if !strings.HasPrefix(p.Greeting, "200 ") {
					t.Fatalf("greeting %q, want 200", p.Greeting)
				}
				p.ExpectCmd(203, "MODE STREAM")
			}
			p.ExpectCmd(220, "ARTICLE %s", stored)
			p.ReadDotLines()
			take(p, 239, "e2e.good", "")
			id, art := take(p, 431, "e2e.bad", "IOError/Missing-dir")
			take(p, 431, "e2e.bad", "IOError/Missing-dir")
			take(p, 239, "e2e.none", "")
			start := time.Now() // each refused article took a second, and the good ones waited
			for range 6 {
				take(p, 431, "e2e.bad", "IOError/Missing-dir")
				take(p, 239, "e2e.good", "")
			}
			if d := time.Since(start); d > 4*time.Second {
				t.Errorf("six refused articles and six for the other spool object took %v", d)
			}

			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			fullSpoolTake(t, p, 239, id, art, "", "TAKETHIS once the directory can be made")
			p.ExpectCmd(223, "STAT %s", id)

			// the next slot, and the directory of the spool object is not there, as of a disk that is not mounted
			news := filepath.Join(s.Dir, "spool", "news", "P.01")
			if err := os.Rename(news, news+".away"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(shift, []byte("1200"), 0o644); err != nil {
				t.Fatal(err)
			}
			id, art = take(p, 431, "e2e.bad", "IOError/Missing-dir")
			take(p, 239, "e2e.good", "")
			p.ExpectCmd(430, "STAT %s", id)
			if err := os.Rename(news+".away", news); err != nil {
				t.Fatal(err)
			}
			fullSpoolTake(t, p, 239, id, art, "", "TAKETHIS once the spool object is there again")
			p.ExpectCmd(205, "QUIT")
			if l := feederLogs(s); !strings.Contains(l, "Unable to create article dir") {
				t.Errorf("no log line about the directory:\n%s", l)
			}
		})
	}
}

const fullDiskSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>

/* the disk is "full" for spool files and directories (prefix B. or D.) while the flag exists */
static int
full(const char *path, const char *prefix)
{
    const char *flag = getenv("FULLDISK_FLAG");
    const char *base = strrchr(path, '/');

    base = base ? base + 1 : path;
    return(flag && strncmp(base, prefix, 2) == 0 && access(flag, F_OK) == 0);
}

static int
fullopen(const char *name, const char *path, int flags, mode_t mode)
{
    int (*real)(const char *, int, ...);

    if ((flags & O_CREAT) && full(path, "B.")) {
	errno = ENOSPC;
	return(-1);
    }
    real = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, name);
    return(real(path, flags, mode));
}

int
open(const char *path, int flags, ...)
{
    mode_t mode = 0;

    if (flags & O_CREAT) {
	va_list ap;

	va_start(ap, flags);
	mode = (mode_t)va_arg(ap, int);
	va_end(ap);
    }
    return(fullopen("open", path, flags, mode));
}

#ifdef __linux__
/* glibc's open() with _FILE_OFFSET_BITS=64 */
int
open64(const char *path, int flags, ...)
{
    mode_t mode = 0;

    if (flags & O_CREAT) {
	va_list ap;

	va_start(ap, flags);
	mode = (mode_t)va_arg(ap, int);
	va_end(ap);
    }
    return(fullopen("open64", path, flags, mode));
}
#endif

int
mkdir(const char *path, mode_t mode)
{
    static int (*real)(const char *, mode_t);

    if (full(path, "D.")) {
	errno = ENOSPC;
	return(-1);
    }
    if (real == NULL)
	real = (int (*)(const char *, mode_t))dlsym(RTLD_NEXT, "mkdir");
    return(real(path, mode));
}
`
