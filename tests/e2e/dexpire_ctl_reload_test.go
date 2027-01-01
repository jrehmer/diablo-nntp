package e2e

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReaderDexpireCtlMissingAtReload (D-270): a reader process re-reads dexpire.ctl when its
// minute changes. A file that cannot be opened at that moment (briefly missing while an admin
// replaces it) stopped the reader process, and with it every client connection it held. The
// process must keep running with the list it loaded and read the file again at a later check.
// The reader checks about every 30 to 50 seconds (the first check later), and only a new
// minute opens the file, so the test waits 110 seconds for one such check; on main the
// connection is closed within that time. The log line of the failed open must name
// dexpire.ctl (it once named the log file: the path buffer was reused by the log call).
func TestReaderDexpireCtlMissingAtReload(t *testing.T) {
	t.Fatal("planted failure, goes with the next push")
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	c := s.Reader(t)
	c.ExpectCmd(111, "DATE")

	if err := os.Remove(filepath.Join(s.Dir, "dexpire.ctl")); err != nil {
		t.Fatal(err)
	}
	if lines, err := c.ExpectClosed(110 * time.Second); err == nil {
		t.Fatalf("the reader closed its client connection (lines %q) after dexpire.ctl was missing at a reload: the reader process stopped", lines)
	}
	c.ExpectCmd(111, "DATE")
	c.ExpectCmd(205, "QUIT")
	if g := generalLog(s); !strings.Contains(g, "dexpire.ctl cannot be opened at reload") {
		t.Errorf("the general log has no line naming dexpire.ctl as not openable at the reload:\n%s", g)
	}
}

// TestReaderDexpireCtlFeedOnlyReload (D-716): a feed-only process (readerfeedforks) never read
// dexpire.ctl again, so the index of a new group, which the feed creates, got the values of the
// start. The test adds a2000 to the file, puts the clock of dreaderd two minutes ahead (the file
// is looked at once a minute), sends commands on the feed connection until the process has had
// its look, and feeds the first article of a new group: its index must have 2000 slots, not the
// default 512.
func TestReaderDexpireCtlFeedOnlyReload(t *testing.T) {
	env, set := filterShim(t)
	st, spool := spoolStore(t)
	st.AddGroup("e2e.new", "new group")
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.new"}, Env: env})
	p := s.dialFrom(t, PeerIP) // feed only: served by the feed-only process

	s.WriteFile(t, "dexpire.ctl", "*:x30:a2000\n")
	// another time than that of the file as loaded, also within the same second
	mtime := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(filepath.Join(s.Dir, "dexpire.ctl"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	set("wall", 120)
	// the process looks at the clock every 10 passes of its loop, and a command makes one
	for range 40 {
		p.ExpectCmd(238, "CHECK %s", msgID(t))
		time.Sleep(20 * time.Millisecond)
	}
	p.ExpectCmd(205, "QUIT")

	feedReader(t, s, st, "e2e.new", newArticle(msgID(t), "e2e.new", "first article", "body"))
	c := s.Reader(t)
	waitCount(t, c, "e2e.new", 1)
	head, err := os.ReadFile(overIndexPath(t, s, "e2e.new"))
	if err != nil {
		t.Fatal(err)
	}
	// oh_MaxArts, behind oh_Version, oh_ByteOrder and oh_HeadSize
	if n := binary.NativeEndian.Uint32(head[12:]); n != 2000 {
		t.Errorf("the index of e2e.new has %d article slots, want the 2000 of the changed dexpire.ctl", n)
	}
	c.ExpectCmd(205, "QUIT")
}
