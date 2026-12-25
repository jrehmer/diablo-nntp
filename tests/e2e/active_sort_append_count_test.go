package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// kpPatch writes v at offset off of the KP file db, in place.
func kpPatch(t *testing.T, db string, off int64, v string) {
	t.Helper()
	f, err := os.OpenFile(db, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(v), off); err != nil {
		t.Fatal(err)
	}
}

// kpCounters returns the counters of the control line of the KP file db: aaaaaaaa, the append
// sequence, and cccccccc, the appends since the last sort.
func kpCounters(t *testing.T, db string) (seq, count int64) {
	t.Helper()
	_, _, header := kpRecords(t, db, "")
	f := strings.Fields(header)
	if len(f) != 4 {
		t.Fatalf("control line %q", header)
	}
	seq, err1 := strconv.ParseInt(f[1], 16, 64)
	count, err2 := strconv.ParseInt(f[3], 16, 64)
	if err1 != nil || err2 != nil {
		t.Fatalf("control line %q", header)
	}
	return seq, count
}

// TestActiveSortAfterKilledWrite (D-585): a program is killed when it has written the record of
// the new group z.last (last number 300) at the end of dactive.kp and has not yet raised the
// append sequence of the control line. The test writes such a record itself. dreaderd has the
// file open and has mapped it before that. Then somebody runs "dkp -s".
//
//   - group: GROUP z.last, on the connection of a reader that had asked for a group that is not
//     there, gives 211;
//   - article: the feed process that had an article for a group that is not there gives the next
//     one, for z.last, the number 301;
//   - wrapped: "dkp -r" has opened the file before the killed write, and has not looked for a
//     group yet. The append sequence is ffffffff, so that it is 0 after the sort. dkp finds
//     z.last;
//   - lookup, append: two killed programs. The new group a.new is the first in the order, and the
//     sort after it is killed too, when it has written the offsets: the marker is set, and the
//     append sequence is the old one. "dkp -r a.new", or a "dkp -w" that makes a record longer, has
//     opened the file before all this and finishes the sort. All groups are found then, once each;
//   - write: no killed program. The sort raises the append sequence, and so does the append of
//     the write that sorts, so it is two more after one "dkp -w" past the limit of 128 appends.
//     A program that maps the file between the two still sees that there is more. The same from
//     7fffffff on, which a program with a long of 32 bits once read as the highest number.
func TestActiveSortAfterKilledWrite(t *testing.T) {
	const group = "z.last" // last in the order: its place is on the line that dreaderd has not mapped
	setup := func(t *testing.T) (*Site, *fakeserver.Store, string) {
		st, spool := spoolStore(t)
		st.AddGroup(group, "")
		s := NewReaderSite(t, ReaderOptions{Spool: spool})
		return s, st, filepath.Join(s.Dir, "dactive.kp")
	}
	killedWriteAndSort := func(t *testing.T, s *Site, db string) {
		t.Helper()
		live, _, _ := kpRecords(t, db, "e2e.test")
		if len(live) != 1 {
			t.Fatalf("setup: records of e2e.test: %q", live)
		}
		_, fields, _ := strings.Cut(live[0], " ")
		rec := "+00000000.0000:" + group + " " + strings.Replace(fields, "NE=0000000000", "NE=0000000300", 1) + "\n"
		if !strings.Contains(rec, "NE=0000000300") {
			t.Fatalf("setup: no NE=0000000000 in %q", live[0])
		}
		kpPatch(t, db, fileSize(t, db), rec)
		s.Run(t, "dkp", "-s", db)
	}

	t.Run("group", func(t *testing.T) {
		s, _, db := setup(t)
		r := s.Reader(t)
		r.ExpectCmd(411, "GROUP no.such.group") // maps the file as it is now
		killedWriteAndSort(t, s, db)
		if code, line := r.Cmd("GROUP %s", group); code != 211 {
			t.Errorf("GROUP %s, which is in dactive.kp: %d %q, want 211", group, code, line)
		}
	})

	t.Run("article", func(t *testing.T) {
		s, st, db := setup(t)
		p := s.dialFrom(t, PeerIP)
		feed := func(g string) {
			t.Helper()
			a := newArticle(msgID(t), g, "killed write", "body")
			head, body := splitArticle(a)
			id := headerValue(head, "Message-ID")
			st.AddArticle(group, fakeserver.Article{MessageID: id, Headers: head, Body: body})
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(a))
			p.ExpectStatus(235, "IHAVE "+id)
		}
		feed("no.such.group")
		killedWriteAndSort(t, s, db)
		feed(group)
		if ne := deepRevNE(t, db, group); ne != "0000000301" {
			t.Errorf("NE=%s of %s after an article, want 0000000301", ne, group)
		}
	})

	t.Run("wrapped", func(t *testing.T) {
		so := preloadShim(t, "trimhold", trimHoldSource)
		s, _, db := setup(t)
		kpPatch(t, db, 8, "ffffffff")
		r := startTrimHold(t, s, so, "opened", "dkp", "-r", db, group)
		if !r.reached() {
			t.Fatalf("setup: dkp -r ended without the lock:\n%s", r.out.String())
		}
		killedWriteAndSort(t, s, db)
		if seq, _ := kpCounters(t, db); seq != 0 {
			t.Fatalf("setup: append sequence %x after the sort, want 0", seq)
		}
		r.finish()
		if !strings.Contains(r.out.String(), "NE=0000000300") {
			t.Errorf("dkp -r %s, which is in the file: %q", group, r.out.String())
		}
	})

	for name, args := range map[string][]string{"lookup": {"-r", "a.new"}, "append": {"-w", "e2e.test", "S=longer"}} {
		t.Run(name, func(t *testing.T) {
			so := preloadShim(t, "trimhold", trimHoldSource)
			s, _, db := setup(t)
			s.Run(t, "dkp", "-w", db, group, "NE=0000000001")
			s.Run(t, "dkp", "-s", db)
			r := startTrimHold(t, s, so, "opened", "dkp", append([]string{args[0], db}, args[1:]...)...)
			if !r.reached() {
				t.Fatalf("setup: dkp ended without the lock:\n%s", r.out.String())
			}
			seq, _ := kpCounters(t, db)
			kpPatch(t, db, fileSize(t, db), "+00000000.0000:a.new NE=0000000300\n")
			s.Run(t, "dkp", "-s", db)
			kpPatch(t, db, 8, fmt.Sprintf("%08x", seq))
			kpPatch(t, db, 26, "0FFFFFFF")
			r.finish()
			if name == "lookup" && !strings.Contains(r.out.String(), "NE=0000000300") {
				t.Errorf("dkp -r a.new, which is in the file: %q", r.out.String())
			}
			for _, g := range []string{"a.new", "e2e.test", group} {
				live, _, _ := kpRecords(t, db, g)
				if out := s.Run(t, "dkp", "-r", db, g); len(live) != 1 || !strings.Contains(out, "NE=") {
					t.Errorf("%s after %v: records %q, dkp -r: %q", g, args, live, out)
				}
			}
		})
	}

	t.Run("write", func(t *testing.T) {
		s, _, db := setup(t)
		for _, high := range []bool{false, true} {
			if high {
				kpPatch(t, db, 8, "7fffffff")
			}
			kpPatch(t, db, 26, "00000081") // 129 appends since the last sort
			seq, _ := kpCounters(t, db)
			s.Run(t, "dkp", "-w", db, fmt.Sprintf("a.new%v", high), "NB=0000000001")
			after, count := kpCounters(t, db)
			if count != 1 {
				t.Fatalf("setup: the write did not sort: %d appends since the last sort", count)
			}
			if after != seq+2 {
				t.Errorf("append sequence %x after a write that sorts, %x before, want 2 more", after, seq)
			}
		}
	})
}
