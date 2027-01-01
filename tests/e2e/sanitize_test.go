package e2e

// Sanitizer builds. ci/build-on-host with E2E_SANITIZE builds the programs with the
// compiler's sanitizers (ASan, UBSan) and leaves the file e2e-sanitize at the top of the
// tree, next to DIABLO_BIN. Then TestMain points the sanitizers' reports into a directory
// of this run, and after the tests prints every report and fails the run when there is
// one. The daemons run detached, with their stderr closed or sent elsewhere, so a report
// on stderr would be lost; and a UBSan report does not stop the program, so no test
// would notice it.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// runSanitized runs the tests and returns the exit status: m.Run's, or 1 when the tests
// passed but a sanitizer reported something, or 2 when the report directory cannot be
// set up.
func runSanitized(m *testing.M) int {
	san, err := sanitizeSetup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 2
	}
	sanRun = san
	code := m.Run()
	if san != nil && san.report(os.Stderr) > 0 && code == 0 {
		code = 1
	}
	return code
}

// sanitizeMarker is the file at the top of the tree that build-on-host writes for a
// sanitizer build: the sanitizer list, the compiler and the sanitizer flags, one a line.
const sanitizeMarker = "e2e-sanitize"

// sanRun is this run's report directory, nil when DIABLO_BIN is no sanitizer build.
var sanRun *sanitizeRun

// asanBuild reports whether DIABLO_BIN is an AddressSanitizer build. Resident sizes say
// little there: ASan keeps freed memory in quarantine instead of reusing it, so a check
// that wants the resident size flat is left out (the rest of its test still runs). It also
// ignores mlock(), and has a malloc() of its own, as some preloaded test libraries have.
func asanBuild() bool {
	bin := os.Getenv(EnvBin)
	if bin == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(bin, "..", sanitizeMarker))
	if err != nil {
		return false
	}
	first, _, _ := strings.Cut(string(b), "\n")
	for _, s := range strings.Split(strings.TrimSpace(first), ",") {
		if s == "address" {
			return true
		}
	}
	return false
}

// sanitizeRun is the report directory of a run against a sanitizer build.
type sanitizeRun struct {
	dir   string   // the reports: san.<pid>
	list  string   // the sanitizers, from the marker
	cc    string   // the compiler of the build, from the marker
	flags []string // the build's sanitizer flags, from the marker
}

// sanitizeSetup returns nil when DIABLO_BIN is unset or is no sanitizer build. Else it
// makes the report directory and sets ASAN_OPTIONS and UBSAN_OPTIONS for every program
// the tests start (they pass os.Environ on; the ones that set their own environment add
// sanitizeEnv()). Options already in the environment are kept, except log_path.
func sanitizeSetup() (*sanitizeRun, error) {
	bin := os.Getenv(EnvBin)
	if bin == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(bin, "..", sanitizeMarker))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sanitizer marker: %w", err)
	}
	dir, err := os.MkdirTemp("", "e2e-san-")
	if err != nil {
		return nil, fmt.Errorf("sanitizer report directory: %w", err)
	}
	// The options are a colon list, split on white space too.
	if strings.ContainsAny(dir, ": \t\n") {
		_ = os.Remove(dir)
		return nil, fmt.Errorf("sanitizer report directory %q: has a colon or white space (set TMPDIR)", dir)
	}
	// Run as root, the daemons switch to news, which must be able to write here.
	if os.Geteuid() == 0 {
		if err := os.Chmod(dir, 0o1777); err != nil {
			_ = os.Remove(dir)
			return nil, fmt.Errorf("sanitizer report directory: %w", err)
		}
	}
	// Options already in the environment go between our defaults and our log_path, so
	// they can change the defaults but not where the reports go: a later option wins,
	// and log_path must stay this run's directory or the reports would go unseen.
	set := func(name, defaults, last string) {
		v := defaults
		if e := os.Getenv(name); e != "" {
			v += ":" + e
		}
		os.Setenv(name, v+":"+last)
	}
	// One log_path for both: in a build with both runtimes they share the setting, and
	// with two different paths gcc's build sent the ASan report to the UBSan file and the
	// UBSan report to stderr. The reports are san.<pid> (plus a log_suffix, if one is
	// set). detect_leaks=0: LeakSanitizer reports what a short-lived program does not
	// free before it exits, which is not a bug here. verify_asan_link_order=0: the fault
	// injection tests preload shims (preloadShim) ahead of the ASan runtime.
	logPath := "log_path=" + filepath.Join(dir, "san")
	set("ASAN_OPTIONS", "detect_leaks=0:verify_asan_link_order=0", logPath)
	set("UBSAN_OPTIONS", "print_stacktrace=1:halt_on_error=0", logPath)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	r := &sanitizeRun{dir: dir, list: strings.TrimSpace(lines[0])}
	if len(lines) > 1 {
		r.cc = strings.TrimSpace(lines[1])
	}
	if len(lines) > 2 {
		r.flags = strings.Fields(lines[2])
	}
	fmt.Fprintf(os.Stderr, "e2e: sanitizer build (%s): reports go to %s\n", r.list, dir)
	return r, nil
}

// sanCompiler returns the sanitizer build's compiler as words (it may be more than one:
// CC='ccache gcc'), from the marker; the test fails when the marker names no compiler or
// no flags (a marker from before they were recorded), so nothing indexes an empty list.
func sanCompiler(t *testing.T) []string {
	t.Helper()
	w := strings.Fields(sanRun.cc)
	if len(w) == 0 || len(sanRun.flags) == 0 {
		t.Fatalf("the sanitizer marker names no compiler or flags (a build from before they were recorded? rebuild)")
	}
	return w
}

// sanitizeEnv returns ASAN_OPTIONS and UBSAN_OPTIONS as TestMain set them, for a program a
// test starts with an environment of its own (cmd.Env without os.Environ()); empty on a
// plain build.
func sanitizeEnv() []string {
	var env []string
	for _, k := range []string{"ASAN_OPTIONS", "UBSAN_OPTIONS"} {
		if v, ok := os.LookupEnv(k); ok && sanRun != nil {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Limits for the reports that report prints; the rest stay in the directory.
const (
	sanitizeShowFiles = 20
	sanitizeShowBytes = 16 << 10
)

// report prints the reports to w and returns how many there are; a directory it
// cannot read counts as one. The directory is removed when it holds none, and kept
// (and named) otherwise.
func (r *sanitizeRun) report(w io.Writer) int {
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		fmt.Fprintf(w, "e2e: sanitizer reports: %v\n", err)
		return 1
	}
	var names []string
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		// kept even when empty: a forked daemon child that outlives the tests and reports
		// later still has a place for its report (it is then not counted)
		return 0
	}
	sort.Strings(names)
	fmt.Fprintf(w, "e2e: FAIL: %d sanitizer report(s) (%s build) in %s\n", len(names), r.list, r.dir)
	for i, n := range names {
		if i == sanitizeShowFiles {
			fmt.Fprintf(w, "e2e: ... %d more in %s\n", len(names)-i, r.dir)
			break
		}
		b, err := os.ReadFile(filepath.Join(r.dir, n))
		if err != nil {
			fmt.Fprintf(w, "=== %s: %v\n", n, err)
			continue
		}
		cut := ""
		if len(b) > sanitizeShowBytes {
			b, cut = b[:sanitizeShowBytes], fmt.Sprintf("\n... (cut at %d bytes)", sanitizeShowBytes)
		}
		fmt.Fprintf(w, "=== %s\n%s%s\n", n, b, cut)
	}
	return len(names)
}

// TestSanitizeReport checks report on its own (no sanitizer build needed): an empty
// directory counts nothing and is kept; empty files are skipped; each other file is
// counted and printed, and the directory is kept.
func TestSanitizeReport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "san")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &sanitizeRun{dir: dir, list: "address,undefined"}
	var out strings.Builder
	if n := r.report(&out); n != 0 || out.Len() != 0 {
		t.Fatalf("empty directory: %d reports, output %q", n, out.String())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("empty directory not kept: %v", err)
	}
	files := map[string]string{
		"asan.101":  "==101==ERROR: AddressSanitizer: heap-buffer-overflow\n",
		"ubsan.202": "lib/x.c:7:3: runtime error: signed integer overflow\n",
		"ubsan.303": "",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	if n := r.report(&out); n != 2 {
		t.Fatalf("got %d reports, want 2:\n%s", n, out.String())
	}
	for _, want := range []string{"=== asan.101", "heap-buffer-overflow", "=== ubsan.202", "signed integer overflow", dir} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "ubsan.303") {
		t.Errorf("empty file printed:\n%s", out.String())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("directory with reports not kept: %v", err)
	}
}

// TestSanitizeCatches checks the report path end to end on a sanitizer build: a small C
// program, built with the build's compiler and sanitizer flags and started with the
// options the tests pass on to the daemons (as the test's own user, not news) plus one
// more log_path, must leave its reports there: a log_path that comes last wins, as
// TestMain's does. -fwrapv comes before the build's flags, as Perl's compiler options do
// in a build with Perl: with it gcc drops the signed overflow check unless the flags undo
// it. Its reports stay in its own temporary directory, so they do not fail the run.
func TestSanitizeCatches(t *testing.T) {
	if sanRun == nil {
		t.Skip("DIABLO_BIN is no sanitizer build")
	}
	ccw := sanCompiler(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "catch.c")
	// argc is 1: the index and the sum are not constants, so the compiler keeps both faults
	prog := `#include <limits.h>
#include <stdlib.h>
int main(int argc, char **argv) {
	volatile int i = INT_MAX;
	char *p = malloc(8);
	volatile char c;
	(void)argv;
	i += argc;		/* UBSan: signed integer overflow */
	c = p[7 + argc];	/* ASan: heap-buffer-overflow, one past the end */
	(void)c;
	free(p);
	return i == 0;
}
`
	if err := os.WriteFile(src, []byte(prog), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "catch")
	args := append(append(ccw[1:], "-g", "-O0", "-fwrapv"), sanRun.flags...)
	cc := exec.Command(ccw[0], append(args, src, "-o", exe)...)
	if out, err := cc.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cc.Args, " "), err, out)
	}
	// Its reports go to a directory of its own, so that nothing has to be told apart by
	// file name (log_exe_name, log_suffix) and no report of another process is touched: the
	// options TestMain set, with one more log_path after them, which wins as TestMain's own
	// does over the options it inherited.
	probe := filepath.Join(dir, "reports")
	if err := os.Mkdir(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != "ASAN_OPTIONS" && k != "UBSAN_OPTIONS" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	for _, k := range []string{"ASAN_OPTIONS", "UBSAN_OPTIONS"} {
		cmd.Env = append(cmd.Env, k+"="+os.Getenv(k)+":log_path="+filepath.Join(probe, "san"))
	}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("%s did not run: %v", exe, err)
	}
	pid := cmd.ProcessState.Pid()
	t.Logf("%s: %v, output %q", exe, err, out)
	// what each sanitizer writes at the start of its report
	var want []string
	for _, s := range strings.Split(sanRun.list, ",") {
		switch s {
		case "address":
			want = append(want, "ERROR: AddressSanitizer: heap-buffer-overflow")
		case "undefined":
			want = append(want, "runtime error: signed integer overflow")
		}
	}
	var got strings.Builder
	ents, err := os.ReadDir(probe)
	if err != nil {
		t.Fatal(err)
	}
	var mine []string
	for _, e := range ents {
		f := filepath.Join(probe, e.Name())
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		got.Write(b)
		mine = append(mine, f)
	}
	t.Logf("reports of pid %d: %v\n%s", pid, mine, got.String())
	for _, w := range want {
		if !strings.Contains(got.String(), w) {
			t.Errorf("no %q in the reports of pid %d in %s: with the options the daemons get, their reports would be lost too", w, pid, probe)
		}
	}
}
