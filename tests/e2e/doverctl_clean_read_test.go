package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// cleanReadErrorSource fails only reads of the fixture's overview index, matched by
// device and inode. O_RDWR selects the index check itself. O_RDONLY selects the
// lookup of the block size while judging data files. The old lookup used read()
// and the new one uses pread(). Record the call that actually injected EIO.
const cleanReadErrorSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static int
fail_read(int fd, const char *call)
{
    const char *index = getenv("CLEAN_READ_INDEX");
    const char *mark = getenv("CLEAN_READ_MARK");
    const char *mode = getenv("CLEAN_READ_MODE");
    struct stat opened, target;
    int flags;
    FILE *f;

    if (index == NULL || mark == NULL || mode == NULL)
        return 0;
    flags = fcntl(fd, F_GETFL);
    if (flags < 0 || (flags & O_ACCMODE) != (strcmp(mode, "index") == 0 ? O_RDWR : O_RDONLY) ||
        fstat(fd, &opened) != 0 || stat(index, &target) != 0 ||
        opened.st_dev != target.st_dev || opened.st_ino != target.st_ino)
        return 0;
    if ((f = fopen(mark, "w")) != NULL) {
        fprintf(f, "%s\n", call);
        fclose(f);
    }
    errno = EIO;
    return 1;
}

ssize_t
read(int fd, void *buf, size_t n)
{
    ssize_t (*real)(int, void *, size_t) = dlsym(RTLD_NEXT, "read");

    if (fail_read(fd, "read"))
        return -1;
    return real(fd, buf, n);
}

ssize_t
pread(int fd, void *buf, size_t n, off_t off)
{
    ssize_t (*real)(int, void *, size_t, off_t) = dlsym(RTLD_NEXT, "pread");

    if (fail_read(fd, "pread"))
        return -1;
    return real(fd, buf, n, off);
}

#ifdef __GLIBC__ /* Diablo is built with _FILE_OFFSET_BITS=64 on Linux. */
ssize_t
pread64(int fd, void *buf, size_t n, off64_t off)
{
    ssize_t (*real)(int, void *, size_t, off64_t) = dlsym(RTLD_NEXT, "pread64");

    if (fail_read(fd, "pread64"))
        return -1;
    return real(fd, buf, n, off);
}
#endif
`

// TestDoverctlCleanKeepsUnreadableOverview (D-352): clean and its dry run keep
// an idle group's index on EIO or an unsupported header, and keep the real
// four-entry data blocks when their size cannot be read from that index.
func TestDoverctlCleanKeepsUnreadableOverview(t *testing.T) {
	const group = "e2e.test"
	for _, tc := range []struct {
		name       string
		fault      string
		diagnostic string
		failures   int
	}{
		{"index_eio", "index", "read failed - kept", 1},
		{"data_eio", "data", "read failed - kept", 2},
		{"newer_version", "", "newer version - kept", 0},
		{"other_byte_order", "", "other byte order - kept", 0},
		{"damaged_byte_order", "", "bad file header - removing", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var preload string
			if tc.fault != "" {
				preload = lockFaultEnv(preloadShim(t, "clean_read_error", cleanReadErrorSource))
			}
			s, home := overSite(t, map[string]string{"readergrouphash": "crc"})
			dir, hash := groupFiles(t, s, group)
			if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(home, dir, "over.0."+hash)
			data := filepath.Join(home, dir, "data.4."+hash)
			first := filepath.Join(home, dir, "data.0."+hash)
			// Block 4 is valid here, but looks misaligned if clean guesses 256.
			header := overHead(group)
			const dataEntriesOffset = 16 + 256
			binary.NativeEndian.PutUint32(header[dataEntriesOffset:], 4)
			switch tc.name {
			case "damaged_byte_order":
				binary.NativeEndian.PutUint32(header[4:], 0)
			case "newer_version":
				binary.NativeEndian.PutUint32(header[0:], 99)
			case "other_byte_order":
				for _, off := range []int{0, 4, 8, 12, dataEntriesOffset} {
					binary.NativeEndian.PutUint32(header[off:], bits.ReverseBytes32(binary.NativeEndian.Uint32(header[off:])))
				}
			}
			writeOver(t, index, header)
			writeOver(t, first, []byte("first block"))
			writeOver(t, data, []byte("second block"))
			before := hfxSnapshot(t, []string{index, first, data})

			for _, dry := range []bool{true, false} {
				args := []string{"clean"}
				if dry {
					args = []string{"-n", "clean"}
				}
				originalEnv := s.Env
				mark := filepath.Join(t.TempDir(), "read-fault")
				if tc.fault != "" {
					s.Env = append(s.Env, preload, "CLEAN_READ_INDEX="+index,
						"CLEAN_READ_MARK="+mark, "CLEAN_READ_MODE="+tc.fault)
				}
				out, err := s.TryRun("doverctl", args...)
				s.Env = originalEnv
				if tc.fault != "" {
					marker, markErr := os.ReadFile(mark)
					call := strings.TrimSpace(string(marker))
					injected := call == "pread" || call == "pread64" || (tc.fault == "data" && call == "read")
					if markErr != nil || !injected {
						t.Errorf("doverctl %v: expected injected EIO, marker = %q (%v)\n%s", args, marker, markErr, out)
					}
					if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
						t.Errorf("doverctl %v: %v, want exit 1\n%s", args, err, out)
					}
					if want := fmt.Sprintf("\n%d file operations failed\n", tc.failures); !strings.Contains(out, want) {
						t.Errorf("doverctl %v: want %d reported failures\n%s", args, tc.failures, out)
					}
				} else if err != nil {
					t.Errorf("doverctl %v: %v, want exit 0\n%s", args, err, out)
				}
				name := index
				if tc.fault == "data" {
					name = data
				}
				if !strings.Contains(out, fmt.Sprintf("%q %s", name, tc.diagnostic)) {
					t.Errorf("doverctl %v: want %q for %s\n%s", args, tc.diagnostic, name, out)
				}
				if tc.name == "damaged_byte_order" {
					// Without a valid index, block 4 is stale under the default block size.
					if !dry {
						for _, path := range []string{index, data} {
							if _, err := os.Stat(path); !os.IsNotExist(err) {
								t.Errorf("doverctl %v: want %s removed, stat error = %v", args, path, err)
							}
							delete(before, path)
						}
					}
				} else if strings.Contains(out, "bad file header - removing") || strings.Contains(out, "Deleting stale overview data") {
					t.Errorf("doverctl %v: unexpected removal\n%s", args, out)
				}
				for name, want := range before {
					got, err := os.ReadFile(name)
					if err != nil || !bytes.Equal(got, want) {
						t.Errorf("doverctl %v: %s changed or disappeared (%v)", args, name, err)
					}
				}
			}
		})
	}
}
