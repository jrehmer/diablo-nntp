package e2e

// dreaderd/group.c OpenOverInfo(): two groups whose overview files have the same name (D-613).

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// sameNameCases are pairs of groups with the same over file name at iteration 0
// (doverctl_crc_iter_test.go, dexpireover_crc_iter_test.go), and as a control two groups with
// different names. With statFails dreaderd cannot look once whose index the file is, when it is
// about to open the one of b: stat() gives EIO.
type sameNameCase struct {
	name, hash, a, b string
	statFails        bool
}

var sameNameCases = []sameNameCase{
	{"crc", "crc", crcCollideA, crcCollideB, false},
	{"md5_short", "md5-32:2/256", md5CollidePopulated, md5CollideEmpty1, false},
	{"control_other_name", "crc", "e2e.test", "e2e.other", false},
	{"crc_stat_fails", "crc", crcCollideA, crcCollideB, true},
}

// sameNameSite starts the site of a case. openB runs f, in which dreaderd opens the index of b
// for the first time, with the fault of the case.
func sameNameSite(t *testing.T, c sameNameCase) (s *Site, openB func(f func())) {
	t.Helper()
	_, spool := spoolStore(t)
	o := ReaderOptions{Spool: spool, Groups: []string{c.a, c.b},
		Config: map[string]string{"readergrouphash": c.hash}}
	if !c.statFails {
		return NewReaderSite(t, o), func(f func()) { f() }
	}
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	flag := filepath.Join(t.TempDir(), "fail")
	o.Env = []string{lockFaultEnv(preloadShim(t, "statfail", statFailSource)),
		"STATFAIL_PATH=/over.", "STATFAIL_FLAG=" + flag}
	return NewReaderSite(t, o), func(f func()) {
		t.Helper()
		if err := os.WriteFile(flag, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		f()
		if _, err := os.Stat(flag); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("no stat() of an overview index has failed (%v)", err)
		}
	}
}

// sameNameRewrite runs dexpireover -a -R while dreaderd has the index of a group open. dreaderd
// closes the group for it (D-762) and the group is rewritten, or dexpireover gives up after a
// second ("file in use", exit status 1). Both are right.
func sameNameRewrite(t *testing.T, s *Site) {
	t.Helper()
	out, err := s.TryRun("dexpireover", "-a", "-R", "-l1", "-v")
	if err != nil && !strings.Contains(out, "left out, index in use") {
		t.Fatalf("dexpireover -a -R -l1 -v: %v\n%s", err, out)
	}
	t.Logf("dexpireover -a -R -l1 -v:\n%s", out)
}

// TestOverviewSameNameFeed (D-613): the feed process has the overview index of group A open and
// holds a shared lock on it. The first article of group B, whose index has the same file name,
// must not cost it that lock.
//
// Input: on one feed connection an article for A and the first one for B; then dexpireover -a -R;
// then a second article for A on the same connection. No reader is connected before, as its
// process would lock the index of A too. Expected: OVER lists both articles of A and the one of
// B. Without the lock dexpireover puts a new index in place, and the second article of A goes
// into the old one, which has no name any more.
//
// When the stat() fails, dreaderd may answer the article for B with 400 and close, as when it
// cannot open an index. It is then offered again on a new connection, as a feeder does, and gets
// the number 1, which the first offer has given back (D-671).
func TestOverviewSameNameFeed(t *testing.T) {
	for _, c := range sameNameCases {
		t.Run(c.name, func(t *testing.T) {
			s, openB := sameNameSite(t, c)
			p := s.dialFrom(t, PeerIP)
			feed := func(group string) string {
				id := msgID(t)
				expiryIhave(t, p, id, newArticle(id, group, "same name", "body"))
				return id
			}
			ids := []string{feed(c.a)}
			b := msgID(t)
			openB(func() {
				art := newArticle(b, c.b, "same name", "body")
				p.ExpectCmd(335, "IHAVE %s", b)
				p.MustSend(client.Stuff(art))
				code, line, err := p.ReadStatus()
				if c.statFails && code == 400 {
					p = s.dialFrom(t, PeerIP)
					expiryIhave(t, p, b, art)
				} else if code != 235 {
					t.Fatalf("IHAVE for %s: %q (%v), want 235", c.b, line, err)
				}
			})
			sameNameRewrite(t, s)
			ids = append(ids, feed(c.a))

			line, over := expiryOver(t, s, c.a, 1, 2)
			if miss, n := expiryMissing(over, 1, ids); n != 0 {
				t.Errorf("%s: %q, not in OVER: %s", c.a, line, miss)
			}
			line, over = expiryOver(t, s, c.b, 1, 1)
			if miss, n := expiryMissing(over, 1, []string{b}); n != 0 {
				t.Errorf("%s: %q, not in OVER: %s", c.b, line, miss)
			}
		})
	}
}

// TestOverviewSameNameReader (D-613): the same for a reader process, with a GROUP command for a
// group without articles.
//
// Input: three articles in A, the first one cancelled, so that a rewrite moves the other two in
// the data file; B has none. dreaderd is started again, so that no feed process has A open. A
// client selects A and reads its overview, selects B, and after dexpireover -a -R reads the
// overview of A again on the same connection. Expected: articles 2 and 3 both times. Without
// the lock the reader process looks into the new data file with the offsets of the old index.
func TestOverviewSameNameReader(t *testing.T) {
	for _, c := range sameNameCases {
		t.Run(c.name, func(t *testing.T) {
			s, openB := sameNameSite(t, c)
			ids := expiryFeed(t, s, c.a, 3)
			s.Proc.Stop()
			if out, err := runWith(t, s, c.a+":1\n", nil, "dcancel", "-r"); err != nil {
				t.Fatalf("dcancel -r: %v\n%s", err, out)
			}
			restartReader(t, s)

			r := s.Reader(t)
			over := func(when string) {
				t.Helper()
				r.ExpectCmd(211, "GROUP %s", c.a)
				r.ExpectCmd(224, "OVER 1-3")
				var got []string
				for _, l := range r.ReadDotLines() {
					if f := strings.Split(l, "\t"); len(f) > 4 {
						got = append(got, f[4])
					}
				}
				if len(got) != 2 || got[0] != ids[1] || got[1] != ids[2] {
					t.Errorf("%s: OVER 1-3 of %s lists %q, want %q", when, c.a, got, ids[1:])
				}
			}
			over("before dexpireover")
			openB(func() { r.ExpectCmd(211, "GROUP %s", c.b) })
			sameNameRewrite(t, s)
			over("after dexpireover")
		})
	}
}
