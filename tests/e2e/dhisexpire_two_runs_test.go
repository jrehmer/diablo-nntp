package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestDhisexpireTwoRuns: a dhisexpire that has read the history to its end is held before it marks
// it dead (the library of TestDhisexpirePartialLastRecord holds it at a record that a crash cut
// off). A dhisexpire -a with another name for the new history goes through meanwhile, and a record
// is added to the history it has put in place. Then the first one goes on, with -a, without it, or
// with -a on a history name that is a symbolic link. Expected: it ends with exit status 1 and the
// reason and removes its own new history; the history of the other run is still in place, alive and
// with both records, and the backup is the old history. Fails before the fix (D-596): the held run
// ended with exit status 0, and with -a its history without the second record was in place.
func TestDhisexpireTwoRuns(t *testing.T) {
	so := preloadShim(t, "partial", partialReadSource)
	for _, tc := range []struct {
		name    string
		install bool // the held run has -a
		symlink bool
	}{
		{"install", true, false},
		{"without -a", false, false},
		{"name is a symbolic link", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			hist := newHistory(t, s)
			before := addRecord(t, s, hist)
			f, err := os.OpenFile(hist, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			f.Close()
			keep := keepHistory(t, hist)
			if tc.symlink {
				if err := os.Remove(hist); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(keep, hist); err != nil {
					t.Fatal(err)
				}
			}

			hold := t.TempDir()
			args := []string{hist, hist + ".a"}
			if tc.install {
				args = append([]string{"-a"}, args...)
			}
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "PARTIAL_HOLD=" + hold}, "dhisexpire", args...)
			in.Close()
			testkit.WaitFor(t, 60*time.Second, "dhisexpire to read the end of the history", func() bool {
				return fileExists(filepath.Join(hold, "reached"))
			})
			s.Run(t, "dhisexpire", "-a", hist, hist+".b")
			wantNewHistory(t, hist, keep)
			other, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			_, in2, out2, done2 := histCmd(t, s, nil, "diload", hist)
			in2.Write([]byte(dumpLine(0x2222222, 2)))
			in2.Close()
			if err := <-done2; err != nil {
				t.Fatalf("diload: %v\n%s", err, out2.String())
			}

			if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if got := lateExitStatus(t, err); got != 1 || !strings.Contains(out.String(), hist+" was replaced or moved away") {
				t.Errorf("the held dhisexpire: exit status %d, want 1 and the reason\n%s", got, out.String())
			}
			if now, err := os.Stat(hist); err != nil || !os.SameFile(other, now) {
				t.Errorf("the history is not the one the other run has put in place (%v)", err)
			}
			wantNewHistory(t, hist, keep)
			for _, id := range []string{before, "02222222.00000002"} {
				if _, found := histExp(t, s, hist, id); !found {
					t.Errorf("%s is not in the history any more", id)
				}
			}
			if fileExists(hist + ".a") {
				t.Errorf("%s.a left behind", hist)
			}
			if fileExists(hist + ".bak.tmp") {
				t.Errorf("%s.bak.tmp left behind", hist)
			}
			old, err := os.Stat(keep)
			if err != nil {
				t.Fatal(err)
			}
			if bak, err := os.Stat(hist + ".bak"); err != nil || !os.SameFile(old, bak) {
				t.Errorf("the backup is not the old history (%v)", err)
			}
		})
	}
}
