package e2e

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDexpireoverRewriteLargeData (D-774): the index has 32 bits for the place of a record in its
// data file (D-251). dexpireover -R took the size of a larger file for a negative number, found
// no record in it and removed the file. Its data files are left alone now, with exit status 1.
func TestDexpireoverRewriteLargeData(t *testing.T) {
	s, home, rec, _ := rewriteFixture(t)
	data := filepath.Join(home, "e2e", "d.0.e2e.test")
	const size = 1<<31 + 1<<20
	if err := os.Truncate(data, size); err != nil { // sparse
		t.Skipf("no file of 2 GB here: %v", err)
	}
	out, err := s.TryRun("dexpireover", "-R", "-v")
	if !rewriteExit1(err) || !strings.Contains(out, "is larger than 2 GB, group e2e.test not rewritten") {
		t.Errorf("dexpireover -R with a data file over 2 GB: %v, want exit status 1 and a message\n%s", err, out)
	}
	if st, err := os.Stat(data); err != nil || st.Size() != size {
		t.Fatalf("the data file is not the old one: %v, %v", st, err)
	}
	ix, err := os.ReadFile(filepath.Join(home, "e2e", "o.0.e2e.test"))
	if err != nil {
		t.Fatal(err)
	}
	o := binary.NativeEndian
	slot := ix[int(o.Uint32(ix[8:]))+(1%int(o.Uint32(ix[12:])))*32:]
	if o.Uint32(slot) != 1 {
		t.Fatalf("article 1 is not in the index any more")
	}
	f, err := os.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := make([]byte, len(rec))
	if _, err := f.ReadAt(got, int64(o.Uint32(slot[4:]))); err != nil || !bytes.Equal(got, rec) {
		t.Errorf("the index does not point to the record any more (%v)", err)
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
