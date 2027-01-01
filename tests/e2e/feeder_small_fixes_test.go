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
		if !strings.Contains(c.Greeting, "temporary server error") {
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
	for _, c := range []struct{ config, want string }{{"diablo.config", "e2e.test"}, {"other.config", "e2e.other"}} {
		for _, from := range [][]string{nil, {"-f", "me@example.invalid", "-A", filepath.Join(s.Dir, "dreader.access")}} {
			args := append([]string{"-C", filepath.Join(s.Dir, c.config)}, from...)
			head, _ := splitCancel(t, s.Run(t, "dcanlock", append(args, "cancel", "<x@example>")...))
			if got := headerValue(head, "Newsgroups"); got != c.want {
				t.Errorf("-C %s %v: Newsgroups %q, want %s", c.config, from, got, c.want)
			}
		}
	}
}
