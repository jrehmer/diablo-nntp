package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// hostCacheDump primes the host cache of a stopped site and returns dprimehostcache -dump.
func hostCacheDump(t *testing.T, feeds string, hosts string) string {
	t.Helper()
	files := map[string]string{}
	if hosts != "" {
		files["diablo.hosts"] = hosts
	}
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: feeds, Files: files})
	s.Run(t, "dprimehostcache", "-prime")
	return s.Run(t, "dprimehostcache", "-dump")
}

// TestHostCacheEndEndsLabel (D-60): an inhost line after the `end` of a label belongs to no
// label and must not be authorised under the previous one. Fails on main: the host cache
// listed 127.0.0.3 under label peer.
func TestHostCacheEndEndsLabel(t *testing.T) {
	dump := hostCacheDump(t, GlobalLabel+"label peer\n    inhost "+PeerIP+"\n    addgroup *\nend\n    inhost 127.0.0.3\nlabel other\n    addgroup *\nend\n", "")
	if !strings.Contains(dump, PeerIP+" label=peer") {
		t.Errorf("the inhost inside the label is missing from the host cache:\n%s", dump)
	}
	if strings.Contains(dump, "127.0.0.3") {
		t.Errorf("an inhost line after `end` was entered into the host cache:\n%s", dump)
	}
}

// TestHostCacheDiabloHostsForms (D-61): diablo.hosts takes an IPv6 address, which holds colons,
// and still the older "host: label" and "host:label" forms. Fails on main: 2001:db8::25 became
// the host "2001" with the label "db8".
func TestHostCacheDiabloHostsForms(t *testing.T) {
	dump := hostCacheDump(t, GlobalLabel+"label v6\n    addgroup *\nend\nlabel colon\n    addgroup *\nend\nlabel old\n    addgroup *\nend\n",
		"2001:db8::25\tv6\n127.0.0.9: colon\n127.0.0.10:old\n")
	for _, want := range []string{"2001:db8::25 label=v6", "127.0.0.9 label=colon", "127.0.0.10 label=old"} {
		if !strings.Contains(dump, want) {
			t.Errorf("host cache has no %q:\n%s", want, dump)
		}
	}
	if strings.Contains(dump, "label=db8") || strings.Contains(dump, "2001 label") {
		t.Errorf("the IPv6 address was split at its colons:\n%s", dump)
	}
}

// TestHostCacheNoLockFile (D-536): the lock file of the host cache cannot be opened (a directory
// has its name). dprimehostcache fails; diablo tells by the same exit status that its rebuild has
// to be tried again. It was 0, as after a rebuild. Without a host cache diablo does not start
// then: it would refuse every peer.
func TestHostCacheNoLockFile(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	if err := os.Mkdir(filepath.Join(s.Dir, ".hostslock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := s.TryRun("dprimehostcache", "-prime"); err == nil || !strings.Contains(out, "Unable to create lockfile") {
		t.Errorf("dprimehostcache -prime: %v\n%s", err, out)
	}
	out, err := s.TryRun("diablo", "-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
	if log := generalLog(s); err == nil || !strings.Contains(log, "not started: no host cache") {
		t.Errorf("diablo: %v\n%s\ngeneral.log:\n%s", err, out, log)
	}
}

// lateReadErrorSource is an LD_PRELOAD shim (Linux): of a diablo.hosts opened with fopen() the
// first 16 KB can be read, then comes EIO.
const lateReadErrorSource = `#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
#include <dlfcn.h>

static ssize_t
rd(void *c, char *b, size_t n)
{
    int fd = (int)(long)c;
    off_t at = lseek(fd, 0, SEEK_CUR);

    if (at >= 16384) {
	errno = EIO;
	return -1;
    }
    return read(fd, b, n < (size_t)(16384 - at) ? n : (size_t)(16384 - at));
}

static int
cl(void *c)
{
    return close((int)(long)c);
}

static FILE *
late(const char *name, const char *path, const char *mode)
{
    static const char end[] = "/diablo.hosts";
    size_t l = strlen(path);
    int fd;

    if (*mode == 'r' && l >= sizeof(end) - 1 && strcmp(path + l - (sizeof(end) - 1), end) == 0 &&
	(fd = open(path, O_RDONLY | O_CLOEXEC)) >= 0) {
	cookie_io_functions_t io = { .read = rd, .close = cl };

	return fopencookie((void *)(long)fd, mode, io);
    }
    return ((FILE *(*)(const char *, const char *))dlsym(RTLD_NEXT, name))(path, mode);
}

FILE *
fopen(const char *path, const char *mode)
{
    return late("fopen", path, mode);
}

#undef fopen64
FILE *
fopen64(const char *path, const char *mode)
{
    return late("fopen64", path, mode);
}
`

// TestHostCacheDiabloHostsUnreadable (D-730): a diablo.hosts that is there but cannot be
// opened or read, to its end, makes no new host cache: dprimehostcache fails, names the file, and the
// cache of before stays. It was replaced by one without the hosts of diablo.hosts.
func TestHostCacheDiabloHostsUnreadable(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Files: map[string]string{"diablo.hosts": "127.0.0.9 peer\n"}})
	hosts := filepath.Join(s.Dir, "diablo.hosts")
	s.Run(t, "dprimehostcache", "-prime")
	starts := 0
	check := func(what string) {
		t.Helper()
		if out, err := s.TryRun("dprimehostcache", "-prime"); err == nil || !strings.Contains(out, "diablo.hosts: ") {
			t.Errorf("%s: dprimehostcache -prime: %v, want a failure that names diablo.hosts\n%s", what, err, out)
		}
		if dump := s.Run(t, "dprimehostcache", "-dump"); !strings.Contains(dump, "127.0.0.9 label=peer") {
			t.Errorf("%s: the host of diablo.hosts is gone from the cache:\n%s", what, dump)
		}
		// with the old cache there, diablo must not start either
		starts++
		out, err := s.TryRun("diablo", "-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
		if log := generalLog(s); err == nil || strings.Count(log, "not started: diablo.hosts cannot be read") != starts {
			t.Errorf("%s: diablo: %v, want a refused start that names diablo.hosts\n%s\n%s", what, err, out, log)
		}
	}

	if os.Geteuid() != 0 { // root reads a file of mode 0
		if err := os.Chmod(hosts, 0); err != nil {
			t.Fatal(err)
		}
		check("diablo.hosts with mode 0")
	}

	// opens, and then the read fails
	if err := os.Remove(hosts); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hosts, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" { // the BSDs may let a directory be read
		check("diablo.hosts is a directory")
	}

	if err := os.Remove(hosts); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" { // fopencookie()
		s.WriteFile(t, "diablo.hosts", "127.0.0.9 peer\n"+strings.Repeat("# a comment\n", 2000))
		env := s.Env
		s.Env = append(slices.Clone(env), lockFaultEnv(preloadShim(t, "lateread", lateReadErrorSource)))
		check("read error behind the first blocks of diablo.hosts")
		s.Env = env
		s.Run(t, "dprimehostcache", "-prime") // the same file without the error is fine
		if err := os.Remove(hosts); err != nil {
			t.Fatal(err)
		}
	}
	s.Run(t, "dprimehostcache", "-prime")
	if dump := s.Run(t, "dprimehostcache", "-dump"); strings.Contains(dump, "127.0.0.9") {
		t.Errorf("diablo.hosts removed: its host is still in the cache:\n%s", dump)
	}
}

// TestHostCacheDiabloHostsUnreadableRunning (D-730): a diablo that runs already says that it cannot
// read diablo.hosts and goes on with the old host cache. diablo.hosts is a directory: it opens,
// and then the read fails, for root too. Fails on main: the host was gone from the cache.
func TestHostCacheDiabloHostsUnreadableRunning(t *testing.T) {
	if !dirReadFails(t) {
		t.Skip("read() of a directory works here, so it gives no read error")
	}
	s := NewSite(t, SiteOptions{Files: map[string]string{"diablo.hosts": "127.0.0.9 peer\n"}})
	testkit.WaitFor(t, 20*time.Second, "the host in the cache", func() bool {
		return strings.Contains(s.Run(t, "dprimehostcache", "-dump"), "127.0.0.9 label=peer")
	})
	time.Sleep(1100 * time.Millisecond) // a later mtime than that of the cache
	hosts := filepath.Join(s.Dir, "diablo.hosts")
	if err := os.Remove(hosts); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hosts, 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 40*time.Second, "the rebuild that fails", func() bool {
		return strings.Contains(generalLog(s), hosts+": ")
	})
	if dump := s.Run(t, "dprimehostcache", "-dump"); !strings.Contains(dump, "127.0.0.9 label=peer") {
		t.Errorf("the host is gone from the cache:\n%s", dump)
	}
	p := s.dialFrom(t, "127.0.0.9")
	p.ExpectCmd(205, "QUIT")
}

// hcHoldLock takes the lock of the host cache rebuild, as a running dprimehostcache holds
// it, and returns the function that releases it.
func hcHoldLock(tb testing.TB, s *Site) func() {
	tb.Helper()
	f, err := os.OpenFile(filepath.Join(s.Dir, ".hostslock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		tb.Fatal(err)
	}
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		tb.Fatalf("lock %s: %v", f.Name(), err)
	}
	return func() { _ = f.Close() }
}

// TestHostCacheRebuildLockHeld (D-731): a rebuild of the host cache that finds another one at
// work has made no cache, so diablo tries again after a minute. It took the change of
// diablo.hosts as done, and the new host was refused until the next rebuild, an hour later.
// A start without a host cache while the lock is held goes on as before. time() of diablo is
// moved forward instead of waiting the minute.
func TestHostCacheRebuildLockHeld(t *testing.T) {
	so := preloadShim(t, "timeshift", withMark(timeShiftSource))
	dir := t.TempDir()
	shift := filepath.Join(dir, "shift")
	busy := func(s *Site) int { return strings.Count(generalLog(s), "Rebuild already in progress") }

	released := make(chan struct{})
	s := NewSite(t, SiteOptions{
		Env: []string{lockFaultEnv(so), "TIMESHIFT_FILE=" + shift, "SHIM_MARK=" + filepath.Join(dir, "mark")},
		Setup: func(tb testing.TB, s *Site) {
			release := hcHoldLock(tb, s)
			go func() {
				defer close(released)
				defer release()
				for end := time.Now().Add(testkit.Deadline()); busy(s) == 0 && time.Now().Before(end); {
					time.Sleep(50 * time.Millisecond)
				}
			}()
		},
	})
	<-released

	release := hcHoldLock(t, s)
	defer release()
	n := busy(s)
	s.WriteFile(t, "diablo.hosts", "127.0.0.9 peer\n")
	testkit.WaitFor(t, testkit.Deadline(), "a rebuild that finds the lock held", func() bool { return busy(s) > n })
	release()
	if err := os.WriteFile(shift, []byte("61"), 0o600); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 25*time.Second, "the new host of diablo.hosts to be let in", func() bool {
		c := s.dialFrom(t, "127.0.0.9")
		defer c.Close()
		return strings.HasPrefix(c.Greeting, "200 ")
	})
	for _, l := range strings.Split(generalLog(s), "\n") {
		if strings.Contains(l, "Rebuild already in progress") && !strings.Contains(l, "dhosts.cache : Rebuild already in progress") {
			t.Errorf("the message names another file than the host cache: %s", l)
		}
	}
}

// TestHostCacheClockSetBack (D-732): after the clock is set back diablo goes on with its
// checks of the host cache: it rebuilds it at once, and a host added to diablo.hosts is let
// in. Nothing was looked at until the clock had passed its old time again. time() of diablo
// is moved forward an hour, back, and then to an hour before its start: peers are let in
// there too (D-735), where each was told that the system was starting up.
func TestHostCacheClockSetBack(t *testing.T) {
	so := preloadShim(t, "timeshift", withMark(timeShiftSource))
	dir := t.TempDir()
	shift := filepath.Join(dir, "shift")
	s := NewSite(t, SiteOptions{
		Env: []string{lockFaultEnv(so), "TIMESHIFT_FILE=" + shift, "SHIM_MARK=" + filepath.Join(dir, "mark")},
	})
	rebuilds := func() int { return strings.Count(generalLog(s), "Rebuilding host cache") }
	testkit.WaitFor(t, testkit.Deadline(), "the log line of the first rebuild", func() bool { return rebuilds() > 0 })
	step := func(sec, what string) {
		t.Helper()
		n := rebuilds()
		if err := os.WriteFile(shift, []byte(sec), 0o600); err != nil {
			t.Fatal(err)
		}
		testkit.WaitFor(t, 25*time.Second, what, func() bool { return rebuilds() > n })
	}

	step("3600", "the periodic rebuild an hour later")
	step("0", "a rebuild after the clock was set back")
	s.WriteFile(t, "diablo.hosts", "127.0.0.9 peer\n")
	testkit.WaitFor(t, 25*time.Second, "the new host of diablo.hosts to be let in", func() bool {
		c := s.dialFrom(t, "127.0.0.9")
		defer c.Close()
		return strings.HasPrefix(c.Greeting, "200 ")
	})

	step("-3600", "a rebuild after the clock was set to a time before the start")
	c := s.dialFrom(t, "127.0.0.9")
	defer c.Close()
	if !strings.HasPrefix(c.Greeting, "200 ") {
		t.Errorf("greeting with the clock an hour before the start of diablo: %q, want 200", c.Greeting)
	}
}
