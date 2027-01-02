package e2e

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// failedWriteSite has the articles 1 to 10 in e2e.test, whose overview index has eight slots, so 3
// to 10 are left. Each article has a data file of its own (e1 in dexpire.ctl).
func failedWriteSite(t *testing.T, conf map[string]string) (*Site, []string) {
	t.Helper()
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Config: conf,
		Files:  map[string]string{"dexpire.ctl": "*:x30:a8:i8:j8:e1\n"},
	})
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	var ids []string
	for n := 1; n <= 10; n++ {
		id := msgID(t)
		ids = append(ids, id)
		expiryIhave(t, p, id, expiryXref(id, "e2e.test", n))
	}
	p.ExpectCmd(205, "QUIT")
	return s, ids
}

// overDataPath is the overview data file of article n of group, there or not.
func overDataPath(t *testing.T, s *Site, group string, n int) string {
	t.Helper()
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", group))
	if len(f) != 2 || !strings.HasPrefix(filepath.Base(f[0]), "over.0.") {
		t.Fatalf("dgrpctl listgrouphashfile %s: %q", group, f)
	}
	dir, base := filepath.Split(filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), f[0]))
	return filepath.Join(dir, fmt.Sprintf("data.%d.%s", n, strings.TrimPrefix(base, "over.0.")))
}

// blockData puts directories where the data files of the articles first to last of group would be,
// so that dreaderd cannot open them. The function it returns takes them away again.
func blockData(t *testing.T, s *Site, group string, first, last int) (unblock func()) {
	t.Helper()
	for n := first; n <= last; n++ {
		if err := os.MkdirAll(overDataPath(t, s, group, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for n := first; n <= last; n++ {
			if err := os.Remove(overDataPath(t, s, group, n)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// offerFails offers art on a new connection with cmd. The write fails: 400, and dreaderd closes
// the connection.
func offerFails(t *testing.T, s *Site, cmd, id string, art []string) {
	t.Helper()
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	if cmd == "IHAVE" {
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
	} else {
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
	}
	if code, line, err := p.ReadStatus(); err != nil || line != "400 Error writing data" {
		t.Errorf("%s, no write possible: %d %q %v, want 400 Error writing data", cmd, code, line, err)
	}
	wantClosed(t, p, cmd)
}

// wantClosed: dreaderd has closed the connection; no reply for a while is not enough.
func wantClosed(t *testing.T, p *client.Conn, what string) {
	t.Helper()
	if code, line, err := p.ReadStatus(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("%s: %d %q %v after the 400, want the connection closed", what, code, line, err)
	}
}

// wantNE waits a moment for it: dreaderd sends the 400 before it gives the number back.
func wantNE(t *testing.T, s *Site, group string, want int) {
	t.Helper()
	got := ""
	for range 20 {
		if got = kpFields(t, s, group)["NE"]; got == fmt.Sprintf("%010d", want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("NE of %s in the active file: %q, want %010d", group, got, want)
}

// wantArticles: GROUP has the marks low and high, STAT and OVER find ids[n-1] as article n for each
// n of have and nothing for the other numbers up to high+1.
func wantArticles(t *testing.T, s *Site, low, high int, ids []string, have ...int) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	want := fmt.Sprintf("211 %d %d %d e2e.test", high-low+1, low, high)
	if _, line := c.Cmd("GROUP e2e.test"); line != want {
		t.Errorf("GROUP: %q, want %q", line, want)
	}
	for n := 1; n <= high+1; n++ {
		code, line := c.Cmd("STAT %d", n)
		if !slices.Contains(have, n) {
			if code != 423 {
				t.Errorf("STAT %d: %q, want 423", n, line)
			}
			continue
		}
		if f := strings.Fields(line); code != 223 || f[1] != strconv.Itoa(n) || f[2] != ids[n-1] {
			t.Errorf("STAT %d: %q, want 223 %d %s", n, line, n, ids[n-1])
		}
		if code, over := overviewList(t, c, fmt.Sprintf("OVER %d", n)); code != 224 || !slices.Equal(over, []string{fmt.Sprintf("%d %s", n, ids[n-1])}) {
			t.Errorf("OVER %d: %d %q, want %s", n, code, over, ids[n-1])
		}
	}
	c.ExpectCmd(205, "QUIT")
}

// TestFailedWriteKeepsNumber (D-671): dreaderd cannot write the overview of an article and answers
// 400. The article number it had given is free again.
//
// Setup: failedWriteSite; the data files of the next articles cannot be opened (blockData). Input:
// the same article, offered nine times, each time on a new connection. Expected: 400 each time, NE
// stays 10, and the articles 3 to 10 are there, also after dexpireover -a. When the data file can
// be written, the article is taken as number 11.
//
// **Fails** without the fix: each offer uses a number. NE is 19, GROUP answers `211 8 12 19`, and
// after dexpireover -a no article is left.
func TestFailedWriteKeepsNumber(t *testing.T) {
	old := []int{3, 4, 5, 6, 7, 8, 9, 10}
	for _, tc := range []struct{ name, cmd string }{{"IHAVE", "IHAVE"}, {"TAKETHIS", "TAKETHIS"}} {
		t.Run(tc.name, func(t *testing.T) {
			s, ids := failedWriteSite(t, nil)
			unblock := blockData(t, s, "e2e.test", 11, 19)
			id := msgID(t)
			art := newArticle(id, "e2e.test", "offered again", "body")
			for range 9 {
				offerFails(t, s, tc.cmd, id, art)
			}
			wantNE(t, s, "e2e.test", 10)
			wantArticles(t, s, 3, 10, ids, old...)
			s.Proc.Stop()
			expireOver(t, s, "-a", "-v")
			restartReader(t, s)
			wantNE(t, s, "e2e.test", 10)
			wantArticles(t, s, 3, 10, ids, old...)

			unblock()
			p := s.dialFrom(t, PeerIP)
			expiryIhave(t, p, id, art)
			p.ExpectCmd(205, "QUIT")
			wantNE(t, s, "e2e.test", 11)
			wantArticles(t, s, 4, 11, append(ids, id), 4, 5, 6, 7, 8, 9, 10, 11)
		})
	}

	// No header is stored, but dreaderd opens the data file.
	t.Run("trackonly", func(t *testing.T) {
		s, _ := failedWriteSite(t, trackonlyConfig(t))
		blockData(t, s, "e2e.test", 11, 12)
		id := msgID(t)
		for range 2 {
			offerFails(t, s, "IHAVE", id, newArticle(id, "e2e.test", "x", "body"))
		}
		wantNE(t, s, "e2e.test", 10)
	})

	// No group has the article, and all numbers are free again (D-783): what was written before the
	// group that fails is taken back, and a group after it is not written.
	for _, groups := range []string{"e2e.test,e2e.other", "e2e.other,e2e.test", "e2e.test,e2e.other,e2e.test"} {
		t.Run("crosspost "+strings.ReplaceAll(groups, "e2e.", ""), func(t *testing.T) {
			s, ids := failedWriteSite(t, nil)
			blockData(t, s, "e2e.test", 11, 12)
			id := msgID(t)
			offerFails(t, s, "IHAVE", id, newArticle(id, groups, "x", "body"))
			wantNE(t, s, "e2e.test", 10)
			wantArticles(t, s, 3, 10, ids, old...)
			wantNE(t, s, "e2e.other", 0)
			if _, records := expiryOver(t, s, "e2e.other", 1, 2); len(records) != 0 {
				t.Errorf("e2e.other: OVER %v, want no article", records)
			}
		})
	}

	t.Run("first article of a group", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Files: map[string]string{"dexpire.ctl": "*:x30:a8:i8:j8:e1\n"}})
		unblock := blockData(t, s, "e2e.test", 1, 2)
		id := msgID(t)
		art := newArticle(id, "e2e.test", "x", "body")
		for range 2 {
			offerFails(t, s, "IHAVE", id, art)
		}
		wantNE(t, s, "e2e.test", 0)
		if nb := kpFields(t, s, "e2e.test")["NB"]; nb != "0000000001" {
			t.Errorf("NB: %q, want 0000000001", nb)
		}
		unblock()
		p := s.dialFrom(t, PeerIP)
		expiryIhave(t, p, id, art)
		p.ExpectCmd(205, "QUIT")
		wantArticles(t, s, 1, 1, []string{id}, 1)
	})

	// The number is the master's, and the article gets it at the next offer.
	t.Run("xref slave", func(t *testing.T) {
		s, ids := failedWriteSite(t, map[string]string{"readerxrefslavehost": PathHost})
		unblock := blockData(t, s, "e2e.test", 11, 11)
		id := msgID(t)
		for range 2 {
			offerFails(t, s, "IHAVE", id, expiryXref(id, "e2e.test", 11))
		}
		wantNE(t, s, "e2e.test", 11)
		unblock()
		p := s.dialFrom(t, PeerIP)
		expiryIhave(t, p, id, expiryXref(id, "e2e.test", 11))
		p.ExpectCmd(205, "QUIT")
		wantArticles(t, s, 4, 11, append(ids, id), 4, 5, 6, 7, 8, 9, 10, 11)
	})
}

// offerWaits offers the article id to groups (e2e.other and e2e.test) on a new connection and returns when it
// has the number n in e2e.test. dreaderd first gives the numbers and then writes to the groups in
// their order. The test holds the lock of the data file in e2e.other, so nothing is written to
// the group after it, and none of its files is opened, until unlock is called.
func offerWaits(t *testing.T, s *Site, n int, id, groups string) (p *client.Conn, unlock func()) {
	t.Helper()
	data := overDataPath(t, s, "e2e.other", 1)
	if err := os.MkdirAll(filepath.Dir(data), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(data), 0o777); err != nil { // dreaderd can run as another user
		t.Fatal(err)
	}
	f, err := os.OpenFile(data, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := os.Chmod(data, 0o666); err != nil {
		t.Fatal(err)
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Len: 4}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	p = s.dialFrom(t, PeerIP)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, groups, "first", "body")))
	testkit.WaitFor(t, testkit.Deadline(), fmt.Sprintf("the number %d for %s", n, id), func() bool {
		return kpFields(t, s, "e2e.test")["NE"] == fmt.Sprintf("%010d", n)
	})
	return p, func() {
		t.Helper()
		if err := f.Close(); err != nil { // lets go of the lock
			t.Fatal(err)
		}
	}
}

// TestFailedWriteKeepsHigherNumber (D-671): a write fails after another feed process has given the
// next number. That number is not taken back.
//
// Setup: failedWriteSite with two feed processes; a directory stands where the data file of article
// 11 would be. Input: the first connection offers an article, which gets the number 11 and is held
// (offerWaits); the second one offers another article, which is stored as 12. Then the first one
// goes on and cannot write: 400. Expected: NE is 12, article 12 is there, and the first article is
// taken as 13 when it is offered again.
func TestFailedWriteKeepsHigherNumber(t *testing.T) {
	s, ids := failedWriteSite(t, map[string]string{"readerfeedforks": "2"})
	blockData(t, s, "e2e.test", 11, 11)
	first, second := msgID(t), msgID(t)
	slow, unlock := offerWaits(t, s, 11, first, "e2e.other,e2e.test")
	defer slow.Close()
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	expiryIhave(t, p, second, newArticle(second, "e2e.test", "second", "body"))
	wantNE(t, s, "e2e.test", 12)

	unlock()
	if code, line, err := slow.ReadStatus(); err != nil || line != "400 Error writing data" {
		t.Fatalf("the first article: %d %q %v, want 400 Error writing data", code, line, err)
	}
	wantClosed(t, slow, "the first article")
	wantNE(t, s, "e2e.test", 12)
	ids = append(ids, "", second)
	// 3 can still be read: article 11 did not take its slot
	wantArticles(t, s, 5, 12, ids, 3, 5, 6, 7, 8, 9, 10, 12)

	expiryIhave(t, p, first, newArticle(first, "e2e.test", "first", "body"))
	p.ExpectCmd(205, "QUIT")
	wantNE(t, s, "e2e.test", 13)
	wantArticles(t, s, 6, 13, append(ids, first), 3, 6, 7, 8, 9, 10, 12, 13)
}

// TestFailedWriteRecreatedGroup (D-671): a write fails after the group has been removed and made
// again. The new group has given the same number to another article, and keeps it.
//
// Setup: two feed processes. Input: the first connection offers an article, which gets the number 1
// and is held (offerWaits). dgrpctl removes the group and makes it again, and the second connection
// offers another article, which is stored as 1. Then a directory stands in the place of the data
// file while the first article goes on: 400. Expected: NE stays 1, and the next article is 2.
//
// **Fails** when only the name of the group and NE are compared: NE goes back to 0, and the next
// article takes the number 1 and the slot of the one that is there.
func TestFailedWriteRecreatedGroup(t *testing.T) {
	const group = "e2e.test"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerfeedforks": "2"},
		Files: map[string]string{"dexpire.ctl": "*:x30:a8:i8:j8:e1\n"}})
	old, second, third := msgID(t), msgID(t), msgID(t)
	slow, unlock := offerWaits(t, s, 1, old, "e2e.other,e2e.test")
	defer slow.Close()

	s.Run(t, "dgrpctl", "rmgroup", group)
	s.Run(t, "dgrpctl", "newgroup", group, "y")
	wantFresh(t, s, group, "dgrpctl")
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	expiryIhave(t, p, second, newArticle(second, group, "second", "body"))
	wantArticles(t, s, 1, 1, []string{second}, 1)

	data, aside := overDataPath(t, s, group, 1), filepath.Join(s.Dir, "aside")
	if err := os.Rename(data, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock()
	if code, line, err := slow.ReadStatus(); err != nil || line != "400 Error writing data" {
		t.Fatalf("the old article: %d %q %v, want 400 Error writing data", code, line, err)
	}
	wantClosed(t, slow, "the old article")
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, data); err != nil {
		t.Fatal(err)
	}
	expiryIhave(t, p, third, newArticle(third, group, "third", "body"))
	p.ExpectCmd(205, "QUIT")
	wantNE(t, s, group, 2)
	wantArticles(t, s, 1, 2, []string{second, third}, 1, 2)
}

// TestTakenBackRecreatedGroup (D-783): an article is written to e2e.test and waits for e2e.other.
// e2e.test is removed and made again, and another article is stored there with the same number.
// Then the write to e2e.other fails: 400. What was written to e2e.test is taken back only when it
// is still that article: the other one stays.
func TestTakenBackRecreatedGroup(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerfeedforks": "2"},
		Files: map[string]string{"dexpire.ctl": "*:x30:a8:i8:j8:e1\n"}})
	old, second := msgID(t), msgID(t)
	slow, unlock := offerWaits(t, s, 1, old, "e2e.test,e2e.other")
	defer slow.Close()
	testkit.WaitFor(t, testkit.Deadline(), "the first article in e2e.test", func() bool {
		_, records := expiryOver(t, s, "e2e.test", 1, 1)
		return records[1] == old
	})

	s.Run(t, "dgrpctl", "rmgroup", "e2e.test")
	s.Run(t, "dgrpctl", "newgroup", "e2e.test", "y")
	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	expiryIhave(t, p, second, newArticle(second, "e2e.test", "second", "body"))
	wantArticles(t, s, 1, 1, []string{second}, 1)

	data := overDataPath(t, s, "e2e.other", 1)
	if err := os.Rename(data, filepath.Join(s.Dir, "aside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock()
	if code, line, err := slow.ReadStatus(); err != nil || line != "400 Error writing data" {
		t.Fatalf("the old article: %d %q %v, want 400 Error writing data", code, line, err)
	}
	wantClosed(t, slow, "the old article")
	wantNE(t, s, "e2e.other", 0)
	wantArticles(t, s, 1, 1, []string{second}, 1)
}

// TestRefusedRecordKeepsNumber (D-671): dreaderd refuses an article for good after it has given it
// a number. That number is free again too.
//
// Input: (1) three articles for a group whose name is so long that the data files from article 12
// on (e4 in dexpire.ctl) cannot be named; the group was made under another layout and has 11
// articles. (2) the same as crossposts to e2e.test, which are stored there. (3) an article whose
// record is too long only with the Xref line that dreaderd adds, twice. Expected: 437, or 235 for
// the crossposts; NE of the long group stays 11, and NE of e2e.test counts the stored articles.
//
// **Fails** without the fix: each article uses a number, NE of the long group is 17, and NE of
// e2e.test is 2 instead of 0.
func TestRefusedRecordKeepsNumber(t *testing.T) {
	refused := func(t *testing.T, s *Site, id, want string, art []string) {
		t.Helper()
		p := s.dialFrom(t, PeerIP)
		defer p.Close()
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		if code, line, err := p.ReadStatus(); err != nil || !strings.HasPrefix(line, want) {
			t.Errorf("IHAVE: %d %q %v, want %q", code, line, err, want)
		}
	}
	t.Run("data file name", func(t *testing.T) {
		long := longName(251, 'y') // d.12.<name> has 256 characters
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", long}, NoStart: true,
			Files: map[string]string{"dexpire.ctl": "*:x30:a16:i16:j16:e4\n"}})
		s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\thierarchy\n")
		restartReader(t, s)
		expiryFeed(t, s, long, 11)
		for range 3 {
			id := msgID(t)
			refused(t, s, id, "437 Rejected, group name too long for overview", newArticle(id, long, "x", "body"))
		}
		wantNE(t, s, long, 11)
		for range 3 {
			id := msgID(t)
			refused(t, s, id, "235", newArticle(id, "e2e.test,"+long, "x", "body"))
		}
		wantNE(t, s, long, 11)
		wantNE(t, s, "e2e.test", 3)
	})
	t.Run("own Xref line", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool})
		for range 2 {
			id := msgID(t)
			art := newArticle(id, "e2e.test", "x", "body")
			head, _ := splitArticle(art)
			size := len(strings.Join(head, "\r\n")) + len("\r\n")
			art = append([]string{"X-Long: " + numberedLine(512<<10-size-len("X-Long: \r\n"))}, art...)
			refused(t, s, id, "437 Rejected, headers too large for overview", art)
		}
		wantNE(t, s, "e2e.test", 0)
	})
}
