package e2e

// localspool=: where the header of an article ends when dreaderd reads it from the feeder's
// spool file itself. A diablo text spool (wireformat off) stores CR LF as LF, so a header line
// that the peer ended with CR CR LF keeps one CR in front of its LF, and a header line that is a
// lone CR (the octets CR CR LF) is stored as CR LF. Over NNTP the feeder sends each stored line
// followed by CR LF: that line is CR CR LF again, a header line like any other, and the header
// ends at the first empty line (RFC 5322 2.1, RFC 3977 3.6). From the file, dreaderd took the
// stored CR LF for the empty line, in the check of the reader's groups (dreaderd/spool.c
// NNGetLocal1) and in what it sent (dreaderd/dfa.c).

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// lheAccess: lheLimited may read e2e.test only, lheAll every group, PeerIP may feed.
const (
	lheLimited = "127.0.0.1"
	lheAll     = "127.0.0.3"
	lheAccess  = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef onlytest
    group e2e.test
end
readerdef lim
    read yes
    groups onlytest
end
readerdef all
    read yes
end
readerdef feed
    feed yes
end
access ` + lheLimited + ` lim
access ` + lheAll + ` all
access ` + PeerIP + ` feed
`
)

// lheCmds are the four commands that fetch an article by its message-id.
func lheCmds(id string) []string {
	return []string{"ARTICLE " + id, "HEAD " + id, "BODY " + id, "STAT " + id}
}

// lheAsk sends each command to the reader s from the address ip, on a connection of its own, and
// returns the replies: the status line and, after a 220, 221 or 222, the bytes of the block as
// they came, without the "." line. A DATE after the command shows that nothing else was sent.
func lheAsk(t *testing.T, s *Site, ip string, cmds ...string) []string {
	t.Helper()
	out := make([]string, len(cmds))
	for i, cmd := range cmds {
		c := s.dialFrom(t, ip)
		if strings.HasSuffix(cmd, " 1") {
			c.ExpectCmd(211, "GROUP e2e.test")
		}
		c.MustSend(cmd + "\r\n")
		code, line, err := c.ReadStatus()
		if err != nil {
			t.Fatalf("%s: %q, %v", cmd, line, err)
		}
		out[i] = line + "\r\n"
		if code >= 220 && code <= 222 {
			_ = c.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline()))
			raw, ok := rfcBlock(c.R, 4<<20)
			if !ok {
				t.Fatalf("%s: %q and %q, want a block that ends with the \".\" line", cmd, line, lheShort(string(raw)))
			}
			out[i] += string(raw)
		}
		c.ExpectCmd(111, "DATE")
		c.Close()
	}
	return out
}

// lheHeader is a header: the lines above, the usual ones without Newsgroups, the lines below. With
// at not 0, X-Pad lines come before the lines below, which then start at that offset of the file.
func lheHeader(t *testing.T, id string, above, below []string, at int) []string {
	t.Helper()
	head := slices.Concat(above, []string{
		"Path: e2e.peer!not-for-mail",
		"From: E2E Test <e2e@example.invalid>",
		"Subject: header end",
		"Message-ID: " + id,
		"Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"),
	})
	if at > 0 {
		size := func() int { return len(strings.Join(head, "\n")) + 1 }
		head = append(head, lsPad(at-size())...)
		if n := size(); n != at {
			t.Fatalf("the lines below start at offset %d of the file, want %d", n, at)
		}
	}
	return append(head, below...)
}

// lheShort cuts a long reply for a message.
func lheShort(s string) string {
	if len(s) > 700 {
		return s[:350] + " ... " + s[len(s)-350:]
	}
	return s
}

// lheSpool starts a spool server with the files of dir (lheStore). It answers WHEREIS with the
// file, offset and length, and ARTICLE as a diablo with a text spool does: each line of the file
// followed by CR LF.
func lheSpool(t *testing.T, addr, dir string, offset int) *fakeserver.Server {
	t.Helper()
	return fakeserver.New(t, fakeserver.Options{Addr: addr, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := append(strings.Fields(line), "", "")
			name := strings.Trim(f[1], "<>") + ".art"
			text, err := os.ReadFile(filepath.Join(dir, name))
			switch cmd := strings.ToLower(f[0]); {
			case cmd == "whereis" && err == nil:
				c.WriteLines("223 0 whereis " + f[1] + " in " + name + " offset " + strconv.Itoa(offset) + " length " + strconv.Itoa(len(text)))
			case cmd == "article" && err == nil:
				_, _ = io.WriteString(c.Raw(), "220 0 "+f[1]+" article\r\n"+
					client.Stuff(strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")))
			case cmd == "mode": // dreaderd's MODE READER (flag M), which waitSpoolConnects looks for
				c.WriteLines("200 reader mode")
			default:
				c.WriteLines("430 no")
			}
		}
	}})
}

// lheFileReader starts a reader with localspool=local and lheSpool as its spool server, with the
// files of dir. The two directories are the same but for a file that the reader cannot read.
func lheFileReader(t *testing.T, dir, local string, offset int) (*Site, *fakeserver.Server) {
	t.Helper()
	sp := lheSpool(t, "127.0.0.1:0", dir, offset)
	return NewReaderSite(t, ReaderOptions{SpoolAddr: sp.Addr(), Access: lheAccess,
		Files: map[string]string{"dserver.hosts": "127.0.0.1\ts1p" + strconv.Itoa(sp.Port()) + " localspool=" + local + "\n"}}), sp
}

// lheStore writes text to the file of the article id in dir.
func lheStore(t *testing.T, dir, id, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, strings.Trim(id, "<>")+".art"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLocalspoolHeaderEndGroups: a reader whose readerdef has a groups list (e2e.test only) asks
// by message-id for an article that dreaderd reads from a file (lheSpool names it). ARTICLE,
// HEAD, BODY and STAT are answered 480 when the header names no group the reader may read,
// wherever a line of a lone CR stands in it: the header goes on after that line. An article
// without Newsgroups and Xref is readable, as before. A Newsgroups line over the 16 KiB kept for
// the check gives 480 to every reader, as over NNTP (main looked at all of it).
//
// When the file has no line with nothing before its LF in the 256 KiB dreaderd reads for the
// check, nothing is decided from the file and nothing is sent from it: dreaderd asks for the
// article with ARTICLE. The answer is then the one for the whole header, when it is longer than
// that, and 430 when there is no empty line at all: every line came with CR CR LF, and an Xref
// line of the body must not count. This goes for a reader without a groups list too.
//
// Fails on main, where the article is sent, when the CR line is above the line that names the
// group (the header ended there, and no group was found) and when the read ends in the
// Newsgroups line (its cut group name was taken for e2e.test). All cases with nntp fail there:
// main decided from the part it had read and never sent ARTICLE.
func TestLocalspoolHeaderEndGroups(t *testing.T) {
	const other, allowed, limit = "Newsgroups: e2e.other", "Newsgroups: e2e.test", 256 * 1024
	const body, xref, last = "\nbody\n", "\nXref: spool.example.test e2e.test:1\nbody\n", "X-After: 1"
	for _, tc := range []struct {
		name         string
		above, below []string
		at           int    // see lheHeader
		end          string // what follows the header
		want         int    // for ARTICLE; 220 stands for the code of each command
		nntp         bool   // fetched with ARTICLE
	}{
		{"no CR line", nil, []string{other}, 0, body, 480, false},
		{"CR line above Newsgroups", nil, []string{"\r", other}, 0, body, 480, false},
		{"CR line first", []string{"\r"}, []string{other}, 0, body, 480, false},
		{"CR line last", nil, []string{other, "\r"}, 0, body, 480, false},
		{"two CR lines", nil, []string{"\r", "\r", other}, 0, body, 480, false},
		{"line of two CRs", nil, []string{"\r\r", other}, 0, body, 480, false},
		{"CR line above Xref", nil, []string{allowed, "\r", "Xref: spool.example.test e2e.other:1"}, 0, body, 480, false},
		{"CR line in a folded Newsgroups", nil, []string{other + ",", "\r", " e2e.test"}, 0, body, 480, false},
		{"allowed group in the body", nil, []string{other}, 0, xref, 480, false},
		{"Newsgroups too long to keep", nil, []string{other + strings.Repeat(",e2e.other", 1700)}, 0, body, 480, false},
		{"allowed group, no CR line", nil, []string{allowed}, 0, body, 220, false},
		{"allowed group below the CR line", nil, []string{"\r", allowed}, 0, body, 220, false},
		{"no groups, CR line", nil, []string{"\r", last}, 0, body, 220, false},
		{"no groups", nil, nil, 0, body, 220, false},
		{"no groups, body past the read", nil, nil, 0, "\n" + strings.Repeat("body line\n", limit/8), 220, false},
		{"empty line last in the read", []string{allowed}, []string{last}, limit - len(last) - 2, body, 220, false},
		{"empty line just past the read", []string{allowed}, []string{last}, limit - len(last) - 1, body, 220, true},
		{"long header, allowed group first", []string{allowed}, []string{last}, limit, body, 220, true},
		{"long header, other group first", []string{other}, []string{last}, limit, body, 480, true},
		{"long header, allowed group last", nil, []string{allowed}, limit, body, 220, true},
		{"long header, CR line, other group last", []string{"\r"}, []string{other}, limit, body, 480, true},
		{"read ends in Newsgroups", nil, []string{allowed + "ing"}, limit - len(allowed), body, 480, true},
		{"CR line and no empty line", nil, []string{"\r", other}, 0, "", 430, true},
		{"all lines end in CR", nil, []string{other}, 0, xref, 430, true},
		{"all lines end in CR, long body", nil, []string{other}, 0, xref + strings.Repeat("body line\n", limit/8), 430, true},
		{"all lines end in CR, allowed group", nil, []string{allowed}, 0, body, 430, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, id := t.TempDir(), msgID(t)
			text := strings.Join(lheHeader(t, id, tc.above, tc.below, tc.at), "\n") + "\n" + tc.end
			if strings.HasPrefix(tc.name, "all lines end in CR") {
				text = strings.ReplaceAll(text, "\n", "\r\n")
			}
			lheStore(t, dir, id, text)
			s, sp := lheFileReader(t, dir, dir, 0)
			for i, got := range lheAsk(t, s, lheLimited, lheCmds(id)...) {
				want := strconv.Itoa(tc.want) + " "
				if tc.want == 220 {
					want = []string{"220 ", "221 ", "222 ", "223 "}[i]
				}
				if !strings.HasPrefix(got, want) {
					t.Errorf("limited reader, %s: %q, want %s", lheCmds(id)[i], lheShort(got), want)
				}
			}
			// a reader without a groups list is checked too, its list is "*": it may read any
			// group that is found (none is when the only line is over the 16 KiB kept)
			want := "220 "
			if tc.want == 430 {
				want = "430 "
			} else if strings.HasSuffix(tc.name, "too long to keep") {
				want = "480 "
			}
			if got := lheAsk(t, s, lheAll, "ARTICLE "+id)[0]; !strings.HasPrefix(got, want) {
				t.Errorf("reader with all groups, ARTICLE: %q, want %s", lheShort(got), want)
			}
			fetched := 0
			if tc.nntp {
				fetched = 5
			}
			if w, a := sp.Count("WHEREIS"), sp.Count("ARTICLE"); w != 5 || a != fetched {
				t.Errorf("the reader sent %d whereis and %d article, want 5 and %d", w, a, fetched)
			}
		})
	}
}

// TestLocalspoolHeaderEndPastFile (D-421): the spool server names an offset past the end of the
// file. Nothing can be read there for the check of the reader's groups, so dreaderd asks for the
// article with ARTICLE: 220 for one in a group the reader may read, 480 for another. Fails on
// main: 480 for both, without a request for the article.
func TestLocalspoolHeaderEndPastFile(t *testing.T) {
	dir := t.TempDir()
	s, sp := lheFileReader(t, dir, dir, 1<<20)
	for n, tc := range []struct{ group, want string }{{"e2e.test", "220 "}, {"e2e.other", "480 "}} {
		id := msgID(t)
		lheStore(t, dir, id, strings.Join(lheHeader(t, id, nil, []string{"Newsgroups: " + tc.group}, 0), "\n")+"\n\nbody\n")
		if got := lheAsk(t, s, lheLimited, "ARTICLE "+id)[0]; !strings.HasPrefix(got, tc.want) || sp.Count("ARTICLE") != n+1 {
			t.Errorf("limited reader, article in %s: %q after %d article sent, want %safter %d", tc.group, got, sp.Count("ARTICLE"), tc.want, n+1)
		}
	}
}

// TestLocalspoolHeaderEndReadError: the reader can open what the spool server names, but not read
// it (a directory). Nothing is decided from it: dreaderd asks for the article with ARTICLE, and
// ARTICLE, HEAD, BODY and STAT give it when it is in a group the reader may read, and 480 for
// another. The log names the file and the error. Skipped where read() of a directory works
// (NetBSD). Fails on main: 480 for both, without a request for the article and without a line in
// the log.
func TestLocalspoolHeaderEndReadError(t *testing.T) {
	if !dirReadFails(t) {
		// what it gives begins with the inode number, and an octet 0x0a there is an empty line
		t.Skip("read() of a directory works here")
	}
	dir, local := t.TempDir(), t.TempDir()
	s, sp := lheFileReader(t, dir, local, 0)
	for n, group := range []string{"e2e.test", "e2e.other"} {
		id := msgID(t)
		lheStore(t, dir, id, strings.Join(lheHeader(t, id, nil, []string{"Newsgroups: " + group}, 0), "\n")+"\n\nbody\n")
		if err := os.Mkdir(filepath.Join(local, strings.Trim(id, "<>")+".art"), 0o755); err != nil {
			t.Fatal(err)
		}
		for i, got := range lheAsk(t, s, lheLimited, lheCmds(id)...) {
			want := []string{"220 ", "221 ", "222 ", "223 "}[i]
			if group == "e2e.other" {
				want = "480 "
			}
			if !strings.HasPrefix(got, want) {
				t.Errorf("limited reader, article in %s, %s: %q, want %s", group, lheCmds(id)[i], got, want)
			}
		}
		if w, a := sp.Count("WHEREIS"), sp.Count("ARTICLE"); w != 4*(n+1) || a != w {
			t.Errorf("the reader sent %d whereis and %d article, want %d of each", w, a, 4*(n+1))
		}
	}
	if l := generalLog(s); strings.Count(l, "cannot read the header of ") != 8 || strings.Contains(l, " bytes read of ") {
		t.Errorf("general.log, want 8 lines \"cannot read the header of\":\n%s", l)
	}
}

// TestLocalspoolHeaderEndNextServer: the first spool server sends the start of a header that
// names a group the reader may read and closes the connection; the next one names a file, whose
// header names another group. Only the header of the file counts: 480. Passes on main, which kept
// no header lines for the check of a file (a control).
func TestLocalspoolHeaderEndNextServer(t *testing.T) {
	dir, id := t.TempDir(), msgID(t)
	lheStore(t, dir, id, strings.Join(lheHeader(t, id, nil, []string{"Newsgroups: e2e.other"}, 0), "\n")+"\n\nbody\n")
	sp1 := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			if strings.HasPrefix(strings.ToLower(line), "article ") {
				c.WriteLines("220 0 "+id+" article", "Newsgroups: e2e.test")
				c.Sleep(300 * time.Millisecond)
				return
			}
			c.WriteLines("200 reader mode") // MODE READER, see lheSpool
		}
	}})
	sp2 := lheSpool(t, "127.0.0.2:0", dir, 0)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: sp1.Addr(), Access: lheAccess, Files: map[string]string{
		"dserver.hosts": "127.0.0.1\ts1p" + strconv.Itoa(sp1.Port()) + "M\n127.0.0.2\ts2p" + strconv.Itoa(sp2.Port()) + "M localspool=" + dir + "\n"}})
	waitSpoolConnects(t, s, "127.0.0.1", "127.0.0.2")
	if got := lheAsk(t, s, lheLimited, "ARTICLE "+id)[0]; !strings.HasPrefix(got, "480 ") {
		t.Errorf("limited reader, ARTICLE: %q, want 480", got)
	}
	if a, w, a2 := sp1.Count("ARTICLE"), sp2.Count("WHEREIS"), sp2.Count("ARTICLE"); a != 1 || w != 1 || a2 != 0 {
		t.Errorf("%d article to the first server, %d whereis and %d article to the next one, want 1, 1 and 0", a, w, a2)
	}
}

// lheSame compares the replies of two readers to the same commands.
func lheSame(t *testing.T, cmds, nntp, local []string) {
	t.Helper()
	for i := range cmds {
		if nntp[i] != local[i] {
			t.Errorf("%s: localspool differs from the fetch over NNTP\nNNTP:       %q\nlocalspool: %q",
				cmds[i], lheShort(nntp[i]), lheShort(local[i]))
		}
	}
}

// TestLocalspoolHeaderEndSameBytes: ARTICLE, HEAD, BODY and STAT by message-id give a reader
// without a groups list the same bytes from a file with LF line ends as from a fake spool server
// that sends the same lines over NNTP, with a line of one or more CRs first, last, twice or in
// the middle of the header, and at the end of the 64 KiB dreaderd reads at a time. The control
// is the article without that line. Fails on main in every other case: the header ended at the
// line, which was sent as an empty line; a line of a CR and white space was an error; and of a
// short line that ends in a CR only the CR was left out.
func TestLocalspoolHeaderEndSameBytes(t *testing.T) {
	const ng, after, bufsize = "Newsgroups: e2e.test", "X-After-Cr: 1", 65536
	for _, tc := range []struct {
		name         string
		above, below []string
		at           int // see lheHeader
	}{
		{"no CR line", nil, []string{ng}, 0},
		{"first", []string{"\r"}, []string{ng}, 0},
		{"middle", nil, []string{"\r", ng}, 0},
		{"last", nil, []string{ng, "\r"}, 0},
		{"twice in a row", nil, []string{"\r", "\r", ng}, 0},
		{"twice", []string{"\r"}, []string{ng, "\r"}, 0},
		{"line of two CRs", nil, []string{"\r\r", ng}, 0},
		{"line of three CRs last", nil, []string{ng, "\r\r\r"}, 0},
		{"CR and a header name", nil, []string{ng, "\rPath: other.example!x", after}, 0},
		{"CR and white space", nil, []string{ng, "\r folded", after}, 0},
		{"short line that ends in a CR", nil, []string{ng, "X:1\r", after}, 0},
		{"read ends before the CR line", []string{ng}, []string{"\r", after}, bufsize},
		{"read ends in the CR line", []string{ng}, []string{"\r", after}, bufsize - 1},
		{"read ends after the CR line", []string{ng}, []string{"\r", after}, bufsize - 2},
		{"read ends before the empty line", []string{ng}, []string{"\r"}, bufsize - 2},
		{"header longer than the check reads", []string{ng}, []string{"\r", after}, 256 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, id := t.TempDir(), msgID(t)
			head, body := lheHeader(t, id, tc.above, tc.below, tc.at), []string{"first", "", ".", "last"}
			st, spool := spoolStore(t)
			st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
			wire := NewReaderSite(t, ReaderOptions{Spool: spool, Access: lheAccess})
			local, _ := lheFileReader(t, dir, dir, 0)
			lheStore(t, dir, id, strings.Join(head, "\n")+"\n\n"+strings.Join(body, "\n")+"\n")
			cmds := lheCmds(id)
			nntp := lheAsk(t, wire, lheAll, cmds...)
			lheSame(t, cmds, nntp, lheAsk(t, local, lheAll, cmds...))
			// the reference itself: the whole header in HEAD, the body in BODY
			if h := nntp[1]; !strings.Contains(h, "\r\n"+ng+"\r\n") || strings.Contains(h, "\r\nfirst\r\n") {
				t.Errorf("HEAD over NNTP: %q", lheShort(h))
			}
			if b := nntp[2]; !strings.HasSuffix(b, "\r\nfirst\r\n\r\n..\r\nlast\r\n") || strings.Contains(b, ng) {
				t.Errorf("BODY over NNTP: %q", lheShort(b))
			}
		})
	}
}

// TestLocalspoolHeaderEndDiablo: the same with a real diablo as the spool server, which gets the
// article with IHAVE. Two readers ask it, one over NNTP and one with localspool=: a reader
// without a groups list gets the same bytes from both, and a reader limited to e2e.test gets 480
// for the article, which is in e2e.other, from both. With a text spool the localspool reader
// sends the feeder WHEREIS and no ARTICLE. An article of a gzip spool or a wireformat one is
// not read from the file (WHEREIS is refused, ARTICLE follows), and neither is one whose header
// does not end in the 256 KiB read for the check. A feeder that takes a line of a
// lone CR for the end of the header refuses an article whose Newsgroups comes after it (437):
// that case is skipped then. Fails on main for the CR line with a header line after it and for
// the line of two CRs: ARTICLE has an empty line there and HEAD ends there.
func TestLocalspoolHeaderEndDiablo(t *testing.T) {
	const ng, after = "Newsgroups: e2e.other", "X-After-Cr: 1"
	for _, tc := range []struct {
		name      string
		so        SiteOptions
		below     []string
		mayRefuse bool
		inPlace   bool // served from the file
	}{
		{"no CR line", SiteOptions{}, []string{ng, after}, false, true},
		{"CR line", SiteOptions{}, []string{ng, "\r", after}, false, true},
		{"two CR lines", SiteOptions{}, []string{ng, "\r", "\r", after}, false, true},
		{"line of two CRs above Newsgroups", SiteOptions{}, []string{"\r\r", ng, after}, false, true},
		{"CR line above Newsgroups", SiteOptions{}, []string{"\r", ng, after}, true, true},
		{"CR line, header over 256 KiB", SiteOptions{Config: map[string]string{"feedermaxheadersize": "1m"}},
			slices.Concat([]string{ng, "\r"}, lsPad(300*1024), []string{after}), false, false},
		{"CR line, gzip", SiteOptions{SpoolCtl: compressedSpoolCtl}, []string{ng, "\r", after}, false, false},
		{"CR line, wireformat", SiteOptions{Config: map[string]string{"wireformat": "on"}}, []string{"\r", ng, after}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dir := lsFeeder(t, tc.so)
			id := msgID(t)
			art := append(lheHeader(t, id, nil, tc.below, 0), "", "first", "", ".", "last")
			p := f.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(art))
			code, line, err := p.ReadStatus()
			if code == 437 && tc.mayRefuse {
				t.Skipf("this feeder ends the header at the line and refuses the article: %q", line)
			}
			if err != nil || code != 235 {
				t.Fatalf("IHAVE %s: %q, %v, want 235", id, line, err)
			}
			p.ExpectCmd(205, "QUIT")
			wire, _ := lsReader(t, f, "", nil, lheAccess)
			local, px := lsReader(t, f, dir, nil, lheAccess)
			cmds := lheCmds(id)
			nntp := lheAsk(t, wire, lheAll, cmds...)
			lheSame(t, cmds, nntp, lheAsk(t, local, lheAll, cmds...))
			if h := nntp[1]; !strings.Contains(h, "\r\n"+ng+"\r\n") || !strings.HasSuffix(h, "\r\n"+after+"\r\n") {
				t.Errorf("HEAD over NNTP: %q", lheShort(h))
			}
			for _, s := range []*Site{wire, local} {
				for i, got := range lheAsk(t, s, lheLimited, cmds...) {
					if !strings.HasPrefix(got, "480 ") {
						t.Errorf("limited reader, localspool %v, %s: %q, want 480", s == local, cmds[i], lheShort(got))
					}
				}
			}
			article := 0
			if !tc.inPlace {
				article = 2 * len(cmds)
			}
			if w, a := px.count("whereis"), px.count("article"); w != 2*len(cmds) || a != article {
				t.Errorf("the localspool reader sent %d whereis and %d article, want %d and %d", w, a, 2*len(cmds), article)
			}
		})
	}
}

// TestLocalspoolHeaderEndByNumber: ARTICLE, HEAD, BODY and STAT by article number: the header
// comes from the reader's overview and the body from the spool file, after the empty line that
// ends the header there, not after a line of a lone CR. The replies of a reader with localspool=
// are those of one that asks the feeder over NNTP. Passes on main (a control).
func TestLocalspoolHeaderEndByNumber(t *testing.T) {
	f, dir := lsFeeder(t, SiteOptions{})
	art := newArticle(msgID(t), "e2e.test", "header end by number", "first", "", ".", "last")
	art = slices.Insert(art, slices.Index(art, ""), "\r", "X-After-Cr: 1")
	lsStore(t, f, art)
	cmds := []string{"ARTICLE 1", "HEAD 1", "BODY 1", "STAT 1"}
	var got [2][]string
	for i, d := range []string{"", dir} {
		s, _ := lsReader(t, f, d, nil, lheAccess)
		lsStore(t, s, art)
		testkit.WaitFor(t, testkit.Deadline(), "the article in GROUP e2e.test", func() bool {
			return strings.HasPrefix(lheAsk(t, s, lheAll, "GROUP e2e.test")[0], "211 1 1 1 ")
		})
		got[i] = lheAsk(t, s, lheAll, cmds...)
	}
	lheSame(t, cmds, got[0], got[1])
	if b := got[1][2]; !strings.HasPrefix(b, "222 1 ") || !strings.HasSuffix(b, "\r\nfirst\r\n\r\n..\r\nlast\r\n") || strings.Contains(b, "X-After-Cr") {
		t.Errorf("BODY 1 with localspool: %q", b)
	}
}
