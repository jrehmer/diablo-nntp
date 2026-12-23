package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// All slot locks in these scenarios must follow the active-record lock, as
// in dgrpctl masscancel. Trace the order instead of racing two blind loops.
func checkOverviewLockOrder(t *testing.T, trace string, wantLocks string) {
	t.Helper()
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	active := false
	var acquired strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.SplitN(line, " ", 5)
		if len(f) != 5 {
			continue
		}
		switch filepath.Base(f[4]) {
		case "dactive.kp":
			if f[2] != "0" && f[2] != "4" {
				active = f[1] != "U"
			}
		case "o.0.e2e.test":
			if f[2] == "0" && f[1] != "U" {
				if !active {
					t.Errorf("slot lock precedes active record: %s", line)
				}
				acquired.WriteString(f[1])
			}
		}
	}
	if !strings.Contains(acquired.String(), wantLocks) {
		t.Fatalf("observed slot locks %q, want %q\n%s", acquired.String(), wantLocks, b)
	}
}

func TestOverviewActiveBeforeSlot(t *testing.T) {
	so := lockFaultShim(t)
	t.Run("expiry", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{
			Spool:  spool,
			Config: map[string]string{"readergrouphash": "hierarchy"},
		})
		expiryFeed(t, s, "e2e.test", 1)
		s.Proc.Stop()
		trace := filepath.Join(t.TempDir(), "locks")
		out, err := runWith(t, s, "", []string{lockFaultEnv(so), "LOCKFAULT_SETLOG=" + trace},
			"dexpireover", "-y", "-NB")
		if err != nil {
			t.Fatalf("dexpireover: %v\n%s", err, out)
		}
		checkOverviewLockOrder(t, trace, "R")
	})

	t.Run("slave writer", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{
			Spool:   spool,
			NoStart: true,
			Config: map[string]string{
				"readergrouphash":     "hierarchy",
				"readerxrefslavehost": PathHost,
			},
		})
		trace := filepath.Join(t.TempDir(), "locks")
		startReaderEnv(t, s, lockFaultEnv(so), "LOCKFAULT_SETLOG="+trace)
		p := s.dialFrom(t, PeerIP)
		defer p.Close()
		first := msgID(t)
		expiryIhave(t, p, first, expiryXref(first, "e2e.test", 1))
		// The first write creates the index. Trace the next append, when
		// no initialization or data-file creation lock is needed.
		if err := os.Truncate(trace, 0); err != nil {
			t.Fatal(err)
		}
		second := msgID(t)
		expiryIhave(t, p, second, expiryXref(second, "e2e.test", 2))
		p.ExpectCmd(205, "QUIT")
		checkOverviewLockOrder(t, trace, "RW")
		_, records := expiryOver(t, s, "e2e.test", 1, 2)
		if records[1] != first || records[2] != second {
			t.Fatalf("overview after two accepted articles: %v", records)
		}
	})
}

// Record bytes read from the index above its header. The before/after
// assertion counts work directly, independent of host timing.
const overviewReadTrace = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
/*FDPATH*/

static void
count(int fd, ssize_t size, long long offset)
{
    const char *log = getenv("OVERVIEW_READ_LOG");
    char path[4096];
    FILE *out;
    if (!log || size <= 0 || offset <= 0)
	return;
    fdpath(fd, path, sizeof(path));
    if (!strstr(path, "/o.0.e2e.test"))
	return;
    out = fopen(log, "a");
    if (out) {
	fprintf(out, "%ld\n", (long)size);
	fclose(out);
    }
}

ssize_t
pread(int fd, void *buf, size_t size, off_t offset)
{
    ssize_t (*real)(int, void *, size_t, off_t) = dlsym(RTLD_NEXT, "pread");
    ssize_t n = real(fd, buf, size, offset);
    count(fd, n, offset);
    return n;
}

#if defined(__GLIBC__)
ssize_t
pread64(int fd, void *buf, size_t size, off64_t offset)
{
    ssize_t (*real)(int, void *, size_t, off64_t) = dlsym(RTLD_NEXT, "pread64");
    ssize_t n = real(fd, buf, size, offset);
    count(fd, n, offset);
    return n;
}
#endif
`

func TestOverviewExpiryChecksEachDataRange(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the overview pread trace is Linux-only")
	}
	so := preloadShim(t, "overviewreads", overviewReadTrace)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a128:e4\n"},
	})
	const expired = 64
	ids := expiryFeed(t, s, "e2e.test", expired+1)
	s.Proc.Stop()
	dir := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e")
	over := filepath.Join(dir, "o.0.e2e.test")
	hfxAge(t, over, expiryRange(1, expired), time.Now().Add(-40*24*time.Hour))

	trace := filepath.Join(t.TempDir(), "reads")
	out, err := runWith(t, s, "", []string{lockFaultEnv(so), "OVERVIEW_READ_LOG=" + trace},
		"dexpireover", "-y", "-NB")
	if err != nil {
		t.Fatalf("dexpireover: %v\n%s", err, out)
	}
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	bytesRead := 0
	for _, field := range strings.Fields(string(b)) {
		n, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		bytesRead += n
	}
	// One pass reads the marked articles again before expiring them,
	// the data pass checks each file's slots, and NB gets a final pass.
	const slotSize = 32
	if bytesRead < expired*slotSize || bytesRead > 4*expired*slotSize {
		t.Errorf("read %d slot bytes for %d articles\n%s", bytesRead, expired, out)
	}
	files, err := filepath.Glob(filepath.Join(dir, "d.*"))
	if want := filepath.Join(dir, fmt.Sprintf("d.%d.e2e.test", expired)); err != nil ||
		len(files) != 1 || files[0] != want {
		t.Fatalf("stale files left: %v, want only %s (%v)\n%s", files, want, err, out)
	}
	restartReader(t, s)
	_, records := expiryOver(t, s, "e2e.test", expired+1, expired+1)
	if records[expired+1] != ids[expired] {
		t.Fatalf("live overview article missing: %v", records)
	}
}

func TestOverviewExpiryLeavesBusyDataFile(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a128:e4\n"},
	})
	expiryFeed(t, s, "e2e.test", 4)
	s.Proc.Stop()
	dir := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e")
	hfxAge(t, filepath.Join(dir, "o.0.e2e.test"), expiryRange(1, 3), time.Now().Add(-40*24*time.Hour))

	old := filepath.Join(dir, "d.0.e2e.test")
	unlock := expiryLock(t, old, 0)
	out := s.Run(t, "dexpireover", "-y")
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("busy data file removed: %v\n%s", err, out)
	}
	unlock()
	out = s.Run(t, "dexpireover", "-y")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("data file remains after releasing its lock: %v\n%s", err, out)
	}
}
