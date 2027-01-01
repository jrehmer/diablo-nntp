package e2e

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// longestSocket is the longest path of a socket below TMPDIR: the directory of shortDir with
// the longest number os.MkdirTemp gives it, and dreaderd's run/.dreadersock, the longest
// socket name the programs make (diablo's is run/.diablosock).
const longestSocket = "/e2e4294967295/1/run/.dreadersock"

// shortDir returns a new empty directory for a test that makes Unix-domain sockets below it,
// and removes it when the test ends. It is t.TempDir without the test's name in the path,
// which alone can fill sun_path. As there, the directory is inside one of mode 0700 that
// holds nothing else, so a test may change the mode or owner of filepath.Dir of it.
func shortDir(tb testing.TB) string {
	tb.Helper()
	// the programs and Go refuse a path that leaves no octet of sun_path for the final NUL
	most := len(syscall.RawSockaddrUnix{}.Path) - 1 - len(longestSocket)
	if n := len(filepath.Clean(os.TempDir())); n > most {
		tb.Fatalf("TMPDIR %s has %d octets, at most %d are possible for the sockets of a test site: set a shorter one", os.TempDir(), n, most)
	}
	base, err := os.MkdirTemp("", "e2e")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			tb.Errorf("remove the test directory: %v", err)
		}
	})
	dir := filepath.Join(base, "1")
	if err := os.Mkdir(dir, 0o777); err != nil {
		tb.Fatal(err)
	}
	return dir
}
