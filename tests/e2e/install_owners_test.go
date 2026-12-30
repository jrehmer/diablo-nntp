package e2e

// The owners of an installed site: install-portable.sh install, show-owners and set-owners
// (D-580). The programs, scripts, samples and manual pages and the home directory are owned by root.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// installAs runs install-portable.sh <mode> for the site home with that owner and group, without
// a terminal, and returns its output and exit status.
func installAs(t *testing.T, mode, home, owner, group string) (string, int) {
	t.Helper()
	// it starts thousands of programs, and its sync waits for the writes of the whole host
	ctx, cancel := context.WithTimeout(context.Background(), max(testkit.Deadline(), 2*time.Minute))
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "./install-portable.sh", mode, home, "", owner, group, "/usr/bin/gmake")
	cmd.Dir = sourceRoot(t)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("install-portable.sh %s was killed at the time limit\n%s", mode, out)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	} else if err != nil {
		t.Fatalf("install-portable.sh %s: %v\n%s", mode, err, out)
	}
	return string(out), 0
}

// owners returns "<uid>:<gid> <mode>" of every path below home, by its name in home.
func owners(t *testing.T, home string) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := filepath.WalkDir(home, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		o := st.Sys().(*syscall.Stat_t)
		mode := strconv.FormatUint(uint64(st.Mode().Perm()), 8)
		special := 0
		for bit, n := range map[os.FileMode]int{os.ModeSticky: 1, os.ModeSetgid: 2, os.ModeSetuid: 4} {
			if st.Mode()&bit != 0 {
				special += n
			}
		}
		if special > 0 {
			mode = strconv.Itoa(special) + mode
		}
		name, _ := filepath.Rel(home, p)
		m[name] = strconv.Itoa(int(o.Uid)) + ":" + strconv.Itoa(int(o.Gid)) + " " + mode
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

func sameOwners(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for p, o := range before {
		if after[p] != o {
			t.Errorf("%s changed %s: %s, was %s", what, p, after[p], o)
		}
	}
}

// managed tells whether the installer manages the path (name in the home): these are owned by root.
func managed(name string) bool {
	if name == "." || name == "diablo-ctl.conf" {
		return true
	}
	switch strings.Split(name, "/")[0] {
	case "dbin", "adm", "samples", "man":
		return !strings.HasPrefix(name, "adm/own")
	}
	return false
}

// TestInstallOwnersListed: somebody who is not root installs a site, as before, and sees the list
// of owners: nobody is asked, and nothing changes. A file of the admin's is listed apart.
func TestInstallOwnersListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("for a user who is not root")
	}
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		t.Skip(err)
	}
	home := filepath.Join(t.TempDir(), "news")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := installAs(t, "install", home, u.Username, g.Name); code != 0 || !strings.Contains(out, "install complete") {
		t.Fatalf("install: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(home, "adm", "own.sh"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	before := owners(t, home)
	// the command names what is not the default
	command := "run as root: gmake set-owners PREFIX=" + home
	if u.Username != "news" {
		command += " INSTALL_OWNER=" + u.Username
	}
	if g.Name != "news" {
		command += " INSTALL_GROUP=" + g.Name
	}
	command += "\n"
	// a small system without cmp
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "cmp"), []byte("#!/bin/sh\necho cmp: not found >&2\nexit 127\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode string
		code int
		want []string
	}{
		{"show-owners", 0, []string{home + "/dbin, ", home + "/adm, 13 scripts and settings", "Not from Diablo", home + "/adm/own.sh", "To make these changes, " + command}},
		{"install", 0, []string{home + "/dbin, ", "The owners stay as they are.  To change them later, " + command, "install complete"}},
		{"set-owners", 1, []string{"Run this as root: gmake set-owners PREFIX=" + home}},
	} {
		path := os.Getenv("PATH")
		t.Setenv("PATH", shim+string(os.PathListSeparator)+path)
		out, code := installAs(t, c.mode, home, u.Username, g.Name)
		t.Setenv("PATH", path)
		if strings.Contains(out, "not found") || strings.Contains(out, "differs from the new version") {
			t.Errorf("%s: a program was not found, or an unchanged script is called different\n%s", c.mode, out)
		}
		if code != c.code {
			t.Errorf("%s: exit %d, want %d\n%s", c.mode, code, c.code, out)
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in\n%s", c.mode, w, out)
			}
		}
		sameOwners(t, c.mode, before, owners(t, home))
	}
}

// TestInstallOwners: root installs. A new site gets the owners at once. At a site whose files
// are all owned by news, as in 7.0-REL, install without a terminal stops and show-owners changes nothing.
// set-owners changes what is listed and nothing else, and a second run finds nothing to change. Needs root.
func TestInstallOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	g, err := user.LookupGroup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(g.Gid)
	root, data := "0:"+g.Gid+" ", news.Uid+":"+g.Gid+" "
	check := func(t *testing.T, home string) {
		t.Helper()
		for p, o := range owners(t, home) {
			want := data
			if managed(p) {
				want = root
			}
			if !strings.HasPrefix(o, want) {
				t.Errorf("%s: %s, want %s", p, o, want)
			}
			if m := o[len(o)-2:]; managed(p) && p != "." && strings.ContainsAny(m, "2367") {
				t.Errorf("%s: %s: others than root can write to it", p, o)
			}
		}
		if o := owners(t, home)["."]; o != root+"1775" && o != root+"3775" {
			t.Errorf("home: %s, want %s1775", o, root)
		}
	}
	home := filepath.Join(t.TempDir(), "news")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := installAs(t, "install", home, "news", "news")
	if code != 0 || strings.Contains(out, "These changes would be made") {
		t.Fatalf("install of a new site: exit %d\n%s", code, out)
	}
	check(t, home)
	conf := filepath.Join(home, "diablo-ctl.conf")
	b, err := os.ReadFile(conf)
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if err != nil || !strings.HasPrefix(l, "#") {
			t.Errorf("diablo-ctl.conf of a new site: %q %v, want only comments", b, err)
			break
		}
	}
	if o := owners(t, home)["diablo-ctl.conf"]; o != root+"640" {
		t.Errorf("diablo-ctl.conf of a new site: %s, want %s640", o, root)
	}

	// the site as 7.0-REL sets it up, with what an admin adds
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	if out, _ := installAs(t, "show-owners", home, "news", "news"); !strings.Contains(out, "does not exist") {
		t.Errorf("show-owners does not list the missing diablo-ctl.conf\n%s", out)
	}
	// the home is owned by root: install creates the file without a question, and changes no owner
	rot := filepath.Join(home, "adm", "rot")
	if err := errors.Join(os.WriteFile(rot, []byte("#!/bin/sh\n# changed\n"), 0o755), os.Chown(rot, uid, gid)); err != nil {
		t.Fatal(err)
	}
	if out, code := installAs(t, "install", home, "news", "news"); code != 0 || !strings.Contains(out, "No terminal to ask at") {
		t.Errorf("install without diablo-ctl.conf: exit %d\n%s", code, out)
	}
	if o := owners(t, home); o["diablo-ctl.conf"] != root+"640" || !strings.HasPrefix(o["adm/rot"], data) {
		t.Errorf("after install: diablo-ctl.conf %q, want %s640; adm/rot %q, want %s", o["diablo-ctl.conf"], root, o["adm/rot"], data)
	}
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"diablo-ctl.conf": 0o600, "adm/own.sh": 0o755, "adm/rc.news": 0o755, "dbin/diconvhist": 0o755} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("# mine\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(conf, []byte("# mine\nDIABLO_START_WAIT=30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// changed scripts are kept, with modes of the admin's own
	for name, mode := range map[string]os.FileMode{"rot": 0o775, "hourly.expire": 0o700, "rot.conf": 0o600} {
		p := filepath.Join(home, "adm", name)
		if err := errors.Join(os.Remove(p), os.WriteFile(p, []byte("#!/bin/sh\n# changed\n"), 0o600), os.Chmod(p, mode)); err != nil {
			t.Fatal(err)
		}
	}
	for p := range owners(t, home) {
		if err := os.Lchown(filepath.Join(home, p), uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	// the home gives its group to new files, and an old program is set-uid
	if err := errors.Join(os.Chmod(home, 0o755|os.ModeSetgid), os.Chmod(filepath.Join(home, "dbin", "diconvhist"), 0o755|os.ModeSetuid)); err != nil {
		t.Fatal(err)
	}
	before := owners(t, home)
	for i, c := range []struct{ mode, want string }{{"show-owners", "To make these changes, run as root: gmake set-owners"}, {"install", "Nothing was installed.  "}, {"uninstall", "Nothing was removed.  "}} {
		out, code := installAs(t, c.mode, home, "news", "news")
		if code != min(i, 1) || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d, want %d and %q\n%s", c.mode, code, min(i, 1), c.want, out)
		}
		sameOwners(t, c.mode, before, owners(t, home))
	}
	if _, err := user.LookupGroup("daemon"); err != nil {
		t.Log(err) // openSUSE 15 does not have it
	} else if out, code := installAs(t, "set-owners", home, "news", "daemon"); code != 1 || !strings.Contains(out, "INSTALL_GROUP is daemon.  ") {
		t.Errorf("set-owners with a group news is not in: exit %d\n%s", code, out)
	}
	sameOwners(t, "set-owners with another group", before, owners(t, home))

	out, code = installAs(t, "set-owners", home, "news", "news")
	if code != 0 || !strings.Contains(out, "Done: all owners and modes in the list are changed.") {
		t.Fatalf("set-owners: exit %d\n%s", code, out)
	}
	check(t, home)
	after := owners(t, home)
	for name, mode := range map[string]string{"diablo-ctl.conf": "640", "adm/hourly.expire": "750", "adm/rot.conf": "640", "adm/rot": "755", "dbin/diconvhist": "755"} {
		if o := after[name]; o != root+mode {
			t.Errorf("%s: %s, want %s%s", name, o, root, mode)
		}
	}
	for _, w := range []string{"root:news 750", "news:news 4755", conf + " exists.  Check its contents.\n"} {
		if !strings.Contains(out, w) {
			t.Errorf("the list does not show %q\n%s", w, out)
		}
	}
	for p, o := range before {
		if !managed(p) && after[p] != o {
			t.Errorf("set-owners changed %s: %s, was %s", p, after[p], o)
		}
	}
	for _, mode := range []string{"set-owners", "show-owners"} {
		if out, code := installAs(t, mode, home, "news", "news"); code != 0 || out != "The owners are as they should be: nothing to change.\n" {
			t.Errorf("%s once more: exit %d\n%s", mode, code, out)
		}
	}
	if out, code := installAs(t, "install", home, "news", "news"); code != 0 || strings.Contains(out, "These changes") {
		t.Errorf("a later install: exit %d\n%s", code, out)
	}
	check(t, home)
}

// TestInstallOwnersLinks: set-owners at a site whose files are owned by news. dbin is a symbolic
// link of root, and a script in adm has two hard links. The owner of the directory dbin leads to changes
// too, and the next install does not change it again. The script is not changed, and the message
// says so; when the other hard link is removed, set-owners changes it. Needs root.
func TestInstallOwnersLinks(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	dir := t.TempDir()
	home, elsewhere := filepath.Join(dir, "news"), filepath.Join(dir, "programs")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := installAs(t, "install", home, "news", "news"); code != 0 {
		t.Fatalf("install: exit %d\n%s", code, out)
	}
	if err := errors.Join(os.Rename(filepath.Join(home, "dbin"), elsewhere), os.Symlink(elsewhere, filepath.Join(home, "dbin"))); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{home, elsewhere} {
		for p := range owners(t, d) {
			if err := os.Lchown(filepath.Join(d, p), uid, gid); err != nil {
				t.Fatal(err)
			}
		}
	}
	rot, second := filepath.Join(home, "adm", "rot"), filepath.Join(home, "log", "second")
	if err := errors.Join(os.Lchown(filepath.Join(home, "dbin"), 0, 0), os.Chmod(home, 0o755), os.Link(rot, second)); err != nil {
		t.Fatal(err)
	}
	out, code := installAs(t, "set-owners", home, "news", "news")
	if want := "Not everything was changed.  Failed: " + rot + ": it has more than one hard link"; code != 1 || !strings.Contains(out, want) {
		t.Errorf("set-owners: exit %d, want 1 and %q\n%s", code, want, out)
	}
	if w := home + "/dbin is a symbolic link to " + elsewhere + "."; !strings.Contains(out, w) {
		t.Errorf("no %q in\n%s", w, out)
	}
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if out, code := installAs(t, "set-owners", home, "news", "news"); code != 0 || !strings.Contains(out, "Done: all owners and modes in the list are changed.") {
		t.Errorf("set-owners again: exit %d\n%s", code, out)
	}
	for _, mode := range []string{"install", "show-owners"} {
		if out, code := installAs(t, mode, home, "news", "news"); code != 0 || strings.Contains(out, "These changes") {
			t.Errorf("%s after that: exit %d\n%s", mode, code, out)
		}
	}
	for p, o := range owners(t, elsewhere) {
		if !strings.HasPrefix(o, "0:") {
			t.Errorf("dbin/%s: %s, want root", p, o)
		}
	}
}

// TestInstallOwnersKilled: set-owners is killed when it has copied a part of diablo-ctl.conf, or of a
// program. The file is there as it was, and the next set-owners completes the change and leaves nothing behind.
// Needs root.
func TestInstallOwnersKilled(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	real, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	for name, copied := range map[string]string{"diablo-ctl.conf": "*/diablo-ctl.conf|*/.owners.new/file", "dbin/dkp": "*/dbin/dkp"} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			home, shim := filepath.Join(t.TempDir(), "news"), t.TempDir()
			now := filepath.Join(shim, "now")
			if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.Mkdir(filepath.Join(home, "adm"), 0o755),
				os.WriteFile(filepath.Join(home, name), []byte("content\n"), 0o644),
				os.WriteFile(filepath.Join(shim, "cat"), []byte("#!/bin/sh\ncase $* in "+copied+") echo cont; echo > "+now+"; sleep 30 ;; esac\nexec "+real+" \"$@\"\n"), 0o755)); err != nil {
				t.Fatal(err)
			}
			for p := range owners(t, home) {
				if err := os.Lchown(filepath.Join(home, p), uid, gid); err != nil {
					t.Fatal(err)
				}
			}
			before := owners(t, home)[name]
			cmd := exec.Command("/bin/sh", "./install-portable.sh", "set-owners", home, "", "news", "news", "make")
			cmd.Dir = sourceRoot(t)
			cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			testkit.WaitFor(t, 2*time.Minute, "the copy", func() bool { _, err := os.Stat(now); return err == nil })
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			b, err := os.ReadFile(filepath.Join(home, name))
			if o := owners(t, home)[name]; err != nil || string(b) != "content\n" || o != before {
				t.Errorf("after the kill: %q %v, %s, want %s", b, err, o, before)
			}
			if out, code := installAs(t, "set-owners", home, "news", "news"); code != 0 {
				t.Errorf("set-owners again: exit %d\n%s", code, out)
			}
			// what an interrupted run leaves goes away also when there is nothing to change
			if err := errors.Join(os.Mkdir(filepath.Join(home, ".owners.new"), 0o700), os.WriteFile(filepath.Join(home, ".owners.new", "copy"), nil, 0o600),
				os.WriteFile(filepath.Join(home, "dbin", ".own.new"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			if out, code := installAs(t, "set-owners", home, "news", "news"); code != 0 || !strings.Contains(out, "nothing to change") {
				t.Errorf("set-owners with files left behind: exit %d\n%s", code, out)
			}
			b, err = os.ReadFile(filepath.Join(home, name))
			all := owners(t, home)
			if err != nil || string(b) != "content\n" || !strings.HasPrefix(all[name], "0:") || all["diablo-ctl.conf"] != fmt.Sprintf("0:%d 640", gid) || all[".owners.new"] != "" || all["dbin/.own.new"] != "" {
				t.Errorf("after the second run: %q %v, %v", b, err, all)
			}
		})
	}
}

// TestInstallOwnersNotChanged: what set-owners says when chmod does nothing, when a file has two hard
// links, when root owns a file already that the group news cannot read, and when a file belongs to
// neither news nor root. These files stay as they are.
// The exit status is 1. Needs root.
func TestInstallOwnersNotChanged(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	for name, want := range map[string]string{
		"chmod":     "Not everything was changed.  These changes are still missing:\n",
		"hard link": "diablo-ctl.conf: it has more than one hard link",
		"root":      "diablo-ctl.conf: root owns it already",
		"other":     "diablo-ctl.conf: it is owned by ",
	} {
		t.Run(name, func(t *testing.T) {
			home, shim := filepath.Join(t.TempDir(), "news"), t.TempDir()
			conf := filepath.Join(home, "diablo-ctl.conf")
			if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.WriteFile(conf, nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "chmod":
				err = errors.Join(os.Chown(conf, uid, gid), os.WriteFile(filepath.Join(shim, "chmod"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			case "hard link":
				err = errors.Join(os.Chown(conf, uid, gid), os.Link(conf, filepath.Join(home, "second")))
			case "root":
				err = os.Chown(conf, 0, 0)
			case "other":
				err = os.Chown(conf, 1, gid)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := owners(t, home)["diablo-ctl.conf"]
			t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			if out, code := installAs(t, "set-owners", home, "news", "news"); code != 1 || !strings.Contains(out, want) || strings.Contains(out, "Done:") {
				t.Errorf("exit %d, want 1 and %q\n%s", code, want, out)
			}
			if after := owners(t, home)["diablo-ctl.conf"]; name != "chmod" && after != before {
				t.Errorf("diablo-ctl.conf: %s, was %s", after, before)
			}
		})
	}
}

// TestInstallOwnersHomeLast (D-580): while the owners change, the home directory is never owned by root
// with a mode that keeps the user news from creating files in it.
func TestInstallOwnersHomeLast(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	uid, _ := strconv.Atoi(news.Uid)
	gid, _ := strconv.Atoi(news.Gid)
	home, shim := filepath.Join(t.TempDir(), "news"), t.TempDir()
	seen := filepath.Join(shim, "seen")
	if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.Chown(home, uid, gid)); err != nil {
		t.Fatal(err)
	}
	for _, prog := range []string{"chown", "chgrp", "chmod"} {
		real, err := exec.LookPath(prog)
		if err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n" + real + " \"$@\"\nr=$?\nls -ldn '" + home + "' >> '" + seen + "'\nexit $r\n"
		if err := os.WriteFile(filepath.Join(shim, prog), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, code := installAs(t, "set-owners", home, "news", "news"); code != 0 {
		t.Fatalf("set-owners: exit %d\n%s", code, out)
	}
	b, _ := os.ReadFile(seen)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 || f[2] == "0" && (!strings.HasPrefix(f[0], "drwxrwxr-t") || f[3] != news.Gid) {
			t.Errorf("the home directory was for a moment: %s", l)
		}
	}
	if len(lines) < 3 {
		t.Errorf("only %d steps seen: %q", len(lines), lines)
	}
}

// TestInstallOwnersRefused (D-580): what cannot work is refused before anything is changed.
func TestInstallOwnersRefused(t *testing.T) {
	t.Run("DESTDIR", func(t *testing.T) {
		root := sourceRoot(t)
		if _, err := os.Stat(filepath.Join(root, "config.mk")); err != nil {
			t.Skip("the source tree is not configured")
		}
		ran := 0
		for _, mk := range []string{"gmake", "bmake", "make"} {
			if _, err := exec.LookPath(mk); err != nil {
				continue
			}
			// the make of NetBSD does not read BSDmakefile
			help := exec.Command(mk, "help")
			help.Dir = root
			if help.Run() != nil {
				continue
			}
			ran++
			live, stage := filepath.Join(t.TempDir(), "news"), t.TempDir()
			for _, d := range []string{live, filepath.Join(stage, live)} {
				if err := os.MkdirAll(filepath.Join(d, "dbin"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			b1, b2 := owners(t, live), owners(t, stage)
			for _, target := range []string{"show-owners", "set-owners"} {
				cmd := exec.Command(mk, target, "PREFIX="+live, "DESTDIR="+stage)
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				if err == nil || !strings.Contains(string(out), target+" does not work with DESTDIR") {
					t.Errorf("%s %s: %v, want an error that names DESTDIR\n%s", mk, target, err, out)
				}
				sameOwners(t, mk+" "+target, b1, owners(t, live))
				sameOwners(t, mk+" "+target+" stage", b2, owners(t, stage))
			}
		}
		if ran == 0 {
			t.Skip("no make")
		}
	})
	// the command that uninstall names has the variable of this make for the owner
	t.Run("BSD make", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("needs root: gives a directory to another user")
		}
		root := sourceRoot(t)
		d, err := user.Lookup("daemon")
		if err != nil {
			t.Skip(err)
		}
		uid, _ := strconv.Atoi(d.Uid)
		ran := false
		for _, mk := range []string{"bmake", "make"} {
			// GNU make has no -V, and the make of NetBSD does not read BSDmakefile
			q := exec.Command(mk, "-V", "MAKENAME")
			q.Dir = root
			if b, err := q.Output(); err != nil || strings.TrimSpace(string(b)) == "" {
				continue
			}
			ran = true
			home := filepath.Join(t.TempDir(), "news")
			if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.Chown(home, uid, 0)); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(mk, "uninstall", "PREFIX="+home, "INSTALL_USER=daemon", "INSTALL_GROUP=daemon")
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			if want := mk + " set-owners PREFIX=" + home + " INSTALL_USER=daemon"; err == nil || !strings.Contains(string(out), want) {
				t.Errorf("%s uninstall: %v, want an error that names %q\n%s", mk, err, want, out)
			}
		}
		if !ran {
			t.Skip("no BSD make")
		}
	})
	t.Run("not installed", func(t *testing.T) {
		u, err := user.Current()
		if err != nil {
			t.Skip(err)
		}
		g, err := user.LookupGroupId(u.Gid)
		if err != nil {
			t.Skip(err)
		}
		home := t.TempDir()
		before := owners(t, home)
		for _, mode := range []string{"show-owners", "set-owners"} {
			if out, code := installAs(t, mode, home, u.Username, g.Name); code != 1 || !strings.Contains(out, "Diablo is not installed in "+home) {
				t.Errorf("%s in an empty directory: exit %d, want 1 and the reason\n%s", mode, code, out)
			}
			sameOwners(t, mode, before, owners(t, home))
		}
		// uninstall leaves dbin
		if err := os.Mkdir(filepath.Join(home, "dbin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, code := installAs(t, "show-owners", home, u.Username, g.Name); code != 0 || strings.Contains(out, "is not installed") {
			t.Errorf("show-owners with an empty dbin: exit %d, want 0\n%s", code, out)
		}
	})
	t.Run("sticky bit", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("needs root: gives files to root and to news")
		}
		news, err := user.Lookup("news")
		if err != nil {
			t.Skip(err)
		}
		gid, _ := strconv.Atoi(news.Gid)
		for mode, made := range map[os.FileMode]bool{0o770: false, 0o770 | os.ModeSticky: true} {
			home := filepath.Join(t.TempDir(), "news")
			if err := errors.Join(os.MkdirAll(filepath.Join(home, "dbin"), 0o755), os.Chown(home, 0, gid), os.Chmod(home, mode)); err != nil {
				t.Fatal(err)
			}
			out, code := installAs(t, "bininstall", home, "news", "news")
			_, err := os.Stat(filepath.Join(home, "diablo-ctl.conf"))
			// without the sticky bit root stops
			if made && (code != 0 || err != nil) || !made && (code != 1 || !errors.Is(err, os.ErrNotExist)) {
				t.Errorf("home with mode %v: exit %d; diablo-ctl.conf: %v, want it made: %v\n%s", mode, code, err, made, out)
			}
		}
	})
	t.Run("group", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("needs root: gives files to root and to news")
		}
		news, err := user.Lookup("news")
		if err != nil {
			t.Skip(err)
		}
		uid, _ := strconv.Atoi(news.Uid)
		other, err := user.LookupGroup("daemon")
		if err != nil {
			t.Skip(err)
		}
		// news is a member of the other group, as far as the installer can see
		shim := t.TempDir()
		real, err := exec.LookPath("id")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shim, "id"), []byte("#!/bin/sh\n[ \"$1\" != -Gn ] || { echo news daemon; exit 0; }\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
		gid, _ := strconv.Atoi(other.Gid)
		newsGid, _ := strconv.Atoi(news.Gid)
		for _, c := range []struct {
			mode, dir string
			rootOwns  bool
			code      int
			end       string
		}{
			{"set-owners", "news/dbin", false, 1, "Nothing was changed."},
			{"install", "news", false, 1, "Nothing was changed."},
			{"install", "news/dbin", true, 1, "Nothing was changed."},
			{"bininstall", "news/dbin", true, 1, "Nothing was changed."},
			{"bininstall", "news/dbin", false, 1, "The owners were not changed."},
		} {
			base := t.TempDir()
			home := filepath.Join(base, "news")
			if err := errors.Join(os.MkdirAll(filepath.Join(base, c.dir), 0o755), os.Chown(home, uid, gid)); err != nil {
				t.Fatal(err)
			}
			if c.rootOwns {
				if err := errors.Join(os.Chown(home, 0, newsGid), os.Chmod(home, 0o775|os.ModeSticky)); err != nil {
					t.Fatal(err)
				}
			}
			before := owners(t, home)
			out, code := installAs(t, c.mode, home, "news", "daemon")
			if code != c.code || !strings.Contains(out, "INSTALL_GROUP is daemon.  ") || !strings.Contains(out, c.end) {
				t.Errorf("%s, home owned by root %v: exit %d, want %d, the reason and %q\n%s", c.mode, c.rootOwns, code, c.code, c.end, out)
			}
			after := owners(t, home)
			sameOwners(t, c.mode, before, after)
			sameOwners(t, c.mode+", a new file:", after, before)
		}
	})
}

// TestInstallConfigLinkKept: a configuration file is a symbolic link into samples/, as old installs made
// them, and its copy cannot be made. The link is still there then: the settings are not lost.
func TestInstallConfigLinkKept(t *testing.T) {
	root := sourceRoot(t)
	stage := t.TempDir()
	install(t, root, "install", stage)
	cfg := filepath.Join(stage, "news", "diablo.config")
	if err := errors.Join(os.Remove(cfg), os.Symlink("/news/samples/diablo.config", cfg)); err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	real, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shim, "cat"), []byte("#!/bin/sh\ncase $* in *samples/diablo.config) exit 1 ;; esac\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := installIn(t, root, "install", stage, "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err == nil {
		t.Errorf("install went on without the copy\n%s", out)
	}
	if l, err := os.Readlink(cfg); err != nil || l != "/news/samples/diablo.config" {
		t.Errorf("diablo.config is no longer the link: %q %v", l, err)
	}
	if m, _ := filepath.Glob(cfg + ".new.*"); len(m) > 0 {
		t.Errorf("left behind: %v", m)
	}
}

// TestMakeDryRun: "make -n" with the targets of the installer only prints the commands.
func TestMakeDryRun(t *testing.T) {
	root := sourceRoot(t)
	mk := ""
	for _, m := range []string{"gmake", "make"} {
		if out, err := exec.Command(m, "--version").CombinedOutput(); err == nil && strings.Contains(string(out), "GNU Make") {
			mk = m
			break
		}
	}
	if mk == "" {
		t.Skip("no GNU make")
	}
	if _, err := os.Stat(filepath.Join(root, "config.mk")); err != nil {
		t.Skip("the source tree is not configured")
	}
	stage := t.TempDir()
	for _, target := range []string{"install", "uninstall", "show-owners", "set-owners"} {
		cmd := exec.Command(mk, "-n", target, "DESTDIR="+stage, "PREFIX=/no/such/news")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "install-portable.sh") || strings.Contains(string(out), "Missing installation directory") {
			t.Errorf("%s -n %s: %v\n%s", mk, target, err, out)
		}
	}
	if e, _ := os.ReadDir(stage); len(e) > 0 {
		t.Errorf("make -n made %v", e)
	}
}
