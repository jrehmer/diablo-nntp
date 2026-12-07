package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// D-393: dreaderd compiles dreader.access into five access cache files and reads them back
// with the record sizes of the running binary. When the rebuild after an upgrade fails (an
// error in dreader.access), the files of the old dreaderd are still there; read with the new
// record sizes they give wrong flags, groups and names. Each file now starts with a header
// (magic, format version, kind, record sizes), and a set with a file that has no header or
// another one is not used.

// accessCacheHeaderSize, accessCacheMagic and accessCacheVersion are ACCESS_CACHE_HDRSIZE,
// ACCESS_CACHE_MAGIC and ACCESS_CACHE_VERSION in dreaderd/defs.h (format 2 since D-427: the
// host names of a Vserver grew from 64 to 256 bytes; format 3 since D-428: a ReaderDef holds
// -1 for a maxconnperhost not set). The kind of a file (ah_Kind) is its index
// in accessCacheFiles plus one.
const (
	accessCacheHeaderSize = 64
	accessCacheMagic      = "\x89DRACC\r\n"
	accessCacheVersion    = 3
	proxyFromSize         = 4 + 16 + 4 // sizeof(ProxyFrom)
)

// accessCacheHeader is an AccessCacheHeader (dreaderd/defs.h) without its magic and spares.
type accessCacheHeader struct {
	Version, HeaderSize, Kind, RecordSize, PartSize uint32
}

// readAccessCache returns the header of the access cache file at path and what follows it.
// ok is false when the file does not start with the magic (a file of an older dreaderd); body
// is then the whole file.
func readAccessCache(t *testing.T, path string) (h accessCacheHeader, body []byte, ok bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < accessCacheHeaderSize || string(b[:len(accessCacheMagic)]) != accessCacheMagic {
		return h, b, false
	}
	o := binary.NativeEndian
	h = accessCacheHeader{o.Uint32(b[8:]), o.Uint32(b[12:]), o.Uint32(b[16:]), o.Uint32(b[20:]), o.Uint32(b[24:])}
	return h, b[accessCacheHeaderSize:], true
}

// accessCacheHeaderBytes builds the header of format version accessCacheVersion that a build
// with records of recSize bytes (and ProxyFrom entries of partSize bytes) writes for the file
// of kind.
func accessCacheHeaderBytes(kind, recSize, partSize uint32) []byte {
	return accessCacheHeaderVersion(accessCacheVersion, kind, recSize, partSize)
}

// accessCacheHeaderVersion is accessCacheHeaderBytes for format version.
func accessCacheHeaderVersion(version, kind, recSize, partSize uint32) []byte {
	b := make([]byte, accessCacheHeaderSize)
	copy(b, accessCacheMagic)
	o := binary.NativeEndian
	o.PutUint32(b[8:], version)
	o.PutUint32(b[12:], accessCacheHeaderSize)
	o.PutUint32(b[16:], kind)
	o.PutUint32(b[20:], recSize)
	o.PutUint32(b[24:], partSize)
	return b
}

// replaceFile puts b in the place of path with a rename, as dreaderd installs its caches: a
// running process maps the file it loaded and must not see it change.
func replaceFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path+".plant", b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".plant", path); err != nil {
		t.Fatal(err)
	}
}

// fredAccess lets 127.0.0.1 read after a login as fred (authdef byfile), with the group
// list groups; the list "otheronly" (e2e.other) is there only with other.
func fredAccess(dir, groups string, other bool) string {
	a := "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
		"groupdef testonly\n    group e2e.test\nend\n"
	if other {
		a += "groupdef otheronly\n    group e2e.other\nend\n"
	}
	return a + "authdef byfile\n    file " + filepath.Join(dir, "userpass") + "\nend\n" +
		"readerdef userfile\n    read yes\n    auth byfile\n    groups " + groups + "\nend\n" +
		"access 127.0.0.1 userfile\n"
}

// loginSite starts a reader site with fredAccess(testonly) and checks that GROUP needs the
// login and that the login gives e2e.test.
func loginSite(t *testing.T) *Site {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
		Files: map[string]string{"userpass": "fred:fredspass\n"}})
	s.WriteFile(t, "dreader.access", fredAccess(s.Dir, "testonly", false))
	restartReader(t, s)
	if got := loginList(t, s); !slices.Equal(got, []string{"e2e.test"}) {
		t.Fatalf("after the login: groups %q, want [e2e.test]", got)
	}
	return s
}

// loginList checks that GROUP needs the login (480), logs in as fred and returns LIST ACTIVE.
func loginList(t *testing.T, s *Site) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(480, "GROUP e2e.test")
	c.ExpectCmd(381, "AUTHINFO USER fred")
	c.ExpectCmd(281, "AUTHINFO PASS fredspass")
	c.ExpectCmd(215, "LIST ACTIVE")
	names := activeNames(c.ReadDotLines())
	c.ExpectCmd(205, "QUIT")
	return names
}

// tryLoginList is loginList for a wait: nil when a reply is not the expected one.
func tryLoginList(t *testing.T, s *Site) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	for _, x := range []struct {
		code int
		cmd  string
	}{{480, "GROUP e2e.test"}, {381, "AUTHINFO USER fred"}, {281, "AUTHINFO PASS fredspass"}, {215, "LIST ACTIVE"}} {
		if code, _, err := c.TryCmd("%s", x.cmd); err != nil || code != x.code {
			return nil
		}
	}
	lines, err := c.TryReadDotLines()
	if err != nil {
		return nil
	}
	return activeNames(lines)
}

// wantAccessCacheHeaders checks the header of each of the five files in dir, that the rest
// holds whole records (counts: records of cache.vserverdef, cache.authdef, cache.readerdef,
// cache.readeraccess), and the strings of cache.groupdef.
func wantAccessCacheHeaders(t *testing.T, dir string, counts map[string]int, groups string) {
	t.Helper()
	for i, name := range accessCacheFiles {
		h, body, ok := readAccessCache(t, filepath.Join(dir, name))
		if !ok {
			t.Errorf("%s does not start with the access cache header (%q)", name, body[:min(len(body), 8)])
			continue
		}
		if h.Version != accessCacheVersion || h.HeaderSize != accessCacheHeaderSize || h.Kind != uint32(i+1) {
			t.Errorf("%s: header %+v, want format %d, %d bytes, kind %d", name, h, accessCacheVersion, accessCacheHeaderSize, i+1)
		}
		wantPart := uint32(0)
		if name == "cache.readerdef" {
			wantPart = proxyFromSize
		}
		if h.PartSize != wantPart {
			t.Errorf("%s: header gives %d-byte parts, want %d", name, h.PartSize, wantPart)
		}
		if name == "cache.groupdef" {
			if h.RecordSize != 0 || string(body) != groups {
				t.Errorf("cache.groupdef: %d-byte records and %q, want 0 and %q", h.RecordSize, body, groups)
			}
			continue
		}
		if name == "cache.authdef" && h.RecordSize != authDefSize {
			t.Errorf("cache.authdef: header gives %d-byte records, want %d (sizeof(AuthDef))", h.RecordSize, authDefSize)
		}
		if h.RecordSize == 0 || len(body)%int(h.RecordSize) != 0 || len(body)/int(h.RecordSize) != counts[name] {
			t.Errorf("%s: %d bytes after the header, want %d records of %d bytes", name, len(body), counts[name], h.RecordSize)
		}
	}
}

// TestAccessCacheHeader (D-393): each access cache file starts with the header of its kind,
// followed by whole records (cache.groupdef: its strings). A change of dreader.access is
// installed with the header, and the client gets the new groups. A start whose rebuild fails
// (an unknown option in dreader.access) loads the files with the header that are there: the
// client keeps the groups of the last good dreader.access. **Fails** on 5c613306: the files
// have no header.
func TestAccessCacheHeader(t *testing.T) {
	s := loginSite(t)
	counts := map[string]int{"cache.vserverdef": 1, "cache.authdef": 2, "cache.readerdef": 2, "cache.readeraccess": 1}
	const groupsA = "DEFAULT\x001\x00*\x00testonly\x001\x00e2e.test\x00"
	const groupsB = groupsA + "otheronly\x001\x00e2e.other\x00"
	wantAccessCacheHeaders(t, s.Dir, counts, groupsA)
	if t.Failed() {
		t.FailNow()
	}

	// a rebuild while running
	s.WriteFile(t, "dreader.access", fredAccess(s.Dir, "otheronly", true))
	testkit.WaitFor(t, 15*time.Second, "the groups of the changed dreader.access", func() bool {
		return slices.Equal(tryLoginList(t, s), []string{"e2e.other"})
	})
	wantAccessCacheHeaders(t, s.Dir, counts, groupsB)

	// a start whose rebuild fails loads the valid files that are there
	s.Proc.Stop()
	bad := filepath.Join(s.Dir, "dreader.access")
	s.WriteFile(t, "dreader.access", fredAccess(s.Dir, "otheronly", true)+"bogusoption yes\n")
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(bad, old, old); err != nil {
		t.Fatal(err)
	}
	restartReader(t, s)
	testkit.WaitFor(t, 10*time.Second, "the refused dreader.access in the log", func() bool {
		return strings.Contains(generalLog(s), "Errors in dreader.access file - not updating")
	})
	if got := loginList(t, s); !slices.Equal(got, []string{"e2e.other"}) {
		t.Errorf("after a start whose rebuild failed: groups %q, want those of the last good dreader.access [e2e.other]", got)
	}
	if strings.Contains(generalLog(s), "written by another build") {
		t.Errorf("the files this build wrote were refused:\n%s", generalLog(s))
	}
}

// plantOtherBuild replaces the five access cache files in dir with the files of another build
// that hold the same rules: how, the name of the file whose refusal is logged, and why.
type plantOtherBuild struct {
	name  string
	plant func(t *testing.T, dir string) (file, why string)
}

// stripHeaders writes the records of each file without the header, as builds before D-393
// wrote them, with grow bytes of zeros behind each AuthDef (an older AuthDef with another
// field): the records of an older dreaderd.
func stripHeaders(t *testing.T, dir string, grow int) {
	t.Helper()
	for _, name := range accessCacheFiles {
		path := filepath.Join(dir, name)
		_, body, _ := readAccessCache(t, path)
		if name == "cache.authdef" && grow > 0 {
			if len(body)%authDefSize != 0 {
				t.Fatalf("cache.authdef: %d bytes of records, not whole AuthDefs of %d bytes", len(body), authDefSize)
			}
			var b []byte
			for off := 0; off < len(body); off += authDefSize {
				b = append(b, body[off:off+authDefSize]...)
				b = append(b, make([]byte, grow)...)
			}
			body = b
		}
		replaceFile(t, path, body)
	}
}

var otherBuilds = []plantOtherBuild{
	// the files of an older dreaderd whose records have this build's layout: no header
	{"older build, same records", func(t *testing.T, dir string) (string, string) {
		stripHeaders(t, dir, 0)
		return "cache.vserverdef", "no header"
	}},
	// an older AuthDef had 256 bytes more: read with ours, the second authdef ("byfile") is
	// not found, and DEFAULT (no login) is used
	{"older build, larger AuthDef", func(t *testing.T, dir string) (string, string) {
		stripHeaders(t, dir, 256)
		return "cache.vserverdef", "no header"
	}},
	// a build with a header and a ReaderDef 8 bytes smaller
	{"other build's header, smaller ReaderDef", func(t *testing.T, dir string) (string, string) {
		path := filepath.Join(dir, "cache.readerdef")
		h, body, ok := readAccessCache(t, path)
		rec := int(h.RecordSize)
		if !ok {
			rec = len(body) / 2 // DEFAULT and userfile
		}
		b := accessCacheHeaderBytes(4, uint32(rec-8), proxyFromSize)
		for off := 0; off+rec <= len(body); off += rec {
			b = append(b, body[off:off+rec-8]...)
		}
		replaceFile(t, path, b)
		return "cache.readerdef", fmt.Sprintf("kind 4, 64-byte header, %d-byte records, %d-byte parts; this build 4, 64, %d, %d",
			rec-8, proxyFromSize, rec, proxyFromSize)
	}},
	// the files of the build before D-427 (main 96b09602): format 1, a Vserver whose cluster
	// name, host name, postpath and newsadmin had 64 bytes each (768 bytes less), the rest as
	// now (format 1 files of builds before D-436 also have other record sizes)
	{"format 1, Vserver with 64-byte host names", func(t *testing.T, dir string) (string, string) {
		plantFormat1(t, dir)
		return "cache.vserverdef", fmt.Sprintf("format 1, this build %d", accessCacheVersion)
	}},
	// the files of the build before D-428 (main 1766dcec): format 2 and the same record sizes,
	// but its ReaderDef held 0 for a maxconnperhost not set, which this build reads as no limit
	// (it writes -1 there, for the default of 20). The records here are this build's: the
	// header alone must refuse them.
	{"format 2, maxconnperhost not set stored as 0", func(t *testing.T, dir string) (string, string) {
		for i, name := range accessCacheFiles {
			path := filepath.Join(dir, name)
			h, body, ok := readAccessCache(t, path)
			if !ok {
				t.Fatalf("%s: no access cache header", name)
			}
			replaceFile(t, path, append(accessCacheHeaderVersion(2, uint32(i+1), h.RecordSize, h.PartSize), body...))
		}
		return "cache.vserverdef", fmt.Sprintf("format 2, this build %d", accessCacheVersion)
	}},
}

// vserverHostFields are the offsets of vs_ClusterName, vs_HostName, vs_PostPath and
// vs_NewsAdm in a Vserver (after vs_Name, 128 bytes): 256 bytes each now, 64 in format 1.
var vserverHostFields = []int{128, 128 + 256, 128 + 2*256, 128 + 3*256}

// plantFormat1 rewrites the five access cache files in dir as the build before D-427 wrote
// them for the same rules: a format 1 header, and Vserver records with the four host names in
// 64 bytes each (the names here are short) and the rest of the record after them unchanged.
func plantFormat1(t *testing.T, dir string) {
	t.Helper()
	for i, name := range accessCacheFiles {
		path := filepath.Join(dir, name)
		h, body, ok := readAccessCache(t, path)
		if !ok || h.Version != accessCacheVersion {
			t.Fatalf("%s: header %+v (ok %v), want format %d", name, h, ok, accessCacheVersion)
		}
		rec := h.RecordSize
		if name == "cache.vserverdef" {
			const grow = 4 * (256 - 64)
			newRec := int(h.RecordSize)
			var b []byte
			for off := 0; off+newRec <= len(body); off += newRec {
				r := body[off : off+newRec]
				old := slices.Clone(r[:128])
				for _, f := range vserverHostFields {
					if j := bytes.IndexByte(r[f:f+256], 0); j < 0 || j > 63 {
						t.Fatalf("cache.vserverdef: a host name field at %d does not fit 64 bytes", f)
					}
					old = append(old, r[f:f+64]...)
				}
				old = append(old, r[128+4*256:]...)
				b = append(b, old...)
			}
			rec = uint32(newRec - grow)
			body = b
		}
		replaceFile(t, path, append(accessCacheHeaderVersion(1, uint32(i+1), rec, h.PartSize), body...))
	}
}

// accessCacheRefusal is the reply to a client while no access cache is loaded (an empty map:
// no vserverdef, so no host name). The main process sends it as it is (main.c), a reader
// process with a period at the end (reader.c); which one a client meets depends on timing.
const accessCacheRefusal = "502 : Access denied to your node"

// isAccessCacheRefusal reports whether the reply g (without its line end) is
// accessCacheRefusal, with or without one period at the end.
func isAccessCacheRefusal(g string) bool {
	return g == accessCacheRefusal || g == accessCacheRefusal+"."
}

// TestAccessCacheOtherBuildRefused (D-393): after an upgrade, the start-up rebuild fails (an
// unknown option in dreader.access) and the access cache files of another build are there.
// They must not be read: the refusal is logged (once per process, naming the file and why),
// and clients are refused (accessCacheRefusal); dreaderd builds the cache from dreader.access
// once more, which fails again. Once dreader.access is fixed, the cache is built (with the
// header), and the client needs the login again. **Fails** on 5c613306: the files are read; with
// the larger AuthDef the client reads without a login (GROUP 211).
func TestAccessCacheOtherBuildRefused(t *testing.T) {
	for _, ob := range otherBuilds {
		t.Run(strings.NewReplacer(" ", "_", ",", "", "'", "").Replace(ob.name), func(t *testing.T) {
			s := loginSite(t)
			s.Proc.Stop()
			file, why := ob.plant(t, s.Dir)
			good := fredAccess(s.Dir, "testonly", false)
			s.WriteFile(t, "dreader.access", good+"bogusoption yes\n")
			old := time.Now().Add(-10 * time.Second)
			if err := os.Chtimes(filepath.Join(s.Dir, "dreader.access"), old, old); err != nil {
				t.Fatal(err)
			}
			restartReader(t, s)

			for i := 0; i < 3; i++ {
				g := strings.TrimSpace(waitGreeting(s.Addr, 10*time.Second))
				if isAccessCacheRefusal(g) {
					continue
				}
				what := ""
				if strings.HasPrefix(g, "20") {
					c := s.Reader(t)
					code, line, _ := c.TryCmd("GROUP e2e.test")
					c.Close()
					what = fmt.Sprintf("; GROUP e2e.test without a login: %d %s", code, line)
				}
				t.Fatalf("client %d with the files of another build: %q%s, want %q (with or without a period)", i, g, what, accessCacheRefusal)
			}
			line := "access cache " + filepath.Join(s.Dir, file) + " was written by another build of dreaderd (" + why +
				"), not used: clients are refused until it is built from dreader.access again"
			var log string
			testkit.WaitFor(t, 15*time.Second, "the refusal and the rebuild that fails again", func() bool {
				readerGreeting(s.Addr) // a connection: the main process looks at dreader.access
				log = generalLog(s)
				at := strings.Index(log, line)
				return at >= 0 && strings.Contains(log[at:], "Errors in dreader.access file - not updating")
			})
			n := strings.Count(log, line)
			if n > 3 {
				t.Errorf("the refusal is logged %d times, want once per process (main, DNS worker, reader)", n)
			}
			if g := strings.TrimSpace(readerGreeting(s.Addr)); !isAccessCacheRefusal(g) {
				t.Errorf("after the failed rebuild: %q, want %q (with or without a period)", g, accessCacheRefusal)
			}

			s.WriteFile(t, "dreader.access", good)
			testkit.WaitFor(t, 15*time.Second, "service once dreader.access is fixed", func() bool {
				return strings.HasPrefix(readerGreeting(s.Addr), "201") // read, no post
			})
			if got := loginList(t, s); !slices.Equal(got, []string{"e2e.test"}) {
				t.Errorf("after the fix: groups %q, want [e2e.test]", got)
			}
			wantAccessCacheHeaders(t, s.Dir, map[string]int{"cache.vserverdef": 1, "cache.authdef": 2,
				"cache.readerdef": 2, "cache.readeraccess": 1}, "DEFAULT\x001\x00*\x00testonly\x001\x00e2e.test\x00")
			if n2 := strings.Count(generalLog(s), line); n2 != n {
				t.Errorf("the refusal was logged again after the wait (%d, then %d times)", n, n2)
			}
		})
	}
}

// TestAccessCacheOtherBuildReplaced (D-393): while dreaderd runs, the five files are replaced
// by those of an older build (no header, a larger AuthDef) with a new stamp, as an install by
// an older dreaderd would leave them; dreader.access is valid. The processes keep the access
// cache they have (GROUP still needs the login), log the refusal, and the main process builds
// the cache from dreader.access again, without a change of the file. **Fails** on 5c613306:
// the files are loaded, the authdef of the readerdef is not found, and GROUP gets 211 without
// a login.
func TestAccessCacheOtherBuildReplaced(t *testing.T) {
	s := loginSite(t)
	stripHeaders(t, s.Dir, 256)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(s.Dir, ".accesslock"), future, future); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		c := s.Reader(t)
		code, line, err := c.TryCmd("GROUP e2e.test")
		c.Close()
		if err != nil || code != 480 {
			t.Fatalf("GROUP e2e.test without a login, with the files of an older build: %d %s %v, want 480", code, line, err)
		}
	}
	line := "access cache " + filepath.Join(s.Dir, "cache.vserverdef") +
		" was written by another build of dreaderd (no header), not used: keeping the one loaded"
	testkit.WaitFor(t, 20*time.Second, "the refusal and a new access cache with the header", func() bool {
		readerGreeting(s.Addr)
		if !strings.Contains(generalLog(s), line) {
			return false
		}
		for _, name := range accessCacheFiles {
			if _, _, ok := readAccessCache(t, filepath.Join(s.Dir, name)); !ok {
				return false
			}
		}
		return true
	})
	if got := loginList(t, s); !slices.Equal(got, []string{"e2e.test"}) {
		t.Errorf("after the rebuild: groups %q, want [e2e.test]", got)
	}
	if n := strings.Count(generalLog(s), line); n > 3 {
		t.Errorf("the refusal is logged %d times, want once per process (main, DNS worker, reader)", n)
	}
}
