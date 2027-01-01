package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDlockhistoryUsesStoredMethod checks the named history's recorded format
// and confirms that the utility locks actual pages on Linux.
func TestDlockhistoryUsesStoredMethod(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("VmLck is Linux-specific")
	}
	if asanBuild() {
		t.Skip("AddressSanitizer build: it ignores mlock()")
	}
	for _, tc := range []struct {
		name, method string
		all          bool
	}{
		{"default", "hash", false},
		{"alternate", "siphash", false},
		{"whole-file-control", "siphash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"msgidhash": tc.method}})
			s.Inject(t, "e2e.test", 1)
			hist := filepath.Join(s.Dir, "dhistory")
			args := []string{"-f", "-s", "1", hist}
			if tc.all {
				args = append([]string{"-a"}, args...)
			}
			cmd := exec.Command(filepath.Join(s.Bin, "dlockhistory"), args...)
			cmd.Dir = s.Dir
			cmd.Env = append(os.Environ(), s.Env...)
			out := &outBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer func() {
				select {
				case <-done:
				default:
					_ = cmd.Process.Signal(syscall.SIGTERM)
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						_ = cmd.Process.Kill()
						select {
						case <-done:
						case <-time.After(3 * time.Second):
							t.Error("dlockhistory did not exit after SIGKILL")
						}
					}
				}
			}()
			time.Sleep(2 * time.Second)
			select {
			case err := <-done:
				done <- err
				t.Fatalf("dlockhistory exited: %v; output: %s", err, out.String())
			default:
			}
			status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", cmd.Process.Pid))
			if err != nil {
				t.Fatal(err)
			}
			match := regexp.MustCompile(`(?m)^VmLck:\s+(\d+)\s+kB$`).FindSubmatch(status)
			if match == nil {
				t.Fatalf("missing VmLck in /proc status; output: %s", out.String())
			}
			kb, err := strconv.Atoi(string(match[1]))
			if err != nil || kb == 0 {
				t.Fatalf("VmLck=%q kB, err=%v; output: %s", match[1], err, out.String())
			}
		})
	}
}

// TestDlockhistoryDoesNotCreateHistory covers independent missing-initial
// and replacement-gap cases. The latter stops its feeder before the gap.
func TestDlockhistoryDoesNotCreateHistory(t *testing.T) {
	run := func(t *testing.T, s *Site, path string) (*exec.Cmd, chan error, *outBuffer) {
		t.Helper()
		cmd := exec.Command(filepath.Join(s.Bin, "dlockhistory"), "-f", "-s", "1", path)
		cmd.Dir = s.Dir
		cmd.Env = append(os.Environ(), s.Env...)
		out := &outBuffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		return cmd, done, out
	}
	stop := func(t *testing.T, cmd *exec.Cmd, done chan error) {
		select {
		case <-done:
			return
		default:
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("dlockhistory did not exit after SIGKILL")
			}
		}
	}
	t.Run("missing-initial", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		absent := filepath.Join(s.Dir, "absent-history")
		cmd, done, out := run(t, s, absent)
		defer stop(t, cmd, done)
		select {
		case err := <-done:
			done <- err
			if err == nil {
				t.Errorf("missing history exited successfully: %s", out.String())
			}
		case <-time.After(3 * time.Second):
			t.Errorf("missing history did not fail: %s", out.String())
		}
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("utility created missing history or stat failed: %v", err)
		}
	})
	t.Run("replacement-gap", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		s.Inject(t, "e2e.test", 1)
		s.shutdown(t)
		select {
		case <-s.Proc.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("feeder still running after shutdown")
		}
		hist := filepath.Join(s.Dir, "dhistory")
		cmd, done, out := run(t, s, hist)
		defer stop(t, cmd, done)
		time.Sleep(1500 * time.Millisecond)
		select {
		case err := <-done:
			done <- err
			t.Fatalf("initial history open failed: %v: %s", err, out.String())
		default:
		}
		if err := os.Remove(hist); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2500 * time.Millisecond)
		if _, err := os.Stat(hist); !os.IsNotExist(err) {
			t.Fatalf("utility created history during replacement gap or stat failed: %v", err)
		}
		if !strings.Contains(out.String(), "New history") {
			t.Fatalf("replacement gap not observed: %s", out.String())
		}
	})
}
