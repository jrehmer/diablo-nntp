package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// unreadableDir opens a directory where read(2) of one fails, to give a program an input
// that cannot be read; elsewhere the test is skipped.
func unreadableDir(t *testing.T, dir string) *os.File {
	t.Helper()
	if _, err := os.ReadFile(dir); err == nil {
		t.Skip("read(2) of a directory does not fail on this platform")
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// TestDsyncgroupsFileReadError (D-351): a -G file that cannot be read gave status 0 and no
// line without -D. Now it says so and exits 1, also with -z. A whole file without the "."
// line is used as before without -D.
func TestDsyncgroupsFileReadError(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	unreadableDir(t, s.Dir)
	for _, extra := range [][]string{nil, {"-z"}} {
		out, err := s.TryRun("dsyncgroups", append([]string{"-G", s.Dir, "-g"}, extra...)...)
		if got := exitCode(t, out, err); got != 1 {
			t.Errorf("%q: exit status %d, want 1\n%s", extra, got, out)
		}
		if !strings.Contains(out, "-G file "+s.Dir+": read error (") || strings.Contains(out, "(-D)") {
			t.Errorf("%q: want a read error line:\n%s", extra, out)
		}
	}
	s.WriteFile(t, "list.txt", "e2e.made 10 1 y\n")
	out := s.Run(t, "dsyncgroups", "-G", filepath.Join(s.Dir, "list.txt"), "-g")
	if kpFields(t, s, "e2e.made") == nil {
		t.Errorf("the group of a file without a \".\" line was not made:\n%s", out)
	}
}

// TestDgrpctlMasscancelReadError (D-351): a standard input that cannot be read was taken as
// an empty one, status 0. Now it is 1; an empty input is still 0.
func TestDgrpctlMasscancelReadError(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	f := unreadableDir(t, s.Dir)
	cmd := exec.Command(filepath.Join(s.Bin, "dgrpctl"), "masscancel", "e2e.test")
	cmd.Dir, cmd.Env, cmd.Stdin = s.Dir, append(os.Environ(), s.Env...), f
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	if got := exitCode(t, b.String(), err); got != 1 ||
		!strings.Contains(b.String(), ">> masscancel: cannot read standard input: ") {
		t.Errorf("exit status %d, want 1 and a \"cannot read\" line:\n%s", got, b.String())
	}
	out, err := runWith(t, s, "", nil, "dgrpctl", "masscancel", "e2e.test")
	if got := exitCode(t, out, err); got != 0 || out != "" {
		t.Errorf("empty input: exit status %d\n%s", got, out)
	}
}

// TestDgrpctlOverviewReadError (D-351): dgrpctl masscancel took an over file whose header it
// could not read for a bad one and re-initialized it: the overview of the group was lost.
// Now the file is unchanged and the status is 1.
func TestDgrpctlOverviewReadError(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("the fault shim needs the path of a descriptor")
	}
	so := preloadShim(t, "readfail", readFailSource)
	s, id, over := overReaderSite(t)
	before, err := os.ReadFile(over)
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(s.Dir, "readfail.mark")
	out, err := runWith(t, s, id+"\n", []string{"LD_PRELOAD=" + so,
		"READFAIL_PATH=/" + filepath.Base(over), "READFAIL_CALL=1", "READFAIL_MARK=" + mark},
		"dgrpctl", "masscancel", "e2e.test")
	if _, e := os.Stat(mark); e != nil {
		t.Fatalf("no read failed:\n%s", out)
	}
	if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, "e2e.test: overview read failed: ") {
		t.Errorf("exit status %d, want 1 and \"overview read failed\":\n%s", got, out)
	}
	if after, _ := os.ReadFile(over); !bytes.Equal(before, after) {
		t.Errorf("%s changed (%d bytes, were %d):\n%s", over, len(after), len(before), out)
	}
}
