package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// TestInstallOwnersYesFails (D-580): root answers yes to the question of install, and the owner of one
// file cannot be changed. The installation ends with status 1 and names the command to run. The old
// settings are still there. The next installation succeeds. Needs root.
func TestInstallOwnersYesFails(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	home, shim := filepath.Join(t.TempDir(), "news"), t.TempDir()
	conf := filepath.Join(home, "diablo-ctl.conf")
	ln, err := exec.LookPath("ln")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.WriteFile(conf, []byte("DIABLO_PS_PAD=0\n"), 0o600), os.Chown(home, uid, gid), os.Chown(conf, uid, gid),
		os.WriteFile(filepath.Join(shim, "ln"), []byte("#!/bin/sh\nexec "+ln+" -s \"$@\"\n"), 0o755)); err != nil {
		t.Fatal(err)
	}
	install := func(path string) (string, int) {
		m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			t.Skip(err)
		}
		defer m.Close()
		var n, unlock int32
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); e != 0 {
			t.Skip(e)
		}
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); e != 0 {
			t.Skip(e)
		}
		tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			t.Skip(err)
		}
		if _, err := m.WriteString("y\n"); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "./install-portable.sh", "install", home, "", "news", "news", "make")
		cmd.Dir = sourceRoot(t)
		cmd.Env = append(os.Environ(), "PATH="+path)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = tty.Close()
		timer := time.AfterFunc(2*time.Minute, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		var out strings.Builder
		b := make([]byte, 4096)
		for { // until the last program has closed the terminal
			k, err := m.Read(b)
			out.Write(b[:k])
			if err != nil {
				break
			}
		}
		_ = cmd.Wait()
		return out.String(), cmd.ProcessState.ExitCode()
	}
	path := os.Getenv("PATH")
	out, code := install(shim + string(os.PathListSeparator) + path)
	if code != 1 || !strings.Contains(out, "but not all owners were changed: see above.  Run as root: make set-owners") || strings.Contains(out, "install complete") {
		t.Errorf("the change fails: exit %d, want 1 and the command to run\n%s", code, out)
	}
	if b, err := os.ReadFile(conf); string(b) != "DIABLO_PS_PAD=0\n" {
		t.Errorf("the settings are now %q %v", b, err)
	}
	if out, code := install(path); code != 0 || !strings.Contains(out, "Done: all owners") || !strings.Contains(out, "install complete") {
		t.Errorf("the next installation: exit %d, want 0\n%s", code, out)
	}
	if b, err := os.ReadFile(conf); string(b) != "DIABLO_PS_PAD=0\n" {
		t.Errorf("the settings are now %q %v", b, err)
	}
}
