package e2e

// The dgrpctl commands for the changes a checkgroups did not make (over the limit, or not
// allowed by the newgroup and rmgroup lines of dcontrol.ctl), which dreaderd writes to the
// control log (and so to the mail) and "dgrpctl checkgroups" without exec prints, are meant to
// be run in a shell by the admin. Their group names and descriptions come from the checkgroups
// text, so they are written in single quotes (DgrpctlArgs() in lib/subs.c): the shell gives
// dgrpctl each of them as one argument, exactly as it was. Before, the description was in
// double quotes, in which the shell expands $, backquotes and backslashes, and the name was not
// quoted at all.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cmdQuoteCases: the new group of the list and its description (also that of e2e.flip, which
// the list makes moderated), and the existing group the list leaves out (to be removed).
var cmdQuoteCases = []struct{ name, group, desc, gone string }{
	{"plain", "e2e.first", "A plain description.", "e2e.gone"},
	{"double quotes", "e2e.first", `The "first" group.`, "e2e.gone"},
	{"dollar", "e2e.first", `Costs $HOME today.`, "e2e.gone"},
	{"command substitution", "e2e.first", "Made by $(echo SUBST1) and `echo SUBST2`.", "e2e.gone"},
	{"backslash", "e2e.first", `A \\ backslash and \$HOME.`, "e2e.gone"},
	{"single quote", "e2e.first", `It's the first group.`, "e2e.gone"},
	{"all at once", "e2e.first", "Say \"hi\", pay $5 for `id` and it's done.", "e2e.gone"},
	{"names with a semicolon", "e2e.first;echo", "A plain description.", "e2e.gone;echo"},
	{"description starting with -C", "e2e.first", "-C programming.", "e2e.gone"},
}

// cmdQuoteModes: the dcontrol.ctl lines after the checkgroups line. With cgGroupLines the 13
// changes of the list are over the limit of 10; with drop lines none is allowed.
var cmdQuoteModes = []struct{ name, lines string }{
	{"over the limit", cgGroupLines},
	{"not allowed", "newgroup:*:*:drop\nrmgroup:*:*:drop\n"},
}

// cmdQuoteBody is the list of a checkgroups: e2e.test, the new group, e2e.flip as moderated and
// ten more new groups. With the removal of gone that makes 13 changes.
func cmdQuoteBody(group, desc string) []string {
	body := []string{"e2e.test\tTest.", group + "\t" + desc, "e2e.flip\t" + desc + " (Moderated)"}
	for i := 1; i <= 10; i++ {
		body = append(body, fmt.Sprintf("e2e.more%d\tMore.", i))
	}
	return body
}

// cmdQuoteWant is what the shell must give dgrpctl for the three commands of a case: the
// newgroup of the new group, the modgroup of e2e.flip and the rmgroup of gone.
func cmdQuoteWant(group, desc, gone string) [][]string {
	return [][]string{
		{"<newgroup>", "<" + group + ">", "<y>", "<>", "<" + desc + ">"},
		{"<modgroup>", "<e2e.flip>", "<m>", "<>", "<" + desc + " (Moderated)>"},
		{"<rmgroup>", "<" + gone + ">"},
	}
}

// cmdQuoteSite feeds the checkgroups of a case to a reader site with e2e.test, e2e.flip (not
// moderated) and gone, and returns the site and the control log once it was processed.
func cmdQuoteSite(t *testing.T, group, desc, gone, lines string) (*Site, string) {
	t.Helper()
	s := cgSiteArt(t, []string{"e2e.test", "e2e.flip", gone}, map[string]string{
		"dcontrol.ctl": cgLogLine + "checkgroups:*:e2e.*:doit\n" + lines}, cgArticle(t, "", nil, cmdQuoteBody(group, desc)...))
	log := cgDone(t, s)
	if !strings.Contains(log, "NOT made") || !strings.Contains(log, "the commands follow") {
		t.Fatalf("the changes were made, or no commands were logged:\n%s", log)
	}
	return s, log
}

// cmdLines returns the lines of out that are dgrpctl commands.
func cmdLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "dgrpctl ") {
			lines = append(lines, l)
		}
	}
	return lines
}

// cmdShellArgs runs line in a shell in which dgrpctl is a function that only prints its
// arguments, each as <argument> on a line of its own, and returns those lines.
func cmdShellArgs(t *testing.T, line string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "dgrpctl() { for a in \"$@\"; do printf '<%s>\\n' \"$a\"; done; }\n"+line)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/e2e-no-home"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("sh: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
}

// cmdWantArgs checks that for each of want one of the lines gives dgrpctl exactly those
// arguments through the shell.
func cmdWantArgs(t *testing.T, lines []string, want [][]string) {
	t.Helper()
	var got [][]string
	for _, l := range lines {
		got = append(got, cmdShellArgs(t, l))
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g []string) bool { return slices.Equal(g, w) }) {
			t.Errorf("no command gives dgrpctl %q", w)
		}
	}
	if t.Failed() {
		for i, l := range lines {
			t.Logf("command: %s\n    a shell gives dgrpctl %q", l, got[i])
		}
	}
}

// TestCheckgroupsCommandsQuoted: the newgroup, modgroup and rmgroup commands that dreaderd logs,
// over the limit and when not allowed (the six places that write them), each read back through
// a shell, give dgrpctl the group names and the descriptions of the list exactly. Fails before
// the quoting for every case with double quotes, $, backquotes, backslashes or a semicolon in a
// name; the plain, the single quote and the -C cases pass before too.
func TestCheckgroupsCommandsQuoted(t *testing.T) {
	for _, tc := range cmdQuoteCases {
		for _, mode := range cmdQuoteModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				_, log := cmdQuoteSite(t, tc.group, tc.desc, tc.gone, mode.lines)
				cmdWantArgs(t, cmdLines(log), cmdQuoteWant(tc.group, tc.desc, tc.gone))
			})
		}
	}
}

// TestCheckgroupsCommandsRunByDgrpctl: the commands that dreaderd logs for a checkgroups over
// the limit, each run in a shell with the real dgrpctl first in PATH, make the changes as the
// list has them: the new group with its description, e2e.flip moderated with its description,
// gone removed. The plain case passes before the quoting too; the others fail: the shell
// dropped the double quotes and $5 and put the output of id in the descriptions, and the
// semicolon ended the commands, which made e2e.first and left e2e.gone;echo. The description
// "-C programming." fails there too, and with the quoting alone: dgrpctl took it for its -C
// option and could not open " programming." as its diablo.config.
func TestCheckgroupsCommandsRunByDgrpctl(t *testing.T) {
	for _, tc := range cmdQuoteCases {
		if tc.name != "plain" && tc.name != "all at once" && tc.name != "names with a semicolon" &&
			tc.name != "description starting with -C" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			s, log := cmdQuoteSite(t, tc.group, tc.desc, tc.gone, cgGroupLines)
			for _, l := range cmdLines(log) {
				cmd := exec.Command("/bin/sh", "-c", l)
				cmd.Dir = s.Dir
				cmd.Env = append(append(os.Environ(), s.Env...), "PATH="+s.Bin+":/usr/bin:/bin", "HOME=/e2e-no-home")
				out, err := cmd.CombinedOutput()
				t.Logf("%s\n    %v: %s", l, err, strings.TrimSpace(string(out)))
			}
			act := cgActive(t, s)
			desc := iscDescriptions(iscList(t, s, "NEWSGROUPS"))
			if f, ok := act[tc.group]; !ok || f != "y" {
				t.Errorf("%s: flag %q (there: %v), want y", tc.group, f, ok)
			}
			if d := desc[tc.group]; d != tc.desc {
				t.Errorf("%s: description %q, want %q", tc.group, d, tc.desc)
			}
			if f := act["e2e.flip"]; f != "m" {
				t.Errorf("e2e.flip: flag %q, want m", f)
			}
			if d, want := desc["e2e.flip"], tc.desc+" (Moderated)"; d != want {
				t.Errorf("e2e.flip: description %q, want %q", d, want)
			}
			if _, ok := act[tc.gone]; ok {
				t.Errorf("%s is still there", tc.gone)
			}
			if t.Failed() {
				t.Logf("LIST ACTIVE %v\ncontrol log:\n%s", act, log)
			}
		})
	}
}

// TestDgrpctlCheckgroupsCommandsQuoted: the commands that "dgrpctl checkgroups" without exec
// prints for the same lists give dgrpctl, through a shell, the names and descriptions exactly.
// Fails before the quoting as TestCheckgroupsCommandsQuoted does.
func TestDgrpctlCheckgroupsCommandsQuoted(t *testing.T) {
	for _, tc := range cmdQuoteCases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test", "e2e.flip", tc.gone}, NoStart: true})
			file := filepath.Join(s.Dir, "checkgroups.txt")
			if err := os.WriteFile(file, []byte(strings.Join(cmdQuoteBody(tc.group, tc.desc), "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			out := s.Run(t, "dgrpctl", "checkgroups", file)
			cmdWantArgs(t, cmdLines(out), cmdQuoteWant(tc.group, tc.desc, tc.gone))
			if t.Failed() {
				t.Logf("dgrpctl checkgroups:\n%s", out)
			}
		})
	}
}

// TestDgrpctlArgsStartingWithC: dgrpctl reads -C (its diablo.config) only among its options,
// before the command word. A group or a description that starts with -C, as a logged command
// can have it, is an argument of the command; "-C file" and "-Cfile" before the command still
// name the diablo.config (DIABLO_CONFIG_PATH names a file that does not exist) and print no
// usage. Fails before: LoadDiabloConfig() took any argument that starts with -C as the file
// ("Unable to open diablo.config"), and dgrpctl's own option loop did not know -C: it printed
// its usage, and "-C file" ran no command.
func TestDgrpctlArgsStartingWithC(t *testing.T) {
	// the logged forms, run in a shell with dgrpctl in PATH, and what LIST NEWSGROUPS of
	// dgrpctl must then have ("" for a group that must not be there); setup is a list that
	// "dgrpctl checkgroups exec" applies first (it makes the group with no -C argument)
	for _, tc := range []struct {
		name  string
		setup string
		lines []string
		group string
		desc  string
	}{
		{"description -C programming.", "", []string{`dgrpctl newgroup 'e2e.cdesc' y "" '-C programming.'`}, "e2e.cdesc", "-C programming."},
		{"description -Cfoo", "", []string{`dgrpctl newgroup 'e2e.cdesc' y "" '-Cfoo'`}, "e2e.cdesc", "-Cfoo"},
		{"group -C.x", "", []string{`dgrpctl newgroup '-C.x' y "" 'Starts with -C.'`}, "-C.x", "Starts with -C."},
		{"group -C.x removed", "-C.x\tStarts with -C.\n", []string{`dgrpctl rmgroup '-C.x'`}, "-C.x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := dgrpctlReaderSite(t)
			if tc.setup != "" {
				file := filepath.Join(s.Dir, "setup.txt")
				if err := os.WriteFile(file, []byte(tc.setup), 0o644); err != nil {
					t.Fatal(err)
				}
				out := s.Run(t, "dgrpctl", "checkgroups", "exec", file)
				if _, ok := iscDescriptions(strings.Split(s.Run(t, "dgrpctl", "listnewsgroups"), "\n"))[tc.group]; !ok {
					t.Fatalf("checkgroups exec did not make %s:\n%s", tc.group, out)
				}
			}
			for _, l := range tc.lines {
				cmd := exec.Command("/bin/sh", "-c", l)
				cmd.Dir = s.Dir
				cmd.Env = append(append(os.Environ(), s.Env...), "PATH="+s.Bin+":/usr/bin:/bin")
				out, err := cmd.CombinedOutput()
				t.Logf("%s\n    %v: %s", l, err, strings.TrimSpace(string(out)))
			}
			got := iscDescriptions(strings.Split(s.Run(t, "dgrpctl", "listnewsgroups"), "\n"))
			d, ok := got[tc.group]
			switch {
			case tc.desc == "" && ok:
				t.Errorf("%s is still there (description %q)", tc.group, d)
			case tc.desc != "" && d != tc.desc:
				t.Errorf("%s: description %q (there: %v), want %q", tc.group, d, ok, tc.desc)
			}
			if t.Failed() {
				t.Logf("listnewsgroups: %v", got)
			}
		})
	}
	for _, tc := range []struct{ name, group string }{
		{"-C file", "e2e.cspace"},
		{"-Cfile", "e2e.cjoined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := dgrpctlReaderSite(t)
			conf := filepath.Join(s.Dir, "diablo.config")
			args := []string{"-C", conf, "newgroup", tc.group, "y"}
			if tc.name == "-Cfile" {
				args = []string{"-C" + conf, "newgroup", tc.group, "y"}
			}
			cmd := exec.Command(filepath.Join(s.Bin, "dgrpctl"), args...)
			cmd.Dir = s.Dir
			cmd.Env = append(os.Environ(), "DIABLO_CONFIG_PATH="+filepath.Join(s.Dir, "no-such-diablo.config"))
			out, err := cmd.CombinedOutput()
			t.Logf("dgrpctl %s\n    %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			if strings.Contains(string(out), "Usage:") {
				t.Errorf("dgrpctl printed its usage for %s", tc.name)
			}
			if _, ok := iscDescriptions(strings.Split(s.Run(t, "dgrpctl", "listnewsgroups"), "\n"))[tc.group]; !ok {
				t.Errorf("%s was not made", tc.group)
			}
		})
	}
}
