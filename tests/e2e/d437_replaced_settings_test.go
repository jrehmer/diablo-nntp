package e2e

// D-437: settings that the docs called replaced are removed. The diablo.config keywords expire
// and slave and the form "active /path" are unknown, which stops every program that reads
// diablo.config; "hash ocrc" and a second hash method after "/" stop them with a message that
// says what to do (the history does not record the method it was written with). The dnewsfeeds
// aliases setqos, ignorebytes and maxqueuefile and the option articlestat are unknown commands,
// dspoolout no longer passes -x, and dnewslink -x and dreaderd -R and -T are unknown options.

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What diablo.config with "hash ocrc" (with msgidhash hash, the default, or siphash), "hash
// crc/prime" (with msgidhash hash, or siphash) or "hash crc/crc" makes every program say (on
// standard error and at LOG_CRIT) before "critical error parsing diablo.config, exiting.".
const (
	ocrcRefused        = "diablo.config: hash ocrc is no longer supported: with msgidhash hash the history was written with it, so do not only change the line: set hash crc, build a new history with it into a new file and keep the old one, and give a reader a new overview (see the release notes)"
	ocrcRefusedSiphash = "diablo.config: hash ocrc is no longer supported: set hash crc; with msgidhash siphash the history does not use it, but with readergrouphash crc or md5 with /N the reader's overview file names do: give such a reader a new overview"
	secondHashRefused  = `diablo.config: hash crc/prime: a second method after "/" is no longer supported: use "hash crc" (history entries written with prime are no longer found)`
	sameSecondRefused  = `diablo.config: hash crc/crc: a second method after "/" is no longer supported: use "hash crc"`
	sipSecondRefused   = `diablo.config: hash crc/prime: a second method after "/" is no longer supported: use "hash crc"`
	configParseRefused = "critical error parsing diablo.config, exiting."
)

// diabloStartRefused starts the diablo server of a site written with NoStart, on a free port
// of its own, and returns its output once it has exited. A refused configuration makes it exit
// with status 1 at once. A diablo that answers on its port, or still runs after 15 s, took the
// configuration: it is stopped with dicmd exit and the test fails.
func diabloStartRefused(t *testing.T, s *Site) string {
	t.Helper()
	l := listenFree(t)
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(filepath.Join(s.Bin, "diablo"), "-d", "-p", PathHost, "-h", PathHost, "-P", addr, "server")
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-done:
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("diablo exited (%v), want exit status 1:\n%s", err, out.String())
			}
			return out.String()
		case <-time.After(100 * time.Millisecond):
		}
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
		}
		if err == nil || time.Now().After(deadline) {
			break
		}
	}
	if o, err := s.TryRun("dicmd", "exit"); err != nil {
		t.Logf("dicmd exit: %v\n%s", err, o)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		<-done
	}
	t.Errorf("diablo started: the configuration was accepted\n%s", out.String())
	return out.String()
}

// TestReplacedConfigKeywordsRefused: diablo.config with one of the removed keywords: "expire
// feeder" (ignored since 3.0-REL), "slave on" (replaced by feederxrefslave) or "active <path>"
// (replaced by path_server_dactive; the named file exists). Expected: the diablo server exits
// with status 1 at start, saying "Unknown diablo.config command: <keyword> <value>" and
// "critical error parsing diablo.config, exiting.". The replacements (feederxrefslave on,
// active on with path_server_dactive naming that file) start, and dpath server_dactive names
// the file. "hash crc/crc" (the same method twice) is refused too, but without the note that
// entries of the second method are no longer found: the second lookup could find nothing the
// first missed; so is "hash crc/prime" with msgidhash siphash, as the second method was tried
// only with msgidhash hash. msgidhash comes after hash in the file, and the message is in the
// general log too. Fails on 9b74c4d8: the removed keywords were taken and diablo started.
func TestReplacedConfigKeywordsRefused(t *testing.T) {
	for _, c := range []struct{ name, key, value string }{
		{"expire", "expire", "feeder"},
		{"slave", "slave", "on"},
		{"active path", "active", "@home@/elsewhere.kp"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{c.key: c.value},
				Files: map[string]string{"elsewhere.kp": ""}})
			out := diabloStartRefused(t, s)
			unknown := "Unknown diablo.config command: " + c.key + " " + s.expand(c.value) + "\n"
			for _, want := range []string{unknown, configParseRefused} {
				if !strings.Contains(out, want) {
					t.Errorf("diablo with %q: no %q in its output:\n%s", strings.TrimSpace(unknown), want, out)
				}
			}
		})
	}
	for _, c := range []struct {
		name    string
		config  map[string]string
		refused string
	}{
		{"same second hash method", map[string]string{"hash": "crc/crc"}, sameSecondRefused},
		{"second hash method with siphash", map[string]string{"hash": "crc/prime", "msgidhash": "siphash"}, sipSecondRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: c.config})
			out := diabloStartRefused(t, s)
			for _, want := range []string{c.refused + "\n", configParseRefused} {
				if !strings.Contains(out, want) {
					t.Errorf("diablo with %v: no %q in its output:\n%s", c.config, want, out)
				}
			}
			if g := generalLog(s); !strings.Contains(g, c.refused) {
				t.Errorf("no %q in the general log:\n%s", c.refused, g)
			}
		})
	}
	t.Run("replacements", func(t *testing.T) {
		s := NewSite(t, SiteOptions{
			Config: map[string]string{"feederxrefslave": "on", "active": "on", "path_server_dactive": "%s/elsewhere.kp"},
			Files:  map[string]string{"elsewhere.kp": ""},
		})
		if got, want := strings.TrimSpace(s.Run(t, "dpath", "server_dactive")), filepath.Join(s.Dir, "elsewhere.kp"); got != want {
			t.Errorf("dpath server_dactive: %q, want %q", got, want)
		}
		if out := s.Dicmd(t, "config", "feederxrefslave"); !strings.Contains(out, "feederxrefslave: 1") {
			t.Errorf("dicmd config feederxrefslave: %q, want feederxrefslave: 1", out)
		}
	})
}

// TestDnewsfeedsReplacedOptionsUnknown: dnewsfeeds label "old" with setqos 16, ignorebytes on,
// maxqueuefile 5 and articlestat on, label "new" with settos 16, preservebytes on and maxqueue
// 5, and label "plain" with none of them. Expected from dfeedtest -F: "new" has TOS 16,
// PreserveBytes 1 and MaxQueueFile 5, "old" has the values of "plain", no label has an
// ArticleStat line, and the general log has "Newsfeed config line N, unknown command" for each
// of the four lines of "old". From dspoolout -n -v with articlestat on in a realtime label with
// a queue entry: neither its batch nor its realtime dnewslink gets -x (dnewslink no longer
// knows it). Fails on 9b74c4d8: the aliases set the options (16, 1, 5), ArticleStat was 1,
// nothing was logged, and dspoolout passed -x.
func TestDnewsfeedsReplacedOptionsUnknown(t *testing.T) {
	t.Run("dfeedtest", func(t *testing.T) {
		oldLines := []string{"setqos 16", "ignorebytes on", "maxqueuefile 5", "articlestat on"}
		before := GlobalLabel + "label old\n    hostname 127.0.0.1\n"
		feeds := before
		for _, l := range oldLines {
			feeds += "    " + l + "\n"
		}
		feeds += "end\n" + outLabel("new", "    settos 16\n    preservebytes on\n    maxqueue 5\n") + outLabel("plain", "")
		s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
		dump := s.Run(t, "dfeedtest", "-F")
		fields := func(label string) map[string]string {
			_, block, _ := strings.Cut(dump, "label "+label+"\n")
			block, _, _ = strings.Cut(block, "\nend\n")
			m := map[string]string{}
			for _, line := range strings.Split(block, "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok {
					m[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			return m
		}
		old, nw, plain := fields("old"), fields("new"), fields("plain")
		for k, want := range map[string]string{"TOS": "16", "PreserveBytes": "1", "MaxQueueFile": "5"} {
			if _, ok := plain[k]; !ok && k == "TOS" {
				continue // shown only where the system has IP_TOS
			}
			if old[k] == "" || old[k] != plain[k] {
				t.Errorf("label old: %s %q, want %q as in a label without the option", k, old[k], plain[k])
			}
			if nw[k] != want {
				t.Errorf("label new: %s %q, want %q", k, nw[k], want)
			}
		}
		if strings.Contains(dump, "ArticleStat") {
			t.Errorf("dfeedtest -F still shows ArticleStat:\n%s", dump)
		}
		g := generalLog(s)
		for i, l := range oldLines {
			if want := fmt.Sprintf("Newsfeed config line %d, unknown command", lineOf(before)+i); !strings.Contains(g, want) {
				t.Errorf("%q: no %q in the general log:\n%s", l, want, g)
			}
		}
		if n := strings.Count(g, "unknown command"); n != len(oldLines) {
			t.Errorf("%d unknown commands in the general log, want %d:\n%s", n, len(oldLines), g)
		}
	})

	t.Run("dspoolout", func(t *testing.T) {
		s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + timerLabel("rt", "    articlestat on\n"), NoStart: true})
		s.WriteFile(t, "dqueue/rt", timerQueue)
		batch, realtime := dspooloutKinds(t, s)
		for kind, links := range map[string]map[string][]string{"batch": batch, "realtime": realtime} {
			args, ok := links["rt"]
			if !ok {
				t.Errorf("no %s dnewslink line for label rt (batch %v, realtime %v)", kind, batch, realtime)
				continue
			}
			if slices.Contains(args, "-x") {
				t.Errorf("%s dnewslink of label rt gets -x: %s", kind, strings.Join(args, " "))
			}
		}
	})
}

// TestDnewslinkStatOptionUnknown: dnewslink -x (stat each spool file before the offer) is
// gone. Its options are read in order, so "-x -V" shows what an unknown option does before -V
// prints the version: dnewslink prints its usage ("Usage: dnewslink -b batchfile -h hostname")
// and exits with status 1. "-V" alone prints the version and exits 0. Fails on 9b74c4d8: -x
// was taken and -V printed the version.
func TestDnewslinkStatOptionUnknown(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	out, err := s.TryRun("dnewslink", "-x", "-V")
	if err == nil || !strings.Contains(out, "Usage: ") || strings.Contains(out, "DIABLO Version") {
		t.Errorf("dnewslink -x -V: %v\n%s\nwant the usage and exit status 1", err, out)
	}
	if out, err := s.TryRun("dnewslink", "-V"); err != nil || !strings.Contains(out, "DIABLO Version") {
		t.Errorf("dnewslink -V: %v\n%s\nwant the version and exit status 0", err, out)
	}
}

// TestDreaderdBufferOptionsUnknown: dreaderd -R and -T, the old names of -SR and -ST, are gone.
// The options are read in order, so "-R 4096 -V" stops at -R: "unknown option: -R", the usage
// and exit status 1 (the same for "-T 4096 -V"). "-SR 4096 -ST 8192 -V" prints the version and
// exits 0. Fails on 9b74c4d8: -R and -T were taken and -V printed the version.
func TestDreaderdBufferOptionsUnknown(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	for _, opt := range []string{"-R", "-T"} {
		out, err := s.TryRun("dreaderd", opt, "4096", "-V")
		if err == nil || !strings.Contains(out, "unknown option: "+opt+"\n") || strings.Contains(out, "DIABLO Version") {
			t.Errorf("dreaderd %s 4096 -V: %v\n%s\nwant \"unknown option: %s\", the usage and exit status 1", opt, err, out, opt)
		}
	}
	if out, err := s.TryRun("dreaderd", "-SR", "4096", "-ST", "8192", "-V"); err != nil || !strings.Contains(out, "DIABLO Version") {
		t.Errorf("dreaderd -SR 4096 -ST 8192 -V: %v\n%s\nwant the version and exit status 0", err, out)
	}
}

// dstartReaderRefused runs "dstart dreaderd args..." for a reader site and returns its output
// once it has exited with status 1. A dreaderd that greets on the site's port, or still runs
// after 15 s, took the options: its process group is killed and the test fails.
func dstartReaderRefused(t *testing.T, s *Site, args ...string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.Bin, "dstart"), append([]string{"dreaderd"}, args...)...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-done:
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("dstart dreaderd %s: exited (%v), want exit status 1:\n%s", strings.Join(args, " "), err, out.String())
			}
			return out.String()
		case <-time.After(200 * time.Millisecond):
		}
		if readerGreeting(s.Addr) != "" {
			break
		}
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-done
	t.Errorf("dstart dreaderd %s: dreaderd started, the options were taken\n%s", strings.Join(args, " "), out.String())
	return out.String()
}

// TestDstartReaderBufferOptions: dstart opens the listening socket and runs path_home/dbin/
// dreaderd with -b and the options it was given. dreaderd's buffer sizes are -SR and -ST:
// dstart passes them on, and dreaderd sets them on the socket it is handed before it listens;
// "dstart dreaderd ... -SR 65536 -ST 65536" gives a reader that greets on the port. -R and -T,
// which man/dstart.8 listed for both daemons, now stop dreaderd: "dstart dreaderd ... -R 65536"
// prints "unknown option: -R" and exits with status 1 (the same for -T). Fails on 9b74c4d8:
// dreaderd took -R and -T and started.
func TestDstartReaderBufferOptions(t *testing.T) {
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
	// dstart runs dreaderd with an empty environment: -C names the site's diablo.config.
	args := []string{"-C", filepath.Join(s.Dir, "diablo.config"), "-P", s.Addr, "-d", "-p", PathHost, "-h", PathHost}
	for _, opt := range []string{"-R", "-T"} {
		out := dstartReaderRefused(t, s, append(slices.Clone(args), opt, "65536")...)
		if !strings.Contains(out, "unknown option: "+opt+"\n") {
			t.Errorf("dstart dreaderd %s 65536: no \"unknown option: %s\" in its output:\n%s", opt, opt, out)
		}
	}
	runDetached(t, s, exec.Command(filepath.Join(s.Bin, "dstart"), append([]string{"dreaderd"}, append(slices.Clone(args), "-SR", "65536", "-ST", "65536")...)...))
	if g := waitGreeting(s.Addr, 15*time.Second); !strings.HasPrefix(g, "200") && !strings.HasPrefix(g, "201") {
		t.Errorf("dreaderd started by dstart with -SR 65536 -ST 65536: greeting %q, want 200 or 201", g)
	}
}
