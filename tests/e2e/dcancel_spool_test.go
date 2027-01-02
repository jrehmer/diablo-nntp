package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func dcancelRun(t *testing.T, s *Site, in string, args ...string) string {
	waitSpoolClosedFor(t, s, args)
	cmd := exec.Command(filepath.Join(s.Bin, "dcancel"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dcancel %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// dcancelStatus runs dcancel with in on its standard input and returns its output and exit
// status.
func dcancelStatus(t *testing.T, s *Site, in string, args ...string) (string, int) {
	t.Helper()
	waitSpoolClosedFor(t, s, args)
	cmd := exec.Command(filepath.Join(s.Bin, "dcancel"), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		t.Fatalf("dcancel %v: %v\n%s", args, err, out)
	}
	return string(out), 0
}

// TestDcancelRewriteNames: dcancel -s of two articles in two spool files, as a rule in one
// directory, names each file while it rewrites them, and the directory. With "reallocint 1m" the
// history has the minute of each article, and the directory is that of the ten minutes it is in.
// Fails before: the name of the first file came twice, and, nine minutes in ten, the directory was
// one that is not there.
func TestDcancelRewriteNames(t *testing.T) {
	s := NewSite(t, SiteOptions{
		SpoolCtl: strings.Replace(DefaultSpoolCtl, "metaspool trad\n", "metaspool trad\n    reallocint 1m\n", 1),
	})
	ids := s.Inject(t, "e2e.test", 1)
	waitSpoolClosed(t, s)
	ids = append(ids, s.Inject(t, "e2e.test", 1)...)
	files := []string{spoolFileOf(t, s, ids[0]), spoolFileOf(t, s, ids[1])}
	if files[0] == files[1] {
		t.Fatal("fixture needs the articles in two spool files")
	}
	out := dcancelRun(t, s, strings.Join(ids, "\n")+"\n", "-s")
	_, rewrite, ok := strings.Cut(out, "Rewriting spool file(s)")
	if !ok {
		t.Fatalf("dcancel -s rewrote nothing:\n%s", out)
	}
	for _, f := range files {
		if n := strings.Count(rewrite, "FILE: "+filepath.Base(f)+"\n"); n != 1 {
			t.Errorf("%s is named %d times, want once:\n%s", f, n, rewrite)
		}
		if !strings.Contains(rewrite, "DIR: "+filepath.Base(filepath.Dir(f))+"\n") {
			t.Errorf("the directory of %s is not named:\n%s", f, rewrite)
		}
	}
}

// D-67: dcancel -a and -s: cancelling the last of three articles stored in one spool file
// leaves the other two readable at their unchanged offsets.
func TestDcancelSpoolOnlyUpdatesHistory(t *testing.T) {
	for _, mode := range []string{"-a", "-s"} {
		t.Run(mode, func(t *testing.T) {
			s := NewSite(t, SiteOptions{})
			ids := s.Inject(t, "e2e.test", 3)
			out := dcancelRun(t, s, ids[2]+"\n", mode)
			t.Logf("dcancel %s:\n%s", mode, out)
			p := s.Peer(t)
			for i, id := range ids {
				code, line := p.Cmd("STAT %s", id)
				t.Logf("STAT %d -> %d %s", i, code, line)
				if i < 2 && code != 223 {
					t.Errorf("article %d (%s) after dcancel %s: %d %s", i, id, mode, code, line)
				}
				if i == 2 && code == 223 {
					t.Errorf("cancelled article still there: %d %s", code, line)
				}
			}
			for i, id := range ids[:2] {
				code, line := p.Cmd("ARTICLE %s", id)
				t.Logf("ARTICLE %d -> %d %s", i+1, code, line)
				if code == 220 {
					body := p.ReadDotLines()
					if !strings.Contains(strings.Join(body, "\n"), id) {
						t.Errorf("ARTICLE %s returned a different article:\n%s", id, strings.Join(body, "\n"))
					}
				}
			}
		})
	}
}
