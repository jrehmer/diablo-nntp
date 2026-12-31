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

// TestDexpireoverDryRunKeepsList (D-720): "dexpireover -o -n" renamed the dexpover list to .bak, and
// the next run renamed the newer list over it. The articles of the first one stayed in the overview,
// as dexpire names them once. The list has the articles 1 and 2, the .bak of the run before has 3. The
// dry run counts what the real run expires, 1 and 2, and leaves both files; with the .bak alone it
// counts 3.
func TestDexpireoverDryRunKeepsList(t *testing.T) {
	s, home := overSite(t, map[string]string{"readergrouphash": "hierarchy"})
	s.WriteFile(t, "dexpire.ctl", "e2e.*:x30\n")
	over := filepath.Join(home, "e2e", "o.0.e2e.test")
	o, head := binary.NativeEndian, overHead("e2e.test")
	index := append(head, make([]byte, 1000*32)...)
	hash := func(n uint32) []byte { return o.AppendUint32(o.AppendUint32(nil, 0x1000+n), 0x2000+n) }
	for n := uint32(1); n <= 3; n++ {
		slot := index[len(head)+int(n)*32:]
		o.PutUint32(slot, n)
		copy(slot[12:], hash(n))
		o.PutUint32(slot[24:], uint32(time.Now().Unix()))
	}
	writeOver(t, over, index)
	list := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "db")), "dexpover.dat")
	both := string(hash(1)) + string(hash(2))
	writeOver(t, list+".bak", hash(3))
	dry := func(want string) {
		t.Helper()
		out := s.Run(t, "dexpireover", "-n", "-o", "-v")
		b, err := os.ReadFile(over)
		if !strings.Contains(out, want) || err != nil || string(b) != string(index) {
			t.Errorf("dexpireover -n -o: want %q and the overview as it was (%v)\n%s", want, err, out)
		}
	}
	dry("expired 1 ")
	writeOver(t, list, []byte(both))
	dry("expired 2 ")
	for p, want := range map[string]string{list: both, list + ".bak": string(hash(3))} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Errorf("dexpireover -n -o changed %s: %q %v", p, b, err)
		}
	}
	out := s.Run(t, "dexpireover", "-o", "-v")
	b, err := os.ReadFile(over)
	if err != nil {
		t.Fatal(err)
	}
	for n := uint32(1); n <= 3; n++ {
		if there := o.Uint32(b[len(head)+int(n)*32:]) == n; there != (n == 3) {
			t.Errorf("after dexpireover -o article %d is there: %v\n%s", n, there, out)
		}
	}
}
