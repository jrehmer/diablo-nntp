package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestDgrpctlUnknownOption (D-779): dgrpctl printed the usage at an unknown option and then
// carried out the command. It stops now, names the option and prints the usage on standard
// error, status 1, and the active file is unchanged. Arguments after the command word that
// start with "-" work as before. listgrouphash with an unknown hash name is refused. Fails
// before: the group is removed.
func TestDgrpctlUnknownOption(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	for _, args := range [][]string{
		{"-z", "rmgroup", "e2e.test"},
		{"-s", "--dry-run", "rmgroup", "e2e.test"},
		{"-", "rmgroup", "e2e.test"},
		{"-x"},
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
func TestDsyncgroupsUnknownOption(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	s.WriteFile(t, "list.txt", "e2e.made 10 1 y\n.\n")
	list := filepath.Join(s.Dir, "list.txt")
	base := []string{"-G", list, "-g", "-D"}
	cases := map[string][]string{"-q": {"-q"}, "--dry-run": {"--dry-run"}, "-": {"-"}}
	for _, o := range []string{"-f", "-F", "-G", "-h", "-M", "-p", "-U", "-u", "-w"} {
		cases[o] = []string{o}
	}
	for option, extra := range cases {
		before := s.ReadFile(t, "dactive.kp")
		want := "Missing argument: " + option + "\n"
		if option == "-q" || option == "--dry-run" || option == "-" {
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
}
