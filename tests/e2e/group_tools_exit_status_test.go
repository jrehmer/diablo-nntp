package e2e

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// exitCode is the exit status of a program run that did not end by a signal.
func exitCode(t *testing.T, out string, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() < 0 {
		t.Fatalf("%v\n%s", err, out)
	}
	return ee.ExitCode()
}

// runRefused runs a program that has to exit with status 1 (D-351) and returns its output.
func runRefused(t *testing.T, s *Site, name string, args ...string) string {
	t.Helper()
	out, err := s.TryRun(name, args...)
	if got := exitCode(t, out, err); got != 1 {
		t.Fatalf("%s %.120q: exit status %d, want 1\n%s", name, args, got, out)
	}
	return out
}

// TestDgrpctlExitStatus (D-351): dgrpctl exited with 0 also when it refused a command or
// could not do it. It exits with 1 then; the lines it prints are the same. A command that
// found nothing or had nothing to do still exits with 0. With hierarchy layouts the names
// of 230 characters are refused too. Fails before D-351: status 0 for every refusal.
func TestDgrpctlExitStatus(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"},
		NoStart: true, Config: map[string]string{"readergrouphash": "hierarchy"}})
	long := longName(hierNameMax+1, 'a')
	list := filepath.Join(s.Dir, "check.txt")
	// e2e.new is listed: exec deletes the groups of e2e.* that are not
	s.WriteFile(t, "check.txt", "e2e.test\ne2e.new\nold.one\tOne.\n")
	s.WriteFile(t, "long.txt", "e2e.test\ne2e.new\n"+long+"\tLong.\n")
	s.WriteFile(t, "empty.txt", "\n")

	run := func(status int, want, stdin string, args ...string) {
		t.Helper()
		out, err := runWith(t, s, stdin, nil, "dgrpctl", args...)
		if got := exitCode(t, out, err); got != status {
			t.Errorf("dgrpctl %.80q: exit status %d, want %d\n%s", args, got, status, out)
		}
		if !strings.Contains(out, want) {
			t.Errorf("dgrpctl %.80q: no %q in:\n%s", args, want, out)
		}
	}

	run(1, "Usage:", "")
	run(1, "Usage:", "", "nosuchcommand")
	run(1, "Usage:", "", "newgroup")
	run(1, "Usage:", "", "groupinfo")
	run(1, "Usage:", "<not-there@e2e>\n", "masscancel")
	run(1, ">> Newgroup: Illegal newsgroup name", "", "newgroup", "e2e..bad")
	run(1, ">> Newgroup: Illegal flag: yy", "", "newgroup", "e2e.flag", "yy")
	run(1, ">> Newgroup: Illegal newsgroup name", "", "modgroup", "e2e..bad", "y")
	run(1, ">> Newgroup: group "+long+" not created: ", "", "newgroup", long)
	run(0, ">> Newgroup: Created new group e2e.new flags=y", "", "newgroup", "e2e.new")
	run(0, ">> Newgroup: updated group e2e.new flags=m", "", "modgroup", "e2e.new", "m")

	run(1, ">> Rmgroup: Illegal newsgroup name", "", "rmgroup", "e2e..bad")
	run(0, ">> RmGroup: No group e2e.nosuch", "", "rmgroup", "e2e.nosuch")

	run(1, ">> adjust: missing newsgroup", "", "adjust")
	run(1, ">> adjust: missing field to adjust", "", "adjust", "e2e.new")
	run(1, ">> adjust: missing adjust value", "", "adjust", "e2e.new", "NE")
	run(1, ">> adjust: Illegal newsgroup name", "", "adjust", "e2e..bad", "NE", "1")
	run(1, ">> adjust: Illegal field: NY", "", "adjust", "e2e.new", "NY", "1")
	run(1, ">> adjust: group 'e2e.nosuch' not found", "", "adjust", "e2e.nosuch", "NE", "1")
	run(0, ">> adjust: NE for e2e.new adjusted from 0 to 1", "", "adjust", "e2e.new", "NE", "=1")

	run(1, ">> groupinfo: Illegal newsgroup name", "", "groupinfo", "e2e..bad")
	run(1, ">> groupinfo: Unable to access group active data", "", "groupinfo", "e2e.nosuch")
	// no article yet, so no over file
	run(0, "  Unable to open ", "", "groupinfo", "e2e.new")

	run(0, "e2e.new", "", "listactive", "e2e.*")
	run(0, "", "", "listactive", "nosuch.*")
	run(0, "", "", "listnewsgroups", "nosuch.*")
	run(0, "", "", "listgrouphash", "nosuch.*")

	run(1, ">> checkgroups: missing filename", "", "checkgroups")
	run(1, ">> checkgroups: cannot open ", "", "checkgroups", filepath.Join(s.Dir, "nosuch.txt"))
	run(1, ">> checkgroups: missing filename", "", "checkgroups", "exec")
	run(0, ">> checkgroups: no valid group in the list", "", "checkgroups", "exec", filepath.Join(s.Dir, "empty.txt"))
	run(0, "dgrpctl newgroup 'old.one'", "", "checkgroups", list)
	run(0, ">> Checkgroups: Group "+long+" not added: ", "", "checkgroups", filepath.Join(s.Dir, "long.txt"))
	run(1, ">> Checkgroups: Group "+long+" not added: ", "", "checkgroups", "exec", filepath.Join(s.Dir, "long.txt"))
	run(0, ">> Checkgroups: Added group old.one", "", "checkgroups", "exec", list)
	run(0, ">> RmGroup: Deleted group old.one", "", "rmgroup", "old.one")

	run(1, ">> masscancel: invalid group: e2e.nosuch", "", "masscancel", "e2e.nosuch")
	run(0, "", "", "masscancel", "e2e.new")
	run(0, "", "<not-there@e2e>\n", "masscancel", "e2e.new")
	run(0, ">> masscancel: invalid message-id: ", "\n", "masscancel", "e2e.new")
	run(1, ">> masscancel: invalid message-id: no-brackets", "no-brackets\n", "masscancel", "e2e.new")

	// masscancel writes the header of an empty over file; then it cannot be read as one
	out := s.Run(t, "dgrpctl", "groupinfo", "e2e.new")
	_, over, ok := strings.Cut(out, "overfile=")
	if !ok {
		t.Fatalf("no overfile= line:\n%s", out)
	}
	over, _, _ = strings.Cut(over, "\n")
	if err := os.MkdirAll(filepath.Dir(over), 0o755); err != nil {
		t.Fatal(err)
	}
	writeOver(t, over, nil)
	run(0, "", "", "masscancel", "e2e.new")
	good, err := os.ReadFile(over)
	if err != nil {
		t.Fatal(err)
	}
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(over, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write([]byte("x"))
	run(1, "  Error reading over header data", "", "groupinfo", "e2e.new")
	write(make([]byte, len(good)))
	run(1, "  Wrong version or byte order", "", "groupinfo", "e2e.new")
	write(good)
	run(0, "  overfile=", "", "groupinfo", "e2e.new")
	if os.Geteuid() != 0 {
		if err := os.Chmod(over, 0); err != nil {
			t.Fatal(err)
		}
		run(1, "  Unable to open ", "", "groupinfo", "e2e.new")
		run(1, "", "<not-there@e2e>\n", "masscancel", "e2e.new")
	}
}

// TestDsyncgroupsExitStatus (D-351): dsyncgroups exited with 0 also when it skipped a line
// of a list, refused an article number, did not create a group or did not do -D. It exits
// with 1 then, with the same lines, and the other groups are still changed. Fails before
// D-351: status 0.
func TestDsyncgroupsExitStatus(t *testing.T) {
	long := longName(hierNameMax+1, 'd')
	for _, tc := range []struct {
		name, body string
		args       []string
		status     int
		want       string
	}{
		{"clean", "e2e.ok 10 1 y\n\n.\n", nil, 0, "Creating e2e.ok"},
		{"clean delete", "e2e.ok 10 1 y\n.\n", []string{"-D"}, 0, "Deleting e2e.local"},
		{"long line", "e2e.long 10 1 y " + strings.Repeat("x", 4100) + "\ne2e.ok 10 1 y\n", nil, 1, "Line over 4095 bytes - skipping : e2e.long"},
		{"invalid name", "e2e..bad 10 1 y\ne2e.ok 10 1 y\n", nil, 1, "Invalid group name - skipping : e2e..bad"},
		{"negative number", "e2e.neg -1 1 y\ne2e.ok 10 1 y\n", nil, 1, "Invalid group begin or end number - skipping : e2e.neg"},
		{"malformed", "e2e.short 10 1\ne2e.ok 10 1 y\n", nil, 1, "Malformed active line - skipping : e2e.short"},
		{"out of range", "e2e.big 1000000000000000 1 y\ne2e.ok 10 1 y\n", nil, 1, "Article number out of range - skipping : e2e.big"},
		{"out of range -z", "e2e.big 1000000000000000 1 y\ne2e.ok 10 1 y\n", []string{"-z"}, 1, "Article number out of range - skipping : e2e.big"},
		{"-n out of range NE", "e2e.local 20 1 y\ne2e.ok 10 1 y\n", []string{"-NE", "-n", "-1000000000"}, 1, "Article number out of range - skipping NE : e2e.local"},
		{"-n out of range NX", "e2e.local 20 1 y\ne2e.ok 10 1 y\n", []string{"-X", "-n", "-1000000000"}, 1, "Article number out of range - skipping NX : e2e.local"},
		{"too long", long + " 10 1 y\ne2e.ok 10 1 y\n", nil, 1, "Not creating " + long + ": "},
		{"-D without dot", "e2e.ok 10 1 y\n", []string{"-D"}, 1, "has no \".\" line at its end: not deleting groups (-D)"},
		{"-D with a skipped line", "e2e.short 10 1\ne2e.ok 10 1 y\n.\n", []string{"-D"}, 1, "1 list lines were skipped: not deleting groups (-D)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.local"},
				NoStart: true, Config: map[string]string{"readergrouphash": "hierarchy"}})
			s.WriteFile(t, "list.txt", tc.body)
			args := append([]string{"-G", filepath.Join(s.Dir, "list.txt"), "-g"}, tc.args...)
			out, err := s.TryRun("dsyncgroups", args...)
			if got := exitCode(t, out, err); got != tc.status {
				t.Errorf("exit status %d, want %d\n%s", got, tc.status, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("no %q in:\n%s", tc.want, out)
			}
			if made := kpFields(t, s, "e2e.ok") != nil; made == strings.Contains(strings.Join(tc.args, " "), "-z") {
				t.Errorf("e2e.ok made=%v\n%s", made, out)
			}
		})
	}

	// the same from a server
	t.Run("server", func(t *testing.T) {
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.local"}, NoStart: true})
		port := dsyncPeer{Active: []string{"e2e..bad 10 1 y", "e2e.ok 10 1 y"}}.listen(t)
		out, err := s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-g")
		if got := exitCode(t, out, err); got != 1 || kpFields(t, s, "e2e.ok") == nil {
			t.Errorf("exit status %d, want 1 and e2e.ok made\n%s", got, out)
		}
	})
}
