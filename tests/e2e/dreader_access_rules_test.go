package e2e

import (
	"bytes"
	"context"
	"net"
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

// Rules of dreader.access that gave a client more access than the file says, or less.

const accessRulesHead = "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
	"readerdef rp\n    read yes\n    post yes\nend\n"

func accessRulesSite(t *testing.T, access string) *Site {
	t.Helper()
	return NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead + access})
}

// wantGroups checks the groups that LIST ACTIVE gives 127.0.0.1, and that GROUP e2e.other, which
// is not one of them, is refused.
func wantGroups(t *testing.T, s *Site, want ...string) {
	t.Helper()
	if got := listActive(t, s); !slices.Equal(got, want) {
		t.Errorf("LIST ACTIVE gives %q, want %q", got, want)
	}
	c := s.Reader(t)
	defer c.Close()
	if code, line := c.Cmd("GROUP e2e.other"); code != 411 {
		t.Errorf("GROUP e2e.other: %q, want 411", line)
	}
}

// runDreaderd runs dreaderd with args on a socket on the port of s (-b), for at most 10 seconds,
// and returns what it wrote and its exit status, -1 when it had to be killed.
func runDreaderd(t *testing.T, s *Site, args ...string) (string, int) {
	t.Helper()
	l := listenOn(t, s)
	defer l.Close()
	f, err := l.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "dreaderd"), append(args, "-b", "3")...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.ExtraFiles = []*os.File{f}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// its readers and DNS processes too with -d; without it the daemon has a process group of its own
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// wantNoStart checks that dreaderd does not start with the dreader.access of s, a site written
// with NoStart (D-529): exit status 1, and each of lines, and the reason, both in what it writes
// and in the general log. args are its options, -d and the names of the host when there are none.
func wantNoStart(t *testing.T, s *Site, args []string, lines ...string) {
	t.Helper()
	if args == nil {
		args = []string{"-d", "-p", PathHost, "-h", PathHost}
	}
	out, code := runDreaderd(t, s, args...)
	if code != 1 {
		t.Errorf("dreaderd with an error in dreader.access: exit status %d, want 1 (-1: it runs)", code)
	}
	for _, l := range append(lines, "Errors in dreader.access file - not starting") {
		if !strings.Contains(out, l) {
			t.Errorf("dreaderd does not write %q:\n%s", l, out)
		}
		if logLines(s, l) == 0 {
			t.Errorf("no log line with %q:\n%s", l, generalLog(s))
		}
	}
}

// TestAccessErrorNoStart (D-529): dreaderd, started as an admin starts it (it detaches), with an
// error in dreader.access and a good access cache of an earlier run: the error is on the terminal,
// the exit status is 1, and no process, pid file or status file is left. The command had the
// status 0 and said nothing, and the daemon served the rules of the earlier run. With the error
// corrected the same command starts dreaderd, with status 0 and without a word.
func TestAccessErrorNoStart(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1"})
	s.Proc.Stop()
	stop := func() {
		pids, err := trySitePids(s, "dreaderd")
		if err != nil {
			t.Logf("a dreaderd may be left: %v", err)
		}
		for _, pid := range pids {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	t.Cleanup(stop)
	args := []string{"-p", PathHost, "-h", PathHost}

	s.WriteFile(t, "dreader.access", DefaultReaderAccess+"acess 192.0.2.1 rp\n")
	out, code := runDreaderd(t, s, args...)
	want := "dreaderd: dreader.access: Invalid access definition : acess in line 13\n" +
		"dreaderd: Errors in dreader.access file - not starting\n"
	if code != 1 || out != want {
		t.Errorf("start with an error in dreader.access: exit status %d and %q, want 1 and %q", code, out, want)
	}
	if n := logLines(s, "Errors in dreader.access file - not starting"); n != 1 {
		t.Errorf("%d log lines that dreaderd does not start, want 1:\n%s", n, generalLog(s))
	}
	if pids := sitePids(t, s, "dreaderd"); len(pids) > 0 {
		t.Errorf("dreaderd processes %v are left", pids)
	}
	for _, name := range []string{"dreaderd.pid", "dreaderd.status"} {
		if _, err := os.Stat(filepath.Join(s.Dir, "log", name)); !os.IsNotExist(err) {
			t.Errorf("%s is left (%v)", name, err)
		}
	}
	stop()

	s.WriteFile(t, "dreader.access", DefaultReaderAccess)
	if out, code := runDreaderd(t, s, args...); code != 0 || out != "" {
		t.Errorf("start with the error corrected: exit status %d and %q, want 0 and nothing", code, out)
	}
	wantVserverGreeting(t, s, "200 ", "greeting with the error corrected")
}

// A detached start must also wait for the control socket (D-798).
func TestReaderStartControlSocket(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	deepRevKillChildren(t, s, "dreaderd")
	run := filepath.Join(s.Dir, "run")
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
	args := []string{"-p", PathHost, "-h", PathHost}
	out, code := runDreaderd(t, s, args...)
	if code != 1 || !strings.Contains(out, "udom-bind") || !strings.Contains(out, filepath.Join(run, ".dreadersock")) {
		t.Fatalf("start without run directory: exit %d, output %q, want 1 and udom-bind", code, out)
	}
	for _, name := range []string{"dreaderd.pid", "dreaderd.status"} {
		if _, err := os.Stat(filepath.Join(s.Dir, "log", name)); !os.IsNotExist(err) {
			t.Errorf("%s left after failed start (%v)", name, err)
		}
	}
	if err := os.Mkdir(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := runDreaderd(t, s, args...); code != 0 || out != "" {
		t.Fatalf("restart: exit %d, output %q, want 0 and no output", code, out)
	}
	if out := s.Run(t, "drcmd", "status"); !strings.Contains(out, "Connect=") {
		t.Errorf("drcmd status after restart: %q", out)
	}
	s.Run(t, "drcmd", "exit")
	testkit.WaitFor(t, 10*time.Second, "detached reader exit", func() bool {
		return len(sitePids(t, s, "dreaderd")) == 0
	})
}

// TestAccessErrorPortFree (D-529): after a refused start nobody holds the port: a log program
// (path_generallog |prog) that is still running had inherited the listening socket. With the old
// setting path_dnntpspool it is started by a warning while diablo.config is read.
func TestAccessErrorPortFree(t *testing.T) {
	for name, config := range map[string]map[string]string{"plain": {}, "old_setting": {"path_dnntpspool": "%s/old.ctl"}} {
		t.Run(name, func(t *testing.T) {
			config["path_generallog"] = "|" + pgpvScript(t, t.TempDir(), "logprog", "exec sleep 5")
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
				Access: DefaultReaderAccess + "acess 192.0.2.1 rp\n", Config: config})
			if out, code := runDreaderd(t, s, "-p", PathHost, "-h", PathHost); code != 1 {
				t.Fatalf("start with an error in dreader.access: exit status %d and %q, want 1", code, out)
			}
			l, err := net.Listen("tcp", s.Addr)
			if err != nil {
				t.Fatalf("the port after a refused start: %v", err)
			}
			l.Close()
		})
	}
}

// TestAccessAuthNotDefined (D-512): a readerdef whose auth names no authdef is an error in
// dreader.access. It was installed without a word, and its clients needed no login.
func TestAccessAuthNotDefined(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: accessRulesHead +
		"authdef staff\n    user u\n    pass p\nend\n" +
		"readerdef members\n    read yes\n    auth staffx\nend\naccess 127.0.0.1 members\n"})
	wantNoStart(t, s, nil, "dreader.access: readerdef members (line 12): auth staffx is not an authdef")
}

// TestAccessUndefinedNames (D-529): an access line whose readerdef is not defined, and a
// readerdef whose vserverdef is not, are errors too: their clients got the DEFAULT one, without a
// word in the log. A definition may come after its use.
func TestAccessUndefinedNames(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: accessRulesHead +
		"readerdef lost\n    read yes\n    vserver nosuchhost\nend\naccess 127.0.0.1 rp\naccess 192.0.2.1 |nobdy\n"})
	wantNoStart(t, s, nil, "dreader.access: readerdef lost (line 8): vserver nosuchhost is not a vserverdef",
		`dreader.access: access in line 13: readerdef "nobdy" is not defined`)

	s = accessRulesSite(t, "access 127.0.0.1 late\nreaderdef late\n    read yes\n    vserver v\nend\n"+
		"vserverdef v\n    hostname late.example\nend\n")
	wantVserverGreeting(t, s, "201 late.example ", "definitions after their use")
}

// TestAccessLoggedErrorsNoStart (D-529): mistakes in dreader.access that were logged, while the
// rest of the file was installed without the line, keep dreaderd from starting too. (The access
// lines that cannot be used are in TestVserverAccessFileUnusableLine, a ratelimitrange of two equal
// numbers is in TestDeepRevRatelimitRangeEqualBounds.) An interface with the characters of an address
// that is none, and a ratelimitrange with a letter in it ("8O-120" was 8 to 120), were not logged.
func TestAccessLoggedErrorsNoStart(t *testing.T) {
	secret := strings.Repeat("s", 40)
	for _, c := range []struct{ name, lines, log string }{
		{"stray end", "end\n", "Found 'end' without define in line 9"},
		{"no end before the next definition", "groupdef DEFAULT\n    group e2e.test\nreaderdef r\n    read yes\nend\n",
			"the definition in line 9 has no 'end'"},
		{"no end at the end of the file", "groupdef DEFAULT\n    group e2e.test\n", "the definition in line 9 has no 'end'"},
		{"password after an equals sign", "authdef a\n    user u\n    pass=secret\nend\n", "Missing value/label for pass in line 11"},
		{"interface that is no address", "vserverdef v\n    interface news.example.com\nend\n",
			"interface news.example.com in line 10: invalid address"},
		{"interface with three colons", "vserverdef v\n    interface 2001:DB8:::1\nend\n",
			"interface 2001:DB8:::1 in line 10: invalid address"},
		{"interface with a bad IPv6 mask", "vserverdef v\n    interface 2001:db8::/129\nend\n",
			"interface 2001:db8::/129 in line 10: invalid address"},
		{"interface with a bad IPv4 mask", "vserverdef v\n    interface 192.0.2.1/33\nend\n",
			"interface 192.0.2.1/33 in line 10: invalid address"},
		{"interface with a wildcard", "vserverdef v\n    interface 192.0.2.*\nend\n",
			"interface 192.0.2.* in line 10: invalid address"},
		{"ratelimitrange with a letter", "readerdef r\n    ratelimitrange 8O-120\nend\n",
			"bad 'ratelimitrange' in line 10: 8O-120 "},
		{"ratelimitrange with text after it", "readerdef r\n    ratelimitrange 80-120x\nend\n",
			"bad 'ratelimitrange' in line 10: 80-120x "},
		{"fifth interface", "vserverdef v\n" + strings.Repeat("    interface 192.0.2.1\n", 5) + "end\n",
			"interface 192.0.2.1 in line 14: too many interfaces"},
		{"addcanlockuser", "readerdef r\n    addcanlockuser user\nend\n",
			"addcanlockuser must be username, ip or none, line 10"},
		{"canlock secret too long", "vserverdef v\n    canlockadmin " + strings.Repeat("s", 128) + "\nend\n",
			"canlockadmin in line 10 is longer than 127 characters"},
		{"fifth canlock secret", "vserverdef v\n" + strings.Repeat("    canlockuser "+secret+"\n", 5) + "end\n",
			"more than 4 canlockuser lines in line 14"},
		{"the same canlock secret twice", "vserverdef v\n    canlockuser " + secret + "\n    canlockadmin " + secret + "\nend\n",
			"a canlockuser secret is also a canlockadmin secret"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if strings.Contains(c.name, "canlock secret") {
				skipWithoutCanLockGenerate(t)
			}
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
				Access: accessRulesHead + "access 127.0.0.1 rp\n" + c.lines})
			wantNoStart(t, s, nil, "dreader.access: ", c.log)
		})
	}
}

// TestAccessGoodInterfaceAndRange (D-529): an IPv6 network, an IPv4 network with a mask in four
// numbers and a short one are good interfaces (the last one is that of the client), and a
// ratelimitrange may have blanks and a note (passes on main too).
func TestAccessGoodInterfaceAndRange(t *testing.T) {
	s := accessRulesSite(t, "vserverdef own\n    hostname own.example\n    interface 2001:db8::/32\n"+
		"    interface 192.0.2.0/255.255.255.0\n    interface 127/8\nend\n"+
		"readerdef r\n    read yes\n    ratelimitrange 80 - 120 # percent\nend\naccess 127.0.0.1 r\n")
	wantVserverGreeting(t, s, "201 own.example ", "the third interface")
}

// TestAccessGroupdefDefault (D-513): a groupdef DEFAULT is the list of a readerdef without a
// groups line, in place of the built-in one with every group. It had no effect.
func TestAccessGroupdefDefault(t *testing.T) {
	wantGroups(t, accessRulesSite(t, "groupdef DEFAULT\n    group e2e.test\nend\naccess 127.0.0.1 rp\n"), "e2e.test")
}

// TestAccessGroupPatternBlank (D-515): a blank after a group pattern is not part of it. The
// pattern matched no group with it, so the group that is left out was allowed. Nor is one after
// the address of an interface: the vserverdef was used for no client.
func TestAccessGroupPatternBlank(t *testing.T) {
	s := accessRulesSite(t, "groupdef most\n    group *\n    group !e2e.oth* \nend\n"+
		"vserverdef own\n    hostname own.example\n    interface 127.0.0.1 \nend\n"+
		"readerdef lim\n    read yes\n    groups most\nend\naccess 127.0.0.1 lim\n")
	wantGroups(t, s, "e2e.test")
	wantVserverGreeting(t, s, "201 own.example ", "interface with a blank after the address")
}

// TestAccessListIdentUser (D-516): the ident user of one host pattern in a list does not count for
// the next one. The line did not apply to 127.0.0.1, which kept the rights of the line before.
func TestAccessListIdentUser(t *testing.T) {
	s := accessRulesSite(t, "readerdef ro\n    read yes\nend\naccess * rp\naccess joe@192.0.2.1,127.0.0.1 ro\n")
	wantVserverGreeting(t, s, "201 ", "greeting for 127.0.0.1")
}

// TestAccessIPv6Capitals (D-517): the letters of an IPv6 pattern may be capitals, as RFC 4291
// writes them: ::A/124 holds ::1. It was taken for a host name, and the line had no effect.
func TestAccessIPv6Capitals(t *testing.T) {
	if !hasNonLoopbackIPv6() {
		t.Skip("no IPv6 address outside loopback (some resolvers then do not take ::1)")
	}
	s, _ := d403Reader(t, "::1", accessRulesHead+"readerdef ro\n    read yes\nend\naccess ::/0 rp\naccess ::A/124 ro\n")
	wantVserverGreeting(t, s, "201 ", "greeting for ::1")
}

// TestAccessStopOtherRealm (D-518): "|" before the readerdef ends the search only if the auth of
// the line fits too: a user of another realm logs in through the next line. The right password
// got 481.
func TestAccessStopOtherRealm(t *testing.T) {
	s := accessRulesSite(t, "authdef a\n    user alice\n    pass pwa\n    realm a.example\nend\n"+
		"authdef b\n    user bob\n    pass pwb\n    realm b.example\nend\n"+
		"readerdef a\n    read yes\n    auth a\nend\nreaderdef b\n    read yes\n    auth b\nend\n"+
		"access 127.0.0.1 |a\naccess 127.0.0.1 |b\n")
	for _, u := range []struct {
		user, pass string
		want       int
	}{{"alice@a.example", "pwa", 281}, {"bob@b.example", "pwb", 281}, {"bob@b.example", "wrong", 481}} {
		c := s.Reader(t)
		c.ExpectCmd(381, "AUTHINFO USER %s", u.user)
		if code, line := c.Cmd("AUTHINFO PASS %s", u.pass); code != u.want {
			t.Errorf("%s with the password %s: %q, want %d", u.user, u.pass, line, u.want)
		}
		c.Close()
	}
}

// TestRejectDbNotBuilt (D-519): a dreaderd that is built without the reject database (./configure
// without db; skipped with it) cannot check <path_home>/db/reject.db: the login goes through, and
// the log says so at the start and at the login. Nothing told the admin.
func TestRejectDbNotBuilt(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("found in reject db")) {
		t.Skip("dreaderd is built with the reject database (./configure option db)")
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: accessRulesHead +
		"authdef a\n    user pat\n    pass pw\nend\nreaderdef a\n    read yes\n    auth a\nend\naccess 127.0.0.1 a\n"})
	if err := os.MkdirAll(filepath.Join(s.Dir, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "db/reject.db", "not read\n")
	restartReader(t, s)
	c := s.Reader(t)
	defer c.Close()
	const line = "reject.db is not checked, as this dreaderd is built without the reject database"
	if n := logLines(s, line); n != 1 {
		t.Errorf("%d lines with %q after the start, want 1:\n%s", n, line, generalLog(s))
	}
	c.ExpectCmd(381, "AUTHINFO USER pat")
	c.ExpectCmd(281, "AUTHINFO PASS pw")
	if n := logLines(s, line); n != 2 {
		t.Errorf("%d lines with %q after one login, want 2:\n%s", n, line, generalLog(s))
	}
}
