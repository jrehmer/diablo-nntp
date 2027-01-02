package e2e

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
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

// overRow is one 32-byte article record of an over file: article no, its overview line of size
// bytes at pos in the data file.
func overRow(no, pos, size int32) []byte {
	b := make([]byte, 32)
	o := binary.NativeEndian
	o.PutUint32(b[0:], uint32(no))
	o.PutUint32(b[4:], uint32(pos))
	o.PutUint32(b[8:], uint32(size))
	o.PutUint32(b[12:], 0x952a1fae)
	o.PutUint32(b[16:], 0x54dcbdde)
	o.PutUint32(b[20:], 1000)
	o.PutUint32(b[24:], uint32(time.Now().Unix()))
	return b
}

// dreadoverCode runs dreadover and returns its standard output, standard error and exit status.
func dreadoverCode(t *testing.T, s *Site, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.Bin, "dreadover"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.Exited()) {
		t.Fatalf("dreadover %s: %v\n%s%s", strings.Join(args, " "), err, o.String(), e.String())
	}
	return o.String(), e.String(), cmd.ProcessState.ExitCode()
}

// gzGoneSource is an LD_PRELOAD shim: dreaderd restores an overview data file for a late article. A
// file whose name ends in .gz loses its name as soon as it is open; or, when there is a file
// <name without .gz>.restored, that gets its plain name and the .gz is removed just before the .gz
// is opened.
const gzGoneSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

static void
restore(const char *gz, size_t n)
{
    char plain[4096], from[4096];

    snprintf(plain, sizeof(plain), "%.*s", (int)(n - 3), gz);
    snprintf(from, sizeof(from), "%s.restored", plain);
    if (rename(from, plain) == 0)
	unlink(gz);
}

#define SHIM(NAME, REAL)							\
int										\
NAME(const char *path, int flags, ...)						\
{										\
    size_t n = strlen(path);							\
    int isGz = (n > 3 && strcmp(path + n - 3, ".gz") == 0);			\
    mode_t mode = 0;								\
    va_list ap;									\
    int fd;									\
										\
    if (flags & O_CREAT) {							\
	va_start(ap, flags);							\
	mode = (mode_t)va_arg(ap, int);						\
	va_end(ap);								\
    }										\
    if (isGz)									\
	restore(path, n);							\
    fd = ((int (*)(const char *, int, ...))dlsym(RTLD_NEXT, REAL))(path, flags, mode);	\
    if (fd >= 0 && isGz)								\
	unlink(path);								\
    return(fd);									\
}

SHIM(open, "open")
#if defined(__linux__) && !defined(open64)	/* musl: a macro for open */
SHIM(open64, "open64")
#endif
`

// TestDreadoverGzipCutInTrailer (D-359 f): a compressed overview data file that is cut off in its
// gzip trailer (CRC32 and ISIZE, 8 bytes), so that every overview line in it is still whole.
//
// Input: e2e.test with the articles 1 and 2, compressed by `dexpireover -z`; the line of article 2,
// the last one, is short or has more than 50 KB (zlib decodes that one straight into dreadover's buffer).
// `dreadover -v` of each article with the whole .gz, with a whole .gz of the same lines whose size
// is a multiple of 8192 (zlib's read buffer; a comment in the gzip header fills it up; also when its name goes away once it is open), and with 1 to
// 8 bytes cut off the end of the first.
// Expected: with a whole file both lines, nothing on standard error and exit 0. With a cut file
// the same standard output; for article 2 "Cannot read overview data: <path>.gz: unexpected end of
// file" on standard error and exit 1; for article 1, which is not the last line, nothing and
// exit 0. **Fails** on main 84000688: nothing is reported for article 2 and the exit status is 0.
func TestDreadoverGzipCutInTrailer(t *testing.T) {
	rnd := rand.New(rand.NewSource(359))
	long := make([]byte, 20000)
	rnd.Read(long)
	for _, tc := range []struct{ name, note string }{
		{"short", "some header text"},
		{"long", strings.Repeat("x", 100) + strconv.QuoteToASCII(string(long))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
			s.WriteFile(t, "dexpire.ctl", "e2e.*:x30:Z0:F0\n")
			rec := []string{
				"Subject: cut 1\r\nMessage-ID: <cut1@example.com>\r\n",
				"Subject: cut 2\r\nMessage-ID: <cut2@example.com>\r\nX-Note: " + tc.note + "\r\n",
			}
			index := append(overHead("e2e.test"), make([]byte, 1000*32)...)
			slots := index[len(overHead("e2e.test")):]
			copy(slots[1*32:], overRow(1, 0, int32(len(rec[0]))))
			copy(slots[2*32:], overRow(2, int32(len(rec[0])+1), int32(len(rec[1]))))
			writeOver(t, filepath.Join(home, "e2e", "o.0.e2e.test"), index)
			data := filepath.Join(home, "e2e", "d.0.e2e.test")
			writeOver(t, data, []byte(rec[0]+"\x00"+rec[1]+"\x00"))
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(data, old, old); err != nil {
				t.Fatal(err)
			}
			if out := s.Run(t, "dexpireover", "-a", "-z", "-v"); !strings.Contains(out, "Compressed 1 files") {
				t.Fatalf("test setup: dexpireover -z did not compress the data file:\n%s", out)
			}
			gz, err := os.ReadFile(data + ".gz")
			if err != nil {
				t.Fatal(err)
			}

			var whole [2]string
			for i := range rec {
				out, errOut, code := dreadoverCode(t, s, "-v", "e2e.test:"+strconv.Itoa(i+1))
				if !strings.Contains(out, "\n"+rec[i]+"-----") || errOut != "" || code != 0 {
					t.Fatalf("whole .gz, article %d: exit %d, standard error %q, want the line and 0:\n%.2000s", i+1, code, errOut, out)
				}
				whole[i] = out
			}
			var z bytes.Buffer
			raw := []byte(rec[0] + "\x00" + rec[1] + "\x00")
			w := gzip.NewWriter(&z)
			w.Comment = strings.Repeat("c", 8191-len(gzipBytes(raw))%8192) // and its NUL
			w.Write(raw)
			w.Close()
			if z.Len()%8192 != 0 {
				t.Fatalf("test setup: a .gz of %d bytes, want a multiple of 8192", z.Len())
			}
			writeOver(t, data+".gz", z.Bytes())
			for i := range rec {
				out, errOut, code := dreadoverCode(t, s, "-v", "e2e.test:"+strconv.Itoa(i+1))
				if out != whole[i] || errOut != "" || code != 0 {
					t.Errorf("whole .gz of %d bytes, article %d: exit %d, standard error %q, want the line and 0:\n%.2000s", z.Len(), i+1, code, errOut, out)
				}
			}
			t.Run("name goes away", func(t *testing.T) {
				env := s.Env
				s.Env = append(slices.Clone(env), lockFaultEnv(preloadShim(t, "gzgone", gzGoneSource)))
				out, errOut, code := dreadoverCode(t, s, "-v", "e2e.test:2")
				s.Env = env
				if out != whole[1] || errOut != "" || code != 0 {
					t.Errorf("whole .gz of %d bytes whose name goes away: exit %d, standard error %q, want the line and 0:\n%.2000s", z.Len(), code, errOut, out)
				}
				if _, err := os.Stat(data + ".gz"); !os.IsNotExist(err) {
					t.Errorf("test setup: the name of the .gz is still there (%v)", err)
				}

				writeOver(t, data+".gz", z.Bytes())
				writeOver(t, data+".restored", raw)
				s.Env = append(slices.Clone(env), lockFaultEnv(preloadShim(t, "gzgone", gzGoneSource)))
				out, errOut, code = dreadoverCode(t, s, "-v", "e2e.test:2")
				s.Env = env
				if !strings.Contains(out, "\n"+rec[1]+"-----") || errOut != "" || code != 0 {
					t.Errorf("the plain file comes back before the .gz is opened: exit %d, standard error %q, want the line and 0:\n%.2000s", code, errOut, out)
				}
				if err := os.Remove(data); err != nil {
					t.Errorf("test setup: the plain file did not come back: %v", err)
				}
			})
			for cut := 1; cut <= 8; cut++ {
				writeOver(t, data+".gz", gz[:len(gz)-cut])
				for i := range rec {
					wantErr, wantCode := "", 0
					if i == 1 {
						wantErr, wantCode = "\nCannot read overview data: "+data+".gz: unexpected end of file\n", 1
					}
					out, errOut, code := dreadoverCode(t, s, "-v", "e2e.test:"+strconv.Itoa(i+1))
					if errOut != wantErr || code != wantCode {
						t.Errorf("%d bytes cut off, article %d: exit %d, standard error %q, want %d and %q", cut, i+1, code, errOut, wantCode, wantErr)
					}
					if out != whole[i] {
						t.Errorf("%d bytes cut off, article %d: another standard output than with the whole .gz:\n%.2000s", cut, i+1, out)
					}
				}
			}
		})
	}
}

// TestDreadoverExitStatus (D-359 e): dreadover exits 1 after it reported a damaged or unreadable
// file or record, and 0 for an article or a group that is just not there.
//
// Input: e2e.test with article 1; each case changes its over file, its record or its data file
// (nil: there is none). Expected: the text (on standard output or standard error, as before) and
// the exit status of the case. **Fails** on main 84000688: every case exits 0, and `-a`, `-h` and
// `-H` say nothing about the over file full of zeros.
func TestDreadoverExitStatus(t *testing.T) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	data := filepath.Join(home, "e2e", "d.0.e2e.test")
	line := "Subject: status\r\nMessage-ID: <status@example.com>\r\n"
	size := int32(len(line))
	head := overHead("e2e.test")
	index := func(row []byte) []byte {
		b := append(bytes.Clone(head), make([]byte, 1000*32)...)
		copy(b[len(head)+32:], row)
		return b
	}
	good, whole := index(overRow(1, 0, size)), []byte(line+"\x00")
	zeros := make([]byte, len(good))
	newer := bytes.Clone(good)
	binary.NativeEndian.PutUint32(newer, 99)
	other := index(overRow(1, 0, size))
	copy(other[16:], "e2e.tesT")
	badGz := gzipBytes(whole)
	damageGzip(t, badGz)
	one := []string{"-v", "e2e.test:1"}

	for _, tc := range []struct {
		name          string
		over, data, z []byte // z: the data file's .gz
		args          []string
		want          string
		code          int
	}{
		{"good", good, whole, nil, one, line, 0},
		{"good_gz", good, nil, gzipBytes(whole), one, line, 0},
		{"good_all", good, whole, nil, []string{"-a"}, "e2e.test:1000\n", 0},
		{"good_file", good, whole, nil, []string{"-H", over}, "\tmaxarts: 1000\n", 0},
		{"not_found", index(nil), whole, nil, one, "(Article not found)", 0},
		{"cancelled", index(overRow(-1, 0, size)), whole, nil, one, "(Article cancelled)", 0},
		{"expired", index(overRow(-2, 0, size)), whole, nil, one, "(Article expired)", 0},
		{"other_article", index(overRow(1001, 0, size)), whole, nil, one, "artNoMismatch", 0},
		{"other_article_forced", index(overRow(1001, 0, size)), nil, nil, []string{"-f", "-v", "e2e.test:1"}, "(data open fail)", 0},
		{"no_over_file", nil, nil, nil, one, "(array open fail)", 0},
		{"no_over_file_all", nil, nil, nil, []string{"-a"}, "(array open fail)", 0},
		{"other_group", other, whole, nil, one, "belongs to group e2e.tesT", 0},
		{"trackonly", index(overRow(1, -1, size)), nil, nil, one, "(data open fail)", 0},
		{"trackonly_empty_data", index(overRow(1, -1, size)), []byte{}, nil, one, "Unable to seek", 0},

		{"over_short", good[:100], whole, nil, one, "(read overview header fail)", 1},
		{"over_short_all", good[:100], whole, nil, []string{"-a"}, "(read header fail)", 1},
		{"over_short_file", good[:100], whole, nil, []string{"-H", over}, "(read header fail)", 1},
		{"over_newer", newer, whole, nil, one, "(wrong overview header version)", 1},
		{"over_newer_all", newer, whole, nil, []string{"-a"}, "(wrong overview header version)", 1},
		{"over_newer_file", newer, whole, nil, []string{"-H", over}, "(wrong overview header version)", 1},
		{"over_zeros", zeros, whole, nil, one, "(wrong overview byte order)", 1},
		{"over_zeros_all", zeros, whole, nil, []string{"-a"}, "(wrong overview header byte order)", 1},
		{"over_zeros_group", zeros, whole, nil, []string{"-h", "e2e.test"}, "(wrong overview header byte order)", 1},
		{"over_zeros_file", zeros, whole, nil, []string{"-H", over}, "(wrong overview header byte order)", 1},
		{"over_no_slots", head, whole, nil, one, "(over file has no article slots)", 1},
		{"no_such_file", nil, nil, nil, []string{"-H", over}, "Cannot open file", 1},
		{"no_data_file", good, nil, nil, one, "(data open fail)", 1},
		{"bad_length", index(overRow(1, 0, -5)), whole, nil, one, "Invalid overview data length: -5", 1},
		{"data_cut", good, whole[:20], nil, one, "Cannot read overview data", 1},
		{"data_gz_damaged", good, nil, badGz, one, "Cannot read overview data", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for p, b := range map[string][]byte{over: tc.over, data: tc.data, data + ".gz": tc.z} {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if b != nil {
					writeOver(t, p, b)
				}
			}
			out, errOut, code := dreadoverCode(t, s, tc.args...)
			if code != tc.code || !strings.Contains(out+errOut, tc.want) {
				t.Errorf("dreadover %s: exit %d, want %d and %q:\n%s%s", strings.Join(tc.args, " "), code, tc.code, tc.want, out, errOut)
			}
		})
	}

	// an over file that must not be read, then a good argument: the status stays 1
	t.Run("over_not_readable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		writeOver(t, over, good)
		if err := os.Chmod(over, 0); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{one, {"-a"}, {"e2e.test:1", "e2e.none:1"}} {
			if out, errOut, code := dreadoverCode(t, s, args...); code != 1 || !strings.Contains(errOut, "(array open fail)") {
				t.Errorf("dreadover %s: exit %d, want 1 and (array open fail):\n%s%s", strings.Join(args, " "), code, out, errOut)
			}
		}
	})
}
