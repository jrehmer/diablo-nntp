package e2e

import (
	"bytes"
	"context"
	"errors"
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

// scanHoldPart is added to holdOpendirSource (D-311): strtoll() (and glibc's C23 name for it,
// both defined by symbol name)
// waits when the number it read is SCANHOLD_NB, at the SCANHOLD_SKIP+1-th such number
// (once): it makes the file SCANHOLD_MARK and waits until SCANHOLD_GO exists (60 s at most).
// doverctl's ScanActive() reads the NB field of every record of dactive.kp with strtoll(),
// so a group whose NB is SCANHOLD_NB holds it at that record of the active scan: the first
// such number is read by the scan at the start, the second by the rescan of RescanActive().
// The value is parsed here by hand: atoll() may itself call strtoll().
const scanHoldPart = `
#include <errno.h>
#include <stdlib.h>

static long long
envnum(const char *name)
{
    const char *p = getenv(name);
    long long v = 0;

    if (p == NULL)
	return -1;
    for (; *p >= '0' && *p <= '9'; ++p)
	v = v * 10 + (*p - '0');
    return v;
}

static void
scanhold(long long v)
{
    static int seen;
    const char *mark = getenv("SCANHOLD_MARK");
    const char *go = getenv("SCANHOLD_GO");
    long long want = envnum("SCANHOLD_NB");
    long long skip = envnum("SCANHOLD_SKIP");
    struct stat st;
    int fd, i;

    if (mark == NULL || go == NULL || want < 0 || v != want)
	return;
    if (skip < 0)
	skip = 0;
    if (seen++ != skip)
	return;
    if ((fd = open(mark, O_WRONLY | O_CREAT, 0644)) >= 0)
	close(fd);
    for (i = 0; i < 12000 && stat(go, &st) != 0; ++i)
	usleep(5000);
}

typedef long long (*strtoll_fn)(const char *, char **, int);

static long long
strtoll_call(const char *name, const char *s, char **end, int base)
{
    strtoll_fn real = (strtoll_fn)dlsym(RTLD_NEXT, name);
    long long v;
    int e;

    if (real == NULL)
	real = (strtoll_fn)dlsym(RTLD_NEXT, "strtoll");
    v = real(s, end, base);
    e = errno;
    scanhold(v);
    errno = e;
    return v;
}

/*
 * By their symbol names: with _GNU_SOURCE, glibc 2.38 and later declare strtoll() as
 * __isoc23_strtoll, so a function called strtoll here would be that one.
 */
long long shim_strtoll(const char *, char **, int) __asm__("strtoll");
long long shim_isoc23_strtoll(const char *, char **, int) __asm__("__isoc23_strtoll");

long long
shim_strtoll(const char *s, char **end, int base)
{
    return strtoll_call("strtoll", s, end, base);
}

long long
shim_isoc23_strtoll(const char *s, char **end, int base)
{
    return strtoll_call("__isoc23_strtoll", s, end, base);
}
`

// scanHoldNB is the NB of group e2e.a, at whose record scanHoldPart holds doverctl.
const scanHoldNB = "4242"

// TestDoverctlCleanSignalDuringActiveScan (D-311): a SIGINT, SIGHUP or SIGTERM while doverctl
// read dactive.kp (ScanActive()) cut the scan short, and clean then went on with the groups
// read so far: the scan at the start let CleanSpool() run, and a rescan (RescanActive(), for a
// file of a group not in the table) was taken as complete, so the file in hand was removed as
// "Group for over file not found" before the MustExit check after it exited. Now ScanActive()
// exits with status 1 when a signal came, before any file is judged:
// "Interrupted while reading the active file" on stderr.
//
// Groups in dactive.kp: e2e.test, e2e.a (NB 4242: the preloaded strtoll() holds doverctl at
// its record, scanHoldPart), and after it e2e.b with an over and a data file. The test sends
// the signal while doverctl is held, then lets it go on:
//   - start_*: held at the start scan; with -n too. On main the files of e2e.b, read after
//     the cut, were removed.
//   - rescan_term: a preloaded opendir() holds clean at its first directory scan (the start
//     scan was complete) while the test creates e2e.c and then e2e.d (with dgrpctl; e2e.d has
//     the over and data file, e2e.c none). The file of e2e.d makes clean rescan, and the rescan
//     is held at e2e.a. On main the rescan went on to the next new group (e2e.c), stopped
//     there and missed e2e.d, whose over file was removed.
//
// In every case doverctl exits with status 1, prints the message, and the files below the
// group home are the same as before.
func TestDoverctlCleanSignalDuringActiveScan(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	for _, tc := range []struct {
		name   string
		sig    syscall.Signal
		rescan bool
		dry    bool
	}{
		{"start_term", syscall.SIGTERM, false, false},
		{"start_int", syscall.SIGINT, false, false},
		{"start_hup", syscall.SIGHUP, false, false},
		{"start_term_dry_run", syscall.SIGTERM, false, true},
		{"rescan_term", syscall.SIGTERM, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
			s.Run(t, "dgrpctl", "newgroup", "e2e.a", "y")
			s.Run(t, "dgrpctl", "adjust", "e2e.a", "NB", "="+scanHoldNB)
			s.Run(t, "dgrpctl", "adjust", "e2e.a", "NE", "=4300")
			late := "e2e.b"
			if tc.rescan {
				late = "e2e.d"
			} else {
				s.Run(t, "dgrpctl", "newgroup", "e2e.b", "y")
				s.Run(t, "dgrpctl", "adjust", "e2e.b", "NB", "=1")
				s.Run(t, "dgrpctl", "adjust", "e2e.b", "NE", "=300")
			}
			dir := filepath.Join(home, "e2e")
			writeOver(t, filepath.Join(dir, "o.0."+late), overHead(late))
			writeOver(t, filepath.Join(dir, "d.256."+late), []byte("xxxxxxxxxx"))
			before := filesBelow(t, home)

			work := t.TempDir()
			mark := func(n string) string { return filepath.Join(work, n) }
			defer os.WriteFile(mark("go"), nil, 0o644)
			defer os.WriteFile(mark("scango"), nil, 0o644)
			args := []string{"-v", "clean"}
			if tc.dry {
				args = []string{"-v", "-n", "clean"}
			}
			skip := "0"
			env := []string{lockFaultEnv(so), "SCANHOLD_NB=" + scanHoldNB,
				"SCANHOLD_MARK=" + mark("scanheld"), "SCANHOLD_GO=" + mark("scango")}
			if tc.rescan {
				skip = "1" // the start scan goes through, the rescan is held
				env = append(env, "HOLD_MARK="+mark("mark"), "HOLD_GO="+mark("go"))
			}
			env = append(env, "SCANHOLD_SKIP="+skip)

			ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), args...)
			cmd.Dir = s.Dir
			cmd.Env = append(append(os.Environ(), s.Env...), env...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			wait := func(what, p string) {
				t.Helper()
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					if _, err := os.Stat(p); err == nil {
						return
					}
					select {
					case err := <-done:
						t.Fatalf("test setup: doverctl ended before %s (%v, or the shim does not load):\n%s%s",
							what, err, stdout.String(), stderr.String())
					default:
					}
					if time.Now().After(deadline) {
						t.Fatalf("test setup: doverctl did not reach %s:\n%s%s", what, stdout.String(), stderr.String())
					}
				}
			}
			if tc.rescan {
				wait("its first directory scan", mark("mark"))
				for _, g := range []string{"e2e.c", "e2e.d"} {
					s.Run(t, "dgrpctl", "newgroup", g, "y")
					s.Run(t, "dgrpctl", "adjust", g, "NB", "=1")
					s.Run(t, "dgrpctl", "adjust", g, "NE", "=300")
				}
				os.WriteFile(mark("go"), nil, 0o644)
			}
			wait("the record of e2e.a in the active scan", mark("scanheld"))
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond) // the handler has run before the scan goes on
			os.WriteFile(mark("scango"), nil, 0o644)
			var err error
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("doverctl did not finish:\n%s%s", stdout.String(), stderr.String())
			}

			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("doverctl %s after %v during the active scan: %v, want exit status 1", strings.Join(args, " "), tc.sig, err)
			}
			if !strings.Contains(stderr.String(), "Interrupted while reading the active file") {
				t.Errorf("no message for the interrupted active scan on stderr: %q", stderr.String())
			}
			if after := filesBelow(t, home); !slices.Equal(before, after) {
				t.Errorf("files below the group home changed: before %q, after %q", before, after)
			}
			if strings.Contains(stdout.String(), "not found, removing") {
				t.Errorf("clean judged a file by the table that was cut short")
			}
			if t.Failed() {
				t.Logf("doverctl %s stdout:\n%s\nstderr:\n%s", strings.Join(args, " "), stdout.String(), stderr.String())
			}
		})
	}
}

// TestDoverctlCleanSignalBeforeRescan (D-311, #536 review r4, Opus N4 / Haiku F4): a signal that
// came while clean scanned the directories, followed by a rescan (RescanActive() for a file of a
// group not in the table), was reported as "Interrupted while reading the active file", although
// the signal came before that read. The outcome was right (exit 1, the file in hand kept).
//
// Input: readergrouphash hierarchy; the preloaded opendir() holds `doverctl -v clean` at its first
// directory scan (the start scan is complete); the test sends SIGTERM, creates e2e.d (with the
// over and data file below e2e/), and lets clean go on: the file of e2e.d makes it rescan.
// Expected: exit status 1, `Interrupted before the active file was read again` on stderr and not
// "while reading", the files below the group home unchanged. **Fails** on 98502688: `Interrupted
// while reading the active file`.
func TestDoverctlCleanSignalBeforeRescan(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	dir := filepath.Join(home, "e2e")
	writeOver(t, filepath.Join(dir, "o.0.e2e.d"), overHead("e2e.d"))
	writeOver(t, filepath.Join(dir, "d.256.e2e.d"), []byte("xxxxxxxxxx"))
	before := filesBelow(t, home)

	work := t.TempDir()
	mark := func(n string) string { return filepath.Join(work, n) }
	defer os.WriteFile(mark("go"), nil, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "HOLD_MARK="+mark("mark"), "HOLD_GO="+mark("go"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(mark("mark")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("test setup: doverctl ended before its first directory scan (%v, or the shim does not load):\n%s%s",
				err, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("test setup: doverctl did not reach its first directory scan")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the handler has run before clean goes on
	s.Run(t, "dgrpctl", "newgroup", "e2e.d", "y")
	s.Run(t, "dgrpctl", "adjust", "e2e.d", "NB", "=1")
	s.Run(t, "dgrpctl", "adjust", "e2e.d", "NE", "=300")
	os.WriteFile(mark("go"), nil, 0o644)
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("doverctl did not finish:\n%s%s", stdout.String(), stderr.String())
	}

	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("doverctl -v clean after SIGTERM before the rescan: %v, want exit status 1", err)
	}
	if !strings.Contains(stderr.String(), "Interrupted before the active file was read again") ||
		strings.Contains(stderr.String(), "while reading") {
		t.Errorf("message for a signal before the rescan: %q", stderr.String())
	}
	if after := filesBelow(t, home); !slices.Equal(before, after) {
		t.Errorf("files below the group home changed: before %q, after %q", before, after)
	}
	if strings.Contains(stdout.String(), "not found, removing") {
		t.Errorf("clean removed a file as of no group")
	}
	if t.Failed() {
		t.Logf("doverctl -v clean stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
}

// TestDoverctlConvertSignalDuringActiveScan (D-311, #536 review F6): the message of a convert
// that a signal stopped in the active scan said "the groups before are converted" also with -n,
// which moves nothing, and a signal while the last group was handled exited with that message
// and without main()'s reminder to set the new hash method, although every group was handled.
//
// readergrouphash hierarchy, e2e.test (range 1..300) with its over file; the preloaded
// strtoll() holds doverctl at the record of the group with NB 4242 (scanHoldPart), the test
// sends SIGTERM and lets it go on:
//   - dry_run_cut: e2e.a (NB 4242), then e2e.b; `doverctl -n convert hierarchy crc`. Expected:
//     exit status 1, `the groups before the cut were handled (-n: nothing was moved)` on
//     stderr, the files below the group home unchanged.
//   - last_group: e2e.zz (NB 4242, empty range) is the last record; `doverctl convert hierarchy crc`.
//     Expected: exit status 1, `every group was handled` on stderr, `Don't forget to set the
//     new hash method in diablo.config` on stdout, the over file of e2e.test moved to its crc
//     name (`over.0.<hash>`, the only file below the group home, same bytes).
//   - missing_source: same signal, but e2e.zz has a nonempty range and no over file.
//     Check skipped groups first, without the reminder to switch methods.
//
// **Fails** on c5de1d87: `the groups before are converted` in both, no reminder.
func TestDoverctlConvertSignalDuringActiveScan(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	for _, tc := range []convertSignalCase{
		{name: "dry_run_cut", held: "e2e.a", after: []string{"e2e.b"}, args: []string{"-n", "convert", "hierarchy", "crc"},
			stderr: "the groups before the cut were handled (-n: nothing was moved)"},
		{name: "last_group", held: "e2e.zz", emptyHeld: true, args: []string{"convert", "hierarchy", "crc"},
			stderr: "every group was handled", stdout: "Don't forget to set the new hash method in diablo.config", moved: true},
		{name: "missing_source", held: "e2e.zz", args: []string{"convert", "hierarchy", "crc"},
			stderr: "every group was handled", stdout: "Check the skipped groups before switching methods",
			notStdout: "Don't forget to set the new hash method", moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) { convertSignal(t, so, tc) })
	}
}

// TestDoverctlConvertSignalDryRunLastGroup (D-311, #536 review r2 R2): with -n, a signal while
// the last group was handled said "every group was handled" without the "-n: nothing was moved"
// that the message of a cut has. Input as last_group of TestDoverctlConvertSignalDuringActiveScan
// with `doverctl -n convert hierarchy crc`. Expected: exit status 1, `every group was handled
// (-n: nothing was moved)` on stderr, no configuration reminder on stdout, the files below the group home
// unchanged. **Fails** on c5de1d87 (the PR head): the old message, no reminder.
func TestDoverctlConvertSignalDryRunLastGroup(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	convertSignal(t, so, convertSignalCase{name: "dry_run_last_group", held: "e2e.zz",
		args:   []string{"-n", "convert", "hierarchy", "crc"},
		stderr: "every group was handled (-n: nothing was moved)", notStdout: "Don't forget to set the new hash method in diablo.config"})
}

// TestDoverctlConvertSignalMessages (D-311, #536 review r4, Haiku F1/F4, Opus N1): the message of
// an interrupted convert said "every group was handled" also when -w had left groups out or a
// move had failed, said "the groups before the cut were handled" when none was, and main()'s
// summary "N file operations failed" was not printed. readergrouphash hierarchy, e2e.test with
// its over file, SIGTERM while the preloaded strtoll() holds the scan at the group with NB 4242:
//   - wild_last_group: `doverctl -w e2e.test convert hierarchy crc`, e2e.zz (left out by -w) is
//     the last record. Expected: `every group that -w names was handled`, the reminder, the over
//     file of e2e.test converted.
//   - failed_move_last_group: `doverctl -m convert hierarchy crc`, a data file of e2e.test that
//     cannot be read (mode 0, as TestDoverctlConvertCopyFailure), e2e.zz last. Expected: `not every
//     group was converted` on stderr; `Cannot move` and `1 file operations failed` (once) on stdout.
//   - none_handled: `doverctl -n -w e2e.b convert hierarchy crc`, held at e2e.a, cut before e2e.b.
//     Expected: `before any group was handled (-n: nothing was moved)`, the files unchanged.
//   - none_handled_real: the same without -n. Expected: `before any group was handled` with no
//     "(-n:", the files unchanged (e2e.test is left out by -w).
//   - failed_move_cut: `doverctl -m -w 'e2e.*' convert hierarchy crc`, the unreadable data file of
//     e2e.test, held at e2e.a, cut before e2e.b. Expected: `the groups that -w names before the cut
//     were handled, not all converted` on stderr, `1 file operations failed` (once) on stdout.
//
// Exit status 1 in every case. **Fails** on 98502688: `every group was handled` in the first two,
// no failure summary, `the groups before the cut were handled` in the third.
func TestDoverctlConvertSignalMessages(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	for _, tc := range []convertSignalCase{
		{name: "wild_last_group", held: "e2e.zz", args: []string{"-w", "e2e.test", "convert", "hierarchy", "crc"},
			stderr: "every group that -w names was handled", notStderr: "every group was handled",
			stdout: "Don't forget to set the new hash method in diablo.config", moved: true},
		{name: "failed_move_last_group", held: "e2e.zz", args: []string{"-m", "convert", "hierarchy", "crc"},
			stderr: "not every group was converted", notStderr: "every group was handled",
			stdout: "1 file operations failed", moreStdout: []string{"Cannot move"}, anyFiles: true,
			setup: unreadableData},
		{name: "none_handled", held: "e2e.a", after: []string{"e2e.b"}, args: []string{"-n", "-w", "e2e.b", "convert", "hierarchy", "crc"},
			stderr: "before any group was handled (-n: nothing was moved)", notStderr: "the groups before the cut were handled"},
		{name: "none_handled_real", held: "e2e.a", after: []string{"e2e.b"}, args: []string{"-w", "e2e.b", "convert", "hierarchy", "crc"},
			stderr: "before any group was handled\n", notStderr: "(-n:"},
		{name: "failed_move_cut", held: "e2e.a", after: []string{"e2e.b"}, args: []string{"-m", "-w", "e2e.*", "convert", "hierarchy", "crc"},
			stderr: "the groups that -w names before the cut were handled, not all converted", notStderr: "(-n:",
			stdout: "1 file operations failed", anyFiles: true, setup: unreadableData},
	} {
		t.Run(tc.name, func(t *testing.T) { convertSignal(t, so, tc) })
	}
}

// convertSignalCase is one case of the convert signal tests.
type convertSignalCase struct {
	name      string
	held      string   // the group with NB 4242
	emptyHeld bool     // the held group has no articles
	after     []string // groups created after it
	args      []string
	stderr    string
	stdout    string
	moved     bool // the over file of e2e.test is converted (else the files stay as they were)

	notStderr  string                          // must not be on stderr
	notStdout  string                          // must not be on stdout
	moreStdout []string                        // also on stdout
	anyFiles   bool                            // the files below the group home are not checked
	setup      func(t *testing.T, home string) // more files, before the run
}

// convertSignal runs tc: doverctl held at the record of tc.held in its active scan, SIGTERM, then
// let go (scanHoldPart, preloaded from so).
func convertSignal(t *testing.T, so string, tc convertSignalCase) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	content := append(overHead("e2e.test"), make([]byte, 32*10)...)
	writeOver(t, over, content)
	for _, g := range append([]string{tc.held}, tc.after...) {
		nb, ne := "=1", "=300"
		if g == tc.held {
			nb, ne = "="+scanHoldNB, "=4300"
			if tc.emptyHeld {
				ne = "=4241"
			}
		}
		s.Run(t, "dgrpctl", "newgroup", g, "y")
		s.Run(t, "dgrpctl", "adjust", g, "NB", nb)
		s.Run(t, "dgrpctl", "adjust", g, "NE", ne)
	}
	if tc.setup != nil {
		tc.setup(t, home)
	}
	before := filesBelow(t, home)

	work := t.TempDir()
	mark := func(n string) string { return filepath.Join(work, n) }
	defer os.WriteFile(mark("scango"), nil, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), tc.args...)
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so), "SCANHOLD_NB="+scanHoldNB,
		"SCANHOLD_SKIP=0", "SCANHOLD_MARK="+mark("scanheld"), "SCANHOLD_GO="+mark("scango"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(mark("scanheld")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("test setup: doverctl ended before the record of %s (%v, or the shim does not load):\n%s%s",
				tc.held, err, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("test setup: doverctl did not reach the record of %s", tc.held)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the handler has run before the scan goes on
	os.WriteFile(mark("scango"), nil, 0o644)
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("doverctl did not finish:\n%s%s", stdout.String(), stderr.String())
	}

	cmdline := "doverctl " + strings.Join(tc.args, " ")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("%s after SIGTERM during the active scan: %v, want exit status 1", cmdline, err)
	}
	if !strings.Contains(stderr.String(), tc.stderr) {
		t.Errorf("%s: stderr %q, want %q", cmdline, stderr.String(), tc.stderr)
	}
	if strings.Contains(stderr.String(), "are converted") {
		t.Errorf("%s: stderr says groups were converted: %q", cmdline, stderr.String())
	}
	if tc.notStderr != "" && strings.Contains(stderr.String(), tc.notStderr) {
		t.Errorf("%s: stderr %q has %q", cmdline, stderr.String(), tc.notStderr)
	}
	if tc.stdout != "" && !strings.Contains(stdout.String(), tc.stdout) {
		t.Errorf("%s: no %q on stdout", cmdline, tc.stdout)
	}
	if tc.notStdout != "" && strings.Contains(stdout.String(), tc.notStdout) {
		t.Errorf("%s: unexpected %q on stdout", cmdline, tc.notStdout)
	}
	for _, m := range tc.moreStdout {
		if !strings.Contains(stdout.String(), m) {
			t.Errorf("%s: no %q on stdout", cmdline, m)
		}
	}
	if n := strings.Count(stdout.String(), "file operations failed"); n > 1 {
		t.Errorf("%s: the failure summary printed %d times", cmdline, n)
	}
	after := filesBelow(t, home)
	if tc.anyFiles {
		// not checked
	} else if !tc.moved {
		if !slices.Equal(before, after) {
			t.Errorf("%s: files below the group home changed: before %q, after %q", cmdline, before, after)
		}
	} else if len(after) != 1 || !strings.HasPrefix(filepath.Base(after[0]), "over.0.") {
		t.Errorf("%s: files below the group home %q, want only the over file of e2e.test under its crc name over.0.<hash>",
			cmdline, after)
	} else if b, rerr := os.ReadFile(filepath.Join(home, after[0])); rerr != nil || !bytes.Equal(b, content) {
		t.Errorf("%s: the converted over file %s is not the over file of e2e.test (%v)", cmdline, after[0], rerr)
	}
	if t.Failed() {
		t.Logf("%s stdout:\n%s\nstderr:\n%s", cmdline, stdout.String(), stderr.String())
	}
}

// unreadableData gives e2e.test a data file that cannot be read (mode 0), so that `convert -m`
// fails to move it, as in TestDoverctlConvertCopyFailure.
func unreadableData(t *testing.T, home string) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	data := filepath.Join(home, "e2e", "d.0.e2e.test")
	writeOver(t, data, []byte("first"))
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
}
