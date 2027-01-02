package e2e

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dryGroup is a group of TestDexpireoverDryRunCount: its line in dexpire.ctl, the number of its
// articles, and the state of each slot of its index.
type dryGroup struct {
	name, ctl string
	arts      int
	nb        int                // NB set by hand, 0: as dreaderd left it
	slot      func(art int) byte // see drySlots
}

// drySlots changes the overview index at path: for the article in each slot, state gives 'o' for
// one received three days ago, 'y' for two hours ago, 'c' for a cancelled one, 'e' for one that
// has expired before, and '0' for a slot that was never written. The rows are OverArt
// (dreaderd/defs.h), 32 bytes, all articles of the test have numbers below 2^31. It returns the
// Message-ID hashes of the rows.
func drySlots(t *testing.T, path string, state func(art int) byte) [][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 16 {
		t.Fatalf("overview index: %d bytes, %v", len(b), err)
	}
	o := binary.NativeEndian
	now := time.Now()
	var hashes [][]byte
	for p := int(o.Uint32(b[8:])); p+32 <= len(b); p += 32 {
		art := int(int32(o.Uint32(b[p:])))
		if art <= 0 || o.Uint32(b[p+24:]) == 0 {
			continue
		}
		hashes = append(hashes, append([]byte(nil), b[p+12:p+20]...))
		age := 72 * time.Hour
		switch state(art) {
		case 'y':
			age = 2 * time.Hour
		case 'c':
			o.PutUint32(b[p:], 0xffffffff)
		case 'e':
			o.PutUint32(b[p:], 0xfffffffe)
		case '0':
			clear(b[p : p+32])
			continue
		}
		o.PutUint32(b[p+24:], uint32(now.Add(-age).Unix()))
	}
	writeOver(t, path, b)
	return hashes
}

// dryFiles reads the files below the directories and files given, by path.
func dryFiles(t *testing.T, paths ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, top := range paths {
		err := filepath.Walk(top, func(p string, i os.FileInfo, err error) error {
			if err != nil || !i.Mode().IsRegular() {
				return err
			}
			b, err := os.ReadFile(p)
			m[p] = string(b)
			return err
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return m
}

// dryLines are the lines of a run that tell of the expiry and the resize of a group, by group.
func dryLines(out string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		switch f[0] {
		case "expired", "resized":
			g := strings.TrimPrefix(f[len(f)-1], "grp=")
			m[g] += l + "\n"
		case "adjust":
			m[f[1]] += l + "\n"
		}
	}
	return m
}

// TestDexpireoverDryRunCount (D-759): `dexpireover -n` prints the same lines "expired", "resized"
// and "adjust" for each group as the run without -n from the same files, when the run also changes
// the size of the index: one that shrinks, one that grows and one that stays, with each way to
// expire (-y, -e, -o) and with -s, -a and -R, and with -s and -R alone, which expire nothing. Some
// groups are made by hand, the others by chance from a fixed seed. Before, the dry run also counted
// articles of the old index that the resize leaves out. It changes no file. Not with -x: the new
// size then depends on the age of an article in seconds, and the two runs are not in the same second.
func TestDexpireoverDryRunCount(t *testing.T) {
	oldTo := func(n int) func(int) byte {
		return func(art int) byte {
			if art <= n {
				return 'o'
			}
			return 'y'
		}
	}
	groups := []dryGroup{
		// 100 of 300 articles stay: 101 to 200 are old, but the resize leaves them out
		{"e2e.cut", "x1:e32:a512:j100", 300, 0, oldTo(200)},
		// the first articles that stay are old too
		{"e2e.cutold", "x1:e32:a512:j100", 300, 0, oldTo(250)},
		{"e2e.shrink", "x1:e32:a1024:i32", 60, 0, oldTo(30)},
		{"e2e.grow", "x1:e32:a64:i32", 60, 0, oldTo(30)},
		// old articles below NB are not copied
		{"e2e.grownb", "x1:e32:a64:i32", 60, 21, oldTo(30)},
		{"e2e.shrinknb", "x1:e32:a1024:i32", 60, 21, oldTo(30)},
		{"e2e.stay", "x1:e32:a96:i96:j96", 60, 21, oldTo(30)},
		// the index has wrapped
		{"e2e.wrap", "x1:e8:a32:i32", 50, 0, oldTo(30)},
		{"e2e.young", "x1:e32:a1024:i32", 60, 0, oldTo(0)},
		{"e2e.none", "x1:e32:a1024:i32", 0, 0, oldTo(0)},
	}
	r := rand.New(rand.NewSource(759))
	for i := range 30 {
		size := []int{8, 16, 32, 64, 128}[r.Intn(5)]
		min := []int{4, 8, 32, 512}[r.Intn(4)]
		max := []int{0, 8, 16, 24, 64}[r.Intn(5)]
		g := dryGroup{name: fmt.Sprintf("e2e.r%d", i), arts: []int{3, 10, 25, 45, 70}[r.Intn(5)],
			ctl: fmt.Sprintf("x%d:e%d:a%d:i%d:j%d:F%d", []int{1, 1, 30}[r.Intn(3)],
				[]int{2, 4, 8}[r.Intn(3)], size, min, max, r.Intn(3))}
		if r.Intn(4) == 0 {
			g.nb = 1 + r.Intn(g.arts)
		}
		cut, mixed := r.Intn(g.arts+1), r.Intn(2) == 0
		states := make([]byte, g.arts+1)
		for a := range states {
			switch x := r.Intn(20); {
			case x < 2:
				states[a] = 'c'
			case x == 2:
				states[a] = 'e'
			case x == 3:
				states[a] = '0'
			case mixed && r.Intn(2) == 0, !mixed && a <= cut:
				states[a] = 'o'
			default:
				states[a] = 'y'
			}
		}
		g.slot = func(art int) byte { return states[art] }
		groups = append(groups, g)
	}

	st, spool := spoolStore(t)
	var names []string
	var ctl strings.Builder
	for _, g := range groups {
		st.AddGroup(g.name, g.name)
		names = append(names, g.name)
		ctl.WriteString(g.name + ":" + g.ctl + "\n")
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: names,
		Config: map[string]string{"readergrouphash": "hierarchy", "hsize": "256k"},
		Files:  map[string]string{"dexpire.ctl": ctl.String()}})
	for _, g := range groups {
		if g.arts > 0 {
			expiryFeed(t, s, g.name, g.arts)
		}
	}
	s.Proc.Stop()

	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	var list, history strings.Builder // -o: the expired articles, -e: those that are still there
	for _, g := range groups {
		if g.arts == 0 {
			continue
		}
		o := binary.NativeEndian
		for _, h := range drySlots(t, filepath.Join(home, "e2e", "o.0."+g.name), g.slot) {
			if r.Intn(2) == 0 {
				list.Write(h)
			} else {
				fmt.Fprintf(&history, "DUMP %x.%x.64 gm=%d ex=0 boff=0 bsize=100\n",
					o.Uint32(h), o.Uint32(h[4:]), time.Now().Unix()/60)
			}
		}
		if g.nb > 0 {
			s.Run(t, "dgrpctl", "adjust", g.name, "NB", fmt.Sprintf("=%d", g.nb))
		}
	}
	hist := strings.TrimSpace(s.Run(t, "dpath", "dhistory"))
	os.Remove(hist)
	if _, e, err := runWithStdin(s, history.String()+".\n", "diload", "-f", hist); err != nil {
		t.Fatalf("diload: %v\n%s", err, e)
	}
	db := strings.TrimSpace(s.Run(t, "dpath", "db"))
	overList, active := filepath.Join(db, "dexpover.dat"), filepath.Join(db, "dactive.kp")
	if err := os.WriteFile(overList, []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	before := dryFiles(t, home, active, overList)
	activeInfo, err := os.Stat(active)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"-y", "-a", "-y -s", "-y -R", "-a -R", "-o", "-o -s", "-o -R",
		"-e", "-e -s", "-e -R", "-s", "-R"} {
		t.Run(strings.ReplaceAll(mode, " ", ""), func(t *testing.T) {
			args := append(strings.Fields(mode), "-v")
			dry := dryLines(s.Run(t, "dexpireover", append(args, "-n")...))
			after := dryFiles(t, home, active, overList)
			for p := range after {
				if after[p] != before[p] {
					t.Errorf("dexpireover %s -n changed %s", mode, p)
				}
			}
			if len(after) != len(before) {
				t.Errorf("dexpireover %s -n: %d files, before %d", mode, len(after), len(before))
			}
			real := dryLines(s.Run(t, "dexpireover", args...))
			if len(real) == 0 {
				t.Errorf("dexpireover %s: no line of a group", mode)
			}
			for _, g := range groups {
				if dry[g.name] != real[g.name] {
					t.Errorf("dexpireover %s, %s (%s, %d articles, NB %d)\nwith -n:\n%swithout:\n%s",
						mode, g.name, g.ctl, g.arts, g.nb, dry[g.name], real[g.name])
				}
			}
			// back to the files before the run
			for p := range dryFiles(t, home, overList+".bak") {
				if _, ok := before[p]; !ok {
					os.Remove(p)
				}
			}
			for p, b := range before {
				if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// with a new time the next open would sort dactive.kp again
			if err := os.Chtimes(active, activeInfo.ModTime(), activeInfo.ModTime()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
