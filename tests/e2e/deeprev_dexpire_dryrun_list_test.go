package e2e

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDeepRevDexpireDryRunList (L7-12): "dexpire -o" appends the hash of every history record
// it expires to the dexpover list, which "dexpireover -o" reads to expire the same articles
// from the overview. With -n (the default without -a) dexpire changes nothing, but it still
// opened the list and wrote the hashes of the records it would have expired, so a dry run
// left a list that the next dexpireover -o acted on.
//
// A spool with keeptime 1 s and one article in a directory that is due: dexpire -n -o must
// not create the list, dexpire -a -o writes one hash (8 bytes) to it.
func TestDeepRevDexpireDryRunList(t *testing.T) {
	s := NewSite(t, SiteOptions{SpoolCtl: "spool 00\n    minfree 1m\n    keeptime 1\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n"})
	s.Inject(t, "e2e.test", 1)
	dir := articleSpoolDir(t, s)
	time.Sleep(2 * time.Second) // past keeptime 1 (seconds)
	newerSpoolDir(t, s)
	list := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "db")), "dexpover.dat")
	if _, err := os.Stat(list); err == nil {
		t.Fatalf("the list %s exists before dexpire ran", list)
	}

	out, err := s.TryRun("dexpire", "-n", "-o", "-v")
	if err != nil {
		t.Fatalf("dexpire -n -o -v: %v\n%s", err, out)
	}
	if st, err := os.Stat(list); err == nil {
		t.Errorf("dexpire -n -o wrote the list %s (%d bytes)\n%s", list, st.Size(), out)
		os.Remove(list)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dexpire -n removed the spool directory: %v\n%s", err, out)
	}

	out, err = s.TryRun("dexpire", "-a", "-o", "-v")
	if err != nil {
		t.Fatalf("dexpire -a -o -v: %v\n%s", err, out)
	}
	if st, err := os.Stat(list); err != nil || st.Size() != 8 {
		t.Errorf("dexpire -a -o: list %s: %v, want one hash of 8 bytes\n%s", list, err, out)
	}
}

// TestDexpireoverListKeptUntilApplied: "dexpireover -o" renamed the dexpover list to .bak before
// it expired anything, also with -n, and the next run renamed the newer list over it. The
// articles of a dry run or of a stopped run stayed in the overview, as dexpire names them once.
//
// Articles 1 to 4 in the overview; article i is in a list as its hash. Article 1 is listed, a
// dry run follows, then article 2 is listed. The .bak of a stopped run lists article 3, and a -w
// run, which covers only some groups, must leave a .bak for the others. The last run (-p2: the
// parent removes the .bak) must expire what is listed and keep article 4; one more leaves no list.
func TestDexpireoverListKeptUntilApplied(t *testing.T) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	s.WriteFile(t, "dexpire.ctl", "e2e.*:x30\n")
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	o := binary.NativeEndian
	head := overHead("e2e.test")
	index := append(head, make([]byte, 1000*32)...)
	hash := func(n int) []byte {
		return o.AppendUint32(o.AppendUint32(nil, 0x1000+uint32(n)), 0x2000+uint32(n))
	}
	for n := 1; n <= 4; n++ {
		slot := index[len(head)+n*32:]
		o.PutUint32(slot[0:], uint32(n))
		copy(slot[12:], hash(n))
		o.PutUint32(slot[24:], uint32(time.Now().Unix()))
	}
	writeOver(t, over, index)
	list := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "db")), "dexpover.dat")
	bak := list + ".bak"
	expired := func(n int) bool {
		b, err := os.ReadFile(over)
		if err != nil || len(b) < len(index) {
			t.Fatalf("over file: %v, %d bytes", err, len(b))
		}
		return int32(o.Uint32(b[len(head)+n*32:])) != int32(n)
	}

	writeOver(t, list, hash(1))
	out := s.Run(t, "dexpireover", "-n", "-o", "-v")
	if _, err := os.Stat(list); err != nil {
		t.Errorf("dexpireover -n -o moved the list away: %v\n%s", err, out)
	}
	if expired(1) {
		t.Fatalf("dexpireover -n -o expired article 1\n%s", out)
	}
	// what dexpire does next: append to the list
	f, err := os.OpenFile(list, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(hash(2)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// what a stopped run leaves, beside the newer list
	writeOver(t, bak, hash(3))

	out = s.Run(t, "dexpireover", "-o", "-v", "-p2")
	for n := 1; n <= 3; n++ {
		if !expired(n) {
			t.Errorf("article %d is listed but still in the overview\n%s", n, out)
		}
	}
	if expired(4) {
		t.Errorf("article 4 is not listed but was expired\n%s", out)
	}
	if _, err := os.Stat(bak); err == nil {
		t.Errorf("%s is still there after a complete run\n%s", bak, out)
	}
	// the list that was read beside the .bak is taken by the next run
	out = s.Run(t, "dexpireover", "-o", "-v")
	for _, p := range []string{list, bak} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s is still there after the next run\n%s", p, out)
		}
	}

	writeOver(t, list, hash(4))
	out = s.Run(t, "dexpireover", "-o", "-v", "-w", "other.*")
	if _, err := os.Stat(bak); err != nil {
		t.Errorf("dexpireover -o -w removed the list: %v\n%s", err, out)
	}
}
