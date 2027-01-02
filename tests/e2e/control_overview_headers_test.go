package e2e

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// D-763: dreaderd put the whole of a control message into its overview record, and it reads no
// record over 512 KiB, so a large one had a number but OVER, HEAD and STAT did not find it. The
// record has the headers only, as that of any other article.

// sizedCheckgroups is a checkgroups for e2e.* that makes e2e.new, of size octets with its line
// ends; the lines that fill it are groups outside its scope.
func sizedCheckgroups(t *testing.T, size int) []string {
	t.Helper()
	art := cgControlArticle(t, "checkgroups e2e", "e2e.test\tTest.", "e2e.new\tNew.")
	n := 0
	for _, l := range art {
		n += len(l) + 2
	}
	for i := 0; size-n > 200; i++ {
		l := fmt.Sprintf("alt.pad.g%07d\tx", i)
		art = append(art, l)
		n += len(l) + 2
	}
	return append(art, "alt.last\t"+strings.Repeat("x", size-n-len("alt.last\t\r\n")))
}

// feedReply feeds art on p by IHAVE or TAKETHIS, and gives the reply.
func feedReply(t *testing.T, p *client.Conn, cmd, id string, art []string) string {
	t.Helper()
	if cmd == "IHAVE" {
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
	} else {
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
	}
	_, line, err := p.ReadStatus()
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return line
}

// oneLine sends cmd, which must answer want, and gives the one line of the list.
func oneLine(t *testing.T, c *client.Conn, want int, cmd string) string {
	t.Helper()
	c.ExpectCmd(want, "%s", cmd)
	l := c.ReadDotLines()
	if len(l) != 1 {
		t.Errorf("%s: %d lines, want 1", cmd, len(l))
		return ""
	}
	return l[0]
}

// servedHeader: l is a line of head as dreaderd serves it, which puts its own name before the Path.
func servedHeader(head []string, l string) bool {
	return containsLine(head, l) || strings.HasPrefix(l, "Path: ") && strings.HasSuffix(l, "!"+headerValue(head, "Path"))
}

// wantControlArticle: article 1 of group is art, by every command that reads its overview record.
func wantControlArticle(t *testing.T, s *Site, group string, art []string) {
	t.Helper()
	head, body := splitArticle(art)
	id := headerValue(head, "Message-ID")
	size := 0
	for _, l := range art {
		size += len(l) + 2
	}
	c := s.Reader(t)
	defer c.Close()
	c.Deadline = time.Minute
	waitCount(t, c, group, 1)
	xref := " " + group + ":1"
	bytes, lines := strconv.Itoa(size+1), strconv.Itoa(len(body))
	for _, cmd := range []string{"OVER 1", "XOVER 1-"} {
		f := strings.Split(oneLine(t, c, 224, cmd), "\t")
		if len(f) < 9 || f[0] != "1" || f[4] != id || f[6] != bytes || f[7] != lines || !strings.HasPrefix(f[8], "Xref: ") || !strings.HasSuffix(f[8], xref) {
			t.Errorf("%s: %q, want article 1, %s, %s bytes, %s lines and an Xref with%s", cmd, f, id, bytes, lines, xref)
		}
	}
	for _, q := range []struct {
		code      int
		cmd, want string
	}{
		{225, "HDR :bytes 1", "1 " + bytes},
		{225, "HDR :lines 1", "1 " + lines},
		{225, "HDR Message-ID 1", "1 " + id},
		{221, "XPAT Message-ID 1- *e2e*", "1 " + id},
		{211, "LISTGROUP " + group, "1"},
	} {
		if got := oneLine(t, c, q.code, q.cmd); got != q.want {
			t.Errorf("%s: %q, want %q", q.cmd, got, q.want)
		}
	}
	c.ExpectCmd(221, "XPAT Subject 1- *alt.pad*")
	if l := c.ReadDotLines(); len(l) != 0 {
		t.Errorf("XPAT for a text of the body: %q", l)
	}
	if line := c.ExpectCmd(223, "STAT 1"); !strings.Contains(line, id) {
		t.Errorf("STAT 1: %q, want %s", line, id)
	}
	checkHead := func(cmd string, got []string) {
		t.Helper()
		n := 0
		for _, l := range got {
			if strings.HasPrefix(l, "Xref: ") && strings.HasSuffix(l, xref) {
				n++
			} else if !servedHeader(head, l) {
				t.Errorf("%s: a line %.80q that is not in the header", cmd, l)
			}
		}
		if n != 1 || len(got) != len(head)+1 {
			t.Errorf("%s: %d header lines, %d of them the Xref, want %d and 1", cmd, len(got), n, len(head)+1)
		}
	}
	c.ExpectCmd(221, "HEAD 1")
	checkHead("HEAD 1", c.ReadDotLines())
	c.ExpectCmd(220, "ARTICLE 1")
	gotHead, gotBody := splitArticle(c.ReadDotLines())
	checkHead("ARTICLE 1", gotHead)
	if strings.Join(gotBody, "\n") != strings.Join(body, "\n") {
		t.Errorf("ARTICLE 1: %d body lines, not the %d that were sent", len(gotBody), len(body))
	}
	out := s.Run(t, "dreadover", "-v", group+":1")
	if !strings.Contains(out, "Message-ID: "+id) || strings.Contains(out, body[0]) {
		t.Errorf("dreadover -v shows no Message-ID, or a part of the body: %.1500s", out)
	}
}

// TestReaderControlOverviewSize: a checkgroups below, at and above 512 KiB with three settings of
// readermaxartsize. One that is taken is listed and read by its number, with the size and the
// lines of the whole article, and carried out once. One over the limit is refused, uses no number
// and is not carried out.
func TestReaderControlOverviewSize(t *testing.T) {
	for _, max := range []string{"", "10m", "0"} {
		for _, size := range []int{300 << 10, 512 << 10, 512<<10 + 1, 2 << 20} {
			for _, cmd := range []string{"IHAVE", "TAKETHIS"} {
				if cmd == "TAKETHIS" && size != 512<<10+1 {
					continue
				}
				t.Run(fmt.Sprintf("%s/%d/%s", or(max, "default"), size, cmd), func(t *testing.T) {
					st, spool := spoolStore(t)
					conf := map[string]string{}
					if max != "" {
						conf["readermaxartsize"] = max
					}
					s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "control.checkgroups"}, Config: conf,
						Files: map[string]string{"dcontrol.ctl": cgLogLine + "checkgroups:*:e2e.*:doit\n" + cgGroupLines}})
					runs := func() int {
						b, _ := os.ReadFile(filepath.Join(s.Dir, "log", "cg.log"))
						return strings.Count(string(b), ">> processing completed ok")
					}
					art := sizedCheckgroups(t, size)
					head, body := splitArticle(art)
					id := headerValue(head, "Message-ID")
					st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
					p := s.dialFrom(t, PeerIP)
					p.Deadline = time.Minute
					taken := max != "" || size <= 512<<10
					want := map[bool]map[string]string{
						true:  {"IHAVE": "235", "TAKETHIS": "239 " + id},
						false: {"IHAVE": "437 Rejected, too big", "TAKETHIS": "439 " + id + " too big"},
					}[taken][cmd]
					if got := feedReply(t, p, cmd, id, art); got != want {
						t.Fatalf("%s: %q, want %q", cmd, got, want)
					}
					next, done := 1, 0
					if taken {
						next, done = 2, 1
						testkit.WaitFor(t, testkit.Deadline(), "the checkgroups in the control log", func() bool { return runs() > 0 })
						wantControlArticle(t, s, "control.checkgroups", art)
					}
					if _, made := cgActive(t, s)["e2e.new"]; made != taken {
						t.Errorf("e2e.new is there: %v, want %v", made, taken)
					}
					// the next article of the connection gets the next number
					a := cgControlArticle(t, "checkgroups e2e", "e2e.test\tTest.", "e2e.new\tNew.")
					aid := headerValue(a, "Message-ID")
					if got := feedReply(t, p, "IHAVE", aid, a); got != "235" {
						t.Errorf("the next article: %q", got)
					}
					c := s.Reader(t)
					waitCount(t, c, "control.checkgroups", next)
					if line := c.ExpectCmd(223, "STAT %d", next); !strings.Contains(line, aid) {
						t.Errorf("STAT %d: %q, want %s", next, line, aid)
					}
					testkit.WaitFor(t, testkit.Deadline(), "the next checkgroups in the control log", func() bool { return runs() > done })
					if n := runs(); n != done+1 {
						t.Errorf("the control log has %d messages that were carried out, want %d", n, done+1)
					}
				})
			}
		}
	}
}

// TestReaderControlOverviewForms: the record of a newgroup whose header ends with a bare LF, that
// has no body or no blank line, or that comes by a header-only feed. Each is listed with its Xref
// and carried out. The description is taken from the body, so it also shows that the message is
// carried out whole. With a write error the message gets 400 and is not
// carried out (D-786); it is, whole, when it is offered again after the repair.
func TestReaderControlOverviewForms(t *testing.T) {
	const descr = "For your newsgroups file:\r\ne2e.fresh\tA fresh group.\r\n"
	for _, tc := range []struct {
		name, sep, body, mode string
		lines                 string
		block                 bool
	}{
		{"body", "\r\n", descr, "", "2", false},
		{"bare LF after the header", "\n", descr, "", "2", false},
		{"bare LF in the body", "\r\n", "first\n\n" + descr + "last\r\n", "", "5", false},
		{"no body", "\r\n", "", "", "0", false},
		{"no blank line", "", "", "", "0", false},
		{"header-only feed", "\r\n", "", "MODE HEADFEED", "7", false},
		{"headfeed, whole", "\r\n", descr, "MODE HEADFEED", "7", false},
		{"write error", "\r\n", descr, "", "2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "control.newgroup"},
				Files: map[string]string{"dcontrol.ctl": "newgroup:*:*:doit\n"}})
			var blocked string
			if tc.block {
				f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "control.newgroup"))
				path := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), strings.Replace(f[0], "over.0.", "data.0.", 1))
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				blocked = path
			}
			head, _ := splitArticle(controlArticle(t, "newgroup e2e.fresh"))
			id := headerValue(head, "Message-ID")
			p := s.dialFrom(t, PeerIP)
			if tc.mode != "" {
				p.ExpectCmd(250, "%s", tc.mode)
				head = append(head, "Bytes: 700 7")
			}
			send := func() {
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(strings.Join(head, "\r\n") + "\r\n" + tc.sep + tc.body + ".\r\n")
			}
			send()
			want := map[bool]string{false: "235", true: "400 Error writing data"}[tc.block]
			if _, line, err := p.ReadStatus(); err != nil || line != want {
				t.Fatalf("IHAVE: %q %v, want %q", line, err, want)
			}
			if tc.block {
				time.Sleep(200 * time.Millisecond)
				if kpFields(t, s, "e2e.fresh") != nil {
					t.Error("e2e.fresh was made although the message got 400")
				}
				if err := os.Remove(blocked); err != nil {
					t.Fatal(err)
				}
				p = s.dialFrom(t, PeerIP)
				send()
				p.ExpectStatus(235, "IHAVE after the repair")
			}
			testkit.WaitFor(t, testkit.Deadline(), "the new group e2e.fresh", func() bool { return kpFields(t, s, "e2e.fresh") != nil })
			if strings.Contains(tc.body, "A fresh group.") {
				testkit.WaitFor(t, testkit.Deadline(), "the description of e2e.fresh", func() bool { return strings.Contains(kpFields(t, s, "e2e.fresh")["GD"], "fresh") })
			}
			c := s.Reader(t)
			waitCount(t, c, "control.newgroup", 1)
			f := strings.Split(oneLine(t, c, 224, "OVER 1"), "\t")
			if len(f) < 9 || f[4] != id || f[7] != tc.lines || !strings.HasSuffix(f[8], " control.newgroup:1") {
				t.Errorf("OVER 1: %q, want %s, %s lines and an Xref", f, id, tc.lines)
			}
			c.ExpectCmd(221, "HEAD 1")
			for _, l := range c.ReadDotLines() {
				if !strings.HasPrefix(l, "Xref: ") && !servedHeader(head, l) {
					t.Errorf("HEAD 1: a line %q that is not in the header", l)
				}
			}
			if out := s.Run(t, "dreadover", "-v", "control.newgroup:1"); !strings.Contains(out, id) || strings.Contains(out, "fresh group") {
				t.Errorf("dreadover -v shows no Message-ID, or the body:\n%s", out)
			}
		})
	}
}

// TestReaderControlOverviewCancel: a checkgroups of 600 KiB can be cancelled with its Cancel-Key
// (readercanlock require-auth), and not with a wrong one. Without its record dreaderd could not
// read its Cancel-Lock.
func TestReaderControlOverviewCancel(t *testing.T) {
	skipWithoutCanLock(t)
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "control.checkgroups", "control.cancel"},
		Config: map[string]string{"readermaxartsize": "10m", "readercanlock": "require-auth"},
		Files:  map[string]string{"dcontrol.ctl": "cancel:*:*:doit\ncheckgroups:*:e2e.*:doit\n" + cgGroupLines}})
	art := sizedCheckgroups(t, 600<<10)
	id := headerValue(art, "Message-ID")
	art = withHeaders(art, "Cancel-Lock: sha256:"+canLock(sha256.New, canKey(sha256.New, adminSecret, "", id)))
	p := s.dialFrom(t, PeerIP)
	p.Deadline = time.Minute
	if got := feedReply(t, p, "IHAVE", id, art); got != "235" {
		t.Fatalf("IHAVE of the checkgroups: %q", got)
	}
	c := s.Reader(t)
	waitCount(t, c, "control.checkgroups", 1)
	c.ExpectCmd(223, "STAT 1")
	for i, secret := range []string{"wrong-secret", adminSecret} {
		a := cancelArticle(t, id, "control.checkgroups", "Cancel-Key: sha256:"+canKey(sha256.New, secret, "", id))
		if got := feedReply(t, p, "IHAVE", headerValue(a, "Message-ID"), a); got != "235" {
			t.Fatalf("IHAVE of the cancel: %q", got)
		}
		c.ExpectCmd(211, "GROUP control.checkgroups")
		want := 223 + 200*i
		if code, line := c.Cmd("STAT 1"); code != want {
			t.Errorf("STAT 1 after the cancel with %q: %q, want %d", secret, line, want)
		}
	}
}
