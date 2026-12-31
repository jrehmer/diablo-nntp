package e2e

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

func TestSQLiteLiveOverview(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite and offline converter")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.other", "e2e.wide", "e2e.limit", "e2e.old", "control.cancel"}, Config: map[string]string{"readercanlock": "all", "readerfeedforks": "2", "readergrouphash": "crc", "hash": "crc", "readerautoaddtoactive": "off"}, Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"}})
	writer := filepath.Join(s.Bin, "doverwriter")
	seed, old := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(seed, "e2e.test", "seed", "hello"))
	feedReader(t, s, st, "e2e.old", newArticle(old, "e2e.old", "old", "hello"))
	s.Proc.Stop()
	dir := t.TempDir()
	// Go's per-test subdirectory can inherit group or other permissions.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	snap, db := filepath.Join(dir, "snapshot"), filepath.Join(dir, "live")
	active := filepath.Join(s.Dir, "dactive.kp")
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read(active)
	py := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("python3", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	py(tool, "convert", "--layout", "crc", "--hash", "crc", "--active", active, "--group-root", filepath.Join(s.Dir, "spool", "group"), "--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"), "--exporter", filepath.Join(s.Bin, "doverstore-export"), snap)
	if out, err := exec.Command(writer, "init", snap, db).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	config := string(read(filepath.Join(s.Dir, "diablo.config")))
	snapshotConfig(t, s, db)
	rejectSnapshot(t, s, "readeroverdb")
	live := config + "\nreaderoverstore sqlite-live\nreaderoverdb "
	s.WriteFile(t, "diablo.config", live+snap+"\n")
	rejectSnapshot(t, s, "readeroverdb")
	s.WriteFile(t, "diablo.config", live+db+"\n")
	t.Run("missing-blocks", func(t *testing.T) {
		if err := os.Rename(db+".blocks", db+".blocks.away"); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(db+".blocks.away", db+".blocks")
		rejectSnapshot(t, s, "readeroverdb")
	})
	t.Run("readernocem", func(t *testing.T) {
		s.WriteFile(t, "diablo.config", live+db+"\nreadernocem on\n")
		defer s.WriteFile(t, "diablo.config", live+db+"\n")
		rejectSnapshot(t, s, "sqlite-live does not support readernocem")
	})
	t.Run("dnocem", func(t *testing.T) {
		// No notices, signatures or keys are needed to open an empty queue.
		queue := t.TempDir()
		run := func(opts string) (string, error) {
			return runWith(t, s, "", nil, "dnocem", opts, "-Q", queue,
				"-c", "/dev/null", "-k", "/dev/null", "-G", filepath.Join(s.Bin, "dnocem"))
		}
		if out, err := run("-hr"); err == nil || !strings.Contains(out, "sqlite-live") {
			t.Fatalf("dnocem reader mode: %v %s", err, out)
		}
		if _, err := os.Stat(filepath.Join(queue, ".lock")); !os.IsNotExist(err) {
			t.Fatalf("dnocem reached reader queue: %v", err)
		}
		if out, err := run("-hp"); err != nil {
			t.Fatalf("dnocem feeder mode: %v %s", err, out)
		}
	})
	t.Run("dcancel", func(t *testing.T) {
		// Feeder NoCeM uses dcancel -s with the same live reader settings.
		feed := NewSite(t, SiteOptions{Config: map[string]string{
			"readeroverstore": "sqlite-live", "readeroverdb": db,
		}})
		ids := feed.Inject(t, "e2e.test", 2)
		if out, err := runWith(t, feed, ids[1]+"\n", nil, "dcancel", "-r"); err == nil || !strings.Contains(out, "sqlite-live") {
			t.Fatalf("dcancel -r not guarded: %v %s", err, out)
		}
		dcancelRun(t, feed, ids[1]+"\n", "-s")
		peer := feed.Peer(t)
		peer.ExpectCmd(430, "STAT %s", ids[1])
		peer.ExpectCmd(220, "ARTICLE %s", ids[0])
		if !strings.Contains(strings.Join(peer.ReadDotLines(), "\n"), ids[0]) {
			t.Fatal("wrong surviving spool article")
		}
		peer.ExpectCmd(205, "QUIT")
	})
	for _, name := range []string{"dgrpctl", "dexpireover", "doverctl", "dsyncgroups", "dreadover"} {
		if out, err := runWith(t, s, "", nil, name, "-h"); err == nil || !strings.Contains(out, "sqlite-live") {
			t.Fatalf("%s not guarded: %v %s", name, err, out)
		}
	}
	start := func() func() { return startOverviewWriter(t, writer, db) }
	s.WriteFile(t, "dreader.access", strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1))
	stop := start()
	startReader(t, s, s.Addr)
	c := s.Reader(t)
	c.ExpectCmd(440, "POST")
	over := func(group string, ids ...string) {
		t.Helper()
		c.ExpectCmd(211, "GROUP %s", group)
		c.ExpectCmd(224, "OVER 1-100")
		rows := c.ReadDotLines()
		if len(rows) != len(ids) {
			t.Fatalf("%s OVER %q want %q", group, rows, ids)
		}
		for i, id := range ids {
			if !strings.Contains(rows[i], "\t"+id+"\t") {
				t.Fatalf("row %q missing %s", rows[i], id)
			}
		}
	}
	over("e2e.test", seed)
	// The cancel is filed in its own target group. The next article must
	// work on that same connection, and both must be visible to a reader.
	const ctl = "control.cancel"
	var stored []string
	for _, method := range []string{"TAKETHIS", "IHAVE"} {
		if len(stored) == 2 {
			// Leave this reader's GROUP high mark at 2 as articles 3 and 4 arrive.
			over(ctl, stored...)
		}
		t.Run(method, func(t *testing.T) {
			peer := s.dialFrom(t, PeerIP)
			defer peer.Close()
			send := func(mid string, article []string) {
				t.Helper()
				if method == "IHAVE" {
					peer.ExpectCmd(335, "IHAVE %s", mid)
					peer.MustSend(client.Stuff(article))
					peer.ExpectStatus(235, mid)
				} else {
					peer.MustSend("TAKETHIS " + mid + "\r\n" + client.Stuff(article))
					peer.ExpectStatus(239, mid)
				}
			}
			self, next := msgID(t), msgID(t)
			send(self, withHeaders(newArticle(self, ctl, "self", "body"), "Control: cancel "+self))
			send(next, newArticle(next, ctl, "after", "body"))
			peer.ExpectCmd(205, "QUIT")
			stored = append(stored, self, next)
		})
	}
	if t.Failed() {
		return
	}
	if len(stored) == 4 {
		c.ExpectCmd(223, "STAT 4")
		for _, want := range []string{"3 " + stored[2], "2 " + stored[1]} {
			if got := c.ExpectCmd(223, "LAST"); !strings.HasPrefix(got, "223 "+want) {
				t.Fatalf("LAST after new arrivals: got %q, want %q", got, want)
			}
		}
	}
	if len(stored) > 0 {
		over(ctl, stored...)
		// Ignoring the self-cancel must leave an independent Supersedes in force.
		both := msgID(t)
		feedReader(t, s, st, ctl, withHeaders(newArticle(both, ctl, "both", "body"),
			"Control: cancel "+both, "Supersedes: "+stored[0]))
		over(ctl, append(stored[1:], both)...)
	}
	id := msgID(t)
	a := newArticle(id, "e2e.test,e2e.other", "crosspost", "first", "last")
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(238, "CHECK %s", id)
	p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(a))
	p.ExpectStatus(239, "committed")
	over("e2e.test", seed, id)
	over("e2e.other", id)
	// A look-up finds a converted article and a new one, in their groups only.
	byID := func(code int, group, id string) {
		t.Helper()
		c.ExpectCmd(211, "GROUP %s", group)
		c.ExpectCmd(code, "OVER %s", id)
		if code != 224 {
			return
		}
		if rows := c.ReadDotLines(); len(rows) != 1 || !strings.Contains(rows[0], "\t"+id+"\t") {
			t.Fatalf("OVER %s: %q", id, rows)
		}
	}
	byID(224, "e2e.old", old)
	byID(430, "e2e.old", id)
	byID(430, "e2e.old", msgID(t))
	feedReader(t, s, st, "e2e.old", cancelArticle(t, old, "e2e.old"))
	byID(430, "e2e.old", old)
	byID(224, "e2e.test", id)
	byID(224, "e2e.other", id)
	// LISTGROUP must validate the range against the requested group's
	// bounds without replacing the current group on a rejected range.
	c.ExpectCmd(203, "XNUMBERING rfc3977")
	c.ExpectCmd(501, "LISTGROUP e2e.test 2147483648")
	if got := c.ExpectCmd(223, "STAT"); !strings.Contains(got, id) {
		t.Fatalf("rejected LISTGROUP changed the current article: %q", got)
	}
	c.ExpectCmd(203, "XNUMBERING rfc977")
	c.ExpectCmd(224, "OVER 1")
	if rows := c.ReadDotLines(); len(rows) != 1 || !strings.Contains(rows[0], "e2e.test:2") || !strings.Contains(rows[0], "e2e.other:1") {
		t.Fatalf("Xref %q", rows)
	}
	stop()
	over("e2e.test", seed, id)
	p.ExpectCmd(431, "CHECK %s", id)
	offer := func(code int, art []string) {
		t.Helper()
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		p.ExpectStatus(code, "offer")
	}
	offer(436, a)
	q := s.dialFrom(t, PeerIP)
	q.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(a) + "CHECK " + id + "\r\n")
	q.ExpectStatus(400, "TAKETHIS while writer down")
	q.Close()
	stop = start()
	offer(235, a)
	offer(437, newArticle(id, "e2e.test", "conflicting retry", "other"))
	over("e2e.test", seed, id)
	p.ExpectCmd(205, "QUIT")
	c.ExpectCmd(215, "LIST ACTIVE e2e.test")
	if rows := c.ReadDotLines(); len(rows) != 1 || rows[0] != "e2e.test 0000000002 0000000001 y" {
		t.Fatalf("LIST ACTIVE %q", rows)
	}
	c.ExpectCmd(230, "NEWNEWS e2e.test 000101 000000 GMT")
	if rows := c.ReadDotLines(); len(rows) != 2 || !strings.Contains(strings.Join(rows, " "), id) {
		t.Errorf("NEWNEWS %q", rows)
	}
	feedReader(t, s, st, "e2e.test", cancelArticle(t, id, "e2e.test"))
	over("e2e.test", seed)
	over("e2e.other", id)
	h := s.dialFrom(t, PeerIP)
	h.ExpectCmd(250, "MODE HEADFEED")
	hid := msgID(t)
	head, _ := splitArticle(newArticle(hid, "e2e.test", "head only", "body"))
	h.ExpectCmd(335, "IHAVE %s", hid)
	h.MustSend(client.Stuff(append(head, "Bytes: 12345 87")))
	h.ExpectStatus(235, "header-only")
	over("e2e.test", seed, hid)
	c.ExpectCmd(224, "OVER 3")
	if rows := c.ReadDotLines(); len(rows) != 1 || !strings.Contains(rows[0], "\t12346\t87\t") {
		t.Fatalf("header metadata %q", rows)
	}
	h.ExpectCmd(205, "QUIT")
	replacement := msgID(t)
	feedReader(t, s, st, "e2e.test", withHeaders(newArticle(replacement, "e2e.test", "revision", "body"), "Supersedes: "+hid))
	over("e2e.test", seed, replacement)
	c.ExpectCmd(223, "STAT 4")
	c.ExpectCmd(423, "STAT 3")
	c.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
	s.WriteFile(t, "diablo.config", live+db+"\nreadercanlock require-auth\n")
	startReader(t, s, s.Addr)
	c = s.Reader(t)
	over("e2e.test", seed, replacement)
	feedReader(t, s, st, "e2e.test", cancelArticle(t, replacement, "e2e.test"))
	over("e2e.test", seed, replacement)
	// Pipeline the same offer from two independent peers. Both must see
	// the result of one allocation, even across separate feed workers.
	left, right := s.dialFrom(t, PeerIP), s.dialFrom(t, PeerIP)
	race := msgID(t)
	packet := "TAKETHIS " + race + "\r\n" + client.Stuff(newArticle(race, "e2e.test,e2e.other", "simultaneous", "body"))
	left.MustSend(packet)
	right.MustSend(packet)
	left.ExpectStatus(239, "first delivery")
	right.ExpectStatus(239, "same delivery")
	left.ExpectCmd(205, "QUIT")
	right.ExpectCmd(205, "QUIT")
	over("e2e.test", seed, replacement, race)
	over("e2e.other", id, race)
	c.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
	s.WriteFile(t, "diablo.config", live+db+"\nreaderxrefslavehost "+PathHost+"\n")
	startReader(t, s, s.Addr)
	c = s.Reader(t)
	slave := func(group, n string) {
		t.Helper()
		wid := msgID(t)
		feedReader(t, s, st, group, withHeaders(newArticle(wid, group, "slave", "body"), "Xref: "+PathHost+" "+group+":"+n))
		if got := c.ExpectCmd(211, "GROUP %s", group); strings.TrimSpace(got) != "211 1 "+n+" "+n+" "+group {
			t.Errorf("first slave delivery GROUP %q", got)
		}
		c.ExpectCmd(215, "LIST ACTIVE %s", group)
		if rows := c.ReadDotLines(); len(rows) != 1 || rows[0] != group+" "+n+" "+n+" y" {
			t.Errorf("first slave delivery LIST %q", rows)
		}
		c.ExpectCmd(224, "OVER %s", n)
		if rows := c.ReadDotLines(); len(rows) != 1 || !strings.Contains(rows[0], wid) {
			t.Fatalf("slave OVER %q", rows)
		}
	}
	const largest = "9223372036854775807"
	slave("e2e.wide", "2199023255784")
	slave("e2e.limit", largest)
	c.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
	stop()
	// Age only the isolated fixture's articles while both processes
	// are stopped. Let the normal writer retire the last row on restart.
	py("-c", `import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    assert db.execute("UPDATE membership SET received=1 WHERE number IN (2199023255784,9223372036854775807)").rowcount==2
    assert db.execute("UPDATE article SET received=1 WHERE id IN (SELECT article_id FROM membership WHERE number IN (2199023255784,9223372036854775807))").rowcount==2`, db)
	stop = start()
	startReader(t, s, s.Addr)
	c = s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "expiry of the last slave membership", func() bool {
		_, got := c.Cmd("GROUP e2e.wide")
		return strings.TrimSpace(got) == "211 0 2199023255785 2199023255784 e2e.wide"
	})
	c.ExpectCmd(215, "LIST ACTIVE e2e.wide")
	if rows := c.ReadDotLines(); len(rows) != 1 || rows[0] != "e2e.wide 2199023255784 2199023255785 y" {
		t.Fatalf("empty LIST %q", rows)
	}
	// Saturating a watermark must not turn zero remaining rows into
	// one current article. Exercise the storage and display limits.
	empty := func(group, limit string) {
		t.Helper()
		want := "211 0 " + limit + " " + limit + " " + group
		if got := c.ExpectCmd(211, "GROUP %s", group); strings.TrimSpace(got) != want {
			t.Errorf("empty GROUP %q, want %q", got, want)
		}
		if got := c.ExpectCmd(211, "LISTGROUP"); strings.TrimSpace(got) != want+" list follows" {
			t.Errorf("empty LISTGROUP %q", got)
		}
		if got := c.ReadDotLines(); len(got) != 0 {
			t.Fatalf("unexpected article numbers %q", got)
		}
		if code, line := c.Cmd("STAT"); code != 420 {
			t.Errorf("empty STAT %q", line)
		}
	}
	empty("e2e.limit", largest)
	c.ExpectCmd(203, "XNUMBERING rfc3977")
	empty("e2e.wide", "2147483647")
	c.ExpectCmd(203, "XNUMBERING rfc977")
	slave("e2e.wide", "3199023255784")
	if !bytes.Equal(before, read(active)) {
		t.Fatal("feed changed the active catalog")
	}
	c.ExpectCmd(205, "QUIT")
	s.Proc.Stop()
	stop()
	// Hold individual DOW2 replies to control ordering within one process.
	s.WriteFile(t, "diablo.config", live+db+"\nreaderfeedforks 1\nreaderthreads 48\nreadermaxartsize 1m\n")
	startReader(t, s, s.Addr)
	writerPressure(t, s, db)
	s.Proc.Stop()
	t.Run("locked-open", func(t *testing.T) { writerLockedOpen(t, s, db) })
}

// The real writer tests above establish commit visibility. Here the local
// socket withholds replies, refuses articles and drops or delays probes.
func writerPressure(t *testing.T, s *Site, db string) {
	path := db + ".sock"
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	readFrame := func(magic, id string) *net.UnixConn {
		t.Helper()
		l.SetDeadline(time.Now().Add(2 * time.Second))
		w, err := l.AcceptUnix()
		if err != nil {
			t.Fatalf("missing frame for %q: %v", id, err)
		}
		t.Cleanup(func() { w.Close() })
		w.SetReadDeadline(time.Now().Add(2 * time.Second))
		var hdr [24]byte
		if _, err = io.ReadFull(w, hdr[:]); err != nil {
			t.Fatal(err)
		}
		n := binary.BigEndian.Uint32(hdr[20:])
		if string(hdr[:4]) != magic || n > 1<<20 || (n == 0) != (id == "") {
			t.Fatalf("expected %s header, got %x", magic, hdr)
		}
		b := make([]byte, n)
		if _, err = io.ReadFull(w, b); err != nil || (id != "" && !bytes.Contains(b, []byte("\x00"+id+"\x00"))) {
			t.Fatalf("wrong frame for %q (%d bytes): %v", id, n, err)
		}
		return w
	}
	reply := func(w *net.UnixConn, r string) {
		t.Helper()
		if _, err := io.WriteString(w, r); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	frame := func(id string) *net.UnixConn { return readFrame("DOW2", id) }
	// A partial vector response must release neither an acceptance nor
	// a following local refusal. The next CHECK is a barrier.
	burst := s.Peer(t)
	burst.ExpectCmd(250, "MODE HEADFEED")
	a, b, bad := msgID(t), msgID(t), msgID(t)
	take := func(id, headerID string) string {
		head, _ := splitArticle(newArticle(headerID, "e2e.test", "batch", "body"))
		return "TAKETHIS " + id + "\r\n" + client.Stuff(append(head, "Bytes: 12345 87"))
	}
	// Park the reader on a probe until the burst is in the socket.
	burst.MustSend("CHECK " + a + "\r\n")
	gate := frame("")
	burst.MustSend(take(a, a) + take(b, b) + take(bad, a) + "CHECK " + a + "\r\n")
	reply(gate, "O")
	burst.ExpectStatus(238, "before vector")
	vec := readFrame("DOW3", b)
	if _, err := vec.Write([]byte("O")); err != nil {
		t.Fatal(err)
	}
	if err := burst.ExpectNoPending(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	reply(vec, "R")
	for i, mid := range []string{a, b, bad} {
		code := []int{239, 439, 439}[i]
		if line := burst.ExpectStatus(code, "ordered vector"); !strings.Contains(line, mid) {
			t.Fatal(line)
		}
	}
	gate = frame("")
	// A partial next article must not hold up the complete one.
	next := take(b, b)
	burst.MustSend(take(a, a) + next[:len(next)-1])
	reply(gate, "O")
	burst.ExpectStatus(238, "after vector")
	reply(frame(a), "O")
	burst.ExpectStatus(239, "before fragment")
	burst.MustSend(next[len(next)-1:])
	gate = frame(b)
	burst.MustSend(take(a, a) + take(b, b))
	reply(gate, "O")
	burst.ExpectStatus(239, "completed fragment")
	reply(readFrame("DOW3", b), "O")
	burst.ExpectStatus(400, "incomplete vector reply")
	burst.Close()
	first, second := s.Peer(t), s.Peer(t)
	id := msgID(t)
	first.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "paused", "body")) + "CHECK " + id + "\r\n")
	one := frame(id)
	second.MustSend("CHECK " + id + "\r\n")
	reply(frame(""), "O")
	second.ExpectStatus(238, "probe while first offer waits")
	if err := first.ExpectNoPending(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	reply(one, "R")
	if line := first.ExpectStatus(439, "held offer"); !strings.Contains(line, id) {
		t.Fatal(line)
	}
	reply(frame(""), "O")
	first.ExpectStatus(238, "pipelined probe after refusal")
	first.ExpectCmd(205, "QUIT")
	// D-745: only a refusal ('T') of an article whose target was not found gives a second run, and only one.
	for _, answers := range [][]string{{"?"}, {""}, {"T", "T"}} {
		c, mid := s.Peer(t), msgID(t)
		c.MustSend("TAKETHIS " + mid + "\r\n" + client.Stuff(withHeaders(newArticle(mid, "e2e.test", "early", "body"), "Supersedes: "+msgID(t))))
		for _, a := range answers {
			reply(frame(mid), a)
		}
		c.ExpectStatus(400, "refused article")
		c.Close()
	}

	// Establish all peers before starting the deadlines.
	peers := make([]*client.Conn, 32)
	waits := make([]*net.UnixConn, len(peers))
	for i := range peers {
		peers[i] = s.Peer(t)
	}
	for i, p := range peers {
		p.MustSend("CHECK " + id + "\r\n")
		waits[i] = frame("")
	}
	second.ExpectCmd(431, "CHECK %s", id)
	second.ExpectCmd(436, "IHAVE %s", id)
	second.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "busy", "body")))
	second.ExpectStatus(400, "full queue closes streaming connection")
	second.Close()
	for i := len(peers) - 1; i >= 0; i-- {
		if i%2 == 0 {
			reply(waits[i], "O")
			peers[i].ExpectStatus(238, "probe released")
		} else {
			waits[i].Close()
			peers[i].ExpectStatus(431, "lost reply")
		}
	}

	// Large frames require multiple writes on small Unix socket buffers.
	// Sixteen of them leave less than a whole offer's admission budget,
	// with half of the slot table still empty.
	for i, p := range peers[:16] {
		mid := msgID(t)
		art := withHeaders(newArticle(mid, "e2e.test", "large", "body"), "X-Large: "+strings.Repeat("x", 470000))
		p.MustSend("TAKETHIS " + mid + "\r\n" + client.Stuff(art))
		waits[i] = frame(mid)
	}
	peers[16].ExpectCmd(436, "IHAVE %s", id)
	for i, p := range peers[:16] {
		reply(waits[i], "R")
		p.ExpectStatus(439, "large frame")
	}
	for _, p := range peers[2:] {
		p.ExpectCmd(205, "QUIT")
	}

	// A timeout releases the slot. A late reply to it must never complete
	// the next offer even when the descriptor number was recycled.
	p, q := peers[0], peers[1]
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(newArticle(id, "e2e.test", "timeout", "body")))
	stale := frame(id)
	q.MustSend("CHECK " + id + "\r\n")
	reply(frame(""), "O")
	q.ExpectStatus(238, "other client during deadline")
	p.ExpectStatus(436, "unconfirmed commit")
	q.MustSend("CHECK " + id + "\r\n")
	now := frame("")
	_, _ = io.WriteString(stale, "O")
	stale.Close()
	reply(now, "?")
	q.ExpectStatus(431, "invalid answer after slot reuse")
	q.ExpectCmd(205, "QUIT")
	p.ExpectCmd(205, "QUIT")
}

func startOverviewWriter(t *testing.T, writer, db string, env ...string) func() {
	t.Helper()
	cmd := exec.Command(writer, "serve", db, "--retention-days", "30")
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	t.Cleanup(stop)
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "READY DOVS 4 WAL FULL\n" {
		t.Fatalf("writer: %q %v", line, err)
	}
	return stop
}

// Gate child opens after the parent's configuration check. The shim only
// coordinates startup. SQLite itself provides the exclusive lock and error.
func writerLockedOpen(t *testing.T, s *Site, db string) {
	const gate = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>
typedef struct sqlite3 sqlite3;
int sqlite3_open_v2(const char *path,sqlite3 **db,int flags,const char *vfs)
{
    static pid_t parent;
    int (*next)(const char *,sqlite3 **,int,const char *) = dlsym(RTLD_NEXT,"sqlite3_open_v2");
    if (!parent)
        parent=getpid();
    if (getpid()!=parent) {
        int fd=open(getenv("OV_WAITING"),O_CREAT|O_WRONLY,0600);
        if (fd>=0) close(fd);
        for (int i=0;i<1000 && access(getenv("OV_GO"),F_OK);++i)
            usleep(10000);
    }
    return next(path,db,flags,vfs);
}
`
	waiting, goFile := db+".waiting", db+".go"
	s.Env = append(s.Env, lockFaultEnv(preloadShim(t, "ovgate", gate)), "OV_WAITING="+waiting, "OV_GO="+goFile)
	startReaderNoWait(t, s)
	testkit.WaitFor(t, 5*time.Second, "workers ready to open SQLite", func() bool { _, err := os.Stat(waiting); return err == nil })
	hold := exec.Command("python3", "-c", `import sqlite3,sys
d=sqlite3.connect(sys.argv[1])
d.execute("PRAGMA locking_mode=EXCLUSIVE")
d.execute("BEGIN EXCLUSIVE")
print("locked",flush=True)
sys.stdin.read()
d.close()`, db)
	hold.Stderr = os.Stderr
	release, err := hold.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := hold.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = hold.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		release.Close()
		if hold.ProcessState == nil {
			hold.Wait()
		}
	}()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("holding lock: %q %v", line, err)
	}
	if err = os.WriteFile(goFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	greeting := func() string {
		t.Helper()
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(PeerIP)}, Timeout: 3 * time.Second}
		c, err := d.Dial("tcp4", s.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(4 * time.Second))
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
	if line := greeting(); line != "400 Overview unavailable\r\n" {
		t.Fatalf("locked: %q", line)
	}
	if !strings.Contains(generalLog(s), "readeroverdb "+db+": database is locked") {
		t.Fatal("missing lock diagnostic")
	}
	release.Close()
	if err = hold.Wait(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, 10*time.Second, "same live file reopened", func() bool {
		line := greeting()
		if strings.HasPrefix(line, "200 ") || strings.HasPrefix(line, "201 ") {
			return true
		}
		if line != "400 Overview unavailable\r\n" {
			t.Fatalf("retry: %q", line)
		}
		return false
	})
}

// TestSQLiteLiveReusedNumber: a number from the Xref of a master comes again for another article after the
// first one was cancelled. The header of the first is still in a packed block, which this reader process
// has read. OVER, HEAD and STAT show the second article.
func TestSQLiteLiveReusedNumber(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerforks": "1", "readerfeedforks": "1", "readerautoaddtoactive": "off"}})
	first, second := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "one", "body"),
		newArticle(first, "e2e.test", "first", "body"), newArticle(msgID(t), "e2e.test", "three", "body"))
	largeGroupHigh(t, s, 3)
	s.Proc.Stop()
	useSnapshot(t, s)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "live")
	s.Run(t, "doverwriter", "init", filepath.Join(s.Dir, "reader.sqlite"), db) // packs all three
	appendConfig(t, s, "\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n")
	defer startOverviewWriter(t, filepath.Join(s.Bin, "doverwriter"), db)()
	startReader(t, s, s.Addr)
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(211, "GROUP e2e.test")
	if _, got := overviewList(t, c, "OVER 2"); len(got) != 1 || !strings.Contains(got[0], first) {
		t.Fatalf("OVER 2: %q, want %s", got, first)
	}
	liveSend(t, db, "<cancel@e2e.test>", "+news", "C2 e2e.test "+liveDigest(t, db, first)+" "+first)
	liveSend(t, db, second, "=", "G2 e2e.test")
	if _, got := overviewList(t, c, "OVER 1-3"); len(got) != 3 || !strings.Contains(got[1], second) {
		t.Errorf("OVER 1-3: %q, want %s as number 2", got, second)
	}
	if line := c.ExpectCmd(223, "STAT 2"); !strings.Contains(line, second) {
		t.Errorf("STAT 2: %q, want %s", line, second)
	}
	c.ExpectCmd(221, "HEAD 2")
	if head := strings.Join(c.ReadDotLines(), "\n"); !strings.Contains(head, "Subject: second") {
		t.Errorf("HEAD 2: %q", head)
	}
}

// liveSend offers an article with the Subject "second" to the writer of db, as a feed worker does: host
// "=" for the numbers of a master's Xref, and one line for a group or a cancel. It must take the article.
func liveSend(t *testing.T, db, mid, host, line string) {
	t.Helper()
	if out, err := exec.Command("python3", "-c", `import os, socket, struct, sys
db, mid, host, line = sys.argv[1:]
body = "\0".join(["F", "120", "4", mid, host, line]) + "\0\0Message-ID: " + mid + "\r\nSubject: second\r\nXref: news e2e.test:2\r\n"
st = os.stat(db)
s = socket.socket(socket.AF_UNIX)
s.connect(db + ".sock")
s.sendall(struct.pack("!4sQQI", b"DOW2", st.st_dev, st.st_ino, len(body)) + body.encode())
assert s.recv(1) == b"O", line
`, db, mid, host, line).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

// liveDigest is what a cancel of mid has to name.
func liveDigest(t *testing.T, db, mid string) string {
	t.Helper()
	out, err := exec.Command("python3", "-c", `import sqlite3, sys
print(sqlite3.connect(sys.argv[1]).execute("SELECT hex(digest) FROM article WHERE message_id=?", (sys.argv[2].encode(),)).fetchone()[0])`,
		db, mid).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func liveWriterSite(t *testing.T, conf ...string) (*Site, string) {
	t.Helper()
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true, Config: map[string]string{"readerfeedforks": "1", "readerautoaddtoactive": "off"},
		Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"}})
	useSnapshot(t, s)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "live")
	s.Run(t, "doverwriter", "init", filepath.Join(s.Dir, "reader.sqlite"), db)
	appendConfig(t, s, "\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n"+strings.Join(conf, ""))
	startReader(t, s, s.Addr)
	return s, db
}

func TestSQLiteLiveSlowCommit(t *testing.T) {
	s, db := liveWriterSite(t, "readercanlock auth\n")
	const gate = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
typedef struct sqlite3 sqlite3;
typedef int (*callback)(void *, int, char **, char **);
int sqlite3_exec(sqlite3 *db, const char *sql, callback cb, void *arg, char **err)
{
    int (*next)(sqlite3 *, const char *, callback, void *, char **) = dlsym(RTLD_NEXT, "sqlite3_exec");
    if (!strcmp(sql, "COMMIT") && !rename(getenv("OV_ARM"), getenv("OV_HELD")))
        sleep(5);
    return next(db, sql, cb, arg, err);
}
`
	arm, held := db+".arm", db+".held"
	stop := startOverviewWriter(t, filepath.Join(s.Bin, "doverwriter"), db,
		lockFaultEnv(preloadShim(t, "ovcommit", gate)), "OV_ARM="+arm, "OV_HELD="+held)
	p, q, reader := s.Peer(t), s.Peer(t), s.Reader(t)
	defer p.Close()
	defer q.Close()
	defer reader.Close()
	offer := func(c *client.Conn, headers ...string) string {
		id := msgID(t)
		c.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(withHeaders(newArticle(id, "e2e.test", "slow", "body"), headers...)))
		return id
	}
	hold := func() string {
		if err := os.WriteFile(arm, nil, 0600); err != nil {
			t.Fatal(err)
		}
		id := offer(p)
		testkit.WaitFor(t, 3*time.Second, "writer in COMMIT", func() bool { _, err := os.Stat(held); return err == nil })
		if err := os.Remove(held); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// The CHECK is a barrier: the writer has already admitted this
	// socket when the commit starts. Finish its probe during the wait.
	probe, err := net.DialTimeout("unix", db+".sock", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	info, err := os.Stat(db)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	hdr := [24]byte{'D', 'O', 'W', '2'}
	binary.BigEndian.PutUint64(hdr[4:], uint64(st.Dev))
	binary.BigEndian.PutUint64(hdr[12:], uint64(st.Ino))
	q.ExpectCmd(238, "CHECK %s", msgID(t))
	start := time.Now()
	stays := hold()
	if _, err := probe.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	offer(q)
	reader.ExpectCmd(211, "GROUP e2e.test")
	if time.Since(start) > 4*time.Second {
		t.Fatal("reader stalled on the commit")
	}
	p.ExpectStatus(239, "first feed")
	if time.Since(start) < 4*time.Second {
		t.Fatal("accepted before the commit")
	}
	q.ExpectStatus(239, "second feed")
	probe.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(probe, hdr[:1]); err != nil || hdr[0] != 'O' {
		t.Fatalf("probe admitted before commit: %q, %v", hdr[0], err)
	}
	// D-745: a cancel, or a Supersedes, of the article that is being saved.
	for _, header := range []string{"Control: cancel ", "Supersedes: "} {
		target := hold()
		cancel := offer(q, header+target)
		p.ExpectStatus(239, "article")
		q.ExpectStatus(239, header+"of an article that is being saved")
		code, rows := overviewList(t, reader, "OVER 1-")
		list := strings.Join(rows, "\n")
		if code != 224 || strings.Count(list, stays) != 1 || strings.Contains(list, target) ||
			header == "Supersedes: " && strings.Count(list, cancel) != 1 {
			t.Errorf("%s%s by %s, stays %s: OVER %d %q", header, target, cancel, stays, code, rows)
		}
	}
	hold()
	start = time.Now()
	stop()
	p.ExpectStatus(400, "writer killed during commit")
	if time.Since(start) > 2*time.Second {
		t.Fatal("did not notice writer exit promptly")
	}
}

// TestSQLiteLiveWriterAway: while doverwriter does not run, or its socket is open to others, CHECK gets
// 431 and dreaderd logs why, one line a minute. When the writer is there CHECK gets 238, and the log says so.
func TestSQLiteLiveWriterAway(t *testing.T) {
	s, db := liveWriterSite(t)
	p := s.Peer(t)
	defer p.Close()
	p.ExpectCmd(203, "MODE STREAM")
	for range 3 {
		p.ExpectCmd(431, "CHECK %s", msgID(t))
	}
	const why, again = "cannot use doverwriter at ", "doverwriter answers again"
	testkit.WaitFor(t, 5*time.Second, "the reason in the log", func() bool {
		return strings.Contains(s.logOutput(), why+db+".sock: No such file or directory")
	})
	defer startOverviewWriter(t, filepath.Join(s.Bin, "doverwriter"), db)()
	p.ExpectCmd(238, "CHECK %s", msgID(t))
	testkit.WaitFor(t, 5*time.Second, "the end in the log", func() bool {
		return strings.Contains(s.logOutput(), again)
	})
	// Within the minute there is no second line.
	if err := os.Chmod(db+".sock", 0666); err != nil {
		t.Fatal(err)
	}
	p.ExpectCmd(431, "CHECK %s", msgID(t))
	if err := os.Chmod(db+".sock", 0600); err != nil {
		t.Fatal(err)
	}
	p.ExpectCmd(238, "CHECK %s", msgID(t))
	if log := s.logOutput(); strings.Count(log, why) != 1 || strings.Count(log, again) != 1 {
		t.Errorf("want one line for each:\n%s", log)
	}
}

// TestSQLiteLiveSlaveNumbers: numbers from the Xref of a master in a converted group. An article that came
// a second time, days after the conversion and with a lower number, is found by its Message-ID at the
// highest number, as overstore.h says. Numbers more than 2^31 apart stay readable: LISTGROUP, OVER, HDR and
// STAT all have both, as the live store has no 31-bit records.
func TestSQLiteLiveSlaveNumbers(t *testing.T) {
	if os.Getenv("E2E_SQLITE_READER") != "1" {
		t.Skip("requires SQLite reader and converter")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readerforks": "1", "readerfeedforks": "1", "readerautoaddtoactive": "off"}})
	first, again := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(first, "e2e.test", "one", "body"),
		newArticle(msgID(t), "e2e.test", "two", "body"), newArticle(again, "e2e.test", "imported", "body"))
	largeGroupHigh(t, s, 3)
	s.Proc.Stop()
	useSnapshot(t, s)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "live")
	s.Run(t, "doverwriter", "init", filepath.Join(s.Dir, "reader.sqlite"), db)
	// the two days in which the writer knows the imported articles are over
	if out, err := exec.Command("python3", "-c", `import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("UPDATE snapshot SET as_of=as_of-3*86400")
db.commit()`, db).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	appendConfig(t, s, "\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n")
	defer startOverviewWriter(t, filepath.Join(s.Bin, "doverwriter"), db)()
	startReader(t, s, s.Addr)
	c := s.Reader(t)
	defer c.Close()
	liveSend(t, db, "<cancel@e2e.test>", "+news", "C1 e2e.test "+liveDigest(t, db, first)+" "+first)
	liveSend(t, db, again, "=", "G1 e2e.test")
	c.ExpectCmd(211, "GROUP e2e.test")
	for n, subject := range map[string]string{"1": "second", "3": "imported", again: "imported"} {
		if _, got := overviewList(t, c, "HDR Subject "+n); len(got) != 1 || !strings.HasSuffix(got[0], " "+subject) {
			t.Errorf("HDR Subject %s: %q, want %s", n, got, subject)
		}
	}

	const far = "2147483652" // 1 + 2^31 + 3
	liveSend(t, db, msgID(t), "=", "G"+far+" e2e.test")
	c.ExpectCmd(211, "LISTGROUP e2e.test")
	if got := strings.Join(c.ReadDotLines(), " "); got != "1 2 3 "+far {
		t.Errorf("LISTGROUP: %s", got)
	}
	for _, n := range []string{"1", far} {
		if code, got := overviewList(t, c, "OVER "+n); code != 224 || len(got) != 1 {
			t.Errorf("OVER %s: %d %q", n, code, got)
		}
		if code, got := overviewList(t, c, "HDR Subject "+n); code != 225 || len(got) != 1 {
			t.Errorf("HDR Subject %s: %d %q", n, code, got)
		}
		if code, line := c.Cmd("STAT %s", n); code != 223 {
			t.Errorf("STAT %s: %q", n, line)
		}
	}
	if _, got := overviewList(t, c, "OVER 1-"); len(got) != 4 {
		t.Errorf("OVER 1-: %d lines, want 4", len(got))
	}
}

func TestSQLitePerGroupExpireMatchesReader(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite and offline converter")
	}
	_, spool := spoolStore(t)
	groups := []string{"e2e.short.one", "e2e.short.keep", "e2e.long.one", "e2e.frac", "e2e.default"}
	ctl := "*:x30:lx\ne2e.short.*:x3:lx\ne2e.short.keep:x10:lx\ne2e.long.*:x3650:lx\ne2e.frac:x0.5:lx\n"
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: groups,
		Config: map[string]string{
			"readerfeedforks": "1", "readergrouphash": "crc", "hash": "crc", "readerautoaddtoactive": "off",
		},
		Files: map[string]string{"dexpire.ctl": ctl},
	})
	s.Proc.Stop()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	snap, db := filepath.Join(dir, "snapshot"), filepath.Join(dir, "live")
	py := func(code string, args ...string) string {
		t.Helper()
		out, err := exec.Command("python3", append([]string{"-c", code}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("python3", tool, "convert", "--layout", "crc", "--hash", "crc",
		"--active", filepath.Join(s.Dir, "dactive.kp"),
		"--group-root", filepath.Join(s.Dir, "spool", "group"),
		"--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"),
		"--exporter", filepath.Join(s.Bin, "doverstore-export"), snap).CombinedOutput(); err != nil {
		t.Fatalf("convert: %v %s", err, out)
	}
	writer := filepath.Join(s.Bin, "doverwriter")
	if out, err := exec.Command(writer, "init", snap, db).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	// Seed live db (leaving origin matching dactive.kp) with one row 60s past each
	// group's dexpire.ctl 'x' boundary and one 60s inside, plus a 4-day-old crosspost
	// across e2e.short.one (3d) and e2e.long.one (10y) in chronological order.
	py(`import hashlib, sqlite3, sys, time
db = sqlite3.connect(sys.argv[1])
now = int(time.time())
spec = [("e2e.short.one", 3*86400), ("e2e.short.keep", 10*86400),
        ("e2e.long.one", 3650*86400), ("e2e.frac", 43200), ("e2e.default", 30*86400)]
gids = dict(db.execute("SELECT CAST(name AS TEXT), id FROM newsgroup").fetchall())
aid = 1
def put(mid, rcvd, grps):
    global aid
    m = mid.encode()
    hdr = b"Message-ID: " + m + b"\r\nSubject: s\r\nFrom: a@b\r\nDate: Mon, 01 Jan 2026 00:00:00 +0000\r\n\r\n"
    db.execute("INSERT INTO article VALUES (?,?,?,X'',?)", (aid, m, rcvd, hashlib.sha256(hdr).digest()))
    db.execute("INSERT INTO staging VALUES (?,0,?)", (aid, hdr))
    for g in grps:
        gid = gids[g]
        hi = db.execute("SELECT high FROM newsgroup WHERE id=?", (gid,)).fetchone()[0] + 1
        db.execute("INSERT INTO membership VALUES (?,?,?,?,120,4)", (gid, hi, aid, rcvd))
        db.execute("UPDATE newsgroup SET high=? WHERE id=?", (hi, gid))
    aid += 1
rows = []
for g, sec in spec:
    rows.append((now - sec - 60, f"<old-{g}@t.invalid>", [g]))
    rows.append((now - sec + 60, f"<keep-{g}@t.invalid>", [g]))
rows.append((now - 4*86400, "<cross-3d-10y@t.invalid>", ["e2e.short.one", "e2e.long.one"]))
for rcvd, mid, grps in sorted(rows, key=lambda r: r[0]):
    put(mid, rcvd, grps)
db.commit()`, db)
	cfg, err := os.ReadFile(filepath.Join(s.Dir, "diablo.config"))
	if err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "diablo.config", string(cfg)+"\nreaderoverstore sqlite-live\nreaderoverdb "+db+"\n")
	startReader(t, s, s.Addr)
	overIDs := func() map[string][]string {
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		res := make(map[string][]string, len(groups))
		for _, g := range groups {
			c.ExpectCmd(211, "GROUP %s", g)
			c.ExpectCmd(224, "OVER 1-100")
			for _, line := range c.ReadDotLines() {
				fields := strings.Split(line, "\t")
				if len(fields) > 4 {
					res[g] = append(res[g], fields[4])
				}
			}
		}
		return res
	}
	// First check what dreaderd shows before doverwriter runs.
	readerBefore := overIDs()
	// Now start doverwriter with the exact same dexpire.ctl and wait for physical expiry.
	cmd := exec.Command(writer, "serve", db, "--retention-days", "3650", "--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"))
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "READY DOVS 4 WAL FULL\n" {
		t.Fatalf("writer: %q %v", line, err)
	}
	testkit.WaitFor(t, 10*time.Second, "per-group physical expiry", func() bool {
		return py(`import sqlite3, sys
d = sqlite3.connect(sys.argv[1])
print(d.execute("SELECT count(*) FROM membership").fetchone()[0])`, db) == "6"
	})
	// Every surviving membership in SQLite must match dreaderd's own dexpire.ctl view.
	got := py(`import json, sqlite3, sys
d = sqlite3.connect(sys.argv[1])
out = {}
for g, mid in d.execute("SELECT CAST(g.name AS TEXT), CAST(a.message_id AS TEXT) FROM membership m JOIN newsgroup g ON g.id=m.group_id JOIN article a ON a.id=m.article_id ORDER BY g.name, m.number"):
    out.setdefault(g, []).append(mid)
print(json.dumps(out, sort_keys=True))`, db)
	readerAfter := overIDs()
	for _, g := range groups {
		want := []string{"<keep-" + g + "@t.invalid>"}
		if g == "e2e.long.one" {
			want = append(want, "<cross-3d-10y@t.invalid>")
		}
		if strings.Join(readerBefore[g], ",") != strings.Join(want, ",") {
			t.Fatalf("reader before %s: got %v want %v", g, readerBefore[g], want)
		}
		if strings.Join(readerAfter[g], ",") != strings.Join(want, ",") {
			t.Fatalf("reader after %s: got %v want %v", g, readerAfter[g], want)
		}
	}
	if !strings.Contains(got, `"e2e.long.one": ["<keep-e2e.long.one@t.invalid>", "<cross-3d-10y@t.invalid>"]`) ||
		strings.Contains(got, "<old-") {
		t.Fatalf("writer physical rows mismatch: %s", got)
	}
}

// initSortSource gives doverwriter's SQLite a page cache of 1 KiB in place of 128 MiB, so that a
// sort of a small store does not fit in it, and marks each temporary file of SQLite with its mode:
// one that it removes (right after the open), or one opened without a name (O_TMPFILE, Linux, as
// SQLite 3.54 does). INITSORT_UNNAMED makes files without a name of an older SQLite's too, and with
// INITSORT_FULL they have no room.
const initSortSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
/*MARK*/
#define FILL(fd) (getenv("INITSORT_FULL") != NULL && dup2(open("/dev/full", O_RDWR), fd) < 0)

int
sqlite3_exec(void *db, const char *sql, void *cb, void *arg, char **err)
{
    static int (*real)(void *, const char *, void *, void *, char **);
    char *copy = strdup(sql), *p;
    int rc;

    if (real == NULL)
	real = (int (*)(void *, const char *, void *, void *, char **))dlsym(RTLD_NEXT, "sqlite3_exec");
    if (copy == NULL || real == NULL)
	abort();
    if ((p = strstr(copy, "cache_size=-131072")) != NULL) {
	int (*option)(const char *) = (int (*)(const char *))dlsym(RTLD_NEXT, "sqlite3_compileoption_used");
	memcpy(p, "cache_size=-000001", 18);
	shim_mark("small cache");
	if (option != NULL && option("TEMP_STORE=3"))
	    shim_mark("sorts in memory only");
    }
    rc = real(db, copy, cb, arg, err);
    free(copy);
    return rc;
}

int
unlink(const char *path)
{
    static int (*real)(const char *);
    struct stat st, f;

    if (real == NULL)
	real = (int (*)(const char *))dlsym(RTLD_NEXT, "unlink");
    if (strstr(path, "etilqs_") != NULL && stat(path, &st) == 0) {
	shim_mark("temporary %o %s", (unsigned)(st.st_mode & 07777), path);
	for (int fd = 3; fd < 256; fd++)
	    if (fstat(fd, &f) == 0 && f.st_ino == st.st_ino && f.st_dev == st.st_dev && FILL(fd))
		abort();
    }
    return real(path);
}

#ifdef O_TMPFILE
static int
open_mark(const char *name, const char *path, int flags, mode_t mode)
{
    int (*real)(const char *, int, ...) = (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, name);
    char dir[4096];
    struct stat st;
    int fd = -1;

    if (getenv("INITSORT_UNNAMED") != NULL && (flags & O_CREAT) && strstr(path, "/etilqs_") != NULL) {
	int unnamed = (flags & ~(O_CREAT | O_EXCL | O_NOFOLLOW)) | O_TMPFILE;
	snprintf(dir, sizeof(dir), "%.*s", (int)(strstr(path, "/etilqs_") - path), path);
	if ((fd = real(dir, unnamed, mode)) >= 0)
	    path = dir, flags = unnamed;
	else
	    shim_mark("no O_TMPFILE in %s", dir);
    }
    if (fd < 0)
	fd = real(path, flags, mode);
    if (fd >= 0 && (flags & O_TMPFILE) == O_TMPFILE && fstat(fd, &st) == 0) {
	shim_mark("temporary %o %s/ unnamed", (unsigned)(st.st_mode & 07777), path);
	if (FILL(fd))
	    abort();
    }
    return fd;
}

#undef open64
#define OPEN(name) int name(const char *path, int flags, ...) { va_list ap; mode_t mode; \
    va_start(ap, flags); mode = (flags & O_CREAT) || (flags & O_TMPFILE) == O_TMPFILE ? va_arg(ap, mode_t) : 0; \
    va_end(ap); return open_mark(#name, path, flags, mode); }
OPEN(open)
OPEN(open64)
#endif
`

// TestSQLiteInitSortsOnDisk (D-746): doverwriter init sorts the rows of the store in files beside
// the new database, or in SQLITE_TMPDIR, not on the heap and not in TMPDIR, which can be a RAM disk.
// The files are private and have no name after the open, so that nothing is left of them after a
// kill. An empty SQLITE_TMPDIR counts as not set, and one that cannot be used is refused.
func TestSQLiteInitSortsOnDisk(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if os.Getenv("E2E_SQLITE_READER") != "1" || tool == "" {
		t.Skip("requires SQLite and offline converter")
	}
	writer := filepath.Join(bin(t), "doverwriter")
	so := preloadShim(t, "initsort", withMark(initSortSource))
	private := func(t *testing.T) string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	snap := filepath.Join(private(t), "snapshot")
	if out, err := exec.Command("python3", "-c", `import sqlite3, sys
sys.path.insert(0, sys.argv[1])
import doverstore
db = sqlite3.connect(sys.argv[2])
db.executescript(doverstore.SCHEMA)
rows = range(1, 100001)
db.execute("INSERT INTO snapshot VALUES (1,0)")
db.execute("INSERT INTO newsgroup VALUES (1,?,1,100000,1,0)", (b"e2e.test",))
db.executemany("INSERT INTO article VALUES (?,?,?,?)",
    ((n, n.to_bytes(32, "big"), b"<%d@e2e.invalid>" % n, b"Subject: s\r\n") for n in rows))
db.executemany("INSERT INTO membership VALUES (1,?,?,1700000000,120,4)", ((n, n) for n in rows))
db.commit()`, filepath.Dir(tool), snap).CombinedOutput(); err != nil {
		t.Fatalf("snapshot: %v %s", err, out)
	}
	other, denied := private(t), private(t)
	file := filepath.Join(private(t), "file")
	if err := errors.Join(os.Chmod(denied, 0500), os.WriteFile(file, nil, 0600)); err != nil {
		t.Fatal(err)
	}
	environ := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "SQLITE_TMPDIR=") })
	for _, tc := range []struct {
		name  string
		env   []string
		sorts string // where the files have to be, "" beside the new database
		fails string
	}{
		{name: "default"},
		{name: "empty", env: []string{"SQLITE_TMPDIR="}},
		{name: "override", env: []string{"SQLITE_TMPDIR=" + other}, sorts: other},
		{name: "unnamed", env: []string{"INITSORT_UNNAMED=1"}},
		{name: "missing", env: []string{"SQLITE_TMPDIR=" + other + "/none"}, fails: "cannot use SQLITE_TMPDIR " + other + "/none: "},
		{name: "denied", env: []string{"SQLITE_TMPDIR=" + denied}, fails: "cannot use SQLITE_TMPDIR " + denied + ": "},
		{name: "no_directory", env: []string{"SQLITE_TMPDIR=" + file}, fails: "cannot use SQLITE_TMPDIR " + file + ": no directory"},
		{name: "full", env: []string{"SQLITE_TMPDIR=" + other, "INITSORT_FULL=1"}, fails: "or, for the sorts, in " + other + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "full" {
				f, err := os.OpenFile("/dev/full", os.O_RDWR, 0)
				if err != nil {
					t.Skip(err)
				}
				f.Close()
			}
			if tc.name == "unnamed" && runtime.GOOS != "linux" || tc.name == "denied" && os.Geteuid() == 0 {
				t.Skip("O_TMPFILE is Linux only, and root may write everywhere")
			}
			dir, mark := private(t), filepath.Join(t.TempDir(), "mark")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, writer, "init", snap, filepath.Join(dir, "live"))
			cmd.Env = append(append(slices.Clone(environ), lockFaultEnv(so), "SHIM_MARK="+mark, "TMPDIR="+t.TempDir()), tc.env...)
			out, err := cmd.CombinedOutput()
			entries, _ := os.ReadDir(dir)
			if len(shimMarked(mark, "sorts in memory only")) != 0 {
				t.Skip("this SQLite library is built with SQLITE_TEMP_STORE=3")
			}
			if tc.fails != "" {
				if err == nil || !strings.Contains(string(out), tc.fails) || len(entries) != 0 {
					t.Errorf("init: %v, files %v, want a refusal with %q\n%s", err, entries, tc.fails, out)
				}
				return
			}
			if err != nil || len(shimMarked(mark, "small cache")) == 0 {
				t.Fatalf("init, or the injector did not change the size of the cache: %v %s", err, out)
			}
			if m := shimMarked(mark, "no O_TMPFILE"); len(m) != 0 {
				t.Skipf("the file system does not have it: %s", m[0])
			}
			sorts := cmp.Or(tc.sorts, dir)
			files := shimMarked(mark, "temporary ")
			// the two indexes, the lookup table and the numbers waiting in each group
			if len(files) < 4 {
				t.Errorf("init sorted 100,000 rows four times with %d temporary files, the rest was in memory: %q", len(files), files)
			}
			for _, f := range files {
				if !strings.Contains(f, "temporary 600 "+sorts+"/") {
					t.Errorf("temporary file %q, want mode 600 in %s", f, sorts)
				}
				if tc.name == "unnamed" && !strings.HasSuffix(f, " unnamed") {
					t.Errorf("temporary file %q, want one without a name", f)
				}
			}
			if len(entries) != 2 {
				t.Errorf("init left more than live and live.blocks: %v", entries)
			}
			if left, err := os.ReadDir(other); err != nil || len(left) != 0 {
				t.Errorf("init left files in SQLITE_TMPDIR: %v, %v", left, err)
			}
		})
	}
}
