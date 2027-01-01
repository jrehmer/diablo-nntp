package e2e

// D-385, fourth point: a Message-ID of 250 octets with its angle brackets, the most that RFC 5536
// 3.1.3 and RFC 3977 3.6 allow, is taken everywhere; one of 251 is refused.

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// longID is a new Message-ID of n octets.
func longID(t *testing.T, n int) string {
	t.Helper()
	id := msgID(t)
	return "<" + strings.Repeat("x", n-len(id)) + id[1:]
}

// TestMessageID250: articles with a Message-ID of 250 octets on their way through a feeder and a
// reader (real diablo and dreaderd; the reader fetches the articles from the feeder and posts to it).
//   - feeder: one comes in by IHAVE (235), one by CHECK and TAKETHIS (238, 239), one by a POST at the
//     reader (240); offered again they are duplicates (435, 438); STAT, HEAD and ARTICLE give them;
//   - dnewslink sends one to the reader by IHAVE and two by CHECK and TAKETHIS;
//   - reader: OVER lists all three; STAT, HEAD and ARTICLE give each one, by Message-ID and by
//     number; a cancel message removes one, the others stay;
//   - 251 octets: IHAVE 435, CHECK 438, TAKETHIS 501, POST 441, STAT 430, as before.
func TestMessageID250(t *testing.T) {
	const label = "reader"
	feeder := NewSite(t, SiteOptions{Newsfeeds: DefaultNewsfeeds + "label " + label + `
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    addgroup *
end
`})
	_, fport, _ := net.SplitHostPort(feeder.Addr)
	r := NewReaderSite(t, ReaderOptions{
		SpoolAddr: feeder.Addr,
		Config:    map[string]string{"readercache": "on", "readercanlock": "all"},
		Files: map[string]string{
			"dserver.hosts": "127.0.0.1\ts1p" + fport + "\n127.0.0.1\to1p" + fport + "\n",
			"dcontrol.ctl":  "cancel:*:*:doit,break\n",
		},
	})
	ids := []string{longID(t, 250), longID(t, 250), longID(t, 250)}
	over := longID(t, 251)

	p := feeder.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", ids[0])
	p.MustSend(client.Stuff(newArticle(ids[0], "e2e.test", "by IHAVE", "body of "+ids[0])))
	p.ExpectStatus(235, "IHAVE of 250 octets")
	p.ExpectCmd(238, "CHECK %s", ids[1])
	p.MustSend("TAKETHIS " + ids[1] + "\r\n" + client.Stuff(newArticle(ids[1], "e2e.test", "by TAKETHIS", "body of "+ids[1])))
	p.ExpectStatus(239, "TAKETHIS of 250 octets")
	p.ExpectCmd(435, "IHAVE %s", over)
	p.ExpectCmd(438, "CHECK %s", over)
	p.MustSend("TAKETHIS " + over + "\r\n" + client.Stuff(newArticle(over, "e2e.test", "too long", "body")))
	p.ExpectStatus(501, "TAKETHIS of 251 octets") // and the article is read, not taken for commands

	c := r.Reader(t)
	for id, want := range map[string]int{ids[2]: 240, over: 441} {
		c.ExpectCmd(340, "POST")
		c.MustSend(client.Stuff([]string{"From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test",
			"Subject: by POST", "Message-ID: " + id, "", "body of " + id}))
		c.ExpectStatus(want, fmt.Sprintf("POST of %d octets", len(id)))
	}

	queue := feeder.waitQueue(t, label, 3)
	for _, id := range ids {
		p.ExpectCmd(435, "IHAVE %s", id)
		p.ExpectCmd(438, "CHECK %s", id)
		msgid250Served(t, p, "", id)
	}
	p.ExpectCmd(205, "QUIT")

	_, rport, _ := net.SplitHostPort(r.Addr)
	feeder.WriteFile(t, "dqueue/one", queue[0]+"\n")
	feeder.WriteFile(t, "dqueue/two", strings.Join(queue[1:], "\n")+"\n")
	feeder.Run(t, "dnewslink", "-b", "one", "-h", "127.0.0.1", "-P", rport, "-B", PeerIP, "-i") // IHAVE
	feeder.Run(t, "dnewslink", "-b", "two", "-h", "127.0.0.1", "-P", rport, "-B", PeerIP)
	waitCount(t, c, "e2e.test", 3)
	listed, _ := readerIds(t, c, "e2e.test")
	if !slices.Equal(sorted(listed), sorted(ids)) {
		t.Fatalf("XOVER 1- lists %q, want %q", listed, ids)
	}
	for i, id := range listed {
		msgid250Served(t, c, "", id)
		msgid250Served(t, c, fmt.Sprint(i+1), id)
		if code, line := c.Cmd("OVER %s", id); code != 224 {
			t.Errorf("OVER %s: %s, want 224", id, line)
		} else if l := c.ReadDotLines(); len(l) != 1 || !strings.Contains(l[0], "\t"+id+"\t") {
			t.Errorf("OVER %s: %q, want its line", id, l)
		}
	}
	c.ExpectCmd(430, "STAT %s", over)

	p = r.dialFrom(t, PeerIP)
	cancel := cancelArticle(t, listed[1], "e2e.test")
	id := headerValue(cancel, "Message-ID")
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(cancel))
	p.ExpectStatus(235, "IHAVE of the cancel")
	p.ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, testkit.Deadline(), "the cancel of "+listed[1], func() bool { return !present(t, c, 2) })
	if !present(t, c, 1) || !present(t, c, 3) {
		t.Errorf("the cancel of article 2 took article 1 or 3 too")
	}
	c.ExpectCmd(205, "QUIT")
}

// msgid250Served asks c for the article id with STAT, HEAD and ARTICLE, by its number num, or by
// the Message-ID when num is "": each reply must name id, and the article must be that one.
func msgid250Served(t *testing.T, c *client.Conn, num, id string) {
	t.Helper()
	arg := or(num, id)
	for cmd, want := range map[string]int{"STAT": 223, "HEAD": 221, "ARTICLE": 220} {
		code, line := c.Cmd("%s %s", cmd, arg)
		if code != want || !strings.Contains(line, id) {
			t.Errorf("%s %s: %q, want %d with %s", cmd, arg, line, want, id)
		}
		if code == want && cmd != "STAT" {
			l := c.ReadDotLines()
			if headerValue(l, "Message-ID") != id || cmd == "ARTICLE" && l[len(l)-1] != "body of "+id {
				t.Errorf("%s %s: not that article: %q", cmd, arg, l)
			}
		}
	}
}

// TestMessageID250NoCheckOldPeer: dnewslink -I (check off: TAKETHIS without CHECK). Input: a queue file
// with an article of 249 octets, one of 250 and a short one, and a second queue file behind it. The
// article of 250 octets is offered with CHECK, the others are not, and both queue files are done.
//   - a peer that answers as the feeder of 7.0-REL does for 250 octets, 438 with the id to CHECK and
//     501 without it to TAKETHIS: each of the others comes once, and the feed log has the refusal of
//     the CHECK. With a TAKETHIS for the long one the 501 fails the connection, on every run: its
//     line stays, and the second file is not reached.
//   - a peer that wants it: all four come once, in the order of the queue. Without the wait for the
//     reply to the CHECK the short one overtakes it.
func TestMessageID250NoCheckOldPeer(t *testing.T) {
	for _, old := range []bool{true, false} {
		t.Run(map[bool]string{true: "old peer", false: "wanted"}[old], func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true})
			dnlSpool(t, s)
			ids := []string{longID(t, 249), longID(t, 250), msgID(t), msgID(t)}
			long, want := ids[1], ids
			if old {
				want = []string{ids[0], ids[2], ids[3]}
			}
			srv := fakeserver.New(t, fakeserver.Options{Greeting: "200 fake", Handler: fakeserver.LineHandler(
				func(_ *fakeserver.Conn, line string) ([]string, bool) {
					cmd, id, _ := strings.Cut(line, " ")
					switch strings.ToLower(cmd) {
					case "mode":
						return []string{"203 stream ok"}, false
					case "quit":
						return []string{"205 bye"}, true
					case "check":
						if id == long && old {
							return []string{"438 " + id + " Bad Message-ID"}, false
						}
						return []string{"238 " + id}, false
					case "takethis":
						if id == long && old {
							return []string{"501 Syntax error: message-id required"}, false
						}
						return []string{"239 " + id}, false
					}
					return nil, false // a line of an article
				})})
			const entry = "D.00000001/B.0001 %s %d,99\n"
			s.WriteFile(t, "dqueue/out.S00000", fmt.Sprintf(entry+entry+entry, ids[0], 0, long, 100, ids[2], 200))
			s.WriteFile(t, "dqueue/out.S00001", fmt.Sprintf(entry, ids[3], 300))
			out, err := s.TryRun("dnewslink", "-I", "-Aall", "-N", "2", "-S", "0", "-b", "out.S%05d", "-h", "127.0.0.1",
				"-P", strconv.Itoa(srv.Port()), "-t", "20", "-w", "1")
			t.Logf("dnewslink: err=%v\n%s", err, out)
			sent := map[string][]string{}
			for _, l := range srv.Lines() {
				cmd, id, _ := strings.Cut(l, " ")
				sent[strings.ToLower(cmd)] = append(sent[strings.ToLower(cmd)], id)
			}
			if !slices.Equal(sent["check"], []string{long}) || !slices.Equal(sent["takethis"], want) {
				t.Errorf("CHECK for %q, want only %q; TAKETHIS for %q, want %q", sent["check"], long, sent["takethis"], want)
			}
			for _, id := range ids {
				if f := outqFilesWith(t, s, id); f != nil {
					t.Errorf("%s is still in the queue files %q", id, f)
				}
			}
			log, err := os.ReadFile(filepath.Join(s.Dir, "log", "feedlog.127.0.0.1"))
			if err != nil || old && !strings.Contains(string(log), long+" refused stream 438 ") {
				t.Errorf("feed log: %v, want the refusal of the CHECK:\n%s", err, log)
			}
		})
	}
}

// TestMessageID250HistoryRebuild: diloadfromspool -Q -a on a spool with an article of 250 and one
// of 251 octets in a file of the present format, and the same in one of the old format (no spool
// headers): both articles of 250 octets are listed with their Message-ID, the others are not.
func TestMessageID250HistoryRebuild(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	var ids, long []string
	for i := range 2 {
		ids, long = append(ids, longID(t, 250)), append(long, longID(t, 251))
		var arts [][]byte
		for _, id := range []string{long[i], ids[i]} {
			// a TAB before the id: it takes no room from it
			art := rebuildArt(strings.Replace(rebuildText(id), "Message-ID: ", "Message-ID: \t", 1), false)
			if i == 1 {
				art = append([]byte(rebuildText(id, "Lines: 1")), 0)
			}
			arts = append(arts, art)
		}
		rebuildWrite(t, s, fmt.Sprintf("D.%08x/B.000%d", rebuildSlot(), i+1), arts...)
	}
	out, _, _ := rebuildRun(t, s, s.Dir, "-Q", "-a")
	for i := range ids {
		if n := strings.Count(out, "\t"+ids[i]+"\t"); n != 1 {
			t.Errorf("file %d: %s is listed %d times, want once", i+1, ids[i], n)
		}
		if strings.Contains(out, long[i][1:]) {
			t.Errorf("file %d: the article of 251 octets is listed", i+1)
		}
	}
}

// TestMessageID250Nocem: a signed notice, itself with a Message-ID of 250 octets, lists one article
// of 250 octets and one of 251. dnocem -r on a reader hides the first and dnocem -h on a feeder
// expires it (STAT 430); the second is counted as skipped, and the log line names the notice.
func TestMessageID250Nocem(t *testing.T) {
	k := newNocemKeys(t)
	listed, other := longID(t, 250), longID(t, 250)
	text := nocemText(nocemFields{}, listed+" e2e.test", longID(t, 251)+" e2e.test")
	notice := nocemArticle(k.clearsign(t, nocemIssuer, text))
	self := longID(t, 250)
	notice = strings.Replace(notice, headerValue(strings.Split(notice, "\n"), "Message-ID"), self, 1)
	arts := [][]string{newArticle(listed, "e2e.test", "listed", "body"), newArticle(other, "e2e.test", "other", "body")}

	r, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", 2)
	out := mustDnocem(t, r, k, notice, "-r", "-v")
	if !strings.Contains(out, "article "+self+": notice ") || !strings.Contains(out, ": 1 ids, 1 skipped; reader: 1 cancelled ") {
		t.Errorf("dnocem -r: want the notice's Message-ID, 1 id, 1 skipped and 1 cancelled")
	}
	checkGroup(t, c, "e2e.test", map[string]int{listed: 1, other: 2}, map[string]bool{other: true})

	s := NewSite(t, SiteOptions{})
	k.install(t, s, nocemCtl)
	p := s.Peer(t)
	for _, a := range arts {
		p.ExpectCmd(335, "IHAVE %s", headerValue(a, "Message-ID"))
		p.MustSend(client.Stuff(a))
		p.ExpectStatus(235, "IHAVE")
	}
	out = mustDnocem(t, s, k, notice, "-h", "-v")
	if !strings.Contains(out, ": 1 ids, 1 skipped; history: 1 expired, 0 not in history") {
		t.Errorf("dnocem -h: want 1 id, 1 skipped and 1 expired")
	}
	p.ExpectCmd(430, "STAT %s", listed)
	p.ExpectCmd(223, "STAT %s", other)
	p.ExpectCmd(205, "QUIT")
}
