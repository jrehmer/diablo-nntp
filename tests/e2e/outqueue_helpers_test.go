package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// Shared by the tests of the outgoing queues: dspoolout, dnewslink and diablo's queue files.

// outqFeeds is d425Feeds (GLOBAL with the lines global, the label OutLabel to 127.0.0.1:port
// with the lines opts) plus the label of the peer that feeds the site and the lines extra.
func outqFeeds(port int, global, opts, extra string) string {
	return d425Feeds(port, global, opts) + "label peer\n    inhost " + PeerIP +
		"\n    alias e2e.peer\n    addgroup *\nend\n" + extra
}

// outqScript is a Setup part: it makes the site's dbin with the shell script lines sh in place
// of the program name. The other programs of the outgoing queues are those of DIABLO_BIN.
func outqScript(tb testing.TB, s *Site, name, sh string) {
	tb.Helper()
	dir := filepath.Join(s.Dir, "dbin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	for _, p := range []string{"dicmd", "dnewslink", "dspoolout"} {
		var err error
		if p == name {
			err = os.WriteFile(filepath.Join(dir, p), []byte("#!/bin/sh\n"+sh+"\n"), 0o755)
		} else {
			err = os.Symlink(filepath.Join(s.Bin, p), filepath.Join(dir, p))
		}
		if err != nil {
			tb.Fatal(err)
		}
	}
}

// outqWithin reports whether ok is true within d.
func outqWithin(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(100 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// outqActive waits until diablo has written to the active queue file of OutLabel.
func outqActive(t *testing.T, s *Site) {
	t.Helper()
	testkit.WaitFor(t, 10*time.Second, "lines in dqueue/"+OutLabel, func() bool {
		st, err := os.Stat(filepath.Join(s.Dir, "dqueue", OutLabel))
		return err == nil && st.Size() > 0
	})
}

// outqKillLinks kills the site's dnewslink and dspoolout processes when the test ends.
func outqKillLinks(t *testing.T, s *Site) {
	t.Helper()
	t.Cleanup(func() {
		for quiet := 0; quiet < 2; time.Sleep(250 * time.Millisecond) {
			pids := append(sitePids(t, s, "dnewslink"), sitePids(t, s, "dspoolout")...)
			if len(pids) == 0 {
				quiet++ // one that ends now can still start its replacement
				continue
			}
			quiet = 0
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

// outqCheck fails the test for every article of ids that the peer did not take once, and
// names the queue files it is in.
func outqCheck(t *testing.T, s *Site, got *collector, what string, ids []string) {
	t.Helper()
	have := got.list()
	bad, first := 0, ""
	for i, id := range ids {
		n := 0
		for _, h := range have {
			if h == id {
				n++
			}
		}
		if n == 1 {
			continue
		}
		if bad++; first == "" {
			first = fmt.Sprintf("article %d %s taken %d times, in the queue files %q", i+1, id, n, outqFilesWith(t, s, id))
		}
	}
	if bad > 0 {
		t.Errorf("%s: the peer did not get %d of %d accepted articles once; the first: %s", what, bad, len(ids), first)
	}
}

// outqFilesWith returns the names of the files in dqueue with a line for the article id.
func outqFilesWith(t *testing.T, s *Site, id string) []string {
	t.Helper()
	var names []string
	files, _ := filepath.Glob(filepath.Join(s.Dir, "dqueue", "*"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), id) {
			names = append(names, filepath.Base(f))
		}
	}
	return names
}

// outqTaken reports whether the peer has every article of ids.
func outqTaken(got *collector, ids ...string) bool {
	have := got.list()
	return !slices.ContainsFunc(ids, func(id string) bool { return !slices.Contains(have, id) })
}

// rtQueue is the queue of a label (rt, if not said otherwise) for a dnewslink run by hand: the test writes the
// lines as diablo does and rotates as dspoolout does.
type rtQueue struct {
	t     *testing.T
	dir   string // dqueue
	label string // the name of the active queue file
	seq   int    // the next queue file number
	n     int    // the articles so far
}

// newRtQueue makes the empty active queue file dqueue/rt (or that of label), and the spool file D.00000001/B.0001.
func newRtQueue(t *testing.T, s *Site, label ...string) *rtQueue {
	t.Helper()
	dnlSpool(t, s)
	q := &rtQueue{t: t, dir: filepath.Join(s.Dir, "dqueue"), label: append(label, "rt")[0]}
	q.create()
	return q
}

func (q *rtQueue) create() {
	q.t.Helper()
	if err := os.WriteFile(filepath.Join(q.dir, q.label), nil, 0o644); err != nil {
		q.t.Fatal(err)
	}
}

// add appends a line for a new article in the spool file file (in D.00000001) and returns
// its message-id. Like diablo it makes the active queue file when there is none.
func (q *rtQueue) add(file string) string {
	q.t.Helper()
	q.n++
	id := fmt.Sprintf("<rt%d@e2e.test>", q.n)
	f, err := os.OpenFile(filepath.Join(q.dir, q.label), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		q.t.Fatal(err)
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "D.00000001/%s %s %d,100\n", file, id, q.n*100); err != nil {
		q.t.Fatal(err)
	}
	return id
}

// rotate renames the active queue file to the next number, writes the sequence file and makes
// a new empty one.
func (q *rtQueue) rotate() {
	q.t.Helper()
	if err := os.Rename(filepath.Join(q.dir, q.label), filepath.Join(q.dir, fmt.Sprintf("%s.S%05d", q.label, q.seq))); err != nil {
		q.t.Fatal(err)
	}
	q.seq++
	line := fmt.Sprintf("%5d %5d %08x\n", 0, q.seq, time.Now().Unix())
	if err := os.WriteFile(filepath.Join(q.dir, "."+q.label+".seq"), []byte(line), 0o644); err != nil {
		q.t.Fatal(err)
	}
	q.create()
}
