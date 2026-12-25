package e2e

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// compressSite is a reader with 12 articles in e2e.test, in four data files of up to four.
// dreaderd is stopped. The first data file is a day old, so it is the only one that -z may
// compress. It returns the path of that file, its contents and the OVER rows.
func compressSite(t *testing.T, layout string) (s *Site, data string, raw []byte, rows []string) {
	t.Helper()
	const articles = 12
	_, spool := spoolStore(t)
	s = NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Config: map[string]string{"readergrouphash": layout},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4:F1:Z1\n"},
	})
	expiryFeed(t, s, "e2e.test", articles)
	if rows = readOver(t, s, "e2e.test", articles); len(rows) != articles {
		t.Fatalf("before compression: OVER returned %d rows, want %d", len(rows), articles)
	}
	s.Proc.Stop()
	name := map[string]string{"crc": "data.0.*", "md5-32/32": "*.d.32.0", "hierarchy": "d.0.e2e.test"}[layout]
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	var found []string
	for _, dir := range []string{"*", "*/*"} {
		m, err := filepath.Glob(filepath.Join(home, dir, name))
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, m...)
	}
	if len(found) != 1 {
		t.Fatalf("first data file %s: found %q, want one", name, found)
	}
	data = found[0]
	raw, err := os.ReadFile(data)
	if err != nil || len(raw) == 0 {
		t.Fatalf("first data file: %d bytes, %v", len(raw), err)
	}
	ageFile(t, data)
	return s, data, raw, rows
}

func ageFile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// checkCompressed: data exists only as .gz, with the contents raw, OVER gives rows, and STAT
// finds article 1, which is in that file, by its number.
func checkCompressed(t *testing.T, s *Site, data string, raw []byte, rows []string) {
	t.Helper()
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Errorf("the plain data file is still there: %v", err)
	}
	if z, err := os.ReadFile(data + ".gz"); err != nil {
		t.Errorf("no compressed data file: %v", err)
	} else if zr, err := gzip.NewReader(bytes.NewReader(z)); err != nil {
		t.Errorf("compressed data file: %v", err)
	} else if got, err := io.ReadAll(zr); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("the compressed data file does not hold the data of before (%v)", err)
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", len(rows)); !slices.Equal(got, rows) {
		t.Errorf("OVER changed:\nbefore %q\nafter  %q", rows, got)
	}
	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	if code, line := c.Cmd("STAT 1"); code != 223 {
		t.Errorf("STAT 1: %q, want 223", line)
	}
	c.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
}

// TestDexpireoverCompressBesideExpiry (D-593): a second dexpireover runs while the first one
// compresses. Setup: compressSite() in three layouts. A preloaded rename() holds
// `dexpireover -y -z -v` just before it gives the compressed file its name; `dexpireover -y -v`
// and `dexpireover -y -z -v` run meanwhile. Expected: both exit 0 and leave the temporary file as
// it is; the first run then compresses the file and exits 0, and OVER is as before. Then the
// temporary file is put back as an abandoned one: the next run removes it.
func TestDexpireoverCompressBesideExpiry(t *testing.T) {
	shim := preloadShim(t, "hold-gzip-rename", interruptOverviewRename)
	for _, layout := range []string{"crc", "md5-32/32", "hierarchy"} {
		t.Run(layout, func(t *testing.T) {
			s, data, raw, rows := compressSite(t, layout)
			temp := filepath.Join(filepath.Dir(data), "."+filepath.Base(data)+".gz")
			resume := pauseOverviewRename(t, s, shim, filepath.Base(data)+".gz", "-y", "-z", "-v")
			staged, err := os.ReadFile(temp)
			if err != nil {
				t.Fatalf("temporary file of the held run: %v", err)
			}
			for _, args := range [][]string{{"-y", "-v"}, {"-y", "-z", "-v"}} {
				out, err := s.TryRun("dexpireover", args...)
				if err != nil {
					t.Errorf("dexpireover %q beside a compression: %v\n%s", args, err, out)
				}
				if got, err := os.ReadFile(temp); err != nil || !bytes.Equal(got, staged) {
					t.Errorf("dexpireover %q removed or changed the temporary file of the first run (%v)\n%s", args, err, out)
				}
			}
			out, err := resume()
			if err != nil || !strings.Contains(out, "Compressed 1 files") {
				t.Errorf("compression beside a second run: %v\n%s", err, out)
			}
			checkCompressed(t, s, data, raw, rows)

			writeOver(t, temp, staged)
			out = s.Run(t, "dexpireover", "-y", "-v")
			if _, err := os.Lstat(temp); !os.IsNotExist(err) {
				t.Errorf("an abandoned temporary file stays (%v)\n%s", err, out)
			}
		})
	}
}

// holdMissingOpen: the first open() of the file OVERVIEW_RENAME_TARGET that finds no file, or opens
// it for writing too, waits, before it returns, for OVERVIEW_RENAME_RELEASE (see pauseOverviewRename()).
const holdMissingOpen = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

typedef int (*open_fn)(const char *, int, ...);

static int
hold_open(const char *name, const char *path, int flags, mode_t mode)
{
    open_fn real = (open_fn)dlsym(RTLD_NEXT, name);
    const char *base = strrchr(path, '/');
    const char *target = getenv("OVERVIEW_RENAME_TARGET");
    const char *ready = getenv("OVERVIEW_RENAME_READY");
    const char *release = getenv("OVERVIEW_RENAME_RELEASE");
    int fd = real(path, flags, mode), e = errno, mark, n;

    if ((fd < 0 ? e == ENOENT : (flags & O_ACCMODE) == O_RDWR) && target && ready && release &&
        strcmp(base ? base + 1 : path, target) == 0 &&
        (mark = real(ready, O_CREAT|O_EXCL|O_WRONLY, 0600)) >= 0) {
        close(mark);
        for (n = 0; n < 6000 && access(release, F_OK) != 0; ++n)
            usleep(10000);
    }
    errno = e;
    return fd;
}

#define HOLD(name) \
int \
name(const char *path, int flags, ...) \
{ \
    mode_t mode = 0; \
    va_list ap; \
 \
    if (flags & O_CREAT) { \
        va_start(ap, flags); \
        mode = (mode_t)va_arg(ap, int); \
        va_end(ap); \
    } \
    return hold_open(#name, path, flags, mode); \
}
HOLD(open)
#if defined(__linux__) && !defined(open64)
HOLD(open64)
#endif
`

// TestDexpireoverCleanupNextCompression (D-593): the clean-up of a run without -z must not take the
// temporary file of a new compression for the one that it has found. Setup: compressSite(). A
// temporary file is there and no plain file (put in place by hand; a single -z does not leave
// this, it renames the temporary file first); a preloaded open() holds `dexpireover -y -v` right after it found no plain
// file. Then the first temporary file goes away, the plain file is back (a late article makes
// dreaderd write it again), and a second `dexpireover -y -z -v` is held just before it gives its
// compressed file the final name. Expected: the clean-up exits 0 and leaves the temporary file of
// the second -z as it is, and that run compresses the file and exits 0.
func TestDexpireoverCleanupNextCompression(t *testing.T) {
	s, data, raw, rows := compressSite(t, "crc")
	temp := filepath.Join(filepath.Dir(data), "."+filepath.Base(data)+".gz")
	parked, first := filepath.Join(s.Dir, "parked"), filepath.Join(s.Dir, "first.gz")
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	writeOver(t, temp, gzipBytes(raw))
	move(data, parked)
	cleanup := pauseOverviewRename(t, s, preloadShim(t, "hold-missing-open", holdMissingOpen), filepath.Base(data), "-y", "-v")
	move(temp, first)
	move(parked, data)
	second := pauseOverviewRename(t, s, preloadShim(t, "hold-second-rename", interruptOverviewRename), filepath.Base(data)+".gz", "-y", "-z", "-v")
	staged, err := os.ReadFile(temp)
	if err != nil {
		t.Fatalf("temporary file of the second compression: %v", err)
	}
	out, err := cleanup()
	if err != nil {
		t.Errorf("dexpireover -y -v: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(temp); err != nil || !bytes.Equal(got, staged) {
		t.Errorf("the clean-up removed or changed the temporary file of the second compression (%v)\n%s", err, out)
	}
	if out, err := second(); err != nil || !strings.Contains(out, "Compressed 1 files") {
		t.Errorf("second compression: %v\n%s", err, out)
	}
	checkCompressed(t, s, data, raw, rows)
}

// TestDexpireoverCompressLargeFile (D-625): dreaderd and -R refuse a .gz with more than 64 MiB of
// data, so -z leaves such a file plain. Setup: compressSite(), the first data file made longer
// with zero bytes that no row uses, first to 64 MiB and one byte, then to 64 MiB. Expected of
// `dexpireover -y -z -v`: "not eligible for compression: over 64 MiB", the file stays and OVER gives
// the same rows; with 64 MiB it is compressed and OVER gives the same rows.
func TestDexpireoverCompressLargeFile(t *testing.T) {
	s, data, raw, rows := compressSite(t, "crc")
	grow := func(size int64) {
		t.Helper()
		if err := os.Truncate(data, size); err != nil {
			t.Fatal(err)
		}
		ageFile(t, data)
	}
	grow(64<<20 + 1)
	if out := s.Run(t, "dexpireover", "-y", "-z", "-v"); !strings.Contains(out, "not eligible for compression: over 64 MiB") {
		t.Errorf("a data file over 64 MiB:\n%s", out)
	}
	if _, err := os.Lstat(data + ".gz"); !os.IsNotExist(err) {
		t.Errorf("a data file over 64 MiB was compressed (%v)", err)
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", len(rows)); !slices.Equal(got, rows) {
		t.Errorf("OVER changed:\nbefore %q\nafter  %q", rows, got)
	}
	s.Proc.Stop()
	if got, err := os.ReadFile(data); err != nil || len(got) != 64<<20+1 || !bytes.HasPrefix(got, raw) {
		t.Errorf("the plain file over 64 MiB was changed: %d bytes (%v)", len(got), err)
	}
	grow(64 << 20)
	s.Run(t, "dexpireover", "-y", "-z", "-v")
	checkCompressed(t, s, data, append(raw, make([]byte, 64<<20-len(raw))...), rows)
}

// TestDexpireoverCompressGrownFile (D-625): a late article takes a data file over 64 MiB after -z has
// looked at its size. Setup: Xref slave, articles 100 to 111 without 102, the file of 100 to 103 made
// 64 MiB long. A preloaded open() holds `dexpireover -y -z -v` before it locks that file; 102 comes in.
// Expected: exit 0, nothing compressed, the plain file stays and OVER lists all twelve.
func TestDexpireoverCompressGrownFile(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxrefslavehost": PathHost, "readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e4:F1:Z1\n"}})
	ids := make([]string, 12)
	feed := func(numbers ...int) {
		p := s.dialFrom(t, PeerIP)
		for _, i := range numbers {
			ids[i] = msgID(t)
			overviewLateIhave(t, p, ids[i], overviewLateXref(ids[i], "e2e.test", 100+i))
		}
	}
	feed(0, 1, 3, 4, 5, 6, 7, 8, 9, 10, 11)
	s.Proc.Stop()
	data := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "d.100.e2e.test")
	if err := os.Truncate(data, 64<<20); err != nil {
		t.Fatal(err)
	}
	ageFile(t, data)
	restartReader(t, s)
	resume := pauseOverviewRename(t, s, preloadShim(t, "hold-data-open", holdMissingOpen), filepath.Base(data), "-y", "-z", "-v")
	feed(2)
	out, err := resume()
	if err != nil || !strings.Contains(out, "not eligible for compression: over 64 MiB") || strings.Contains(out, "Compressed 1 files") {
		t.Errorf("a data file that grew over 64 MiB: %v\n%s", err, out)
	}
	fi, err := os.Stat(data)
	if _, gz := os.Lstat(data + ".gz"); err != nil || fi.Size() <= 64<<20 || !os.IsNotExist(gz) {
		t.Errorf("the plain file is gone or did not grow (%v), or was compressed (%v)", err, gz)
	}
	restartReader(t, s)
	_, over := overviewLateOver(t, s, "e2e.test", 100, 111)
	if missing, n := overviewLateMissing(over, 100, ids); n != 0 {
		t.Errorf("OVER does not list %s", missing)
	}
}

// TestDexpireoverCompressAfterInterrupt (D-594): `dexpireover -z` is stopped after it gave the
// compressed file its name and before it removed the plain one. Setup: compressSite(); a
// preloaded rename() ends `dexpireover -y -z -v` right after it renamed the compressed file, so
// both files are there. In three layouts; with crc and hierarchy the data file has 70000 more
// bytes that no row uses, so that the two files are compared in more than one part of 32768 bytes.
// First the compressed file is replaced by others in turn: a gzip file of other data, one that
// differs in the last byte only, one with less data, one with more, one cut in the middle, one cut
// in its trailer, one with a wrong checksum, and the plain data not compressed. Expected with each:
// `dexpireover -y -z -v` says "Unable to compress", exits 1 and changes neither file. With a whole
// gzip file of the data whose size is a multiple of 8192 (zlib's read buffer; a comment in the gzip
// header fills it up), with one that has more bytes behind its end, and with the file of the
// stopped run: `-y -z -n` says "1 files would be compressed" and exits 0, `-y -z -v` compresses the
// block again (so nothing of the old file stays) and exits 0, the plain file is gone and OVER is as
// before. Last, both files with different data and `dexpireover -a -y -R`: the .gz is gone and OVER
// is as before.
func TestDexpireoverCompressAfterInterrupt(t *testing.T) {
	shim := preloadShim(t, "stop-after-gzip-rename",
		strings.Replace(interruptOverviewRename, "_exit(77)", "_exit(real_rename(from, to) == 0 ? 77 : 78)", 1))
	for layout, more := range map[string]int{"crc": 70000, "md5-32/32": 0, "hierarchy": 70000} {
		t.Run(layout, func(t *testing.T) {
			compressAfterInterrupt(t, shim, layout, more)
		})
	}
}

func compressAfterInterrupt(t *testing.T, shim, layout string, more int) {
	s, data, raw, rows := compressSite(t, layout)
	if more > 0 {
		tail := make([]byte, more)
		rand.New(rand.NewSource(1)).Read(tail) // stays large in the .gz too
		raw = append(raw, tail...)
		writeOver(t, data, raw)
		ageFile(t, data)
	}
	out, err := runWith(t, s, "", []string{lockFaultEnv(shim), "OVERVIEW_RENAME_TARGET=" + filepath.Base(data) + ".gz"},
		"dexpireover", "-y", "-z", "-v")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 77 {
		t.Fatalf("compression was not stopped after the rename: %v\n%s", err, out)
	}
	left, err := os.ReadFile(data + ".gz")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(data); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("the plain file of the stopped run: %v", err)
	}

	other := bytes.Clone(raw)
	other[len(other)/2] ^= 1
	last := bytes.Clone(raw)
	last[len(last)-1] ^= 1
	badSum := bytes.Clone(left)
	badSum[len(badSum)-8] ^= 1
	for _, c := range []struct {
		name string
		gz   []byte
	}{
		{"other data", gzipBytes(other)},
		{"another last byte", gzipBytes(last)},
		{"less data", gzipBytes(raw[:len(raw)-1])},
		{"more data", gzipBytes(append(bytes.Clone(raw), 0))},
		{"cut in the middle", left[:len(left)*3/4]},
		{"cut in the trailer", left[:len(left)-4]},
		{"wrong checksum", badSum},
		{"not compressed", raw},
	} {
		writeOver(t, data+".gz", c.gz)
		out, err := s.TryRun("dexpireover", "-y", "-z", "-v")
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(out, "Unable to compress "+data) {
			t.Errorf("%s at the compressed name: want exit 1 and \"Unable to compress\", got %v\n%s", c.name, err, out)
		}
		if got, err := os.ReadFile(data + ".gz"); err != nil || !bytes.Equal(got, c.gz) {
			t.Errorf("%s at the compressed name was changed (%v)", c.name, err)
		}
		if got, err := os.ReadFile(data); err != nil || !bytes.Equal(got, raw) {
			t.Errorf("%s at the compressed name: the plain file was changed (%v)", c.name, err)
		}
	}

	var full bytes.Buffer
	w := gzip.NewWriter(&full)
	w.Comment = strings.Repeat("c", 8191-len(gzipBytes(raw))%8192) // and its NUL
	w.Write(raw)
	w.Close()
	if full.Len()%8192 != 0 {
		t.Fatalf("test setup: a .gz of %d bytes, want a multiple of 8192", full.Len())
	}
	junk := append(bytes.Clone(left), "junk"...)
	for _, gz := range [][]byte{full.Bytes(), junk, left} {
		writeOver(t, data, raw)
		ageFile(t, data)
		writeOver(t, data+".gz", gz)
		out, err = s.TryRun("dexpireover", "-y", "-z", "-n")
		if err != nil || strings.Contains(out, "Unable to compress") || !strings.Contains(out, "1 files would be compressed") {
			t.Errorf("dexpireover -z -n after a stopped run, .gz of %d bytes: %v\n%s", len(gz), err, out)
		}
		out, err = s.TryRun("dexpireover", "-y", "-z", "-v")
		if err != nil || !strings.Contains(out, "Compressed 1 files") {
			t.Errorf("dexpireover -z after a stopped run, .gz of %d bytes: %v\n%s", len(gz), err, out)
		}
		checkCompressed(t, s, data, raw, rows)
	}

	writeOver(t, data, raw)
	writeOver(t, data+".gz", gzipBytes(last))
	if out, err := s.TryRun("dexpireover", "-a", "-y", "-R"); err != nil {
		t.Errorf("dexpireover -a -R with both files: %v\n%s", err, out)
	}
	if _, err := os.Lstat(data + ".gz"); !os.IsNotExist(err) {
		t.Errorf("dexpireover -a -R left the compressed file: %v", err)
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", len(rows)); !slices.Equal(got, rows) {
		t.Errorf("OVER changed by dexpireover -a -R:\nbefore %q\nafter  %q", rows, got)
	}
}

// TestDexpireoverCompressShortFile (D-625): a data file under 256 bytes is compressed and read
// again. Setup: a reader with two articles per data file (e2) and five articles with few and short
// headers in e2e.test. The first data file holds only article 1, as there is no article 0; it is a
// day old, dreaderd is stopped, and the test checks that the file is under 256 bytes.
// `dexpireover -y -z -v` compresses it, first made longer to 255 and to 256 bytes with bytes that
// no row uses, then as it was. Expected each time: OVER gives the same five rows as before, and
// STAT 1 gets 223; then `dexpireover -a -R -v` exits 0, the file is plain again, and OVER still
// gives the same rows.
func TestDexpireoverCompressShortFile(t *testing.T) {
	const articles = 5
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:e2:F1:Z1\n"},
	})
	p := s.dialFrom(t, PeerIP)
	for i := range articles {
		id := "<" + strconv.Itoa(i+1) + "@short.test>"
		expiryIhave(t, p, id, newArticle(id, "e2e.test", "short", "body"))
	}
	p.ExpectCmd(205, "QUIT")
	rows := readOver(t, s, "e2e.test", articles)
	if len(rows) != articles {
		t.Fatalf("before compression: OVER returned %d rows, want %d", len(rows), articles)
	}
	s.Proc.Stop()
	found, err := filepath.Glob(filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "*", "data.0.*"))
	if err != nil || len(found) != 1 {
		t.Fatalf("first data file: found %q, want one (%v)", found, err)
	}
	data := found[0]
	raw, err := os.ReadFile(data)
	if err != nil || len(raw) == 0 || len(raw) >= 256 {
		t.Fatalf("first data file: %d bytes, want 1 to 255 (%v)", len(raw), err)
	}
	for _, size := range []int{255, 256, len(raw)} {
		if err := os.Remove(data + ".gz"); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		want := append(bytes.Clone(raw), make([]byte, size-len(raw))...)
		writeOver(t, data, want)
		ageFile(t, data)
		expireOver(t, s, "-y", "-z", "-v")
		checkCompressed(t, s, data, want, rows)
	}

	expireOver(t, s, "-a", "-R", "-v")
	if got, err := os.ReadFile(data); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("the data file after -R does not hold the data of before (%v)", err)
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", articles); !slices.Equal(got, rows) {
		t.Errorf("OVER changed after -R:\nbefore %q\nafter  %q", rows, got)
	}
}
