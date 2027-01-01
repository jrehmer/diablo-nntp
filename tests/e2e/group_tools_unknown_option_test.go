package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDgrpctlUnknownOption (D-779): dgrpctl printed the usage at an unknown option and then
// carried out the command. It stops now, names the option and prints the usage on standard
// error, status 1, and the active file is unchanged. Arguments after the command word that
// start with "-" work as before. listgrouphash with an unknown hash name is refused. Fails
// before: the group is removed. Letters after -s or -V are refused the same way; a file
// name after -C in the same word works.
func TestDgrpctlUnknownOption(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	for _, args := range [][]string{
		{"-z", "rmgroup", "e2e.test"},
		{"-s", "--dry-run", "rmgroup", "e2e.test"},
		{"-", "rmgroup", "e2e.test"},
		{"-x"},
		{"-sxyz", "rmgroup", "e2e.test"},
		{"-sV", "rmgroup", "e2e.test"},
		{"-Vx", "rmgroup", "e2e.test"},
	} {
		before := s.ReadFile(t, "dactive.kp")
		stdout, stderr, err := runWithStdin(s, "", "dgrpctl", args...)
		if got := exitCode(t, stdout+stderr, err); got != 1 {
			t.Errorf("dgrpctl %q: exit status %d, want 1\n%s%s", args, got, stdout, stderr)
		}
		option := args[0]
		if option == "-s" {
			option = args[1]
		}
		if stdout != "" || !strings.Contains(stderr, "dgrpctl: unknown option: "+option+"\n") ||
			!strings.Contains(stderr, "Usage:") {
			t.Errorf("dgrpctl %q: stdout %q, stderr:\n%s", args, stdout, stderr)
		}
		if after := s.ReadFile(t, "dactive.kp"); after != before {
			t.Errorf("dgrpctl %q changed the active file:\n%s", args, after)
		}
	}

	conf := "-C" + filepath.Join(s.Dir, "diablo.config")
	if out := s.Run(t, "dgrpctl", conf, "groupinfo", "e2e.test"); !strings.Contains(out, "e2e.test") {
		t.Errorf("dgrpctl %s groupinfo:\n%s", conf, out)
	}

	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=10")
	if out := s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "-5"); !strings.Contains(out, "adjusted from 10 to 5") {
		t.Errorf("adjust NE -5:\n%s", out)
	}
	out, err := runWith(t, s, "e2e.test\te2e group\n", nil, "dgrpctl", "checkgroups", "-")
	if got := exitCode(t, out, err); got != 0 {
		t.Errorf("checkgroups -: exit status %d\n%s", got, out)
	}

	for _, cmd := range []string{"listgrouphash", "listgrouphashfile"} {
		out, err := s.TryRun("dgrpctl", cmd, "e2e.*", "nosuchhash")
		if got := exitCode(t, out, err); got != 1 || out != ">> listgrouphash: unknown hash: nosuchhash\n" {
			t.Errorf("%s with an unknown hash: exit status %d\n%s", cmd, got, out)
		}
		for _, hash := range []string{"crc", "md5", "md5-64:20/16", "hierarchy"} {
			if out := s.Run(t, "dgrpctl", cmd, "e2e.*", hash); !strings.HasSuffix(out, " e2e.test\n") {
				t.Errorf("%s with hash %s:\n%s", cmd, hash, out)
			}
		}
	}
}

// TestDsyncgroupsUnknownOption (D-779): dsyncgroups said "Unknown option" and went on, and an
// option without its argument at the end was taken as not given (-p crashed). It stops now
// with status 1, before a list is read. Fails before: the group of the list is made.
// Letters after an option without an argument are refused too (-Dz was -D and deleted);
// a value in the same word works. So are letters that -N or -X does not know and a -d level
// that is not a number; the valid forms of the three work.
func TestDsyncgroupsUnknownOption(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	s.WriteFile(t, "list.txt", "e2e.made 10 1 y\n.\n")
	list := filepath.Join(s.Dir, "list.txt")
	base := []string{"-G", list, "-g", "-D"}
	cases := map[string][]string{"-q": {"-q"}, "--dry-run": {"--dry-run"}, "-": {"-"}}
	for _, o := range []string{"-f", "-F", "-G", "-h", "-M", "-p", "-U", "-u", "-w"} {
		cases[o] = []string{o}
	}
	joined := []string{"-ax", "-Dz", "-gz", "-iz", "-mz", "-oz", "-Vx", "-vz", "-zD",
		"-Nz", "-NBz", "-Xz", "-XEz", "-dz", "-d2z"}
	for _, o := range joined {
		cases[o] = []string{o}
	}
	// -Dz without another -D or -g: it was -D, which deletes e2e.test
	active := s.ReadFile(t, "dactive.kp")
	out, err := s.TryRun("dsyncgroups", "-G", list, "-Dz")
	if got := exitCode(t, out, err); got != 1 || out != "Unknown option: -Dz\n" {
		t.Errorf("dsyncgroups -Dz: exit status %d, want 1:\n%s", got, out)
	}
	if after := s.ReadFile(t, "dactive.kp"); after != active {
		t.Errorf("dsyncgroups -Dz changed the active file:\n%s", after)
	}
	for option, extra := range cases {
		before := s.ReadFile(t, "dactive.kp")
		want := "Missing argument: " + option + "\n"
		if option == "-q" || option == "--dry-run" || option == "-" || slices.Contains(joined, option) {
			want = "Unknown option: " + option + "\n"
		}
		out, err := s.TryRun("dsyncgroups", append(append([]string{}, base...), extra...)...)
		if got := exitCode(t, out, err); got != 1 || out != want {
			t.Errorf("dsyncgroups %s: exit status %d, want 1 and %q:\n%s", option, got, want, out)
		}
		if after := s.ReadFile(t, "dactive.kp"); after != before {
			t.Errorf("dsyncgroups %s changed the active file:\n%s", option, after)
		}
	}

	args := []string{"-C" + filepath.Join(s.Dir, "diablo.config"), "-G" + list, "-g", "-we2e.m*", "-d2", "-NBX", "-P50", "-n0"}
	s.Run(t, "dsyncgroups", args...)
	if after := s.ReadFile(t, "dactive.kp"); !strings.Contains(after, "e2e.made") {
		t.Errorf("dsyncgroups %q: e2e.made is not in the active file:\n%s", args, after)
	}
	for _, o := range []string{"-NB", "-NE", "-NX", "-NBE", "-NR", "-X", "-XE", "-XX", "-NB,E", "-XE,X", "-d", "-d2", "-d0x1"} {
		s.Run(t, "dsyncgroups", "-G", list, "-z", o)
	}
}
