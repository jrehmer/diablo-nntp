package e2e

// install-portable.sh run by root: which directories, files and symbolic links it works with, and
// what it does with the others.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// ownedSite is an installed site below a directory of its own, and a directory outside of it.
type ownedSite struct {
	t                 *testing.T
	base, home, other string
	uid, gid          int
	otherAtStart      string // owners and modes in other
}

// newOwnedSite installs a site as root. With old, news then owns all of it, as in 7.0-REL.
func newOwnedSite(t *testing.T, old bool) *ownedSite {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	news, err := user.Lookup("news")
	if err != nil {
		t.Skip(err)
	}
	s := &ownedSite{t: t}
	s.uid, _ = strconv.Atoi(news.Uid)
	s.gid, _ = strconv.Atoi(news.Gid)
	// news has to reach the site, so not t.TempDir(), whose parent may be closed to others
	if s.base, err = os.MkdirTemp("", "diablo-install-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(s.base) })
	s.home, s.other = filepath.Join(s.base, "news"), filepath.Join(s.base, "other")
	if err := errors.Join(os.Chmod(s.base, 0o755), os.Mkdir(s.home, 0o755), os.Mkdir(s.other, 0o700),
		os.WriteFile(filepath.Join(s.other, "group"), []byte("not for news\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	s.want("install", 0, "install complete")
	if old {
		for p := range owners(t, s.home) {
			if err := os.Lchown(filepath.Join(s.home, p), s.uid, s.gid); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(s.home, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.otherAtStart = fmt.Sprint(owners(t, s.other))
	return s
}

// want runs the installer and checks its exit status and a part of its output.
func (s *ownedSite) want(mode string, code int, text string) string {
	s.t.Helper()
	out, got := installAs(s.t, mode, s.home, "news", "news")
	if got != code || !strings.Contains(out, text) {
		s.t.Errorf("%s: exit %d, want %d and %q\n%s", mode, got, code, text, out)
	}
	return out
}

// news runs a command as the user news.
func (s *ownedSite) news(args ...string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(s.uid), Gid: uint32(s.gid)}}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

func (s *ownedSite) mustNews(args ...string) {
	s.t.Helper()
	if err := s.news(args...); err != nil {
		s.t.Fatal(err)
	}
}

// otherSame checks that the installer has changed nothing outside of the site.
func (s *ownedSite) otherSame(what string) {
	s.t.Helper()
	if now := fmt.Sprint(owners(s.t, s.other)); now != s.otherAtStart {
		s.t.Errorf("%s: the directory outside of the site is now %s, was %s", what, now, s.otherAtStart)
	}
}

// newsCreates checks that news can create files in the home directory.
func (s *ownedSite) newsCreates(when string) {
	s.t.Helper()
	f := filepath.Join(s.home, "created")
	if err := s.news("touch", f); err != nil {
		s.t.Errorf("%s: news cannot create a file in the home directory (%s): %v", when, owners(s.t, s.home)["."], err)
	}
	_ = os.Remove(f)
}

// start runs the installer in a process group of its own, up to the first call of prog whose arguments,
// followed by its working directory, match the pattern of the shell. Then it runs step, and prog goes on.
// It returns the output and the state of the installer.
func (s *ownedSite) start(mode, prog, pattern string, step func(cmd *exec.Cmd)) (string, *os.ProcessState) {
	s.t.Helper()
	shim := s.t.TempDir()
	ready, release := filepath.Join(shim, "ready"), filepath.Join(shim, "release")
	real, err := exec.LookPath(prog)
	if err != nil {
		s.t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$* $(pwd -P)\" in " + pattern + ")\n\tif [ ! -e " + ready + " ]; then\n\t\t: > " + ready +
		"\n\t\ti=0; while [ ! -e " + release + " ] && [ $i -lt 30 ]; do sleep 1; i=$((i + 1)); done\n\tfi ;;\nesac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, prog), []byte(script), 0o755); err != nil {
		s.t.Fatal(err)
	}
	var out strings.Builder
	cmd := exec.Command("/bin/sh", "./install-portable.sh", mode, s.home, "", "news", "news", "make")
	cmd.Dir = sourceRoot(s.t)
	cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 40 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	testkit.WaitFor(s.t, 60*time.Second, prog+" "+pattern, func() bool { _, err := os.Stat(ready); return err == nil })
	step(cmd)
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		s.t.Error(err)
	}
	_ = cmd.Wait()
	return out.String(), cmd.ProcessState
}

// TestInstallLinksOfNews: a directory of Diablo is a symbolic link that root does not own. Every action
// of root refuses it and changes nothing where it leads. Needs root.
func TestInstallLinksOfNews(t *testing.T) {
	s := newOwnedSite(t, true)
	adm := filepath.Join(s.home, "adm")
	s.mustNews("mv", adm, adm+".old")
	s.mustNews("ln", "-s", s.other, adm)
	for _, mode := range []string{"show-owners", "set-owners", "install", "bininstall"} {
		s.want(mode, 1, "Stopped: "+adm+" is a symbolic link")
		s.otherSame(mode)
	}
	s.want("uninstall", 1, "Nothing was removed.")
	if o := owners(t, s.home)["."]; o != fmt.Sprintf("%d:%d 755", s.uid, s.gid) {
		t.Errorf("the home directory is now %s", o)
	}

	s = newOwnedSite(t, false)
	man := filepath.Join(s.home, "man")
	if err := os.RemoveAll(man); err != nil {
		t.Fatal(err)
	}
	s.mustNews("ln", "-s", s.other, man)
	for _, mode := range []string{"install", "set-owners", "uninstall"} {
		s.want(mode, 1, "Stopped: "+man+" is a symbolic link")
		s.otherSame(mode)
	}
}

// TestInstallDirectoryTaken: dbin is missing at the start, and its name is taken when root makes it. The
// installation stops. Needs root.
func TestInstallDirectoryTaken(t *testing.T) {
	s := newOwnedSite(t, false)
	dbin := filepath.Join(s.home, "dbin")
	if err := os.RemoveAll(dbin); err != nil {
		t.Fatal(err)
	}
	out, state := s.start("install", "mkdir", "*"+dbin+"*", func(*exec.Cmd) { s.mustNews("ln", "-s", s.other, dbin) })
	if state.Success() || strings.Contains(out, "complete") {
		t.Errorf("install: %v, want an error\n%s", state, out)
	}
	s.otherSame("install")
}

// TestInstallOwnersLinksFirst: man is a symbolic link of root, and news owns a directory on the way. show-owners
// and set-owners name this directory before anything is changed, and work when root owns it. Needs root.
func TestInstallOwnersLinksFirst(t *testing.T) {
	s := newOwnedSite(t, true)
	volume, man := filepath.Join(s.base, "volume"), filepath.Join(s.home, "man")
	if err := errors.Join(os.Mkdir(volume, 0o755), os.Rename(man, filepath.Join(volume, "man")), os.Symlink(filepath.Join(volume, "man"), man),
		os.Chown(volume, s.uid, s.gid)); err != nil {
		t.Fatal(err)
	}
	before := owners(t, s.base)
	for _, mode := range []string{"show-owners", "set-owners", "install"} {
		s.want(mode, 1, "Stopped: "+man+" is a symbolic link, and others than root can change where it leads: look at "+volume+".")
		sameOwners(t, mode, before, owners(t, s.base))
	}
	if err := os.Chown(volume, 0, 0); err != nil {
		t.Fatal(err)
	}
	s.want("set-owners", 0, "Done: ")
	s.want("install", 0, "install complete")
	if o := owners(t, volume)["man"]; o != fmt.Sprintf("0:%d 755", s.gid) {
		t.Errorf("the directory man leads to: %s", o)
	}
}

// setACL gives the directory an ACL with a right to write for the user, also for new files in it.
var setACL = func(dir string, uid int) error {
	args := []string{"setfacl", "-m", fmt.Sprintf("u:%d:rwxp:fd:allow", uid), dir}
	if runtime.GOOS == "illumos" || runtime.GOOS == "solaris" {
		args = []string{"/usr/bin/chmod", fmt.Sprintf("A+user:%d:rwxp:fd:allow", uid), dir}
	}
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

// TestInstallDirectoryACL: a directory of Diablo, or the home directory, has an ACL. Every action of root stops,
// names the directory and the command that removes the ACL, and changes nothing. Needs root.
func TestInstallDirectoryACL(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, old := range []bool{true, false} {
		for _, name := range []string{"dbin", "samples/adm", "."} {
			t.Run(fmt.Sprintf("%s, news owns the site %v", name, old), func(t *testing.T) {
				s := newOwnedSite(t, old)
				dir := filepath.Join(s.home, name)
				if err := setACL(dir, s.uid); err != nil {
					t.Skip(err)
				}
				// the ls that the installer uses; that of busybox shows no ACL
				ls := "ls"
				if runtime.GOOS == "illumos" || runtime.GOOS == "solaris" {
					ls = "/usr/bin/ls"
				}
				if b, err := exec.Command(ls, "-ldn", dir).Output(); err != nil || !strings.HasSuffix(strings.SplitN(string(b), " ", 2)[0], "+") {
					t.Skipf("ls does not show the ACL: %q %v", b, err)
				}
				before := owners(t, s.home)
				for _, mode := range []string{"set-owners", "install"} {
					out := s.want(mode, 1, "Stopped: "+dir+" has an ACL")
					sameOwners(t, mode, before, owners(t, s.home))
					if i := strings.Index(out, "remove it as root: "); i < 0 || !strings.HasSuffix(strings.TrimSpace(out[i:]), " "+dir) {
						t.Errorf("%s does not name the command\n%s", mode, out)
					}
				}
			})
		}
	}
}

// runAsNews starts a program as the user news. It ends with the test.
func (s *ownedSite) runAsNews(args ...string) *exec.Cmd {
	s.t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(s.uid), Gid: uint32(s.gid)}}
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// TestInstallOwnersProcesses: a process of the user news is running. set-owners names it, with control
// characters replaced, and changes nothing; install at a site with the new owners works. When one starts
// while set-owners works, it is named at the end, and the exit status is 1. Needs root.
func TestInstallOwnersProcesses(t *testing.T) {
	s := newOwnedSite(t, false)
	running := s.runAsNews("sleep", "300")
	s.want("install", 0, "install complete")
	_ = running.Process.Kill()
	_ = running.Wait()

	s = newOwnedSite(t, true)
	script := filepath.Join(s.base, "own.sh")
	if err := os.WriteFile(script, []byte("sleep 300 &\nwait\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	running = s.runAsNews("/bin/sh", script, "a\x1b[7mb")
	before := owners(t, s.home)
	out := s.want("set-owners", 1, fmt.Sprintf("Nothing was changed.  These processes with the user number %d (news) are running:", s.uid))
	if !regexp.MustCompile(fmt.Sprintf(`(?m)^  %d .*own\.sh`, running.Process.Pid)).MatchString(out) || strings.Contains(out, "\x1b") {
		t.Errorf("want pid %d and its command, without control characters\n%q", running.Process.Pid, out)
	}
	sameOwners(t, "set-owners", before, owners(t, s.home))
	_ = exec.Command("pkill", "-P", strconv.Itoa(running.Process.Pid)).Run()
	_ = running.Process.Kill()
	_ = running.Wait()

	out, state := s.start("set-owners", "chmod", "*"+filepath.Join(s.home, "adm")+"*", func(*exec.Cmd) { s.runAsNews("sleep", "301") })
	if state.ExitCode() != 1 || !strings.Contains(out, "sleep 301") || strings.Contains(out, "Done: ") {
		t.Errorf("a process that starts while set-owners works: %v, want exit status 1 and its name\n%s", state, out)
	}
}

// withProgram puts a program of the test before the others in PATH, for the installer. $real is the system's.
func withProgram(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	real, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nreal="+real+"\nhere="+dir+"\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestInstallOwnersNoProcessList: ps fails, or its list has not this process. set-owners stops: before the
// change with nothing changed, after it without saying that it is done. Needs root.
func TestInstallOwnersNoProcessList(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for name, script := range map[string]string{
		"fails":        "exit 1\n",
		"other format": "echo ' PID TTY TIME CMD'\n",
		"fails later":  "echo >> $here/called\n[ $(wc -l < $here/called) -lt 3 ] || exit 1\nexec $real \"$@\"\n", // the third look
	} {
		t.Run(name, func(t *testing.T) {
			s := newOwnedSite(t, true)
			before := owners(t, s.home)
			withProgram(t, "ps", script)
			text := "Nothing was changed.  ps does not show which processes are running."
			if name == "fails later" {
				text = "The owners are changed, but look at this and at the files.  ps does not show"
			}
			if out := s.want("set-owners", 1, text); strings.Contains(out, "Done: ") {
				t.Errorf("it is not done\n%s", out)
			}
			if name != "fails later" {
				sameOwners(t, "set-owners", before, owners(t, s.home))
			}
		})
	}
}

// TestInstallOwnersListAgain: the list, or a directory in it, is another one after the look at the processes.
// set-owners stops with nothing changed. Needs root.
func TestInstallOwnersListAgain(t *testing.T) {
	for text, step := range map[string][]string{
		"Nothing was changed.  The list is not the same any more.": {"chmod", "700", "adm/rot"},
		"Stopped: ": {"mv", "adm", "own"},
	} {
		s := newOwnedSite(t, true)
		var before map[string]string
		out, state := s.start("set-owners", "ps", "*", func(*exec.Cmd) {
			for i := range step {
				if strings.Contains(step[i], "adm") || step[i] == "own" {
					step[i] = filepath.Join(s.home, step[i])
				}
			}
			s.mustNews(step...)
			if step[0] == "mv" {
				s.mustNews("ln", "-s", s.other, filepath.Join(s.home, "adm"))
			}
			before = owners(t, s.home)
		})
		if state.ExitCode() != 1 || !strings.Contains(out, text) {
			t.Errorf("%v, want exit status 1 and %q\n%s", state, text, out)
		}
		sameOwners(t, "set-owners", before, owners(t, s.home))
		s.otherSame("set-owners")
	}
}

// TestInstallPartOfSite: dbin and adm are missing, and a diablo-ctl.conf of news is there. install names it and
// does not change its owner, with a home directory of news and of root. set-owners has it in its list, with
// the hint to look at its contents. Needs root.
func TestInstallPartOfSite(t *testing.T) {
	for _, old := range []bool{true, false} {
		s := newOwnedSite(t, old)
		conf := filepath.Join(s.home, "diablo-ctl.conf")
		for _, d := range []string{"dbin", "adm", "samples", "man"} {
			if err := os.RemoveAll(filepath.Join(s.home, d)); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.WriteFile(conf, []byte("DIABLO_START_WAIT=30\n"), 0o640), os.Chown(conf, s.uid, s.gid)); err != nil {
			t.Fatal(err)
		}
		before, code := owners(t, s.home)["diablo-ctl.conf"], 0
		if old {
			code = 1
		}
		s.want("install", code, conf+" exists.  Check its contents")
		if o := owners(t, s.home)["diablo-ctl.conf"]; o != before {
			t.Errorf("diablo-ctl.conf: %s, was %s", o, before)
		}
		s.want("set-owners", 0, conf+" exists.  Check its contents")
		if o, want := owners(t, s.home)["diablo-ctl.conf"], fmt.Sprintf("0:%d 640", s.gid); o != want {
			t.Errorf("diablo-ctl.conf after set-owners: %s, want %s", o, want)
		}
		s.want("install", 0, "install complete")
	}
}

// TestInstallNewSite: the home directory is empty at the start. A file of news is there when the installer has
// begun: diablo-ctl.conf, or diablo-ctl in adm. Its owner does not change without a question. Needs root.
func TestInstallNewSite(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, name := range []string{"diablo-ctl.conf", "adm/diablo-ctl"} {
		for _, old := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, news owns the home %v", name, old), func(t *testing.T) {
				s := newOwnedSite(t, old)
				names, err := os.ReadDir(s.home)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range names {
					if err := os.RemoveAll(filepath.Join(s.home, n.Name())); err != nil {
						t.Fatal(err)
					}
				}
				file := filepath.Join(s.home, name)
				// when the installer looks at the home directory for the first time
				withProgram(t, "ls", fmt.Sprintf("case \"$*\" in *' %s/.') if [ ! -e $here/called ]; then\n"+
					": > $here/called; [ -d %[2]s ] || { mkdir %[2]s; chown %[3]d:%[4]d %[2]s; }\n"+
					"echo '# of news' > %[5]s; echo 'DIABLO_START_WAIT=30' >> %[5]s; chown %[3]d:%[4]d %[5]s\nfi ;; esac\nexec $real \"$@\"\n",
					s.home, filepath.Dir(file), s.uid, s.gid, file))
				code := 1
				if !old && name == "diablo-ctl.conf" {
					code = 0 // root installs, and the file stays as it is
				}
				s.want("install", code, file)
				b, err := os.ReadFile(file)
				if o := owners(t, s.home)[name]; err != nil || !strings.HasPrefix(string(b), "# of news\n") || !strings.HasPrefix(o, fmt.Sprintf("%d:", s.uid)) {
					t.Errorf("%s: %s, %q, %v, want the file of news as it was", name, o, b, err)
				}
			})
		}
	}
}

// TestInstallSettingsOnDisk: set-owners runs sync for the settings, not for each program. Needs root.
func TestInstallSettingsOnDisk(t *testing.T) {
	s := newOwnedSite(t, true)
	count := filepath.Join(t.TempDir(), "count")
	withProgram(t, "sync", "echo >> "+count+"\n")
	s.want("set-owners", 0, "Done: ")
	if b, err := os.ReadFile(count); err != nil || len(b) != 1 {
		t.Errorf("sync ran %d times, %v, want once", len(b), err)
	}
}

// TestInstallPrivateDirectory: the name of the directory for new files is there already. One of root, as an
// interrupted run leaves it, is removed. For one of news the message says whose it is. Needs root.
func TestInstallPrivateDirectory(t *testing.T) {
	s := newOwnedSite(t, false)
	for _, d := range []string{"", "dbin"} {
		private := filepath.Join(s.home, d, ".owners.new")
		if err := errors.Join(os.Mkdir(private, 0o700), os.Chmod(private, 0o700|os.ModeSetgid), os.WriteFile(filepath.Join(private, "diablo.config"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	s.want("install", 0, "install complete")
	for p := range owners(t, s.home) {
		if strings.HasSuffix(p, ".owners.new") {
			t.Errorf("%s is still there", p)
		}
	}
	private := filepath.Join(s.home, ".owners.new")
	s.mustNews("mkdir", private)
	if err := os.Remove(filepath.Join(s.home, "moderators")); err != nil {
		t.Fatal(err)
	}
	s.want("install", 1, private+" is in the way.  It is owned by news.")
}

// TestInstallLinksOfAdmin: the home directory and directories of Diablo are symbolic links of root to
// directories that only root can change: all actions work through them. When others can write to the
// directory above, root refuses the link. A staged installation takes every link. Needs root.
func TestInstallLinksOfAdmin(t *testing.T) {
	s := newOwnedSite(t, false)
	disk := filepath.Join(s.base, "disk")
	if err := errors.Join(os.Mkdir(disk, 0o755), os.Symlink(disk, filepath.Join(s.base, "volume")),
		// dbin through a second link, man with a relative one, and /news itself
		os.Rename(filepath.Join(s.home, "dbin"), filepath.Join(disk, "programs")), os.Symlink(filepath.Join(s.base, "volume", "programs"), filepath.Join(s.home, "dbin")),
		os.Rename(filepath.Join(s.home, "man"), filepath.Join(disk, "man")), os.Symlink("../disk/man", filepath.Join(s.home, "man"))); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(disk, "programs", "diablo")
	for _, linked := range []bool{false, true} {
		if linked {
			man := filepath.Join(s.home, "man")
			if err := errors.Join(os.Remove(man), os.Symlink("../man", man),
				os.Rename(s.home, filepath.Join(disk, "home")), os.Symlink(filepath.Join(disk, "home"), s.home)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(program); err != nil {
			t.Fatal(err)
		}
		s.want("install", 0, "install complete")
		if _, err := os.Stat(program); err != nil {
			t.Error(err)
		}
		s.want("show-owners", 0, "nothing to change")
		s.want("set-owners", 0, "nothing to change")
	}
	s.want("uninstall", 0, "Uninstalled")
	if _, err := os.Stat(program); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after uninstall: %v, want no program", err)
	}
	if err := os.Chmod(disk, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"install", "set-owners", "uninstall"} {
		s.want(mode, 1, "Stopped: "+s.home+" is a symbolic link")
	}

	stage := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(stage, "news"), 0o755), os.Symlink(s.other, filepath.Join(stage, "news", "dbin")),
		os.Lchown(filepath.Join(stage, "news", "dbin"), s.uid, s.gid)); err != nil {
		t.Fatal(err)
	}
	install(t, sourceRoot(t), "install", stage)
	if _, err := os.Stat(filepath.Join(s.other, "diablo")); err != nil {
		t.Errorf("staged installation with a symbolic link: %v", err)
	}
}

// TestInstallSpoolDirectories: a directory is missing in a spool that news owns. The installer names the
// command for news and goes on, but does not create it as root. In a spool that root owns, it does.
// Needs root.
func TestInstallSpoolDirectories(t *testing.T) {
	s := newOwnedSite(t, false)
	spool := filepath.Join(s.home, "spool")
	group := filepath.Join(spool, "group")
	command := "Run this as the user news: mkdir " + group + "\n"
	s.mustNews("rmdir", group)
	s.want("install", 0, command)
	if _, err := os.Lstat(group); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("spool/group: %v, want it missing", err)
	}
	s.mustNews("mkdir", group)
	if out := s.want("install", 0, "install complete"); strings.Contains(out, "Run this as the user") {
		t.Errorf("nothing is missing, but\n%s", out)
	}

	if err := errors.Join(os.Remove(group), os.Chown(spool, 0, 0)); err != nil {
		t.Fatal(err)
	}
	s.want("install", 0, "install complete")
	if o, want := owners(t, s.home)["spool/group"], fmt.Sprintf("%d:%d 755", s.uid, s.gid); o != want {
		t.Errorf("spool/group in a spool of root: %s, want %s", o, want)
	}

	// the installer ends while it makes the spool: the next one makes it whole
	if err := os.RemoveAll(spool); err != nil {
		t.Fatal(err)
	}
	s.start("install", "chown", "*spool*", func(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	s.want("install", 0, "install complete")
	for _, d := range []string{"spool", "spool/news", "spool/group", "spool/cache"} {
		if o, want := owners(t, s.home)[d], fmt.Sprintf("%d:%d 755", s.uid, s.gid); o != want {
			t.Errorf("%s after an interrupted installation: %q, want %s", d, o, want)
		}
	}

	// the spool leads to a directory of root
	s.mustNews("mv", spool, spool+".old")
	s.mustNews("ln", "-s", s.other, spool)
	s.want("install", 0, "Run this as the user news: mkdir "+filepath.Join(spool, "news")+"\n")
	s.otherSame("install with a linked spool")
}

// TestInstallDataDirectoryOwner: log, run and dqueue are missing. The installer makes them and gives them to news
// in its last step: no chown, chgrp or chmod works on the name after that. Needs root.
func TestInstallDataDirectoryOwner(t *testing.T) {
	s := newOwnedSite(t, false)
	names := []string{"log", "run", "dqueue"}
	script := ""
	for _, n := range names {
		dir, file := filepath.Join(s.home, n), filepath.Join(s.other, n)
		if err := errors.Join(os.RemoveAll(dir), os.WriteFile(file, nil, 0o640), os.Chown(file, 0, 0)); err != nil {
			t.Fatal(err)
		}
		// when news owns the directory already, another file has its name
		script += fmt.Sprintf("case \"$*\" in *' %[1]s') if [ -d %[1]s ] && [ \"$(ls -ldn %[1]s | awk '{ print $3 }')\" = %[2]d ]; then rmdir %[1]s; ln %[3]s %[1]s; fi ;; esac\n",
			dir, s.uid, file)
	}
	for _, p := range []string{"chown", "chgrp", "chmod"} {
		withProgram(t, p, script+"exec $real \"$@\"\n")
	}
	before := owners(t, s.other)
	s.want("install", 0, "install complete")
	sameOwners(t, "install", before, owners(t, s.other)) // the other files are as they were
	for _, n := range names {
		if o, want := owners(t, s.home)[n], fmt.Sprintf("%d:%d 7", s.uid, s.gid); !strings.HasPrefix(o, want) || !fileMode(t, filepath.Join(s.home, n)).IsDir() {
			t.Errorf("%s: %s, want a directory, %s", n, o, want)
		}
	}
}

// TestInstallConfigLinkSource: a configuration file is an old symbolic link into samples, and the file there
// is a symbolic link itself, has a second hard link, is one of root that news cannot read, or one of another user. It is not copied, all else is installed, and the
// exit status is 1. A link to a regular file becomes a file. Needs root.
func TestInstallConfigLinkSource(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, kind := range []string{"symbolic link", "hard link", "root", "other"} {
		t.Run(kind, func(t *testing.T) {
			s := newOwnedSite(t, true)
			conf, sample := filepath.Join(s.home, "dnewsfeeds"), filepath.Join(s.home, "samples", "dnewsfeeds")
			good, goodSample := filepath.Join(s.home, "dexpire.ctl"), filepath.Join(s.home, "samples", "dexpire.ctl")
			link := map[string]func(string, string) error{"symbolic link": os.Symlink, "hard link": os.Link, "root": os.Rename,
				"other": func(from, to string) error { return errors.Join(os.Rename(from, to), os.Chown(to, 1, 1)) }}[kind]
			if err := errors.Join(os.Remove(conf), os.Remove(sample), os.Symlink(sample, conf), link(filepath.Join(s.other, "group"), sample),
				os.Remove(good), os.Symlink(goodSample, good), os.Remove(goodSample), os.WriteFile(goodSample, []byte("# mine\n"), 0o444)); err != nil {
				t.Fatal(err)
			}
			code := 0
			if kind != "symbolic link" {
				code = 1 // set-owners names the file and leaves it
			}
			s.want("set-owners", code, "")
			for range 2 {
				s.want("install", 1, "Not changed: "+conf+" is a symbolic link to "+sample)
				if l, err := os.Readlink(conf); err != nil || l != sample {
					t.Errorf("dnewsfeeds: %q %v, want the link to samples", l, err)
				}
			}
			if b, err := os.ReadFile(good); err != nil || string(b) != "# mine\n" || !fileMode(t, good).IsRegular() {
				t.Errorf("dexpire.ctl: %q %v, want a file with the settings", b, err)
			}
			if o, want := owners(t, s.home)["dexpire.ctl"], fmt.Sprintf("%d:%d 640", s.uid, s.gid); o != want {
				t.Errorf("dexpire.ctl: %s, want %s", o, want)
			}
			if err := errors.Join(os.Remove(conf), os.WriteFile(conf, []byte("# new\n"), 0o640)); err != nil {
				t.Fatal(err)
			}
			s.want("install", 0, "install complete")
			if o := owners(t, s.home)["samples/dnewsfeeds"]; !fileMode(t, sample).IsRegular() || !strings.HasPrefix(o, "0:") {
				t.Errorf("samples/dnewsfeeds: %s, want a new file of root", o)
			}
		})
	}
}

// TestInstallConfigFileCreated: root creates a missing configuration file. It is where it belongs also when the
// name is a symbolic link by then, and nothing is written elsewhere. Needs root.
func TestInstallConfigFileCreated(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, kind := range []string{"directory", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			s := newOwnedSite(t, false)
			conf, target := filepath.Join(s.home, "moderators"), s.other
			if err := os.Remove(conf); err != nil {
				t.Fatal(err)
			}
			if kind == "fifo" {
				target = filepath.Join(s.other, "fifo")
				if err := exec.Command("mkfifo", "-m", "600", target).Run(); err != nil {
					t.Fatal(err)
				}
				fifo, err := os.OpenFile(target, os.O_RDWR, 0) // so that nothing waits for a reader
				if err != nil {
					t.Fatal(err)
				}
				defer fifo.Close()
				defer func() {
					b := make([]byte, 10)
					if err := fifo.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
						t.Skip(err)
					}
					if n, _ := fifo.Read(b); n > 0 {
						t.Errorf("written where the link leads: %q", b[:n])
					}
				}()
				s.otherAtStart = fmt.Sprint(owners(t, s.other))
			}
			out, state := s.start("install", "chmod", "640\\ *moderators*", func(*exec.Cmd) { s.mustNews("ln", "-s", target, conf) })
			if state.ExitCode() != 0 {
				t.Errorf("install: %v\n%s", state, out)
			}
			s.otherSame("install")
			if o, want := owners(t, s.home)["moderators"], fmt.Sprintf("%d:%d 640", s.uid, s.gid); o != want || !fileMode(t, conf).IsRegular() {
				t.Errorf("moderators: %s, want a file, %s", o, want)
			}
		})
	}
}

// TestInstallSettingsKept: the installer is killed when it has written a part of the settings: of
// diablo-ctl.conf, with set-owners, and of an old configuration link, with install. All settings are there
// then, and after the next run. Needs root.
func TestInstallSettingsKept(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for name, mode := range map[string]string{"diablo-ctl.conf": "set-owners", "dreader.access": "install"} {
		t.Run(name, func(t *testing.T) {
			s := newOwnedSite(t, mode == "set-owners")
			conf, shim := filepath.Join(s.home, name), t.TempDir()
			settings, ready := []byte(strings.Repeat("# my settings, a line of some length\n", 5000)), filepath.Join(shim, "ready")
			err := os.Remove(conf)
			if mode == "install" {
				sample := filepath.Join(s.home, "samples", name)
				err = errors.Join(err, os.Remove(sample), os.WriteFile(sample, settings, 0o444), os.Symlink(sample, conf))
			} else {
				err = errors.Join(err, os.WriteFile(conf, settings, 0o600), os.Chown(conf, s.uid, s.gid))
			}
			cat, e2 := exec.LookPath("cat")
			script := "#!/bin/sh\n[ ! -f \"$1\" ] || case $(wc -c < \"$1\") in *" + strconv.Itoa(len(settings)) + ") " +
				"dd bs=1000 count=20 < \"$1\" 2>/dev/null; : > " + ready + "; sleep 30 ;; esac\nexec " + cat + " \"$@\"\n"
			if err = errors.Join(err, e2, os.WriteFile(filepath.Join(shim, "cat"), []byte(script), 0o755)); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/sh", "./install-portable.sh", mode, s.home, "", "news", "news", "make")
			cmd.Dir = sourceRoot(t)
			cmd.Env = append(os.Environ(), "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			testkit.WaitFor(t, 60*time.Second, "a part of the settings", func() bool { _, err := os.Stat(ready); return err == nil })
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			if b, err := os.ReadFile(conf); err != nil || !bytes.Equal(b, settings) {
				t.Errorf("after the kill: %d octets, %v, want all %d", len(b), err, len(settings))
			}
			s.want(mode, 0, "")
			if b, err := os.ReadFile(conf); err != nil || !bytes.Equal(b, settings) || !fileMode(t, conf).IsRegular() {
				t.Errorf("after the next run: %d octets, %v, want a file with all %d", len(b), err, len(settings))
			}
		})
	}
}

// TestInstallInterrupted: install and set-owners end by a signal. Before and after that, news can create
// files in the home directory, the exit status is not 0, and the next run completes the work. Needs root.
func TestInstallInterrupted(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGKILL} {
		for _, mode := range []string{"install", "set-owners"} {
			t.Run(mode+" "+sig.String(), func(t *testing.T) {
				// a signal that the test itself ignores would be ignored by the installer too
				c := make(chan os.Signal, 1)
				signal.Notify(c, sig)
				defer signal.Stop(c)
				s := newOwnedSite(t, mode == "set-owners")
				adm := filepath.Join(s.home, "adm")
				out, state := s.start(mode, "chmod", "*"+adm+"*", func(cmd *exec.Cmd) {
					s.newsCreates("while " + mode + " works")
					if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
						t.Fatal(err)
					}
				})
				if state.Success() || strings.Contains(out, "complete") || strings.Contains(out, "Done:") {
					t.Errorf("%v, want an error\n%s", state, out)
				}
				s.newsCreates("after the signal")
				if mode == "set-owners" {
					s.want("set-owners", 0, "Done: ")
				}
				s.want("install", 0, "install complete")
				if o, want := owners(t, s.home)["."], fmt.Sprintf("0:%d 1775", s.gid); o != want {
					t.Errorf("the home directory: %s, want %s", o, want)
				}
				s.newsCreates("at the end")
			})
		}
	}
}
