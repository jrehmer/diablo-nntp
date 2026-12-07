package e2e

// D-435: dnntpspool.ctl, the old file of outgoing feeds, is no longer read. dspoolout and
// doutq used it instead of dnewsfeeds whenever it was in the path_lib directory; now they
// always use dnewsfeeds. While the file is still there, dspoolout says on every run (general
// log and standard error) that it is no longer read, so a site that still has it notices. A
// path_dnntpspool line in diablo.config is accepted and ignored, with a warning, instead of
// stopping the programs.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDspooloutLeftoverSpoolCtlIgnored: dnewsfeeds with the outgoing label nf (to 127.0.0.1),
// and an old control file whose line names the label old (to 127.0.0.1, maxqueue 5); an entry
// in the queue file of each. Expected from dspoolout -n (exit 0): nf is rotated and its
// dnewslink would be started (add nf.S00000, run nf.S00000), old is not (no "add old", no
// "run old"; dqueue/old stays as it was); doutq -h lists nf and not old.
//
// "leftover file": the file is <path_lib>/dnntpspool.ctl. The output and the general log say
// "<path_lib>/dnntpspool.ctl is no longer read and its feeds are not run: move them to
// dnewsfeeds and remove the file". "path_dnntpspool": diablo.config has path_dnntpspool
// naming %s/old.ctl, which holds the line; dspoolout and doutq still run, the output and the
// general log say "path_dnntpspool is no longer used, ignored", and nothing says that
// dnntpspool.ctl is no longer read (there is no such file).
//
// Fails on 31bfea45 (both): dspoolout read the old file instead of dnewsfeeds (add old.S00000,
// no nf), said nothing, and doutq listed old and not nf.
func TestDspooloutLeftoverSpoolCtlIgnored(t *testing.T) {
	const feeds = GlobalLabel + "label nf\n    hostname 127.0.0.1\n    addgroup *\nend\n"
	const oldLine = "old 127.0.0.1 5\n"
	for _, c := range []struct {
		name   string
		config map[string]string
		file   string // name of the old control file in the site directory (path_lib)
	}{
		{"leftover file", nil, "dnntpspool.ctl"},
		{"path_dnntpspool", map[string]string{"path_dnntpspool": "%s/old.ctl"}, "old.ctl"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: feeds, Config: c.config, NoStart: true,
				Files: map[string]string{c.file: oldLine}})
			for _, q := range []string{"nf", "old"} {
				s.WriteFile(t, "dqueue/"+q, timerQueue)
			}

			out, err := s.TryRun("dspoolout", "-n")
			noSanitizerReport(t, out)
			if err != nil {
				t.Fatalf("dspoolout -n: %v\n%.1500s", err, out)
			}
			for _, want := range []string{"add nf.S00000", "run nf.S00000"} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in the dspoolout output: the dnewsfeeds label was not run:\n%.1500s", want, out)
				}
			}
			if strings.Contains(out, "add old") || strings.Contains(out, "run old") {
				t.Errorf("dspoolout worked on the label of the old control file:\n%.1500s", out)
			}
			if got, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", "old")); err != nil || string(got) != timerQueue {
				t.Errorf("dqueue/old: %q (%v), want it unchanged (%q)", got, err, timerQueue)
			}

			notRead := filepath.Join(s.Dir, "dnntpspool.ctl") +
				" is no longer read and its feeds are not run: move them to dnewsfeeds and remove the file"
			ignored := "path_dnntpspool is no longer used, ignored"
			g := generalLog(s)
			if c.file == "dnntpspool.ctl" {
				if !strings.Contains(out, notRead) {
					t.Errorf("no %q in the dspoolout output:\n%.1500s", notRead, out)
				}
				if !strings.Contains(g, notRead) {
					t.Errorf("no %q in the general log:\n%s", notRead, g)
				}
			} else {
				if strings.Contains(out, "is no longer read") || strings.Contains(g, "is no longer read") {
					t.Errorf("dspoolout says a dnntpspool.ctl is no longer read, but there is none:\n%.1500s\ngeneral log:\n%s", out, g)
				}
				if !strings.Contains(out, ignored) {
					t.Errorf("no %q in the dspoolout output:\n%.1500s", ignored, out)
				}
				if !strings.Contains(g, ignored) {
					t.Errorf("no %q in the general log:\n%s", ignored, g)
				}
			}

			out, err = s.TryRun("doutq", "-h")
			if err != nil {
				t.Fatalf("doutq -h: %v\n%s", err, out)
			}
			if !strings.Contains(out, "nf 127.0.0.1\n") {
				t.Errorf("doutq -h does not list nf:\n%s", out)
			}
			for _, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(l, "old ") {
					t.Errorf("doutq -h lists the label of the old control file: %q", l)
				}
			}
		})
	}
}
