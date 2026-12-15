package e2e

// A program that starts another Diablo program hands on the diablo.config it was given:
// dspoolout to the dicmd flush and the dnewslink programs it starts, dstart to the daemon.
// Before, these read the default diablo.config (/news/diablo.config) unless DIABLO_CONFIG_PATH
// in their environment named another, so a site whose diablo.config is elsewhere and is given
// with -C (from cron, say) had its flush and its dnewslinks read another site's file, or none.
// dstart starts the daemon with an empty environment, so DIABLO_CONFIG_PATH did not reach it.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// runConfigEnv runs the Diablo program name in the site's directory with the test's
// environment less DIABLO_CONFIG_PATH, plus env, and returns its combined output, as
// Site.run does.
func runConfigEnv(s *Site, env []string, name string, args ...string) (string, error) {
	return runConfigEnvIn(s, s.Dir, env, name, args...)
}

// runConfigEnvIn is runConfigEnv with the working directory dir.
func runConfigEnvIn(s *Site, dir string, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, name), args...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(e, "DIABLO_CONFIG_PATH=")
	})
	cmd.Env = append(cmd.Env, env...)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	// dspoolout's dnewslink keeps our output pipe open; stop waiting shortly after dspoolout
	// itself has exited.
	cmd.WaitDelay = 3 * time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return out.String(), err
}

// TestDspooloutPassesConfig: a running site (its diablo.config in the test's temporary
// directory, not the default place) with the batch label fake to a fake peer, two articles
// queued for it. dspoolout runs without the site's DIABLO_CONFIG_PATH and is given the site's
// diablo.config in three ways: "-C" (-C <site>/diablo.config), "-C over DIABLO_CONFIG_PATH"
// (the same -C, and DIABLO_CONFIG_PATH naming a file that does not exist) and "relative
// DIABLO_CONFIG_PATH" (DIABLO_CONFIG_PATH=diablo.config, run in the site's directory; dspoolout
// then works in dqueue). Each time the dicmd flush must reach the site's diablo ("211
// Flushing feeds" in the output, no "dicmd flush failed"), and the batch dnewslink must send
// the two articles of the site's queue to the peer.
//
// Fails on dd7a3d2e (all three): dicmd and dnewslink read the default diablo.config, the file
// that does not exist, or diablo.config in dqueue ("Unable to open diablo.config"), so the
// flush failed and the peer got nothing.
func TestDspooloutPassesConfig(t *testing.T) {
	for _, c := range []struct {
		name string
		env  func(conf string) []string
		args func(conf string) []string
	}{
		{"-C",
			func(string) []string { return nil },
			func(conf string) []string { return []string{"-C", conf} }},
		{"-C over DIABLO_CONFIG_PATH",
			func(conf string) []string {
				return []string{"DIABLO_CONFIG_PATH=" + filepath.Join(filepath.Dir(conf), "missing", "diablo.config")}
			},
			func(conf string) []string { return []string{"-C", conf} }},
		{"relative DIABLO_CONFIG_PATH",
			func(string) []string { return []string{"DIABLO_CONFIG_PATH=diablo.config"} },
			func(string) []string { return nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s, _ := d425SiteFeeds(t, peer, strings.Replace(OutNewsfeeds, "    hostname 127.0.0.1\n",
				"    hostname 127.0.0.1\n    port "+strconv.Itoa(peer.Port())+"\n", 1))
			ids := s.Inject(t, "e2e.test", 2)
			s.waitQueue(t, OutLabel, 2)

			conf := filepath.Join(s.Dir, "diablo.config")
			args, env := c.args(conf), c.env(conf)
			out, err := runConfigEnv(s, env, "dspoolout", args...)
			noSanitizerReport(t, out)
			if err != nil {
				t.Fatalf("dspoolout %s (%s): %v\n%s", strings.Join(args, " "), strings.Join(env, " "), err, out)
			}
			if !strings.Contains(out, "211 Flushing feeds") || strings.Contains(out, "dicmd flush failed") {
				t.Errorf("dspoolout %s (%s): the dicmd flush did not reach the site's diablo:\n%s",
					strings.Join(args, " "), strings.Join(env, " "), out)
			}
			var sent []string
			testkit.WaitFor(t, 15*time.Second, "the peer has the two queued articles", func() bool {
				sent = got.list()
				return len(sent) >= len(ids)
			})
			if !slices.Equal(sent, ids) {
				t.Errorf("peer accepted %q, want %q\ndspoolout output:\n%s", sent, ids, out)
			}
		})
	}
}

// TestDspooloutConfigNoFullPath: the site and queue of TestDspooloutPassesConfig, and a copy
// of the site's diablo.config in a directory 20 levels of 250 characters below the site's
// directory, deeper than PATH_MAX. dspoolout runs there without DIABLO_CONFIG_PATH and with
// "-C diablo.config": it opens the file by its relative name, but getcwd() fails, so
// LoadDiabloConfig() cannot obtain its full path name. dspoolout must exit 1 with "cannot
// pass diablo.config on to dicmd and dnewslink: its full path name could not be obtained"
// before it reads dnewsfeeds: no "211 Flushing feeds" in the output, no rotated queue file
// and no article at the peer. The directory is built with mkdirat/openat steps (os.Root),
// and dspoolout is started in it through /proc/self/fd; skipped where /proc/self/fd cannot
// name a directory.
//
// Fails on 0474273f: dspoolout handed the relative name on, so after its change to dqueue
// dicmd and dnewslink could not open diablo.config ("dicmd flush failed"), and it exited 0.
func TestDspooloutConfigNoFullPath(t *testing.T) {
	peer, got := newPeer(t, &fakeserver.PeerOptions{})
	s, q := d425SiteFeeds(t, peer, strings.Replace(OutNewsfeeds, "    hostname 127.0.0.1\n",
		"    hostname 127.0.0.1\n    port "+strconv.Itoa(peer.Port())+"\n", 1))
	conf, err := os.ReadFile(filepath.Join(s.Dir, "diablo.config"))
	if err != nil {
		t.Fatal(err)
	}

	// Each step is relative to the directory before it, so no full path name is used.
	if err := os.Mkdir(filepath.Join(s.Dir, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(filepath.Join(s.Dir, "deep"))
	if err != nil {
		t.Fatal(err)
	}
	level := strings.Repeat("d", 250)
	for range 20 {
		if err := r.Mkdir(level, 0o755); err != nil {
			t.Fatal(err)
		}
		next, err := r.OpenRoot(level)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		r = next
	}
	defer r.Close()
	f, err := r.Create("diablo.config")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(conf); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	deep, err := r.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer deep.Close()
	dir := "/proc/self/fd/" + strconv.Itoa(int(deep.Fd()))
	viaProc, err := os.Stat(dir)
	if err != nil {
		t.Skip("cannot name the deep directory through /proc/self/fd:", err)
	}
	if direct, err := deep.Stat(); err != nil || !os.SameFile(viaProc, direct) {
		t.Skip("/proc/self/fd does not name the deep directory here")
	}

	ids := s.Inject(t, "e2e.test", 2)
	s.waitQueue(t, OutLabel, 2)

	out, err := runConfigEnvIn(s, dir, nil, "dspoolout", "-C", "diablo.config")
	noSanitizerReport(t, out)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("dspoolout -C diablo.config deeper than PATH_MAX: %v, want exit status 1\n%s", err, out)
	}
	const want = "dspoolout: cannot pass diablo.config on to dicmd and dnewslink: its full path name could not be obtained"
	if !strings.Contains(out, want) {
		t.Errorf("dspoolout output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "211 Flushing feeds") || strings.Contains(out, "dicmd flush failed") {
		t.Errorf("dspoolout ran the dicmd flush:\n%s", out)
	}
	if rotated, _ := filepath.Glob(filepath.Join(q, OutLabel+".S*")); len(rotated) > 0 {
		t.Errorf("dspoolout rotated the queue: %q", rotated)
	}
	time.Sleep(3 * time.Second)
	if sent := got.list(); len(sent) > 0 {
		t.Errorf("peer accepted %q, want none (queued %q)\ndspoolout output:\n%s", sent, ids, out)
	}
}

// TestDstartPassesConfigPath: dstart dreaderd -P <addr> -d -p e2e.test -h e2e.test, without
// -C and with DIABLO_CONFIG_PATH naming the site's diablo.config (in the test's temporary
// directory, not the default place): the dreaderd that dstart starts on its socket greets with
// 200 or 201 and writes its pid file log/dreaderd.pid into that site (path_log of that
// diablo.config). Skipped as root or without a news user and group, as
// TestDstartReaderBufferOptions.
//
// Fails on dd7a3d2e: dstart started dreaderd with an empty environment, so dreaderd read the
// default diablo.config ("Unable to open diablo.config" where there is none or it cannot be
// read) and the port did not greet.
func TestDstartPassesConfigPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run as root, dstart switches to news, which cannot read the test's directory")
	}
	if _, err := user.Lookup("news"); err != nil {
		t.Skip("dstart needs a user news:", err)
	}
	if _, err := user.LookupGroup("news"); err != nil {
		t.Skip("dstart needs a group news:", err)
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	if err := os.Mkdir(filepath.Join(s.Dir, "dbin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.Bin, "dreaderd"), filepath.Join(s.Dir, "dbin", "dreaderd")); err != nil {
		t.Fatal(err)
	}
	// runDetached gives dstart the site's environment, DIABLO_CONFIG_PATH with it.
	args := []string{"dreaderd", "-P", s.Addr, "-d", "-p", PathHost, "-h", PathHost}
	runDetached(t, s, exec.Command(filepath.Join(s.Bin, "dstart"), args...))
	if g := waitGreeting(s.Addr, 15*time.Second); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Fatalf("dstart %s with DIABLO_CONFIG_PATH=%s/diablo.config: greeting %q, want 200 or 201",
			strings.Join(args, " "), s.Dir, g)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "log", "dreaderd.pid")); err != nil {
		t.Errorf("the dreaderd started by dstart did not write the site's log/dreaderd.pid: %v", err)
	}
}
