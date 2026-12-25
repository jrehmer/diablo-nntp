package e2e

// Header lines that come with a dot in front.
//
// An article is sent dot-stuffed, and the receiver takes the first dot off each line that has
// one, also when no second dot follows it (RFC 3977 3.1.1). So ".Subject: x" on the wire is the
// line "Subject: x", and a dot and a TAB start a continuation line.
//
// dreaderd passes a post on as it came, still stuffed, and the post server takes the dots off:
// POST refuses a header line that starts with a dot. diablo reads the lines of a fed article
// without their dot, with wireformat off and on. With it on the spool holds a line dot-stuffed as
// it has to be sent: with a dot in front only when the line itself starts with one, so that the
// programs that read the spool find the same header lines.

import (
	"encoding/binary"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// hdotRaw is an article as the bytes on the wire: each line gets CRLF, unless it brings its own
// line end, and no line is dot-stuffed. The terminator is added.
func hdotRaw(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			b.WriteString("\r\n")
		}
	}
	return b.String() + ".\r\n"
}

// hdotPut returns head with lines put in after index at (0: before the first line).
func hdotPut(head []string, at int, lines ...string) []string {
	return slices.Concat(head[:at], lines, head[at:])
}

// hdotEventually polls ok for up to sec seconds.
func hdotEventually(sec int, ok func() bool) bool {
	end := time.Now().Add(time.Duration(sec) * time.Second)
	for !ok() {
		if time.Now().After(end) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
	return true
}

// hdotHead returns the header lines of id at the connection, nil when it is not there. The
// client is strict: a line with one dot in front that is not stuffed fails the test.
func hdotHead(c *client.Conn, id string) []string {
	if code, _ := c.Cmd("HEAD %s", id); code != 221 {
		return nil
	}
	return c.ReadDotLines()
}

// hdotListed: does group at the reader list id?
func hdotListed(t *testing.T, c *client.Conn, group, id string) bool {
	t.Helper()
	if code, _ := c.Cmd("GROUP %s", group); code != 211 {
		return false
	}
	ids, _ := readerIds(t, c, group)
	return hasString(ids, id)
}

// hdotFeeds: PeerIP feeds, 127.0.0.1 (the reader) feeds and gets a header feed. peerExtra goes
// into the label of PeerIP.
func hdotFeeds(peerExtra string) string {
	return GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
` + peerExtra + `end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    headfeed on
    addgroup *
end
`
}

// hdotGroups are the groups (with their status) at the reader, and at a feeder with "active on".
var hdotGroups = map[string]string{"e2e.test": "y", "e2e.other": "y", "e2e.staff": "y",
	"e2e.nopost": "n", "e2e.mod": "m", "control.cancel": "y", "control.newgroup": "y"}

// hdotChain is a real diablo and a dreaderd that posts to it, fetches articles from it and gets
// its header feed (hdotToReader).
func hdotChain(t *testing.T, feeds string, conf map[string]string, access string, files map[string]string) (r, feeder *Site) {
	t.Helper()
	feeder = NewSite(t, SiteOptions{Newsfeeds: feeds, Config: conf, Setup: func(tb testing.TB, s *Site) {
		if conf["active"] != "on" {
			return
		}
		s.WriteFile(tb, "dactive.kp", "")
		for g, st := range hdotGroups {
			s.Run(tb, "dgrpctl", "-s", "newgroup", g, st)
		}
	}})
	_, port, _ := net.SplitHostPort(feeder.Addr)
	all := map[string]string{"dserver.hosts": "127.0.0.1\ts1p" + port + "\n127.0.0.1\to1p" + port + "\n"}
	for k, v := range files {
		all[k] = v
	}
	r = NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Access: access, Groups: []string{},
		Config: map[string]string{"readerdns": "4"}, Files: all})
	for g, st := range hdotGroups {
		r.Run(t, "dgrpctl", "newgroup", g, st)
	}
	return r, feeder
}

// hdotToReader sends the one article diablo has queued for the reader.
func hdotToReader(t *testing.T, r, feeder *Site) {
	t.Helper()
	feeder.waitQueue(t, "reader", 1)
	_, port, _ := net.SplitHostPort(r.Addr)
	feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", port, "-H", "-B", PeerIP)
}

// hdotPost posts raw and returns the reply.
func hdotPost(t *testing.T, s *Site, raw string) (int, string) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(340, "POST")
	c.MustSend(raw)
	c.Deadline = 15 * time.Second
	code, line, err := c.ReadStatus()
	if err != nil {
		t.Fatalf("POST reply: %v", err)
	}
	return code, line
}

// hdotPostAccess: 127.0.0.1 may post to e2e.test only, without approve and controlpost.
const hdotPostAccess = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef only
    group e2e.test
end
readerdef rp
    read yes
    post yes
    postgroups only
    controlpost no
    approve no
end
readerdef feed
    feed yes
end
access 127.0.0.1 rp
access ` + PeerIP + ` feed
`

// hdotRefusal is what POST says about a header line that starts with a dot.
const hdotRefusal = "441 Header line starts with a dot"

// TestPostHeaderDotLine: a post with a header line that starts with a dot gets 441 "Header line
// starts with a dot", wherever the line is in the header and whatever follows the dot, and
// nothing of it reaches the post server (a real diablo). Controls: the plain post (240, and it
// comes back to the reader in e2e.test), and the same headers without the dot, refused for what
// they are. When a post with such a line is taken all the same, the test follows it over the
// feeder back to the reader and says what became of it.
func TestPostHeaderDotLine(t *testing.T) {
	type postCase struct {
		name  string
		ng    string   // Newsgroups:
		at    int      // where lines go in: after that many of From, Newsgroups, Subject, Message-ID
		lines []string // further header lines
		want  string   // the start of the reply
		group string   // a group the post must not be in at the reader ("" none)
		hdr   string   // a header it must not have there ("" none)
	}
	plain := postCase{"control-plain", "e2e.test", 2, nil, "240", "", ""}
	for _, site := range []struct {
		name  string
		conf  map[string]string
		cases []postCase
	}{
		{"feeder", map[string]string{}, []postCase{
			plain,
			{"control-group", "e2e.test,", 2, []string{"\te2e.staff"}, "441 Nonexistent", "e2e.staff", ""},
			{"control-status-n", "e2e.test,", 2, []string{"\te2e.nopost"}, "441 Posting to e2e.nopost", "e2e.nopost", ""},
			{"control-Approved", "e2e.test", 2, []string{"Approved: me@example.invalid"}, "441 You are not", "", "Approved"},
			{"control-Control", "e2e.test", 2, []string{"Control: newgroup e2e.viapost"}, "441 Illegal \"Control\"", "", "Control"},
			{"control-Posting-Host", "e2e.test", 2, []string{"NNTP-Posting-Host: other.example"}, "441 Illegal \"NNTP-Posting-Host\"", "", "NNTP-Posting-Host"},
			{"control-Injection-Info", "e2e.test", 2, []string{"Injection-Info: other.example"}, "441 Injection-Info", "", ""},

			{"group", "e2e.test,", 2, []string{".\te2e.staff"}, hdotRefusal, "e2e.staff", ""},
			{"group-space", "e2e.test,", 2, []string{". e2e.staff"}, hdotRefusal, "e2e.staff", ""},
			{"status-n", "e2e.test,", 2, []string{".\te2e.nopost"}, hdotRefusal, "e2e.nopost", ""},
			{"Approved", "e2e.test", 2, []string{".Approved: me@example.invalid"}, hdotRefusal, "", "Approved"},
			{"mod-Approved", "e2e.test,", 2, []string{".\te2e.mod", ".Approved: me@example.invalid"}, hdotRefusal, "e2e.mod", "Approved"},
			{"Control", "e2e.test", 2, []string{".Control: newgroup e2e.viapost"}, hdotRefusal, "", "Control"},
			{"Posting-Host", "e2e.test", 2, []string{".NNTP-Posting-Host: other.example"}, hdotRefusal, "", "NNTP-Posting-Host"},
			{"Injection-Info", "e2e.test", 2, []string{".Injection-Info: other.example"}, hdotRefusal, "", ""},
			{"Xref", "e2e.test", 2, []string{".Xref: other.example e2e.staff:1"}, hdotRefusal, "", ""},
			// other places and forms
			{"first-line", "e2e.test", 0, []string{".Approved: me@example.invalid"}, hdotRefusal, "", "Approved"},
			{"last-line", "e2e.test", 4, []string{".Approved: me@example.invalid"}, hdotRefusal, "", "Approved"},
			{"after-bare-LF", "e2e.test", 2, []string{"X-Note: a\n", ".Approved: me@example.invalid"}, hdotRefusal, "", "Approved"},
			{"bare-LF", "e2e.test", 2, []string{".Approved: me@example.invalid\n"}, hdotRefusal, "", "Approved"},
			{"after-fold", "e2e.test", 3, []string{"\tof the subject", ".Approved: me@example.invalid"}, hdotRefusal, "", "Approved"},
			{"dot-and-blanks", "e2e.test", 2, []string{". \t "}, hdotRefusal, "", ""},
			{"dot-line", "e2e.test", 2, []string{".."}, hdotRefusal, "", ""},
			{"two-dots", "e2e.test", 2, []string{"..Name: x"}, hdotRefusal, "", ".Name"},
			{"unknown-name", "e2e.test", 2, []string{".X-Note: x"}, hdotRefusal, "", "X-Note"},
		}},
		// the feeder drops an article without Approved: in a moderated group
		{"activedrop", map[string]string{"active": "on", "activedrop": "yes", "xrefhost": PathHost}, []postCase{
			plain,
			{"mod", "e2e.test,", 2, []string{".\te2e.mod"}, hdotRefusal, "e2e.mod", ""},
			{"mod-Approved", "e2e.test,", 2, []string{".\te2e.mod", ".Approved: me@example.invalid"}, hdotRefusal, "e2e.mod", "Approved"},
		}},
	} {
		t.Run(site.name, func(t *testing.T) {
			r, feeder := hdotChain(t, hdotFeeds(""), site.conf, hdotPostAccess,
				map[string]string{"dcontrol.ctl": cgLogLine + "newgroup:*:e2e.*:doit\n"})
			for _, tc := range site.cases {
				t.Run(tc.name, func(t *testing.T) {
					id := msgID(t)
					head := hdotPut([]string{"From: Poster <poster@example.invalid>", "Newsgroups: " + tc.ng,
						"Subject: header dot line", "Message-ID: " + id}, tc.at, tc.lines...)
					_, line := hdotPost(t, r, hdotRaw(append(head, "", "body")...))
					t.Logf("with %q: %q", tc.lines, line)
					if !strings.HasPrefix(line, tc.want) {
						t.Errorf("POST with %q: %q, want %s", tc.lines, line, tc.want)
					}
					p := feeder.Peer(t)
					code, _ := p.Cmd("STAT %s", id)
					p.Close()
					if !strings.HasPrefix(line, "240") {
						if code == 223 {
							t.Errorf("the post was refused, but the feeder has it")
						}
						return
					}
					if code != 223 {
						t.Fatalf("the post was taken, but the feeder does not have it: %d", code)
					}
					hdotToReader(t, r, feeder)
					c := r.Reader(t)
					defer c.Close()
					if tc.hdr == "Control" { // the reader does not file it under e2e.test
						if hdotEventually(10, func() bool { return cgActive(t, r)["e2e.viapost"] != "" }) {
							t.Errorf("the post was run as a newgroup: %s", cgDone(t, r))
						}
						return
					}
					testkit.WaitFor(t, testkit.Deadline(), "the post at the reader", func() bool {
						return hdotListed(t, c, "e2e.test", id)
					})
					got := hdotHead(c, id)
					t.Logf("the head at the reader: %q", got)
					if tc.group != "" && hdotListed(t, c, tc.group, id) {
						t.Errorf("the post is in %s (status %s) at the reader", tc.group, hdotGroups[tc.group])
					}
					if v := headerValue(got, tc.hdr); tc.hdr != "" && v != "" {
						t.Errorf("the post has %q at the reader", tc.hdr+": "+v)
					}
				})
			}
		})
	}
}

// TestPostBodyDotLines (a control for TestPostHeaderDotLine): lines that start with a dot in the
// body, also as its first line, with one dot too few, and after a bare LF, are taken (240), and
// the feeder has the body as a receiver reads it: one dot less on each.
func TestPostBodyDotLines(t *testing.T) {
	r, feeder := hdotChain(t, hdotFeeds(""), nil, hdotPostAccess, nil)
	for _, tc := range []struct {
		name string
		wire []string
		want []string
	}{
		{"first-stuffed", []string{"..first", "last"}, []string{".first", "last"}},
		{"first-one-dot", []string{".Approved: x", "last"}, []string{"Approved: x", "last"}},
		{"first-dot-line", []string{"..", "last"}, []string{".", "last"}},
		{"later", []string{"first", "", "..stuffed", "...", ".\tone", "a\n", "..b", "last"},
			[]string{"first", "", ".stuffed", "..", "\tone", "a", ".b", "last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			lines := slices.Concat([]string{"From: Poster <poster@example.invalid>", "Newsgroups: e2e.test",
				"Subject: body dot lines", "Message-ID: " + id, ""}, tc.wire)
			if code, line := hdotPost(t, r, hdotRaw(lines...)); code != 240 {
				t.Fatalf("POST with the body %q: %q, want 240", tc.wire, line)
			}
			p := feeder.Peer(t)
			defer p.Close()
			p.ExpectCmd(222, "BODY %s", id)
			if got := p.ReadDotLines(); !slices.Equal(got, tc.want) {
				t.Errorf("the body at the feeder: %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPostHeaderDotLineModerated: a post to a moderated group with a header line that starts with
// a dot is refused before it is mailed to the moderator, and nothing goes to the post server.
// Control: a plain post to an open group goes there.
func TestPostHeaderDotLineModerated(t *testing.T) {
	m := newModerationReader(t, ModOptions{})
	for _, l := range []string{".X-Note: x", "..X-Note: x", ".\tof the header before"} {
		code, line := hdotPost(t, m.Site, hdotRaw("From: Poster <poster@example.invalid>",
			"Newsgroups: "+ModGroup, "Subject: moderated", l, "Message-ID: "+msgID(t), "", "body"))
		if code != 441 || !strings.HasPrefix(line, hdotRefusal) {
			t.Errorf("POST to %s with %q: %q, want %s", ModGroup, l, line, hdotRefusal)
		}
	}
	m.noPost(t, "posts with a header line that starts with a dot")
	if m.Mail != nil {
		if n := len(m.Mail.mails()); n != 0 {
			t.Errorf("%d mails to the moderator, want none", n)
		}
	}
	if _, line := m.postArticle(t, OpenGroup); !strings.HasPrefix(line, "240") {
		t.Errorf("plain post to %s: %q, want 240", OpenGroup, line)
	}
	m.waitPost(t, 1, "the plain post at the post server")
}

// hdotSpoolHas: does a spool file of the site hold the bytes b?
func hdotSpoolHas(t *testing.T, s *Site, b string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(filepath.Join(s.Dir, "spool"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "B.") {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			found = found || strings.Contains(string(data), b)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// TestFeederHeaderDotLine: the feeder gives an article with header lines that come with a dot in
// front the same answer with wireformat off and on: the answer it gives without the dots. The
// peer's label filters e2e.staff and control.newgroup, activedrop drops an article without
// Approved: in e2e.mod, and the IFILTER label drops binaries (told by the headers, or by the
// lines of the body, which come with a dot in front too). An article it takes is in the same
// groups at the reader behind it in both modes, and the feeder returns the same header lines;
// with wireformat on they are in the spool file without the dot they came with. Controls: each header without
// the dot, a header line with a real dot in front (sent as two dots), and one after a line ended
// by a bare LF, where the dot is data.
func TestFeederHeaderDotLine(t *testing.T) {
	b64 := b64Wrap(randBytes(150, 23), 76) // 3 lines: a binary by its headers only
	uu := append([]string{"begin 644 a.bin"}, atLines(12, 60, uuAlphabet, "M")...)
	uuDot := edit(uu, func(l string) string { return "." + l })
	type feedCase struct {
		name   string
		drop   string   // the header of a plain article to leave out ("" none)
		after  string   // the header the lines go in after
		lines  []string // "@id@" is the Message-ID
		body   []string // nil: "body"
		want   string   // the reason in the 437, or "" for 235
		groups []string // where the reader lists it
	}
	test, both := []string{"e2e.test"}, []string{"e2e.test", "e2e.other"}
	cases := []feedCase{
		{"control-plain", "", "Newsgroups", nil, nil, "", test},
		{"control-fold", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", "\te2e.other"}, nil, "", both},
		{"control-fold-filtered", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", "\te2e.staff"}, nil, "GroupFilter", nil},
		{"control-second", "", "Newsgroups", []string{"Newsgroups: e2e.staff"}, nil, "DuplicateHeader", nil},
		{"control-mod", "Newsgroups", "From", []string{"Newsgroups: e2e.mod"}, nil, "Unapproved/e2e.mod", nil},
		{"control-mod-Approved", "Newsgroups", "From", []string{"Newsgroups: e2e.mod", "Approved: mod@example.invalid"}, nil, "", []string{"e2e.mod"}},
		{"control-newgroup", "", "Newsgroups", []string{"Control: newgroup e2e.new"}, nil, "GroupFilter", nil},
		{"control-binary", "", "Newsgroups", []string{"MIME-Version: 1.0", "Content-Type: application/octet-stream",
			"Content-Transfer-Encoding: base64"}, b64, "IncomingFilter", nil},
		{"control-uuencode", "", "Newsgroups", nil, uu, "IncomingFilter", nil},
		{"control-real-dot", "", "Newsgroups", []string{"..Newsgroups: e2e.staff"}, nil, "", test},
		{"control-after-bare-LF", "", "Newsgroups", []string{"X-Note: a\n", ".Newsgroups: e2e.staff"}, nil, "", test},

		{"fold", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", ".\te2e.other"}, nil, "", both},
		{"fold-filtered", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", ".\te2e.staff"}, nil, "GroupFilter", nil},
		{"fold-space", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", ". e2e.staff"}, nil, "GroupFilter", nil},
		{"second", "", "Newsgroups", []string{".Newsgroups: e2e.staff"}, nil, "DuplicateHeader", nil},
		{"second-first", "", "From", []string{".Newsgroups: e2e.staff"}, nil, "DuplicateHeader", nil},
		{"only", "Newsgroups", "From", []string{".Newsgroups: e2e.test"}, nil, "", test},
		{"only-filtered", "Newsgroups", "From", []string{".Newsgroups: e2e.staff"}, nil, "GroupFilter", nil},
		{"mod-fold", "Newsgroups", "From", []string{"Newsgroups: e2e.test,", ".\te2e.mod"}, nil, "Unapproved/e2e.mod", nil},
		{"mod-Approved", "Newsgroups", "From", []string{"Newsgroups: e2e.mod", ".Approved: mod@example.invalid"}, nil, "", []string{"e2e.mod"}},
		{"newgroup", "", "Newsgroups", []string{".Control: newgroup e2e.new"}, nil, "GroupFilter", nil},
		{"binary", "", "Newsgroups", []string{"MIME-Version: 1.0", ".Content-Type: application/octet-stream",
			".Content-Transfer-Encoding: base64"}, b64, "IncomingFilter", nil},
		{"uuencode", "", "Newsgroups", nil, uuDot, "IncomingFilter", nil},
		{"Path", "Path", "From", []string{".Path: e2e.peer!not-for-mail"}, nil, "", test},
		{"Subject", "Subject", "From", []string{".Subject: header dot line"}, nil, "", test},
		{"Message-ID", "Message-ID", "From", []string{".Message-ID: @id@"}, nil, "", test},
		{"second-Message-ID", "", "From", []string{".Message-ID: <other@e2e.test>"}, nil, "DuplicateHeader", nil},
		{"second-Date", "", "From", []string{".Date: Mon, 02 Jan 2006 15:04:05 -0700"}, nil, "DuplicateHeader", nil},
		{"Xref", "", "From", []string{".Xref: other.example e2e.staff:1"}, nil, "", test},
	}
	feeds := hdotFeeds("    filter e2e.staff\n    filter control.newgroup\n") +
		"label IFILTER\n    addgroup *\n    arttypes binary\nend\n"
	for _, wf := range []string{"off", "on"} {
		t.Run("wireformat-"+wf, func(t *testing.T) {
			r, feeder := hdotChain(t, feeds, map[string]string{"wireformat": wf, "active": "on", "activedrop": "yes",
				"xrefhost": PathHost}, "", nil)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					id := msgID(t)
					head, _ := splitArticle(newArticle(id, "e2e.test", "header dot line"))
					var lines, want []string // as sent; as the feeder must return them
					for _, h := range head {
						name, _, _ := strings.Cut(h, ":")
						if name != tc.drop {
							lines = append(lines, h)
						}
						if name == tc.after {
							for _, l := range tc.lines {
								lines = append(lines, strings.ReplaceAll(l, "@id@", id))
							}
						}
					}
					for i, l := range lines {
						l = strings.TrimSuffix(l, "\n")
						if i > 0 && !strings.HasSuffix(lines[i-1], "\n") {
							l = strings.TrimPrefix(l, ".")
						}
						switch {
						case strings.HasPrefix(l, "Path: "): // the feeder adds itself
							l = "Path: " + PathHost + "!" + strings.TrimPrefix(l, "Path: ")
						case strings.HasPrefix(l, "Xref: "): // and writes its own Xref
							continue
						}
						want = append(want, l)
					}
					body := tc.body
					if body == nil {
						body = []string{"body"}
					}
					p := feeder.Peer(t)
					defer p.Close()
					p.ExpectCmd(335, "IHAVE %s", id)
					p.MustSend(hdotRaw(slices.Concat(lines, []string{""}, body)...))
					code, line, err := p.ReadStatus()
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("with %q: %q", tc.lines, line)
					if tc.want != "" {
						if code != 437 || !strings.HasSuffix(line, " "+tc.want) {
							t.Errorf("IHAVE: %q, want 437 ... %s", line, tc.want)
						}
					} else if code != 235 {
						t.Errorf("IHAVE: %q, want 235", line)
					}
					if code != 235 {
						return
					}

					got := hdotHead(p, id)
					got = slices.DeleteFunc(got, func(l string) bool { return strings.HasPrefix(l, "Xref: "+PathHost+" ") })
					if !slices.Equal(got, want) {
						t.Errorf("HEAD at the feeder:\n%q, want\n%q", got, want)
					}
					for i, l := range tc.lines {
						l = strings.ReplaceAll(l, "@id@", id)
						if wf == "off" || !strings.HasPrefix(l, ".") ||
							strings.HasPrefix(l, ".Path:") || strings.HasPrefix(l, ".Xref:") {
							continue // the feeder writes these two itself
						}
						if !strings.HasPrefix(l, "..") && (i == 0 || !strings.HasSuffix(tc.lines[i-1], "\n")) {
							l = l[1:]
						}
						if !hdotSpoolHas(t, feeder, "\n"+l+"\r\n") {
							t.Errorf("the spool file has no line %q for %q", l, tc.lines[i])
						}
					}

					hdotToReader(t, r, feeder)
					c := r.Reader(t)
					defer c.Close()
					var in []string
					hdotEventually(10, func() bool {
						in = nil
						for _, g := range []string{"e2e.test", "e2e.other", "e2e.staff", "e2e.mod", "control.cancel"} {
							if hdotListed(t, c, g, id) {
								in = append(in, g)
							}
						}
						return in != nil
					})
					if !slices.Equal(in, tc.groups) {
						t.Errorf("the reader has the article in %q, want %q", in, tc.groups)
					}
				})
			}
		})
	}
}

// TestFeederHeaderEndsAtDotLF: a line of a dot and a bare LF, after a line ended by CRLF, is an
// empty line once the dot is taken off: the header ends there, with wireformat off and on.
// ARTICLE, HEAD and BODY of the feeder return the same split in both modes, and dnewslink sends
// the peer one article with it (the whole article, and its header alone for a header feed) and
// nothing after it that the peer would read as commands.
func TestFeederHeaderEndsAtDotLF(t *testing.T) {
	art := func(t *testing.T) (id, raw string, head []string) {
		id = msgID(t)
		head, _ = splitArticle(newArticle(id, "e2e.test", "dot LF"))
		return id, crlfHead(id, "dot LF") + ".\n" + "X-Body: one\r\n" + "\r\n" + "three\r\n" + ".\r\n", head
	}
	want := []string{"X-Body: one", "", "three"}
	for _, wf := range []string{"off", "on"} {
		t.Run("wireformat-"+wf, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": wf}})
			id, raw, _ := art(t)
			if code, line := feedTakethis(t, s, id, raw); code != 239 {
				t.Fatalf("TAKETHIS: %q, want 239", line)
			}
			p := s.Peer(t)
			defer p.Close()
			if got := hdotHead(p, id); headerValue(got, "Message-ID") != id || headerValue(got, "X-Body") != "" {
				t.Errorf("HEAD: %q, want the header without X-Body:", got)
			}
			p.ExpectCmd(222, "BODY %s", id)
			if got := p.ReadDotLines(); !slices.Equal(got, want) {
				t.Errorf("BODY: %q, want %q", got, want)
			}
			p.ExpectCmd(220, "ARTICLE %s", id)
			if _, got := splitArticle(p.ReadDotLines()); !slices.Equal(got, want) {
				t.Errorf("the body in ARTICLE: %q, want %q", got, want)
			}
		})
	}
	for _, m := range feedModes {
		t.Run("dnewslink-"+m.name, func(t *testing.T) {
			id, raw, _ := art(t)
			lines := wireSendThrough(t, id, raw, m.headOnly)
			head, body := splitArticle(lines)
			if headerValue(head, "Message-ID") != id || headerValue(head, "X-Body") != "" {
				t.Errorf("the header the peer read: %q, want the one without X-Body:", head)
			}
			if m.headOnly && len(body) != 0 || !m.headOnly && !slices.Equal(body, want) {
				t.Errorf("the body the peer read: %q, want %q (none for a header feed)", body, want)
			}
		})
	}
}

// TestSpoolHeaderDotLineTools: the programs that read articles from a wireformat spool see the
// header lines the feeder read when the article came in. The spool file has an article whose
// Message-ID: line has a dot in front, one whose group list goes on with a dot and a TAB, and a
// plain one. dspoolrefeed lists all three as diablo's own queue does, and with -g e2e.other the
// second one; diloadfromspool -Q gives the second one's full group list and all three Message-IDs;
// dcancel -s can take the plain one off the end of the file (it refuses to move an article, so not
// one from before the others). Control: the same with wireformat off.
func TestSpoolHeaderDotLineTools(t *testing.T) {
	for _, site := range []struct {
		name string
		wf   string
		ctl  string
	}{{"wireformat-off", "off", ""}, {"wireformat-on", "on", ""}, {"wireformat-on-gzip", "on", compressedSpoolCtl}} {
		t.Run(site.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, SpoolCtl: site.ctl, Config: map[string]string{"wireformat": site.wf}})
			ids := []string{msgID(t), msgID(t), msgID(t)}
			date := "Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700")
			top := []string{"Path: e2e.peer!not-for-mail", "From: e2e@example.invalid", "Subject: tools", date}
			p := s.Peer(t)
			for i, h := range [][]string{
				{"Newsgroups: e2e.test", ".Message-ID: " + ids[0]},
				{"Newsgroups: e2e.test,", ".\te2e.other", "Message-ID: " + ids[1]},
				{"Newsgroups: e2e.test", "Message-ID: " + ids[2]},
			} {
				p.ExpectCmd(335, "IHAVE %s", ids[i])
				p.MustSend(hdotRaw(slices.Concat(top, h, []string{"", "body of " + ids[i]})...))
				if code, line, err := p.ReadStatus(); code != 235 {
					t.Errorf("IHAVE with %q: %q %v, want 235", h, line, err)
				}
			}
			p.ExpectCmd(205, "QUIT")

			queue := s.waitQueue(t, OutLabel, 3)
			s.Run(t, "dspoolrefeed", "-q", "-o", "dqueue/all")
			if got := refeedLines(t, s, "dqueue/all"); !slices.Equal(sorted(got), sorted(queue)) {
				t.Errorf("dspoolrefeed: %q, want diablo's queue lines %q", got, queue)
			}
			s.Run(t, "dspoolrefeed", "-q", "-g", "e2e.other", "-o", "dqueue/other")
			if got := refeedLines(t, s, "dqueue/other"); len(got) != 1 || !strings.Contains(got[0], ids[1]) {
				t.Errorf("dspoolrefeed -g e2e.other: %q, want the one line of %s", got, ids[1])
			}

			cmd := exec.Command(filepath.Join(s.Bin, "diloadfromspool"), "-Q", "-a")
			cmd.Dir = s.Dir
			cmd.Env = append(os.Environ(), s.Env...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("diloadfromspool -Q -a: %v\n%s", err, out)
			}
			groups := map[string]string{}
			for _, l := range strings.Split(string(out), "\n") {
				if f := strings.Split(l, "\t"); len(f) > 4 && strings.HasSuffix(f[0], "SOUT") {
					groups[f[3]] = f[4]
				}
			}
			for i, want := range []string{"e2e.test", "e2e.test,e2e.other", "e2e.test"} {
				if groups[ids[i]] != want {
					t.Errorf("diloadfromspool -Q: groups %q for %s, want %q", groups[ids[i]], ids[i], want)
				}
			}

			dout, code := dcancelStatus(t, s, ids[2]+"\n", "-s")
			if code != 0 {
				t.Errorf("dcancel -s of the plain article: exit %d, want 0\n%s", code, dout)
			}
			p = s.Peer(t)
			defer p.Close()
			for i, want := range []int{220, 220, 0} {
				code, line := p.Cmd("ARTICLE %s", ids[i])
				if code == 220 {
					if _, body := splitArticle(p.ReadDotLines()); !slices.Equal(body, []string{"body of " + ids[i]}) {
						t.Errorf("after dcancel -s: ARTICLE %s has the body %q", ids[i], body)
					}
				}
				if (code == 220) != (want == 220) {
					t.Errorf("after dcancel -s: ARTICLE %s: %q", ids[i], line)
				}
			}
		})
	}
}

// TestReaderGroupsHeaderDotLine: the readerdef's "groups" limit on articles fetched by Message-ID
// (e2e.test only here) goes by the groups of the article as the client reads them, also when a
// header line came to the spool server, a diablo with wireformat on, with a dot in front: from
// the spool and, the second time, from the reader's cache. Control: the same with wireformat off.
func TestReaderGroupsHeaderDotLine(t *testing.T) {
	for _, wf := range []string{"off", "on"} {
		t.Run("wireformat-"+wf, func(t *testing.T) {
			feeder := NewSite(t, SiteOptions{Newsfeeds: hdotFeeds(""), Config: map[string]string{"wireformat": wf}})
			r := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Access: groupsAccess,
				Config: map[string]string{"readercache": "on"}})
			p := feeder.Peer(t)
			defer p.Close()
			for _, tc := range []struct {
				name string
				ng   []string
				code int
			}{
				{"control-allowed", []string{"Newsgroups: e2e.test"}, 220},
				{"control-not", []string{"Newsgroups: e2e.other"}, 480},
				{"control-fold", []string{"Newsgroups: e2e.other,", "\te2e.test"}, 220},
				{"only", []string{".Newsgroups: e2e.other"}, 480},
				{"fold", []string{"Newsgroups: e2e.other,", ".\te2e.test"}, 220},
			} {
				id := msgID(t)
				head, _ := splitArticle(newArticle(id, "e2e.test", "groups"))
				lines := slices.Concat(head[:2], tc.ng, head[3:], []string{"", "body"})
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(hdotRaw(lines...))
				if code, line, err := p.ReadStatus(); code != 235 {
					t.Errorf("%s: IHAVE with %q: %q %v, want 235", tc.name, tc.ng, line, err)
					continue
				}
				for _, from := range []string{"spool", "cache"} {
					c := r.Reader(t)
					code, line := c.Cmd("ARTICLE %s", id)
					if code != tc.code {
						t.Errorf("%s, %s: ARTICLE of an article with %q: %q, want %d", tc.name, from, tc.ng, line, tc.code)
					}
					c.Close()
				}
			}
		})
	}
}

// hdotWire returns, for an article sent as lines (see hdotRaw), what a receiver reads (a line that
// comes after a CRLF without its first dot, any other as it is) and what a wireformat spool
// holds: the same lines, each dot-stuffed only when it comes after a CRLF and starts with a dot.
func hdotWire(lines []string) (read []string, stored string) {
	afterCRLF := true
	var b strings.Builder
	for _, l := range lines {
		end := "\r\n"
		if strings.HasSuffix(l, "\n") {
			l, end = strings.TrimSuffix(l, "\n"), "\n"
		}
		if afterCRLF {
			l = strings.TrimPrefix(l, ".")
			if strings.HasPrefix(l, ".") {
				b.WriteString(".")
			}
		}
		read = append(read, l)
		b.WriteString(l + end)
		afterCRLF = end == "\r\n"
	}
	return read, b.String()
}

// hdotAsk sends cmd (ARTICLE, HEAD or BODY) for id and returns the raw block of the reply as RFC
// 3977 3.1.1 frames it. QUIT after it must get 205: nothing is left over that would be read as
// the next reply.
func hdotAsk(t *testing.T, s *Site, cmd, id string) string {
	t.Helper()
	p := s.Peer(t)
	defer p.Close()
	p.MustSend(cmd + " " + id + "\r\n")
	code, line, err := p.ReadStatus()
	if err != nil || code < 220 || code > 222 {
		t.Fatalf("%s %s: %q (%v)", cmd, id, line, err)
	}
	_ = p.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
	raw, ok := rfcBlock(p.R, 1<<21)
	if !ok {
		t.Fatalf("%s %s: no CRLF \".\" CRLF at the end of %q", cmd, id, raw)
	}
	p.MustSend("QUIT\r\n")
	if line, err := p.ReadLine(); err != nil || !strings.HasPrefix(line, "205") {
		t.Errorf("after %s: the reply to QUIT is %q (%v), want 205", cmd, line, err)
	}
	return string(raw)
}

// TestFeederStoredDotLines: an article with header and body lines that come with one, two or
// three dots in front, after a CRLF and after a bare LF, "." with a bare LF, and lines longer
// than the feeder's input buffer (splitDataMaxes) that start with one or two dots, have a dot
// where the second piece begins or the CR of their CRLF at the end of the first. ARTICLE gives
// the lines a receiver of the original reads, with wireformat off and on. With it on the spool
// holds each line with a dot in front only when it needs one, and the lengths in its spool
// header, the size and line count in the queue line, and the Bytes: of a header feed are those
// of what is stored. The same with feederarttypes off, where the feeder copies body lines together.
func TestFeederStoredDotLines(t *testing.T) {
	for _, m := range []struct{ name, wf, artTypes string }{
		{"wireformat-off", "off", "on"},
		{"wireformat-on", "on", "on"},
		{"lines-together", "on", "off"},
	} {
		t.Run(m.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds,
				Config: map[string]string{"wireformat": m.wf, "feederarttypes": m.artTypes}})
			id := msgID(t)
			head, _ := splitArticle(newArticle(id, "e2e.test", "stored dot lines"))
			head = append(head, ".X-One: a", "..X-Two: b", "...X-Three: c", "X-Four: d\n", ".X-Five: e", "..X-Six: f\n", "..X-Seven: g")
			body := []string{".one", "..two", "...three", "..", "...", "a\n", ".after a bare LF", "..x\n", "..y",
				".\n", "after dot LF", ".\n", ".and a dot", ". ", "last but one"}
			for _, d := range splitDataMaxes() {
				head = append(head, ".X-Long: "+strings.Repeat("h", d-9)+".tail")
				body = append(body, "."+strings.Repeat("x", d-1)+".tail", ".."+strings.Repeat("y", d-2)+".tail",
					"."+strings.Repeat("z", d-2), "..after it")
			}
			lines := slices.Concat(head, []string{""}, body)
			code, line := feedTakethis(t, s, id, hdotRaw(lines...))
			if code != 239 {
				t.Fatalf("TAKETHIS: %q, want 239", line)
			}
			lines[0] = strings.Replace(lines[0], "Path: ", "Path: "+PathHost+"!", 1)
			read, stored := hdotWire(lines)
			_, storedHead := hdotWire(lines[:len(head)])
			stored += ".\r\n"

			if got := blockLines([]byte(hdotAsk(t, s, "ARTICLE", id))); !slices.Equal(got, read) {
				for i := range min(len(got), len(read)) {
					if got[i] != read[i] {
						t.Fatalf("ARTICLE: line %d is %.60q, want %.60q", i+1, got[i], read[i])
					}
				}
				t.Fatalf("ARTICLE: %d lines, want %d", len(got), len(read))
			}
			q := strings.Fields(s.waitQueue(t, OutLabel, 1)[0])
			if want := fmt.Sprintf("L%d", len(body)); !slices.Contains(q, want) {
				t.Errorf("queue line %q, want %s", q, want)
			}
			if m.wf == "off" {
				return
			}

			data, err := os.ReadFile(onlySpoolFile(t, s))
			if err != nil {
				t.Fatal(err)
			}
			recs := spoolRecs(t, data)
			if len(recs) != 1 {
				t.Fatalf("%d records in the spool file, want 1", len(recs))
			}
			rec := data[recs[0].off:recs[0].end]
			artLen := int(binary.NativeEndian.Uint32(rec[12:]))
			if got := string(rec[int(rec[3]) : len(rec)-1]); got != stored || artLen != len(stored) {
				t.Errorf("the spool holds %d bytes (ArtLen %d), want %d bytes, each line with a dot only when it needs one",
					len(got), artLen, len(stored))
			}
			if got := recHead(t, data, recs[0]); got != storedHead {
				t.Errorf("the header block in the spool is %d bytes, want %d", len(got), len(storedHead))
			}
			if want := fmt.Sprintf("0,%d", len(stored)+int(rec[3])); !slices.Contains(q, want) {
				t.Errorf("queue line %q, want %s", q, want)
			}
			fp := newFramingPeer(t)
			s.Run(t, "dnewslink", "-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10", "-H")
			_, arts, _ := fp.result()
			if len(arts) != 1 {
				t.Fatalf("header feed: the peer read %d articles, want 1", len(arts))
			}
			if got, want := headerValue(blockLines(arts[0].raw), "Bytes"), fmt.Sprintf("%d %d", len(stored), len(body)); got != want {
				t.Errorf("header feed: Bytes: %s, want %s", got, want)
			}
		})
	}
}

// TestWireStoredLoneDot: a wireformat spool written before the feeder took the dot off a line of
// "." and a bare LF can hold one, in the header or in the body. (The test stores a line of the same
// length and changes it in the spool file.) ARTICLE, HEAD and BODY, and dnewslink (the whole
// article and a header feed), send it stuffed, "..", with CRLF: the reply or the article ends only
// where it should, and no line of it is a "." with a bare LF, which a receiver that ends lines at any
// LF takes for the end.
func TestWireStoredLoneDot(t *testing.T) {
	filler := dropHdrLines(strings.Repeat("f", 70), 600) // over dnewslink's output buffer of 32 KiB
	for _, tc := range []struct {
		name       string
		head, body []string // after the header lines of a plain article; as sent to the feeder
		old, new   string   // changed in the spool file
		readHead   []string
		readBody   []string
	}{
		{"header", []string{"@\n", "X-After: b"}, []string{"body"}, "\r\n@\n", "\r\n.\n",
			[]string{".", "X-After: b"}, []string{"body"}},
		{"header-big", []string{"@\n", "X-After: b"}, filler, "\r\n@\n", "\r\n.\n",
			[]string{".", "X-After: b"}, filler},
		{"header-last", []string{"@\n"}, []string{"body"}, "\r\n@\n", "\r\n.\n", []string{"."}, []string{"body"}},
		{"header-dot-next", []string{"@\n", ".X-After: b"}, []string{"body"}, "\r\n@\n", "\r\n.\n",
			[]string{".", ".X-After: b"}, []string{"body"}},
		{"body", nil, []string{"one", "@\n", "two"}, "\r\n@\n", "\r\n.\n", nil, []string{"one", ".", "two"}},
		{"body-big", nil, slices.Concat([]string{"@\n"}, filler), "\r\n@\n", "\r\n.\n", nil, slices.Concat([]string{"."}, filler)},
		{"body-dot-next", nil, []string{"one", "@\n", ".two"}, "\r\n@\n", "\r\n.\n", nil, []string{"one", ".", ".two"}},
		{"body-last", nil, []string{"one", "@"}, "one\r\n@\r\n.\r\n", "one \r\n.\n.\r\n", nil, []string{"one ", "."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			top, _ := splitArticle(newArticle(id, "e2e.test", "stored lone dot"))
			raw := hdotRaw(slices.Concat(top, tc.head, []string{""}, tc.body)...)
			patch := func(s *Site) {
				file := onlySpoolFile(t, s)
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(string(b), tc.old); n != 1 || len(tc.old) != len(tc.new) {
					t.Fatalf("%q is in the spool file %d times, want once", tc.old, n)
				}
				if err := os.WriteFile(file, []byte(strings.Replace(string(b), tc.old, tc.new, 1)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			check := func(t *testing.T, what, raw string, head, body []string) {
				t.Helper()
				if strings.Contains("\r\n"+raw, "\r\n.\n") {
					t.Errorf("%s: a line of \".\" with a bare LF goes out", what)
				}
				gotHead, gotBody := splitArticle(blockLines([]byte(raw)))
				if what == "BODY" {
					gotHead, gotBody = nil, blockLines([]byte(raw))
				}
				if what != "BODY" && (len(gotHead) < len(top) || !slices.Equal(gotHead[len(top):], head)) {
					t.Errorf("%s: header lines %q, want the article's and then %q", what, gotHead, head)
				}
				if !slices.Equal(gotBody, body) {
					t.Errorf("%s: body of %d lines, want %d: %.200q", what, len(gotBody), len(body), gotBody)
				}
			}
			s := NewSite(t, SiteOptions{Config: map[string]string{"wireformat": "on"}})
			if code, line := feedTakethis(t, s, id, raw); code != 239 {
				t.Fatalf("TAKETHIS: %q, want 239", line)
			}
			patch(s)
			check(t, "HEAD", hdotAsk(t, s, "HEAD", id), tc.readHead, nil)
			check(t, "ARTICLE", hdotAsk(t, s, "ARTICLE", id), tc.readHead, tc.readBody)
			check(t, "BODY", hdotAsk(t, s, "BODY", id), nil, tc.readBody)
			for _, m := range feedModes {
				t.Run(m.name, func(t *testing.T) {
					s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": "on"}})
					if code, line := feedTakethis(t, s, id, raw); code != 239 {
						t.Fatalf("TAKETHIS: %q, want 239", line)
					}
					s.waitQueue(t, OutLabel, 1)
					patch(s)
					fp := newFramingPeer(t)
					args := []string{"-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10"}
					body := tc.readBody
					if m.headOnly {
						args, body = append(args, "-H"), nil
					}
					s.TryRun("dnewslink", args...)
					testkit.WaitFor(t, 10*time.Second, "the peer's connections to end", func() bool {
						fp.mu.Lock()
						defer fp.mu.Unlock()
						return fp.ended == fp.Accepted()
					})
					_, arts, other := fp.result()
					if len(arts) != 1 || !arts[0].complete || len(other) != 0 {
						t.Fatalf("the peer read %d articles and %d other lines, want one article: %.300q", len(arts), len(other), other)
					}
					got := string(arts[0].raw)
					if m.headOnly { // the header feed's own line
						i := strings.Index(got, "Bytes: ")
						if i < 0 {
							t.Fatalf("no Bytes: in the header feed: %q", got)
						}
						got = got[:i] + got[i+strings.Index(got[i:], "\n")+1:]
					}
					check(t, m.name, got, tc.readHead, body)
				})
			}
		})
	}
}

// TestFeederDroppedXrefDotLine: the feeder leaves a peer's Xref: header out of the article, with
// its continuation lines. Whether a line after it that starts with a dot is stuffed in a
// wireformat spool goes by the line stored before it: an Xref: that ended in a bare LF is followed
// by a line whose dot is data, and a kept line that ended in one by a line that is stored after a
// bare LF. With wireformat off and on the feeder returns the lines it read, dnewslink sends one
// article (full and header-only feed) and nothing after it, and the reader files it in e2e.test
// alone. Control: a stuffed line after an Xref: that ended in CRLF.
func TestFeederDroppedXrefDotLine(t *testing.T) {
	const xref, ctl = "Xref: other.example e2e.staff:1", "Control: cancel <none@e2e.test>"
	for _, wf := range []string{"off", "on"} {
		t.Run("wireformat-"+wf, func(t *testing.T) {
			r, feeder := hdotChain(t, hdotFeeds("    filter control.cancel\n    filter e2e.staff\n"),
				map[string]string{"wireformat": wf, "active": "on", "xrefhost": PathHost}, "", nil)
			inner := newArticle(msgID(t), "e2e.staff", "inner article", "inner body")
			for _, tc := range []struct {
				name  string
				first bool     // the lines go before the other header lines, not after them
				lines []string // as sent
				read  []string // what the feeder keeps of them
				body  []string
			}{
				{"control", false, []string{xref, "..X-Note: a"}, []string{".X-Note: a"}, []string{"body"}},
				{"bare-LF", false, []string{xref + "\n", "." + ctl}, []string{"." + ctl}, []string{"body"}},
				{"newsgroups", false, []string{xref + "\n", ".Newsgroups: e2e.staff"}, []string{".Newsgroups: e2e.staff"}, []string{"body"}},
				{"folded-xref", false, []string{"Xref: other.example", "\te2e.staff:1\n", "." + ctl}, []string{"." + ctl}, []string{"body"}},
				{"first-line", true, []string{xref + "\n", "." + ctl}, []string{"." + ctl}, []string{"body"}},
				{"dot-line", false, []string{xref + "\n", "."}, []string{"."},
					append([]string{"TAKETHIS " + headerValue(inner, "Message-ID")}, inner...)},
				{"kept-line-bare-LF", false, []string{"X-A: a\n", xref, "..X-B: b"}, []string{"X-A: a", ".X-B: b"}, []string{"body"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					id := msgID(t)
					top, _ := splitArticle(newArticle(id, "e2e.test", "dropped Xref"))
					sent := slices.Concat(top, tc.lines)
					want := slices.Concat(top, tc.read)
					if tc.first {
						sent, want = slices.Concat(tc.lines, top), slices.Concat(tc.read, top)
					}
					code, line := feedTakethis(t, feeder, id, hdotRaw(slices.Concat(sent, []string{""}, tc.body)...))
					if code != 239 {
						t.Fatalf("TAKETHIS: %q, want 239", line)
					}
					check := func(what, raw string, body []string) {
						t.Helper()
						head, got := splitArticle(blockLines([]byte(raw)))
						head = slices.DeleteFunc(head, func(l string) bool { // the feeder's and dnewslink's own
							return strings.HasPrefix(l, "Xref: "+PathHost+" ") || strings.HasPrefix(l, "Bytes: ")
						})
						for i, l := range head {
							head[i] = strings.Replace(l, "Path: "+PathHost+"!", "Path: ", 1)
						}
						if !slices.Equal(head, want) || !slices.Equal(got, body) {
							t.Errorf("%s:\nheader %q\nwant   %q\nbody %q, want %q", what, head, want, got, body)
						}
					}
					check("ARTICLE", hdotAsk(t, feeder, "ARTICLE", id), tc.body)
					queue := strings.Join(feeder.waitQueue(t, "reader", 1), "\n") + "\n"
					for _, m := range feedModes {
						feeder.WriteFile(t, "dqueue/copy", queue)
						fp := newFramingPeer(t)
						args, body := []string{"-b", "copy", "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10"}, tc.body
						if m.headOnly {
							args, body = append(args, "-H"), nil
						}
						feeder.TryRun("dnewslink", args...)
						testkit.WaitFor(t, 10*time.Second, "the peer's connections to end", func() bool {
							fp.mu.Lock()
							defer fp.mu.Unlock()
							return fp.ended == fp.Accepted()
						})
						_, arts, other := fp.result()
						if len(arts) != 1 || len(other) != 0 {
							t.Errorf("dnewslink, %s: the peer read %d articles and %d other lines, want one article: %.200q", m.name, len(arts), len(other), other)
							continue
						}
						check("dnewslink, "+m.name, string(arts[0].raw), body)
					}
					hdotToReader(t, r, feeder)
					c := r.Reader(t)
					defer c.Close()
					var in []string
					hdotEventually(10, func() bool {
						in = nil
						for g := range hdotGroups {
							if hdotListed(t, c, g, id) {
								in = append(in, g)
							}
						}
						return in != nil
					})
					if !slices.Equal(in, []string{"e2e.test"}) {
						t.Errorf("the reader has the article in %q, want e2e.test alone", in)
					}
				})
			}
		})
	}
}
