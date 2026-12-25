package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// cleanLateSite is a running reader site in Xref slave mode with four articles per data file.
// The article numbers are fed to e2e.test, whose range begins with the first of them. It
// returns the site and the directory of the group.
func cleanLateSite(t *testing.T, policy string, numbers ...int) (*Site, string, map[int]string) {
	t.Helper()
	s, dir := cleanLateReader(t, "hierarchy-full", policy, "e2e.test")
	return s, dir, cleanLateFeed(t, s, "e2e.test", numbers...)
}

// cleanLateReader starts the reader site of cleanLateSite with the layout hash and the groups,
// without articles, and returns it and the directory e2e.
func cleanLateReader(t *testing.T, hash, policy string, groups ...string) (*Site, string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": hash, "readerxrefslavehost": PathHost},
		Files:  map[string]string{"dexpire.ctl": policy}})
	return s, filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e")
}

// cleanLateFeed feeds the article numbers to group, whose range begins with the first of them.
func cleanLateFeed(t *testing.T, s *Site, group string, numbers ...int) map[int]string {
	t.Helper()
	s.Run(t, "dgrpctl", "adjust", group, "NB", "="+strconv.Itoa(numbers[0]))
	s.Run(t, "dgrpctl", "adjust", group, "NE", "="+strconv.Itoa(numbers[0]-1))
	p := s.dialFrom(t, PeerIP)
	ids := map[int]string{}
	for _, n := range numbers {
		ids[n] = msgID(t)
		overviewLateIhave(t, p, ids[n], overviewLateXref(ids[n], group, n))
	}
	p.ExpectCmd(205, "QUIT")
	return ids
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

// recordLockPid is the process that holds a write lock on the active record of group, or 0.
// F_GETLK only asks.
func recordLockPid(t *testing.T, s *Site, group string) int {
	t.Helper()
	db := filepath.Join(s.Dir, "dactive.kp")
	f, err := os.OpenFile(db, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: kpRecordOffset(t, db, group), Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk); err != nil {
		t.Fatalf("F_GETLK on the record of %s: %v", group, err)
	}
	if lk.Type == syscall.F_UNLCK {
		return 0
	}
	return int(lk.Pid)
}

// lateArticleAtRemove holds doverctl clean with a preloaded remove() at the data file, checks that
// clean has the active records of groups locked, and feeds an article with the number n to the
// first of them. Without the lock the article is written now, which written sees. Then clean goes
// on, removes the file as one of the last group, and the feed gets 235. It returns the Message-ID and the output of clean.
func lateArticleAtRemove(t *testing.T, s *Site, data string, n int, written func() bool, groups ...string) (string, string) {
	t.Helper()
	so := preloadShim(t, "removegate", coRemoveGateSource)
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
	for _, g := range groups {
		if pid := recordLockPid(t, s, g); pid != cmd.Process.Pid {
			t.Errorf("the active record of %s is locked by process %d while clean (%d) removes the file", g, pid, cmd.Process.Pid)
		}
	}
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(overviewLateXref(id, groups[0], n)))
	expiryEventually(3, written)
	if err := os.WriteFile(resume, nil, 0o600); err != nil {
		t.Error(err)
	}
	p.ExpectStatus(235, "IHAVE "+id)
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), "Deleting stale overview data "+groups[len(groups)-1]+": "+data) {
		t.Errorf("clean did not remove the stale file: %v\n%s", err, out.String())
	}
	return id, out.String()
}

// TestDoverctlCleanLateArticleAtRemove (D-591): the late article comes after clean has found the
// data file stale. e2e.test holds 104, 105 and 108 to 111, and NB is raised to 108, so d.104 is
// stale. A preloaded remove() holds clean at that file, and the late article 107 is fed, which
// belongs into it. Expected: clean holds the group's active record locked and removes the old
// file, the feed gets 235, and OVER lists 107 after a restart of dreaderd.
func TestDoverctlCleanLateArticleAtRemove(t *testing.T) {
	s, dir, _ := cleanLateSite(t, "*:x30:e4:F1\n", 104, 105, 108, 109, 110, 111)
	s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=108")
	data := filepath.Join(dir, "d.104.e2e.test")
	before, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	id, out := lateArticleAtRemove(t, s, data, 107, func() bool {
		st, err := os.Stat(data)
		return err != nil || st.Size() > before.Size()
	}, "e2e.test")
	s.Proc.Stop()
	restartReader(t, s)
	if line, over := overviewLateOver(t, s, "e2e.test", 107, 111); over[107] != id || len(over) != 5 {
		t.Errorf("OVER 107-111 after clean: %q %v, want five rows with the late article\n%s", line, over, out)
	}
}

// TestDoverctlCleanLateArticleTwoGroups (D-591): in the plain hierarchy layout d.104.e2e.x.gz is
// the plain data file of e2e.x.gz or the compressed one of e2e.x. Here it is the one of e2e.x, with
// 104 and 105, and it is stale for both: they hold 1000 to 1003 and 108 to 111. A preloaded remove() holds clean at that file, and the late
// article 107 is fed to e2e.x. Expected: clean holds the active records of both groups locked and
// removes the file, the feed gets 235, and OVER lists 107 in e2e.x and all of e2e.x.gz.
func TestDoverctlCleanLateArticleTwoGroups(t *testing.T) {
	s, dir := cleanLateReader(t, "hierarchy", "*:x30:e4:F1\n", "e2e.x", "e2e.x.gz")
	cleanLateFeed(t, s, "e2e.x", 104, 105, 108, 109, 110, 111)
	s.Run(t, "dgrpctl", "adjust", "e2e.x", "NB", "=108")
	cleanLateFeed(t, s, "e2e.x.gz", 1000, 1001, 1002, 1003)
	plain := filepath.Join(dir, "d.104.e2e.x")
	data := plain + ".gz"
	rows, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	writeOver(t, data, gzipBytes(rows))
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	// Without the lock dreaderd unpacks the file for the article and removes it itself.
	id, out := lateArticleAtRemove(t, s, data, 107, func() bool { return !hfxExists(data) }, "e2e.x", "e2e.x.gz")
	if line, over := overviewLateOver(t, s, "e2e.x", 107, 111); over[107] != id || len(over) != 5 {
		t.Errorf("OVER 107-111 of e2e.x after clean: %q %v, want five rows with the late article\n%s", line, over, out)
	}
	if line, over := overviewLateOver(t, s, "e2e.x.gz", 1000, 1003); len(over) != 4 {
		t.Errorf("OVER 1000-1003 of e2e.x.gz after clean: %q %v, want four rows\n%s", line, over, out)
	}
}
