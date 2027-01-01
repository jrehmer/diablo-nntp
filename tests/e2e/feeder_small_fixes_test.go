package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDicmdDebugLabel (D-775): "dicmd debug label" turns debugging on for this label. It answered
// "Debugging turned off" with a label too.
func TestDicmdDebugLabel(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	for _, c := range []struct{ args, want string }{
		{"debug somepeer", "200 Debugging 'somepeer'"},
		{"debug", "200 Debugging turned off"},
	} {
		if out := s.Run(t, "dicmd", strings.Fields(c.args)...); !strings.Contains(out, c.want) {
			t.Errorf("dicmd %s: %q, want %q", c.args, out, c.want)
		}
	}
	// on standard input the line goes to diablo as it is
	for in, want := range map[string]string{"debug  somepeer \n": "200 Debugging 'somepeer'", "debug  \n": "200 Debugging turned off"} {
		if out, stderr, err := runWithStdin(s, in, "dicmd"); err != nil || !strings.Contains(out, want) {
			t.Errorf("dicmd with %q: %v %q %s, want %q", in, err, out, stderr, want)
		}
	}
}

// TestFeederMaxAgeClockBack (D-778): the clock goes back two hours after an article came in. Its
// age is below 0 then, so no greatest age refuses it.
func TestFeederMaxAgeClockBack(t *testing.T) {
	env, set := filterShim(t)
	s := NewSite(t, SiteOptions{Setup: func(tb testing.TB, s *Site) { s.Env = append(s.Env, env...) }})
	id := s.Inject(t, "e2e.test", 1)[0]
	set("wall", -7200)
	p := s.Peer(t)
	p.ExpectCmd(220, "ARTICLE %s a3600", id)
	p.ReadDotLines()
	p.ExpectCmd(221, "HEAD %s a1", id)
	p.ReadDotLines()
	p.ExpectCmd(222, "BODY %s a3600", id)
	p.ReadDotLines()
	set("wall", 7200)
	p.ExpectCmd(430, "ARTICLE %s a3600", id)
	p.ExpectCmd(205, "QUIT")
}

// TestFeederNoSpoolNoPause (D-776): without a spool directory a peer gets 400. The main process
// waited two seconds after each one, and did nothing else meanwhile.
func TestFeederNoSpoolNoPause(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory without write permission")
	}
	s := NewSite(t, SiteOptions{Setup: func(tb testing.TB, s *Site) {
		news := filepath.Join(s.Dir, "spool", "news")
		if err := os.Chmod(news, 0o555); err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { os.Chmod(news, 0o755) })
	}})
	start := time.Now()
	for range 5 {
		c := s.Peer(t)
		if !strings.HasPrefix(c.Greeting, "400 ") || !strings.Contains(c.Greeting, "temporary server error") {
			t.Fatalf("greeting %q, want 400 and temporary server error", c.Greeting)
		}
		c.Close()
	}
	s.Run(t, "dicmd", "status")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("five peers and dicmd status took %v", d)
	}
}

// TestDcanlockCancelConfig (D-777): dreadart reads the article with the diablo.config that
// dcanlock got with -C. It used the default one.
func TestDcanlockCancelConfig(t *testing.T) {
	s := dcanlockSite(t, vsBoth)
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join(s.Bin, "dcanlock"))
	if err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ncase \"$DIABLO_CONFIG_PATH\" in */other.config) g=e2e.other;; *) g=e2e.test;; esac\n" +
		"printf 'Newsgroups: %s\\r\\n\\r\\n' $g\n"
	for name, b := range map[string][]byte{"dcanlock": src, "dreadart": []byte(fake)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.WriteFile(t, "other.config", s.ReadFile(t, "diablo.config"))
	s.Bin = dir
	// -S and -f need no diablo.config; the words of another option are not one
	out, code := dcanlock(t, s, "secret\n", "-S", "-f", "me@example.invalid", "-s", "-Cancel this", "-C", filepath.Join(s.Dir, "none", "other.config"), "cancel", "<x@example>")
	if head, _ := splitCancel(t, out); code != 0 || headerValue(head, "Newsgroups") != "e2e.other" || headerValue(head, "Subject") != "-Cancel this" {
		t.Errorf("-S without a diablo.config: exit status %d\n%s", code, out)
	}
	for _, c := range []struct{ config, want string }{{"diablo.config", "e2e.test"}, {"other.config", "e2e.other"}} {
		for _, from := range [][]string{nil, {"-s", "-Cancel this"}, {"-f", "me@example.invalid", "-A", filepath.Join(s.Dir, "dreader.access")}} {
			args := append([]string{"-C", filepath.Join(s.Dir, c.config)}, from...)
			head, _ := splitCancel(t, s.Run(t, "dcanlock", append(args, "cancel", "<x@example>")...))
			if got := headerValue(head, "Newsgroups"); got != c.want {
				t.Errorf("-C %s %v: Newsgroups %q, want %s", c.config, from, got, c.want)
			}
		}
	}
}
