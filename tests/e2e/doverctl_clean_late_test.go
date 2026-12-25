package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// cleanLateSite is a running reader site in Xref slave mode with four articles per data file.
// The articles numbers are fed to e2e.test, whose range begins with the first of them. It
// returns the site and the directory of the group.
func cleanLateSite(t *testing.T, policy string, numbers ...int) (*Site, string, map[int]string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Config: map[string]string{"readergrouphash": "hierarchy-full", "readerxrefslavehost": PathHost},
		Files:  map[string]string{"dexpire.ctl": policy}})
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "="+strconv.Itoa(numbers[0]))
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "="+strconv.Itoa(numbers[0]-1))
	p := s.dialFrom(t, PeerIP)
	ids := map[int]string{}
	for _, n := range numbers {
		ids[n] = msgID(t)
		overviewLateIhave(t, p, ids[n], overviewLateXref(ids[n], "e2e.test", n))
	}
	p.ExpectCmd(205, "QUIT")
	return s, filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e"), ids
}

// TestDoverctlCleanLateArticleAfterScan (D-591): e2e.test holds the articles 104 to 107 in Xref
// slave mode, four per data file. A preloaded opendir() holds doverctl clean after it has read
// the active file (NB 104). Then the late article 101 is fed: NB is 101 and there is a data
// file d.100. Expected: clean keeps that file and OVER lists 101 after a restart of dreaderd.
func TestDoverctlCleanLateArticleAfterScan(t *testing.T) {
	so := preloadShim(t, "holdopendir", holdOpendirSource)
	s, dir, _ := cleanLateSite(t, "*:x30:e4:F1\n", 104, 105, 106, 107)
	data := filepath.Join(dir, "d.100.e2e.test")
	id := msgID(t)
	out := runCleanHeld(t, s, so, func() {
		overviewLateIhave(t, s.dialFrom(t, PeerIP), id, overviewLateXref(id, "e2e.test", 101))
		if _, over := overviewLateOver(t, s, "e2e.test", 101, 101); over[101] != id {
			t.Errorf("setup: OVER does not list the late article: %v", over)
		}
		if _, err := os.Stat(data); err != nil {
			t.Errorf("setup: no data file of the late article: %v", err)
		}
	})
	if _, err := os.Stat(data); err != nil {
		t.Errorf("clean removed the data file of the late article: %v\n%s", err, out)
	}
	s.Proc.Stop()
	restartReader(t, s)
	if line, over := overviewLateOver(t, s, "e2e.test", 101, 101); over[101] != id {
		t.Errorf("OVER does not list the late article after clean: %q %v\n%s", line, over, out)
	}
}

// TestDoverctlCleanLateArticleAtRemove (D-591): the late article comes after clean has found the
// data file stale. e2e.test holds 104, 105 and 108 to 111, and NB is raised to 108, so d.104 is
// stale. A preloaded remove() holds clean at that file, and the late article 107 is fed, which
// belongs into it. Expected: clean removes the old file, the feed waits for that and gets 235,
// and OVER lists 107 after a restart of dreaderd.
func TestDoverctlCleanLateArticleAtRemove(t *testing.T) {
	so := preloadShim(t, "removegate", coRemoveGateSource)
	s, dir, _ := cleanLateSite(t, "*:x30:e4:F1\n", 104, 105, 108, 109, 110, 111)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=108")
	data := filepath.Join(dir, "d.104.e2e.test")
	before, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	gates := t.TempDir()
	held, resume := filepath.Join(gates, "held"), filepath.Join(gates, "go")
	defer os.WriteFile(resume, nil, 0o600)
	ctx, cancel := context.WithTimeout(context.Background(), 2*testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, "doverctl"), "-v", "clean")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), lockFaultEnv(so),
		"REMOVEGATE_MATCH="+filepath.Base(data), "REMOVEGATE_HELD="+held, "REMOVEGATE_GO="+resume)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	p := s.dialFrom(t, PeerIP)
	id := msgID(t)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitMarker(held, testkit.Deadline()) {
		cancel()
		t.Fatalf("clean did not reach the removal of the stale file (%v)\n%s", cmd.Wait(), out.String())
	}
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(overviewLateXref(id, "e2e.test", 107)))
	// Without the lock the article is written now, into the file that clean removes next.
	expiryEventually(3, func() bool {
		st, err := os.Stat(data)
		return err != nil || st.Size() > before.Size()
	})
	if err := os.WriteFile(resume, nil, 0o600); err != nil {
		t.Error(err)
	}
	p.ExpectStatus(235, "IHAVE "+id)
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), "Deleting stale overview data e2e.test: "+data) {
		t.Errorf("clean did not remove the stale file: %v\n%s", err, out.String())
	}
	s.Proc.Stop()
	restartReader(t, s)
	if line, over := overviewLateOver(t, s, "e2e.test", 107, 111); over[107] != id || len(over) != 5 {
		t.Errorf("OVER 107-111 after clean: %q %v, want five rows with the late article\n%s", line, over, out.String())
	}
}
