package e2e

// D-599: dreaderd puts the cluster name of the vserver into the Path and the Xref line of an
// article that a client reads (NNSpoolResponse2() in dreaderd/spool.c, DumpArticleFromCache() in
// dreaderd/cache.c, DumpOVHeaders() in dreaderd/nntp.c, dreaderd/dfa.c). The rest of the line goes
// out as it came, whatever its length.

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// countedLine returns start, then elem (a format for a number) with 0, 1, 2 and so on, cut so that
// it has n bytes with end behind it: a part that is missing, doubled or out of place shows.
func countedLine(start, elem string, n int, end string) string {
	var b strings.Builder
	b.WriteString(start)
	for i := 0; b.Len() < n-len(end); i++ {
		fmt.Fprintf(&b, elem, i)
	}
	return b.String()[:n-len(end)] + end
}

// pathXrefCase is a Path and an Xref header, each with its folded lines, as they are stored and as
// a client gets them.
type pathXrefCase struct {
	name                           string
	path, xref, wantPath, wantXref []string
}

// pathXrefCases returns the cases for a cluster name. The Xref names article n of e2e.test, n
// counted from 1 in the order of the cases, and other groups that the reader does not have.
func pathXrefCases(cluster string) []pathXrefCase {
	const pathElem, xrefElem = "p%05d.example!", " e2e.x%05d:77"
	const pathEnd, xrefEnd = "!path.end!not-for-mail", " e2e.last:12345"
	var cases []pathXrefCase
	xref := func(host string, size int) string { // size: with the cluster name as the host
		return countedLine("Xref: "+host+fmt.Sprintf(" e2e.test:%d", len(cases)+1), xrefElem, size+len(host)-len(cluster), xrefEnd)
	}
	for _, c := range []struct {
		name string
		size int // of both lines as the client gets them, without the CRLF
	}{
		{"short", 600},
		{"8189 bytes", 8189}, // the longest line that came whole before
		{"8190 bytes", 8190},
		{"60000 bytes", 60000}, // about the longest that a feeder takes with the default feedermaxheadersize
		{"200000 bytes", 200000},
	} {
		path := countedLine("Path: ", pathElem, c.size-len(cluster)-1, pathEnd)
		cases = append(cases, pathXrefCase{c.name, []string{path}, []string{xref("spool.example.test", c.size)},
			[]string{"Path: " + cluster + "!" + path[len("Path: "):]}, []string{xref(cluster, c.size)}})
	}
	// only the first line of a folded header is changed, and the fold stays where it is
	path := countedLine("Path: ", pathElem, 20000, "!fold")
	pathMore := []string{countedLine("\t!", pathElem, 20000, "!fold2"), " " + pathEnd}
	xrefMore := []string{countedLine("\te2e.f:1", xrefElem, 20000, xrefEnd), " e2e.f2:2"}
	cases = append(cases, pathXrefCase{"folded", append([]string{path}, pathMore...), append([]string{xref("spool.example.test", 20000)}, xrefMore...),
		append([]string{"Path: " + cluster + "!" + path[len("Path: "):]}, pathMore...), append([]string{xref(cluster, 20000)}, xrefMore...)})
	// the Path has the name already
	path = countedLine("Path: "+cluster+"!", pathElem, 20000, pathEnd)
	return append(cases, pathXrefCase{"own name first", []string{path}, []string{xref("spool.example.test", 20000)},
		[]string{path}, []string{xref(cluster, 20000)}})
}

// joinFolds is the value of a header as HDR and OVER give it: the folded lines joined by a space.
func joinFolds(lines []string) string {
	_, v, _ := strings.Cut(lines[0], ": ")
	for _, l := range lines[1:] {
		v += " " + strings.TrimLeft(l, " \t")
	}
	return v
}

// sameLines reports the first line of got that is not the one of want, without printing long lines
// whole.
func sameLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		switch {
		case i >= len(got):
			t.Errorf("%s: %d lines, want %d; line %d, %.40q, is missing", what, len(got), len(want), i+1, want[i])
		case i >= len(want):
			t.Errorf("%s: %d lines, want %d; line %d is %.40q", what, len(got), len(want), i+1, got[i])
		case got[i] != want[i]:
			g, w := got[i], want[i]
			at := 0
			for at < len(g) && at < len(w) && g[at] == w[at] {
				at++
			}
			t.Errorf("%s: line %d, %.20q, has %d bytes, want %d; after %d bytes comes %.40q, want %.40q",
				what, i+1, w, len(g), len(w), at, g[at:], w[at:])
		default:
			continue
		}
		return
	}
}

// TestReaderPathXrefWhole: articles with Path and Xref lines of up to 200000 bytes, one of them
// folded, are read by Message-ID (from the spool server, and with readercache on from the cache)
// and by number (the header comes from the overview), with a short cluster name and with the
// longest one. ARTICLE and HEAD give every line whole, with the cluster name in place of the
// server name in the Xref and in front of the Path; HDR, OVER and XPAT, which change nothing, give
// the whole value.
func TestReaderPathXrefWhole(t *testing.T) {
	for _, tc := range []struct{ name, cache, cluster string }{
		{"spool server", "off", "news.example.test"},
		{"cache", "on", "news.example.test"},
		{"spool server, long name", "off", dnsName("cl", 255)},
		{"cache, long name", "on", dnsName("cl", 255)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool,
				Config: map[string]string{"readercache": tc.cache, "readerxrefslavehost": "spool.example.test"},
				Access: strings.Replace(DefaultReaderAccess, "    hostname "+PathHost+"\n",
					"    hostname "+PathHost+"\n    clustername "+tc.cluster+"\n", 1)})
			cases := pathXrefCases(tc.cluster)
			body := []string{"Path: in the body", ".dot", "last"}
			ids, heads, wants := make([]string, len(cases)), make([][]string, len(cases)), make([][]string, len(cases))
			for i, c := range cases {
				ids[i] = msgID(t)
				rest, _ := splitArticle(newArticle(ids[i], "e2e.test", c.name))
				rest = rest[1:] // without the Path
				heads[i] = slices.Concat(c.path, rest, c.xref, []string{"X-After: 1"})
				wants[i] = slices.Concat(c.wantPath, rest, c.wantXref, []string{"X-After: 1"})
				feedReader(t, s, st, "e2e.test", slices.Concat(heads[i], []string{""}, body))
			}
			c, noGroup := s.Reader(t), s.Reader(t)
			c.MaxLine, noGroup.MaxLine = -1, -1
			waitCount(t, c, "e2e.test", len(cases))
			for i, pc := range cases {
				art := slices.Concat(wants[i], []string{""}, body)
				read := func(code int, cmd, arg string, want []string) {
					t.Helper()
					c.ExpectCmd(code, "%s %s", cmd, arg)
					sameLines(t, pc.name+": "+cmd+" "+arg, c.ReadDotLines(), want)
				}
				before := spool.Count("ARTICLE")
				read(220, "ARTICLE", ids[i], art)
				read(220, "ARTICLE", ids[i], art)
				read(221, "HEAD", ids[i], wants[i])
				n := map[string]int{"off": 3, "on": 1}[tc.cache]
				if got := spool.Count("ARTICLE") - before; got != n {
					t.Errorf("%s: the reader asked the spool server %d times for the article, want %d", pc.name, got, n)
				}
				num := fmt.Sprint(i + 1)
				read(220, "ARTICLE", num, art)
				read(221, "HEAD", num, wants[i])
				path, xref := joinFolds(pc.path), joinFolds(pc.xref)
				read(225, "HDR Path", num, []string{num + " " + path})
				read(225, "HDR Xref", num, []string{num + " " + xref})
				read(221, "XPAT Path", num+" *!not-for-mail", []string{num + " " + path})
				for _, arg := range []string{num, ids[i]} {
					c.ExpectCmd(224, "OVER %s", arg)
					over := c.ReadDotLines()
					if len(over) != 1 {
						t.Fatalf("%s: OVER %s: %d lines, want 1", pc.name, arg, len(over))
					}
					sameLines(t, pc.name+": the last field of OVER "+arg, []string{over[0][strings.LastIndex(over[0], "\t")+1:]}, []string{"Xref: " + xref})
				}
				// without a group: from the spool server (HEAD), not from the overview
				for _, h := range []struct{ name, value string }{{"Path", path}, {"Xref", xref}} {
					noGroup.ExpectCmd(225, "HDR %s %s", h.name, ids[i])
					sameLines(t, pc.name+": HDR "+h.name+" by Message-ID", noGroup.ReadDotLines(), []string{"0 " + h.value})
				}
			}
			c.ExpectCmd(205, "QUIT")
			noGroup.ExpectCmd(205, "QUIT")
		})
	}
}

// TestReaderPathXrefKeptByNumber (D-718): a vserver with noxrefhostupdate or noreadpath changed
// the Xref or Path line all the same when the article was asked for by number, where the header
// comes from the overview. ARTICLE and HEAD by number must give both lines as by Message-ID.
func TestReaderPathXrefKeptByNumber(t *testing.T) {
	const cluster = "news.example.test"
	const path, xref = "Path: a.example!not-for-mail", "Xref: spool.example.test e2e.test:1"
	const newPath, newXref = "Path: " + cluster + "!a.example!not-for-mail", "Xref: " + cluster + " e2e.test:1"
	for _, tc := range []struct{ option, path, xref string }{
		{"noxrefhostupdate yes", newPath, xref},
		{"noreadpath yes", path, newXref},
	} {
		t.Run(tc.option, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool,
				Config: map[string]string{"readerxrefslavehost": "spool.example.test"},
				Access: strings.Replace(DefaultReaderAccess, "    hostname "+PathHost+"\n",
					"    hostname "+PathHost+"\n    clustername "+cluster+"\n    "+tc.option+"\n", 1)})
			id := msgID(t)
			rest, _ := splitArticle(newArticle(id, "e2e.test", "as stored"))
			feedReader(t, s, st, "e2e.test", slices.Concat([]string{path}, rest[1:], []string{xref, "", "body"}))
			c := s.Reader(t)
			waitCount(t, c, "e2e.test", 1)
			head := slices.Concat([]string{tc.path}, rest[1:], []string{tc.xref})
			for _, arg := range []string{id, "1"} {
				c.ExpectCmd(220, "ARTICLE %s", arg)
				sameLines(t, "ARTICLE "+arg, c.ReadDotLines(), slices.Concat(head, []string{"", "body"}))
				c.ExpectCmd(221, "HEAD %s", arg)
				sameLines(t, "HEAD "+arg, c.ReadDotLines(), head)
			}
			c.ExpectCmd(205, "QUIT")
		})
	}
}

// TestLocalspoolPathXrefWhole: the same articles, read from the file of the spool server
// (localspool=), come out as when they are fetched over NNTP, byte for byte. Not the one with a
// header of more than 256 KiB: dreaderd fetches it over NNTP in any case (ACC_LOCAL_MAX in
// dreaderd/spool.c).
func TestLocalspoolPathXrefWhole(t *testing.T) {
	for _, c := range pathXrefCases(PathHost) {
		if c.name == "200000 bytes" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			id := msgID(t)
			rest := lsHead(id)
			body := []string{"body", ".", "end"}
			nntp, local := lsBothWays(t, slices.Concat(c.path, rest, c.xref), body)
			want := client.Stuff(slices.Concat(c.wantPath, rest, c.wantXref, []string{""}, body))
			for _, got := range []struct {
				way string
				raw []byte
			}{{"NNTP", nntp}, {"localspool", local}} {
				if !bytes.Equal(got.raw, []byte(want)) {
					sameLines(t, got.way, strings.Split(string(got.raw), "\r\n"), strings.Split(want, "\r\n"))
				}
			}
		})
	}
}

// TestReaderPathXrefBareLF: a Path or Xref line that ends in a bare LF, with a line of only a dot
// behind it, which is data there and not stuffed (RFC 3977 3.1.1): ARTICLE and HEAD by Message-ID
// give both lines with the line ends they came with, from the spool server and from the cache.
// With a CRLF in the place of the bare LF the dot would end the reply. A Subject line with the
// same bytes, in which dreaderd changes nothing, is the control.
func TestReaderPathXrefBareLF(t *testing.T) {
	for _, cache := range []string{"off", "on"} {
		for _, name := range []string{"Path", "Xref", "Subject"} {
			t.Run("cache "+cache+", "+name, func(t *testing.T) {
				id := msgID(t)
				header := func(path, xref string) string {
					var b strings.Builder
					for _, l := range [][2]string{{"Path", path + "e2e.peer!not-for-mail"}, {"Xref", xref + " e2e.test:1"}, {"Subject", "bare LF"}} {
						b.WriteString(l[0] + ": " + l[1])
						if l[0] == name {
							b.WriteString("\n.")
						}
						b.WriteString("\r\n")
					}
					return b.String() + "From: E2E Test <e2e@example.invalid>\r\nNewsgroups: e2e.test\r\nMessage-ID: " + id +
						"\r\nDate: Thu, 26 Nov 2026 20:00:00 +0000\r\n"
				}
				const body = "\r\nbody\r\nlast\r\n"
				var asked atomic.Int32
				spool := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
					for {
						line, err := c.ReadLine()
						if err != nil {
							return
						}
						if f := strings.Fields(line); len(f) < 2 || !strings.EqualFold(f[0], "article") {
							_ = c.WriteLines("500 unknown command")
							continue
						}
						asked.Add(1)
						if _, err := c.Raw().Write([]byte("220 0 " + id + "\r\n" + header("", "spool.example.test") + body + ".\r\n")); err != nil {
							return
						}
					}
				}})
				s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercache": cache}})
				c := dialRaw(t, s.Addr)
				want := header(PathHost+"!", PathHost)
				for _, r := range []struct{ cmd, code, want string }{
					{"ARTICLE", "220 ", want + body}, // fills the cache
					{"ARTICLE", "220 ", want + body},
					{"HEAD", "221 ", want},
				} {
					fmt.Fprintf(c.c, "%s %s\r\n", r.cmd, id)
					if st := c.line(); !strings.HasPrefix(st, r.code) {
						t.Fatalf("%s: %q, want %s", r.cmd, st, r.code)
					}
					if raw, ok := rfcBlock(c.r, 1<<20); !ok || string(raw) != r.want {
						t.Fatalf("%s: %q (ended %v), want %q", r.cmd, raw, ok, r.want)
					}
				}
				fmt.Fprintf(c.c, "DATE\r\n")
				if st := c.line(); !strings.HasPrefix(st, "111 ") {
					t.Errorf("DATE after the articles: %q, want 111", st)
				}
				if n, want := asked.Load(), map[string]int32{"off": 3, "on": 1}[cache]; n != want {
					t.Errorf("%d ARTICLE commands at the spool server, want %d", n, want)
				}
			})
		}
	}
}
