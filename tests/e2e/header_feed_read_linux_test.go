package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestHeaderFeedReadsHeaders: for a header-only feed dnewslink reads the headers from the spool
// and not the rest of the body, unless it needs the body: a control message, -L with neither a
// line count in the queue line nor a Lines: header, and an article file without a spool header. What the peer gets is the same
// either way, and a missing terminator after the article is still found.
func TestHeaderFeedReadsHeaders(t *testing.T) {
	so := preloadShim(t, "spoolpread", withMark(spoolPreadSource))
	const nlines = 3000
	body := dropHdrLines(strings.Repeat("b", 70), nlines)
	long := make([]string, 200)
	for i := range long {
		long[i] = fmt.Sprintf("X-Long-%d: %s", i, strings.Repeat("h", 60))
	}
	for _, tc := range []struct {
		name  string
		wire  string
		head  []string // more header lines
		args  []string // for dnewslink, with -H
		noL   bool     // take the line count out of the queue line
		plain bool     // send the article from a file of its own, without a spool header
		bad   bool     // overwrite the terminator in the spool file
		whole bool     // the body has to be read
	}{
		{name: "wire", wire: "on"},
		{name: "not-wire", wire: "off"},
		{name: "long-headers", wire: "on", head: long},
		{name: "old-queue-line", wire: "on", noL: true},
		{name: "lines", wire: "on", args: []string{"-L"}},
		{name: "lines-line-old-queue-line", wire: "on", head: []string{"Lines: 3000"}, args: []string{"-L"}, noL: true},
		{name: "lines-old-queue-line", wire: "on", args: []string{"-L"}, noL: true, whole: true},
		{name: "lines-old-queue-line-not-wire", wire: "off", args: []string{"-L"}, noL: true, whole: true},
		{name: "control", wire: "on", head: []string{"Control: checkgroups"}, whole: true},
		{name: "no-spool-header", wire: "off", noL: true, plain: true, whole: true},
		{name: "no-terminator", wire: "on", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: OutNewsfeeds, Config: map[string]string{"wireformat": tc.wire}})
			id := msgID(t)
			top, _ := splitArticle(newArticle(id, "e2e.test", "header feed"))
			art := append(append(append(top, tc.head...), "X-Last: end", ""), body...)
			p := s.Peer(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(art))
			p.ExpectStatus(235, "IHAVE "+id)
			p.ExpectCmd(205, "QUIT")

			q := strings.Fields(s.waitQueue(t, OutLabel, 1)[0])
			_, sz, _ := strings.Cut(q[2], ",")
			size, err := strconv.Atoi(sz)
			if err != nil {
				t.Fatalf("queue line %q: %v", q, err)
			}
			size -= 24 // the spool header
			lineCount := " L" + strconv.Itoa(nlines)
			line := strings.Join(q, " ")
			if !strings.Contains(line+" ", lineCount+" ") {
				t.Fatalf("queue line %q has no%s", line, lineCount)
			}
			if tc.noL {
				line = strings.Replace(line, lineCount, "", 1)
			}
			if tc.plain {
				text := strings.Join(art, "\n") + "\n"
				size = len(text)
				file := filepath.Join(filepath.Dir(onlySpoolFile(t, s)), "plain")
				if err := os.WriteFile(file, []byte(text+"\x00"), 0o644); err != nil {
					t.Fatal(err)
				}
				line = filepath.Join(filepath.Dir(q[0]), "plain") + " " + id + " 0," + strconv.Itoa(size)
			}
			if err := os.WriteFile(filepath.Join(s.Dir, "dqueue", OutLabel), []byte(line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.bad {
				file := onlySpoolFile(t, s)
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				b[len(b)-1] = 'x'
				if err := os.WriteFile(file, b, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			mark := filepath.Join(t.TempDir(), "mark")
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark)
			fp := newFramingPeer(t)
			args := append([]string{"-b", OutLabel, "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10", "-H"}, tc.args...)
			out := s.Run(t, "dnewslink", args...)
			_, arts, _ := fp.result()

			read := 0
			for _, l := range shimMarked(mark, " read ") {
				n, _ := strconv.Atoi(l[strings.LastIndex(l, " ")+1:])
				read += n
			}
			if tc.whole && read < size || !tc.whole && (read == 0 || read > 20000) {
				t.Errorf("dnewslink read %d bytes of the article of %d from the spool, whole article wanted: %v", read, size, tc.whole)
			}
			if tc.bad {
				log, err := os.ReadFile(filepath.Join(s.Dir, "log", "general.log"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(log), "article batch corrupted") || len(arts) != 0 {
					t.Errorf("the missing terminator was not found, the peer read %d articles", len(arts))
				}
				return
			}
			if len(arts) != 1 {
				t.Fatalf("the peer read %d articles, want 1\n%s", len(arts), out)
			}
			got := blockLines(arts[0].raw)
			for _, h := range append([]string{"Message-ID: " + id, "X-Last: end"}, tc.head...) {
				name, want, _ := strings.Cut(h, ": ")
				if v := headerValue(got, name); v != want {
					t.Errorf("%s: %q, want %q", name, v, want)
				}
			}
			want := strconv.Itoa(size)
			if !tc.noL {
				want += " " + strconv.Itoa(nlines)
			}
			if v := headerValue(got, "Bytes"); v != want {
				t.Errorf("Bytes: %q, want %q", v, want)
			}
			if len(tc.args) > 0 {
				if v := headerValue(got, "Lines"); v != strconv.Itoa(nlines) {
					t.Errorf("Lines: %q, want %d", v, nlines)
				}
			}
			_, sent := splitArticle(got)
			if tc.name == "control" {
				if strings.Join(sent, "\n") != strings.Join(body, "\n") {
					t.Errorf("the body of the control message is not whole: %d lines", len(sent))
				}
			} else if len(sent) != 0 {
				t.Errorf("a header-only feed sent %d body lines", len(sent))
			}
		})
	}
}
