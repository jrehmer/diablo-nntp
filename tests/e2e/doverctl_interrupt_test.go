package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDoverctlCleanSignalDuringDirectoryScan (D-357): readergrouphash hierarchy. A preloaded
// opendir() holds `doverctl clean` after it has read the active file, before its first directory;
// the test sends SIGTERM there and lets it go on, so clean stops behind the first file it looks at:
//   - over_file: the over file of e2e.test in e2e/ (first pass of a directory), with e2e/stray, a
//     file that clean removes, behind it;
//   - other_file: e2e/stray (second pass), whose removal fails with EPERM;
//   - top: the over file of e2etop at the top of the group home.
//
// Expected: exit status 1, the message about the interrupted directory scan on stderr, for
// other_file also `1 file operations failed` on stdout, and the same files as before.
func TestDoverctlCleanSignalDuringDirectoryScan(t *testing.T) {
	so := preloadShim(t, "cleansignal", holdOpendirSource+tlRemoveFailSource)
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		fails bool
	}{
		{"over_file", map[string][]byte{"e2e/o.0.e2e.test": overHead("e2e.test"), "e2e/stray": nil}, false},
		{"other_file", map[string][]byte{"e2e/stray": nil}, true},
		{"top", map[string][]byte{"o.0.e2etop": overHead("e2etop")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
			s.Run(t, "dgrpctl", "newgroup", "e2etop", "y")
			for f, data := range tc.files {
				writeOver(t, filepath.Join(home, f), data)
			}
			before := filesBelow(t, home)
			gates := t.TempDir()
			held, resume := filepath.Join(gates, "held"), filepath.Join(gates, "go")
			defer os.WriteFile(resume, nil, 0o600)

			ctx, cancel := context.WithTimeout(context.Background(), 2*testkit.Deadline())
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "clean")
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
				"HOLD_MARK="+held, "HOLD_GO="+resume, "REMOVEFAIL_NAME=stray")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if !waitMarker(held, testkit.Deadline()) {
				cancel()
				t.Fatalf("setup: clean did not reach its first directory (%v)\n%s%s", cmd.Wait(), stdout.String(), stderr.String())
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(resume, nil, 0o600); err != nil {
				t.Error(err)
			}
			err := cmd.Wait()

			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("clean after SIGTERM: %v, want exit status 1", err)
			}
			if want := "Interrupted while scanning the directories: stopped, no further file removed\n"; stderr.String() != want {
				t.Errorf("stderr %q, want %q", stderr.String(), want)
			}
			if got := strings.Contains(stdout.String(), "1 file operations failed\n"); got != tc.fails {
				t.Errorf("count of failed operations on stdout: %v, want %v\n%s", got, tc.fails, stdout.String())
			}
			if after := filesBelow(t, home); !slices.Equal(before, after) {
				t.Errorf("files below the group home: before %q, after %q", before, after)
			}
		})
	}
}

// TestDoverctlFourthSignalStdoutStalled (D-357): stdout of `doverctl clean` is a full pipe that
// nobody reads, as with a paused less. Clean removes an empty over file and then 300 files of no
// group, and prints a line for each, so it blocks when it writes its buffer. The over file goes
// first, before its line is printed: once it is gone there is output, and the test sends SIGTERM
// until doverctl ends. Expected: it ends with status 1.
func TestDoverctlFourthSignalStdoutStalled(t *testing.T) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	writeOver(t, over, nil)
	for i := range 300 {
		writeOver(t, filepath.Join(home, "e2e", fmt.Sprintf("stray.%03d", i)), nil)
	}

	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{4096, 1} {
		for err := error(nil); err == nil; {
			_, err = syscall.Write(fds[1], make([]byte, size))
		}
	}
	if err := syscall.SetNonblock(fds[1], false); err != nil {
		t.Fatal(err)
	}
	r, w := os.NewFile(uintptr(fds[0]), "stdout-r"), os.NewFile(uintptr(fds[1]), "stdout-w")
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	err := cmd.Start()
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	for deadline := time.Now().Add(testkit.Deadline()); hfxExists(over); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("setup: clean did not remove the empty over file")
		}
	}
	stop := time.After(testkit.Deadline())
	for sent := 0; ; sent++ {
		select {
		case err := <-done:
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("doverctl after %d signals: %v, want exit status 1\n%s", sent, err, stderr.String())
			}
			return
		case <-stop:
			t.Fatalf("doverctl still runs after %d signals", sent)
		case <-time.After(50 * time.Millisecond):
			cmd.Process.Signal(syscall.SIGTERM)
		}
	}
}
