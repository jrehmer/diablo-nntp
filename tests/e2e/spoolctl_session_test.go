package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// D-578: only diablo's main process looks every minute whether dspool.ctl has changed. A
// connection that is already open keeps the spool objects it started with, and loads the file
// again when it is asked for an article in a spool object it does not know.

// openSpoolCtlNew has two spool objects more than DefaultSpoolCtl: 01, which takes every article
// from then on, and 02 for the group e2e.zip, compressed and with spooldirs.
const openSpoolCtlNew = `spool 00
    minfree 1m
end
spool 01
    minfree 1m
end
spool 02
    minfree 1m
    path P.zip
    spooldirs 2
    compresslvl 6
end
metaspool trad
    spool 01
end
metaspool zip
    spool 02
end
expire e2e.zip zip
expire * trad
`

// openSpoolSite starts a feeder (labels peer and rdr of lsFeeder) that logs the pid of the
// process with each line, and has the directories of the spool objects 01 and 02. dspoolctl is the
// path_dspoolctl of its diablo.config.
func openSpoolSite(t *testing.T, ctl, dspoolctl string) (*Site, string) {
	t.Helper()
	return lsFeeder(t, SiteOptions{SpoolCtl: ctl, Config: map[string]string{"logformat": "syslog", "path_dspoolctl": dspoolctl},
		Setup: func(tb testing.TB, s *Site) {
			for _, d := range []string{"P.01", "P.zip"} {
				if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", d), 0o755); err != nil {
					tb.Fatal(err)
				}
			}
		}})
}

// openSpoolCtl puts ctl in the place of the site's dspool.ctl, whole at once and with a
// modification time (in seconds, as diablo compares it) that the file did not have before.
func openSpoolCtl(t *testing.T, s *Site, ctl string) {
	t.Helper()
	path := filepath.Join(s.Dir, "dspool.ctl")
	mtime := time.Now()
	if st, err := os.Stat(path); err == nil && !mtime.After(st.ModTime().Add(time.Second)) {
		mtime = st.ModTime().Add(time.Second)
	}
	s.WriteFile(t, "dspool.ctl.new", ctl)
	if err := os.Chtimes(path+".new", mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// openSpoolNextMinute waits until the next minute has begun: a process of diablo looks at
// dspool.ctl once in each minute of the clock.
func openSpoolNextMinute(t *testing.T) {
	t.Helper()
	sleepUntilWall(t, time.Now().Truncate(time.Minute).Add(time.Minute+time.Second))
}

// openSpoolWhere returns the spool file of id, relative to the spool directory, as a new
// connection gives it.
func openSpoolWhere(t *testing.T, s *Site, id string) string {
	t.Helper()
	c := s.Stranger(t)
	defer c.Close()
	c.ExpectCmd(223, "STAT %s", id)
	code, line := c.Cmd("WHEREIS %s REL", id)
	_, line, _ = strings.Cut(line, " in ")
	file, _, ok := strings.Cut(line, " ")
	if code == 503 { // compressed
		return ""
	}
	if code != 223 || !ok {
		t.Fatalf("WHEREIS %s REL on a new connection: %d %q", id, code, line)
	}
	return file
}

// openSpoolLog returns the lines of the general log that contain text, by the pid of the process
// that wrote them.
func openSpoolLog(s *Site, text string) map[string][]string {
	pid := regexp.MustCompile(` diablo\[(\d+)\]: `)
	lines := map[string][]string{}
	for _, l := range strings.Split(generalLog(s), "\n") {
		if m := pid.FindStringSubmatch(l); m != nil && strings.Contains(l, text) {
			lines[m[1]] = append(lines[m[1]], l)
		}
	}
	return lines
}

// openSpoolUnknown checks that exactly one process, the one of the test's old connection, has
// logged that it does not know the spool object 01, and has done so once, and that nothing is
// said about a damaged article. It returns the pid.
func openSpoolUnknown(t *testing.T, s *Site) (pid string) {
	t.Helper()
	lines := openSpoolLog(s, "its spool object 01 is not in the dspool.ctl this connection has loaded")
	for p, l := range lines {
		if pid = p; len(l) != 1 {
			t.Errorf("logged %d times, want once:\n%s", len(l), strings.Join(l, "\n"))
		}
	}
	if len(lines) != 1 {
		t.Errorf("%d processes say that spool object 01 is not in dspool.ctl, want 1", len(lines))
	}
	if strings.Contains(generalLog(s), "corrupt spool entry") {
		t.Errorf("the log says that the article is damaged")
	}
	return pid
}

// openSpoolBlock sends cmd with id and returns the status line and the lines of the article. A
// reply without the article is an error.
func openSpoolBlock(t *testing.T, c *client.Conn, who, cmd, id string) (string, []string) {
	t.Helper()
	code, line := c.Cmd("%s %s", cmd, id)
	if code != 220 && code != 221 && code != 222 {
		t.Errorf("%s: %s %s: %q", who, cmd, id, line)
		return line, nil
	}
	return line, c.ReadDotLines()
}

// TestSpoolCtlNewObjectOpenConnection: spool objects are added to dspool.ctl and used while
// connections are open. Each of them gets an article stored there later, whichever command it
// asks with first (ARTICLE, HEAD, BODY, STAT, WHEREIS), also a compressed one and a header-only
// one, and so do the clients of a dreaderd that keeps its connection to the feeder open, over NNTP
// and with localspool=. A connection that feeds stores in the old spool object until it is asked
// for such an article and in the new one after that, and loses nothing in between. Fails before
// the fix: 430 for all of them (STAT 223, WHEREIS 503), and the feeding connection goes on with
// the old spool object.
func TestSpoolCtlNewObjectOpenConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for diablo's once-a-minute dspool.ctl check")
	}
	t.Parallel()
	s, dir := openSpoolSite(t, DefaultSpoolCtl, "%s/dspool.ctl")
	idA := lsStore(t, s, newArticle(msgID(t), "e2e.test", "before the change", "body A"))[0]

	readers := map[string]*Site{}
	proxies := map[string]*lsProxy{}
	conns := map[string]int{}
	for name, localspool := range map[string]string{"dreaderd": "", "dreaderd with localspool=": dir} {
		r, px := lsReader(t, s, localspool, nil, "")
		c := r.Reader(t)
		openSpoolBlock(t, c, name, "ARTICLE", idA)
		c.Close()
		readers[name], proxies[name] = r, px
	}
	cmds := []string{"ARTICLE", "HEAD", "BODY", "STAT", "WHEREIS", "WHEREIS REL", "compressed", "header-only"}
	old := map[string]*client.Conn{}
	for _, cmd := range cmds {
		old[cmd] = s.Stranger(t)
		old[cmd].ExpectCmd(223, "STAT %s", idA)
	}
	feeder := s.Peer(t) // with a spool file of spool object 00 open
	feeder.ExpectCmd(335, "IHAVE %s", "<before."+idA[1:])
	feeder.MustSend(client.Stuff(newArticle("<before."+idA[1:], "e2e.test", "from the old connection", "body")))
	feeder.ExpectStatus(235, "IHAVE over the old connection before the change")

	time.Sleep(500 * time.Millisecond)
	for name, px := range proxies {
		conns[name] = px.count("mode") // sent once over each new connection
	}
	openSpoolCtl(t, s, openSpoolCtlNew)
	var idB string
	for deadline := time.Now().Add(75 * time.Second); ; time.Sleep(2 * time.Second) {
		// each time a new connection, which has what the main process has loaded by then
		idB = lsStore(t, s, newArticle(msgID(t), "e2e.test", "after the change", "line one", "body B"))[0]
		if d, _ := filepath.Glob(filepath.Join(dir, "P.01", "D.*")); len(d) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("setup: the main process has not loaded the new dspool.ctl")
		}
	}
	idZ := lsStore(t, s, newArticle(msgID(t), "e2e.zip", "compressed", strings.Repeat("zip ", 200), "body Z"))[0]
	if d, _ := filepath.Glob(filepath.Join(dir, "P.zip", "N.0[01]", "D.*", "B.*")); len(d) != 1 {
		t.Fatalf("setup: spool files of spool object 02: %q, want one", d)
	}
	idH := msgID(t)
	p := s.Peer(t)
	p.ExpectCmd(250, "MODE HEADFEED")
	p.ExpectCmd(335, "IHAVE %s", idH)
	p.MustSend(client.Stuff(slices.Insert(newArticle(idH, "e2e.test", "header-only"), 1, "Bytes: 1000")))
	p.ExpectStatus(235, "IHAVE header-only")
	p.ExpectCmd(205, "QUIT")

	fresh := s.Stranger(t) // what the others have to say
	for _, cmd := range cmds {
		c, who := old[cmd], "the connection from before the change"
		switch cmd {
		case "ARTICLE", "HEAD", "BODY":
			wantLine, want := openSpoolBlock(t, fresh, "a new connection", cmd, idB)
			if line, got := openSpoolBlock(t, c, who, cmd, idB); line != wantLine || !slices.Equal(got, want) {
				t.Errorf("%s: %s: %q\n%q\nwant as on a new connection: %q\n%q", who, cmd, line, got, wantLine, want)
			}
		case "STAT", "WHEREIS", "WHEREIS REL":
			verb, arg, _ := strings.Cut(cmd, " ")
			code, want := fresh.Cmd("%s %s %s", verb, idB, arg)
			if code != 223 || verb == "WHEREIS" && !strings.Contains(want, "P.01/D.") {
				t.Fatalf("a new connection: %s %s: %q", cmd, idB, want)
			}
			if _, got := c.Cmd("%s %s %s", verb, idB, arg); got != want {
				t.Errorf("%s: %s: %q, want %q", who, cmd, got, want)
			}
		case "compressed":
			_, want := openSpoolBlock(t, fresh, "a new connection", "ARTICLE", idZ)
			if _, got := openSpoolBlock(t, c, who, "ARTICLE", idZ); !slices.Equal(got, want) {
				t.Errorf("%s: the compressed article is %q, want %q", who, got, want)
			}
			if code, line := c.Cmd("WHEREIS %s", idZ); code != 503 || !strings.Contains(line, "compressed") {
				t.Errorf("%s: WHEREIS of the compressed article: %q, want 503 and why", who, line)
			}
		case "header-only":
			if _, got := openSpoolBlock(t, c, who, "HEAD", idH); headerValue(got, "Message-ID") != idH {
				t.Errorf("%s: HEAD of the header-only article: %q", who, got)
			}
			c.ExpectCmd(430, "ARTICLE %s", idH)
		}
		c.ExpectCmd(223, "STAT %s", idA)
		c.ExpectCmd(205, "QUIT")
	}

	for name, r := range readers {
		c := r.Reader(t)
		for _, id := range []string{idB, idZ, idA} {
			if _, got := openSpoolBlock(t, c, name, "ARTICLE", id); got != nil && headerValue(got, "Message-ID") != id {
				t.Errorf("%s: ARTICLE %s: %q", name, id, got)
			}
		}
		c.Close()
		if n := proxies[name].count("mode"); n != conns[name] {
			t.Errorf("setup: %s has made %d new connections to the feeder, want 0", name, n-conns[name])
		}
	}
	if n := proxies["dreaderd with localspool="].count("article"); n != 1 {
		t.Errorf("the dreaderd with localspool= has sent %d ARTICLE, want 1 (the compressed one)", n)
	}

	// In one piece, as a streaming peer sends it: an article, the question for one in the new
	// spool object, another article.
	id1, id2 := msgID(t), msgID(t)
	var body1 []string
	for range 5000 {
		body1 = append(body1, "a line of the article before the question")
	}
	feeder.MustSend("TAKETHIS " + id1 + "\r\n" + client.Stuff(newArticle(id1, "e2e.test", "one", body1...)) +
		"ARTICLE " + idB + "\r\n" +
		"TAKETHIS " + id2 + "\r\n" + client.Stuff(newArticle(id2, "e2e.test", "two", "body two")) +
		"STAT " + id2 + "\r\n")
	feeder.ExpectStatus(239, "TAKETHIS before the question")
	if code, line, err := feeder.ReadStatus(); err != nil || code != 220 {
		t.Errorf("the old feeding connection: ARTICLE %s: %q %v", idB, line, err)
	} else {
		feeder.ReadDotLines()
	}
	feeder.ExpectStatus(239, "TAKETHIS after the question")
	feeder.ExpectStatus(223, "STAT of the second article")
	for id, want := range map[string]struct {
		dir  string
		last string
	}{id1: {"D.", body1[0]}, id2: {"P.01/", "body two"}} {
		if file := openSpoolWhere(t, s, id); !strings.HasPrefix(file, want.dir) {
			t.Errorf("the old feeding connection has stored %s in %q, want %s...", id, file, want.dir)
		}
		for who, c := range map[string]*client.Conn{"a new connection": fresh, "the old feeding connection": feeder} {
			if _, got := openSpoolBlock(t, c, who, "ARTICLE", id); len(got) == 0 || got[len(got)-1] != want.last {
				t.Errorf("%s: ARTICLE %s has %d lines and does not end with %q", who, id, len(got), want.last)
			}
		}
	}
	if n := len(openSpoolLog(s, "its spool object")); n != 0 {
		t.Errorf("%d processes did not know a spool object", n)
	}
}

// openSpoolRemoved returns a running site whose history has the article idB in spool object 01,
// which is no longer in dspool.ctl, and idA in spool object 00.
func openSpoolRemoved(t *testing.T, dspoolctl string) (s *Site, idA, idB string) {
	t.Helper()
	s, _ = openSpoolSite(t, openSpoolCtlNew, dspoolctl)
	idB = lsStore(t, s, newArticle(msgID(t), "e2e.test", "in spool object 01", "body B"))[0]
	s.shutdown(t)
	openSpoolCtl(t, s, DefaultSpoolCtl)
	rebuildStart(t, s)
	idA = lsStore(t, s, newArticle(msgID(t), "e2e.test", "in spool object 00", "body A"))[0]
	return s, idA, idB
}

// TestSpoolCtlObjectNotThere: an article in a spool object that is not in dspool.ctl (any more) is
// not found: ARTICLE, HEAD, BODY and STAT say 430, WHEREIS says 503 with the reason. The log names
// the spool object, once. The connection does not look at dspool.ctl for each request, only once a
// minute: with the file gone it logs that it cannot open it once for 20 requests. Fails before the
// fix: STAT says 223, and the log says "corrupt spool entry for /dev/null".
func TestSpoolCtlObjectNotThere(t *testing.T) {
	t.Parallel()
	s, idA, idB := openSpoolRemoved(t, "%s/dspool.ctl")
	c := s.Stranger(t)
	for _, cmd := range []string{"ARTICLE", "HEAD", "BODY", "STAT"} {
		if code, line := c.Cmd("%s %s", cmd, idB); code != 430 {
			t.Errorf("%s: %q, want 430", cmd, line)
			if code != 223 {
				c.ReadDotLines()
			}
		}
	}
	for _, arg := range []string{"", " REL"} {
		if code, line := c.Cmd("WHEREIS %s%s", idB, arg); code != 503 || !strings.Contains(line, "its spool object is not in dspool.ctl") {
			t.Errorf("WHEREIS%s: %q, want 503 and why", arg, line)
		}
	}
	c.ExpectCmd(223, "STAT %s", idA)
	pid := openSpoolUnknown(t, s)
	if testing.Short() || t.Failed() {
		return // the rest waits for the next minute
	}

	ctl := filepath.Join(s.Dir, "dspool.ctl")
	if err := os.Rename(ctl, ctl+".away"); err != nil {
		t.Fatal(err)
	}
	openSpoolNextMinute(t)
	start := time.Now()
	for range 20 {
		c.ExpectCmd(430, "ARTICLE %s", idB)
	}
	minutes := int(time.Now().Truncate(time.Minute).Sub(start.Truncate(time.Minute))/time.Minute) + 1
	if l := openSpoolLog(s, "cannot open")[pid]; len(l) != minutes {
		t.Errorf("20 requests in %d minute(s): the connection has looked at dspool.ctl %d times:\n%s", minutes, len(l), strings.Join(l, "\n"))
	}
	c.ExpectCmd(223, "STAT %s", idA)
	openSpoolUnknown(t, s)
	if err := os.Rename(ctl+".away", ctl); err != nil {
		t.Fatal(err)
	}
}

// TestSpoolCtlFaultyOpenConnection: dspool.ctl has an error when an open connection wants to load
// it again. The connection goes on with what it has: it says 430 for the article in the spool
// object it does not know, logs the refusal once for 20 requests, and still stores and serves
// articles in the old spool object. When the file is corrected, it loads it, serves the article and
// stores in the new spool object. Fails before the fix: 430 also after that.
func TestSpoolCtlFaultyOpenConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for two of diablo's once-a-minute dspool.ctl checks")
	}
	t.Parallel()
	s, idA, idB := openSpoolRemoved(t, "%s/dspool.ctl")
	c := s.Peer(t)
	c.ExpectCmd(223, "STAT %s", idA)
	openSpoolCtl(t, s, openSpoolCtlNew+"spooool 03\n    minfree 1m\nend\n")
	openSpoolNextMinute(t)
	start := time.Now()
	for range 20 {
		c.ExpectCmd(430, "ARTICLE %s", idB)
	}
	minutes := int(time.Now().Truncate(time.Minute).Sub(start.Truncate(time.Minute))/time.Minute) + 1
	pid := openSpoolUnknown(t, s)
	if l := openSpoolLog(s, "keeping the old spool configuration")[pid]; len(l) < 1 || len(l) > minutes {
		t.Errorf("20 requests in %d minute(s): the connection has logged %d refusals of the file:\n%s", minutes, len(l), strings.Join(l, "\n"))
	}
	id := feedQueueArticle(t, c)
	openSpoolBlock(t, c, "the open connection", "ARTICLE", id)
	openSpoolBlock(t, c, "the open connection", "ARTICLE", idA)
	if file := openSpoolWhere(t, s, id); !strings.HasPrefix(file, "D.") {
		t.Errorf("with the faulty dspool.ctl the connection has stored in %q, want spool object 00", file)
	}

	openSpoolCtl(t, s, openSpoolCtlNew)
	openSpoolNextMinute(t)
	openSpoolBlock(t, c, "the open connection, with the corrected dspool.ctl", "ARTICLE", idB)
	id = feedQueueArticle(t, c)
	if file := openSpoolWhere(t, s, id); !strings.HasPrefix(file, "P.01/") {
		t.Errorf("with the corrected dspool.ctl the connection has stored in %q, want spool object 01", file)
	}
	openSpoolBlock(t, c, "the open connection", "ARTICLE", id)
	select {
	case <-s.Proc.Done():
		t.Error("diablo has ended")
	default:
	}
}

// TestSpoolCtlRelativePathOpenConnection: path_dspoolctl is relative, so it counts from the spool
// directory, where diablo starts. A connection that has stored and served an article stands in the
// directory of that article; it still finds the changed dspool.ctl, serves the article in the spool
// object that was added, and stores there. Without the way back to the spool directory it logs
// "cannot open" and says 430.
func TestSpoolCtlRelativePathOpenConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for diablo's once-a-minute dspool.ctl check")
	}
	t.Parallel()
	s, _, idB := openSpoolRemoved(t, "../../dspool.ctl")
	c := s.Peer(t)
	id := feedQueueArticle(t, c)
	openSpoolBlock(t, c, "the open connection", "ARTICLE", id)
	openSpoolCtl(t, s, openSpoolCtlNew)
	openSpoolNextMinute(t)
	openSpoolBlock(t, c, "the open connection, with spool object 01 added", "ARTICLE", idB)
	openSpoolBlock(t, c, "the open connection", "ARTICLE", id)
	id = feedQueueArticle(t, c)
	if file := openSpoolWhere(t, s, id); !strings.HasPrefix(file, "P.01/") {
		t.Errorf("the connection has stored in %q, want spool object 01", file)
	}
	openSpoolBlock(t, c, "the open connection", "ARTICLE", id)
	if n := len(openSpoolLog(s, "cannot open")); n != 0 {
		t.Errorf("%d processes could not open dspool.ctl", n)
	}
}

// TestSpoolCtlSpooldirsMadeAtOnce: 24 programs load a dspool.ctl at the same moment whose new
// spool objects have spooldirs, as the open connections of a feeder can. The N.xx directories are
// not there yet, and each program makes those it does not find. All of them load the file. Fails
// before the fix: most stop with "Unable to create spooldir N.xx on ...: File exists", when
// another one has made the directory in between.
func TestSpoolCtlSpooldirsMadeAtOnce(t *testing.T) {
	s, _ := openSpoolSite(t, DefaultSpoolCtl, "%s/dspool.ctl")
	id := lsStore(t, s, newArticle(msgID(t), "e2e.test", "spooldirs", "body"))[0]
	ctl := DefaultSpoolCtl
	for round := range 3 {
		for i := range 4 { // 1024 directories each time
			n := 10*(round+1) + i
			if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", fmt.Sprintf("P.%02d", n)), 0o755); err != nil {
				t.Fatal(err)
			}
			ctl += fmt.Sprintf("spool %02d\n    minfree 1m\n    spooldirs 256\nend\n", n)
		}
		openSpoolCtl(t, s, ctl)
		var wg sync.WaitGroup
		for range 24 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if out, err := s.TryRun("dilookup", id); err != nil {
					t.Errorf("round %d: dilookup: %v\n%s", round, err, out)
				}
			}()
		}
		wg.Wait()
	}
	if n := strings.Count(generalLog(s), "Unable to create spooldir"); n != 0 {
		t.Errorf("%d times \"Unable to create spooldir\" in the log", n)
	}
}
