package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// installAtTerminal runs "install" for the site home at a terminal of its own, with that PATH. When the
// installer has asked its question, answer writes to the terminal. It returns the output and the exit status.
func installAtTerminal(t *testing.T, home, path string, answer func(terminal *os.File)) (string, int) {
	t.Helper()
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
	cmd := exec.Command("/bin/sh", "./install-portable.sh", "install", home, "", "news", "news", "make")
	cmd.Dir = sourceRoot(t)
	cmd.Env = append(os.Environ(), "PATH="+path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true} // Ctrl-C goes to the installer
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
		if answer != nil && strings.Contains(out.String(), "[y/N] ") {
			answer(m)
			answer = nil
		}
		if err != nil {
			break
		}
	}
	_ = cmd.Wait()
	return out.String(), cmd.ProcessState.ExitCode()
}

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
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.WriteFile(conf, []byte("DIABLO_PS_PAD=0\n"), 0o600), os.Chown(home, uid, gid), os.Chown(conf, uid, gid),
		os.WriteFile(filepath.Join(shim, "cat"), []byte("#!/bin/sh\ncase $* in "+conf+"|*/.owners.new/file) exit 1 ;; esac\nexec "+cat+" \"$@\"\n"), 0o755)); err != nil {
		t.Fatal(err)
	}
	yes := func(path string) (string, int) {
		return installAtTerminal(t, home, path, func(terminal *os.File) {
			if _, err := terminal.WriteString("y\n"); err != nil {
				t.Fatal(err)
			}
		})
	}
	path := os.Getenv("PATH")
	out, code := yes(shim + string(os.PathListSeparator) + path)
	if code != 1 || !strings.Contains(out, "but not all owners were changed: see above.  Run as root: make set-owners") || strings.Contains(out, "install complete") {
		t.Errorf("the change fails: exit %d, want 1 and the command to run\n%s", code, out)
	}
	if b, err := os.ReadFile(conf); string(b) != "DIABLO_PS_PAD=0\n" {
		t.Errorf("the settings are now %q %v", b, err)
	}
	if out, code := yes(path); code != 0 || !strings.Contains(out, "Done: all owners") || !strings.Contains(out, "install complete") {
		t.Errorf("the next installation: exit %d, want 0\n%s", code, out)
	}
	if b, err := os.ReadFile(conf); string(b) != "DIABLO_PS_PAD=0\n" {
		t.Errorf("the settings are now %q %v", b, err)
	}
}

// TestInstallOwnersQuestion: while install waits for the answer to its question, news can create files in the
// home directory. After "n", root installs only at a site whose directories only root can change. After Ctrl-C,
// or "y" while a process of news is running, nothing is changed. When one is running before, there is no
// question. Needs root.
func TestInstallOwnersQuestion(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, old := range []bool{false, true} {
		for key, name := range map[string]string{"n\n": "no", "\x03": "Ctrl-C", "y\n": "yes", "": "no question"} {
			t.Run(fmt.Sprintf("%s, news owns the site %v", name, old), func(t *testing.T) {
				// a signal that the test itself ignores would be ignored by the installer too
				c := make(chan os.Signal, 1)
				signal.Notify(c, os.Interrupt)
				defer signal.Stop(c)
				s := newOwnedSite(t, old)
				rot := filepath.Join(s.home, "adm", "rot") // a changed script is not replaced
				if err := errors.Join(os.WriteFile(rot, []byte("#!/bin/sh\n# changed\n"), 0o755), os.Lchown(rot, s.uid, s.gid)); err != nil {
					t.Fatal(err)
				}
				if name == "yes" && !old {
					t.Skip("for a site of news")
				}
				if name == "no question" {
					s.runAsNews("sleep", "300")
				}
				before := owners(t, s.home)
				out, code := installAtTerminal(t, s.home, os.Getenv("PATH"), func(terminal *os.File) {
					if name == "no question" {
						t.Error("install asks while a process of news is running")
					}
					s.newsCreates("at the question")
					if name == "yes" {
						s.runAsNews("sleep", "300")
					}
					if _, err := terminal.WriteString(key + map[bool]string{true: "\n"}[key == ""]); err != nil {
						t.Fatal(err)
					}
				})
				want, text := -1, "[y/N] " // -1: ended by the signal
				if name != "Ctrl-C" && old {
					want, text = 1, "Nothing was installed.  "
				} else if name != "Ctrl-C" {
					want, text = 0, "install complete"
				}
				if code != want || !strings.Contains(out, text) {
					t.Errorf("exit %d, want %d and %q\n%s", code, want, text, out)
				}
				sameOwners(t, "install", before, owners(t, s.home))
				s.newsCreates("at the end")
			})
		}
	}
}
