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
//
// D-788: an unknown form of md5, or a value out of range after it, is refused too. Fails
// before: the names of another method are listed, status 0. The valid forms work, and so
// does readergrouphash in diablo.config.
//
// D-802: so are letters after a number of :B, /N or \N and parts in another order than :B,
// then levels of one kind, on the command line and in diablo.config. Fails before: status 0,
// and the letters or the misplaced part are dropped. doverctl convert names the value it
// refuses. Fails before: the value is taken, or not named.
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
		for _, hash := range []string{"nosuchhash", "md5-128", "md5-16/4", "md5-128/4", "md5x",
			"md5x/4", "md532", "md5_64", "md5-32x", "md5-32x/4", "md5-32:0", "md5:201",
			"md5-64/0", `md5-32\0`,
			"md5-32:20x", "md5-32:20x/4", "md5-32/4x", "md5-32/4x/4", "md5-32/4/4x", `md5-64\2x`,
			"md5/4:20", "md5/4:20/8", `md5/4\2`, `md5\2/4`, "md5:20:30/4",
			"md5-32/2/2/2/2/2/2/2/2/2/2/7", "md5-32/4294967300", "md5:4294967316/4"} {
			out, err := s.TryRun("dgrpctl", cmd, "e2e.*", hash)
			if got := exitCode(t, out, err); got != 1 || out != ">> listgrouphash: unknown hash: "+hash+"\n" {
				t.Errorf("%s with hash %s: exit status %d, want 1\n%s", cmd, hash, got, out)
			}
		}
		for _, hash := range []string{"crc", "md5", "MD5", "md5-32", "md5-64", "md5-32:20", "md5:16/4",
			"md5-64:20/16", "md5-32/4/4", `md5-64\2\2`, "md5-32/2/2/2/2/2/2/2/2/2/2",
			"hierarchy", "hierarchy-full"} {
			if out := s.Run(t, "dgrpctl", cmd, "e2e.*", hash); !strings.HasSuffix(out, " e2e.test\n") {
				t.Errorf("%s with hash %s:\n%s", cmd, hash, out)
			}
		}
	}

	for _, c := range []struct{ src, dst, want string }{
		{"md5-32/4x", "crc", "Missing or bad src hash method: md5-32/4x\n"},
		{"crc", "md5/4:20/8", "Missing or bad dst hash method: md5/4:20/8\n"},
	} {
		out, err := s.TryRun("doverctl", "convert", c.src, c.dst)
		if got := exitCode(t, out, err); got != 1 || !strings.Contains(out, c.want) {
			t.Errorf("doverctl convert %s %s: exit status %d, want 1 and %q:\n%s", c.src, c.dst, got, c.want, out)
		}
	}

	config := s.ReadFile(t, "diablo.config")
	for hash, valid := range map[string]bool{"md5-32/4": true, "md5-64:20/16": true, `md5-64\2\2`: true,
		"md5x/4": false, "md5-128/4": false, "md5-32:20x/4": false, "md5-32/4x": false,
		"md5/4:20/8": false, `md5/4\2`: false} {
		s.WriteFile(t, "hash.config", config+"\nreadergrouphash "+hash+"\n")
		out, err := s.TryRun("dgrpctl", "-C"+filepath.Join(s.Dir, "hash.config"), "listgrouphash", "e2e.*")
		want := 0
		if !valid {
			want = 1
		}
		if got := exitCode(t, out, err); got != want {
			t.Errorf("readergrouphash %s: exit status %d, want %d\n%s", hash, got, want, out)
		}
		if !valid && !strings.Contains(out, "Unknown diablo.config command: readergrouphash "+hash+"\n") {
			t.Errorf("readergrouphash %s: the option and the value are not named:\n%s", hash, out)
		}
	}
}

// TestDsyncgroupsUnknownOption (D-779): dsyncgroups said "Unknown option" and went on, and an
// option without its argument at the end was taken as not given (-p crashed). It stops now
// with status 1, before a list is read. Fails before: the group of the list is made.
// Letters after an option without an argument are refused too (-Dz was -D and deleted);
// a value in the same word works. So are letters that -N or -X does not know and a -d level
// that is not a number; the valid forms of the three work.
//
// D-784: a next word that starts with "-" is not the argument of an option, and -M takes one
// status letter. Fails before: "-M -z" was no dry run, and -D deleted e2e.test.
//
// D-802: the whole value of -p is a port number from 1 to 65535. Fails before: "119abc" was
// taken for 119 and 65536 was taken as it stood, and the list was applied.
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

	// -n takes a negative number and -P names its range: both refused "-z" before, too
	refused := map[string]string{"-n": "-n must be -1000000000..1000000000\n", "-P": "-P must be 0..10000\n"}
	for _, o := range []string{"-B", "-f", "-F", "-G", "-h", "-M", "-p", "-w"} {
		refused[o] = "Missing argument: " + o + "\n"
	}
	for option, want := range refused {
		before := s.ReadFile(t, "dactive.kp")
		out, err := s.TryRun("dsyncgroups", "-G", list, "-D", option, "-z")
		if got := exitCode(t, out, err); got != 1 || out != want {
			t.Errorf("dsyncgroups -D %s -z: exit status %d, want 1 and %q:\n%s", option, got, want, out)
		}
		if after := s.ReadFile(t, "dactive.kp"); after != before {
			t.Errorf("dsyncgroups -D %s -z changed the active file:\n%s", option, after)
		}
	}
	for _, m := range [][]string{{"-Mz"}, {"-MY"}, {"-Myy"}, {"-M", "moderated"}, {"-M", ""}, {"-M", "=e2e.test"}} {
		before := s.ReadFile(t, "dactive.kp")
		out, err := s.TryRun("dsyncgroups", append([]string{"-G", list, "-g", "-D"}, m...)...)
		if got := exitCode(t, out, err); got != 1 || out != "-M must be y, m, n, x or j\n" {
			t.Errorf("dsyncgroups %q: exit status %d, want 1:\n%s", m, got, out)
		}
		if after := s.ReadFile(t, "dactive.kp"); after != before {
			t.Errorf("dsyncgroups %q changed the active file:\n%s", m, after)
		}
	}
	for _, p := range [][]string{{"-p", "119abc"}, {"-p119abc"}, {"-p", "119 "}, {"-p", ""}, {"-p", "nntp"},
		{"-p", "0"}, {"-p", "65536"}, {"-p", "4294967415"}} {
		before := s.ReadFile(t, "dactive.kp")
		value := strings.TrimPrefix(p[0], "-p")
		if len(p) > 1 {
			value = p[1]
		}
		want := "Illegal port option: -p " + value + "\n"
		out, err := s.TryRun("dsyncgroups", append([]string{"-G", list, "-g", "-D"}, p...)...)
		if got := exitCode(t, out, err); got != 1 || out != want {
			t.Errorf("dsyncgroups %q: exit status %d, want 1 and %q:\n%s", p, got, want, out)
		}
		if after := s.ReadFile(t, "dactive.kp"); after != before {
			t.Errorf("dsyncgroups %q changed the active file:\n%s", p, after)
		}
	}
	for _, p := range []string{"-p1", "-p119", "-p65535", "-p0x77"} {
		s.Run(t, "dsyncgroups", "-G", list, "-z", p)
	}
	for _, m := range []string{"y", "m", "n", "x", "j"} {
		s.Run(t, "dsyncgroups", "-G", list, "-z", "-M", m)
		s.Run(t, "dsyncgroups", "-G", list, "-z", "-M"+m)
	}
	// each argument as a word of its own; a user name and a password may start with "-"
	kp := filepath.Join(s.Dir, "dactive.kp")
	s.Run(t, "dsyncgroups", "-G", list, "-z", "-C", filepath.Join(s.Dir, "diablo.config"),
		"-f", kp, "-F", kp, "-w", "e2e.*", "-B", "127.0.0.1", "-p", "119",
		"-n", "-5", "-P", "20", "-U", "-name", "-u", "-secret")

	args := []string{"-C" + filepath.Join(s.Dir, "diablo.config"), "-G" + list, "-g", "-we2e.m*", "-d2", "-NBX", "-P50", "-n0"}
	s.Run(t, "dsyncgroups", args...)
	if after := s.ReadFile(t, "dactive.kp"); !strings.Contains(after, "e2e.made") {
		t.Errorf("dsyncgroups %q: e2e.made is not in the active file:\n%s", args, after)
	}
	for _, o := range []string{"-NB", "-NE", "-NX", "-NBE", "-NR", "-X", "-XE", "-XX", "-NB,E", "-XE,X", "-d", "-d2", "-d0x1"} {
		s.Run(t, "dsyncgroups", "-G", list, "-z", o)
	}
}
