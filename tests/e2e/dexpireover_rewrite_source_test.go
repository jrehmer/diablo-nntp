package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDexpireoverRewriteLargeData (D-774): dexpireover -R took the size of a data file of 2 GiB or
// more for a negative number, found no record in it and removed the file. It copies the records
// that the index can name (below 2 GiB, D-251).
func TestDexpireoverRewriteLargeData(t *testing.T) {
	s, home, _, found := rewriteFixture(t)
	data := filepath.Join(home, "e2e", "d.0.e2e.test")
	if err := os.Truncate(data, 1<<31+1<<20); err != nil { // sparse
		t.Skipf("no file of 2 GB here: %v", err)
	}
	out, err := s.TryRun("dexpireover", "-R", "-v")
	if err != nil {
		t.Errorf("dexpireover -R with a data file over 2 GB: %v\n%s", err, out)
	}
	if st, err := os.Stat(data); err != nil || st.Size() > 1<<20 {
		t.Fatalf("the data file is not packed: %v, %v\n%s", st, err, out)
	}
	if ok, why := found(); !ok || why != "record at offset 0" {
		t.Errorf("after the run: %s, want the record at offset 0\n%s", why, out)
	}
}

// bigDataSource says that the next record of a new data file goes to 2 GiB - 16.
const bigDataSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
#include <sys/types.h>
#include <fcntl.h>
/*FDPATH*/
static int
big(int fd, off_t off, int whence)
{
    char path[4096];

    if (off != 0 || whence != SEEK_CUR)
	return 0;
    fdpath(fd, path, sizeof(path));
    return strstr(path, "/.d.0.") != NULL;
}

off_t
lseek(int fd, off_t off, int whence)
{
    off_t (*real)(int, off_t, int) = (off_t (*)(int, off_t, int))dlsym(RTLD_NEXT, "lseek");

    return big(fd, off, whence) ? 0x7FFFFFF0 : real(fd, off, whence);
}

#ifndef __sun	/* 64-bit illumos names lseek64 lseek */
#ifdef __GLIBC__	/* off_t can have 32 bits */
#define off64 off64_t
#else
#define off64 off_t
#endif
off64
lseek64(int fd, off64 off, int whence)
{
    off64 (*real)(int, off64, int) = (off64 (*)(int, off64, int))dlsym(RTLD_NEXT, "lseek64");

    return big(fd, off, whence) ? 0x7FFFFFF0 : real(fd, off, whence);
}
#endif
`

// TestDexpireoverRewriteMakesLargeData (D-774): a larger "e" in dexpire.ctl can put so many records
// into one new data file that it passes 2 GiB. The index then got negative places, without a
// message. The group keeps its data files now, with exit status 1.
func TestDexpireoverRewriteMakesLargeData(t *testing.T) {
	s, _, _, found := rewriteFixture(t)
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "bigdata", bigDataSource)))
	out, err := s.TryRun("dexpireover", "-R", "-v")
	if !rewriteExit1(err) || !strings.Contains(out, "the new data file of e2e.test would reach 2 GB") {
		t.Errorf("dexpireover -R: %v, want exit status 1 and a message\n%s", err, out)
	}
	if ok, why := found(); !ok || why != "record at offset 10" {
		t.Errorf("after the run: %s, want the record where it was, at offset 10", why)
	}
}

// TestDexpireoverRewriteFullTemp (D-773): dexpireover -R unpacks a compressed data file in memory.
// It wrote it to a file in /tmp through a mapping, and a full /tmp ended the run with SIGBUS.
func TestDexpireoverRewriteFullTemp(t *testing.T) {
	un, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	if out, err := exec.Command(un, "-Urm", "true").CombinedOutput(); err != nil {
		t.Skipf("user and mount namespaces unavailable: %v %s", err, out)
	}
	// the programs and the site must stay visible under the new /tmp
	if strings.HasPrefix(bin(t), "/tmp/") {
		t.Skip("the programs are below /tmp")
	}
	base, err := os.MkdirTemp(filepath.Dir(bin(t)), "dt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	t.Setenv("TMPDIR", base)
	s, _, _, found := rewriteFixtureGz(t, true)
	// root in the namespace for the mount only, then the same user as before
	cmd := exec.Command(un, "-Urm", "sh", "-c", "mount -t tmpfs -o size=64k tmpfs /tmp && "+
		"{ cat /dev/zero > /tmp/fill 2>/dev/null; true; } && "+`exec "$0" "$@"`, un, "-U",
		"--map-user="+strconv.Itoa(os.Getuid()), "--map-group="+strconv.Itoa(os.Getgid()),
		filepath.Join(s.Bin, "dexpireover"), "-R", "-v")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("dexpireover -R with a full /tmp: %v\n%s", err, out)
	}
	// packed: the record was behind 10 bytes that belong to none
	if ok, why := found(); !ok || why != "record at offset 0" {
		t.Errorf("after the run: %s, want the record at offset 0\n%s", why, out)
	}
}
