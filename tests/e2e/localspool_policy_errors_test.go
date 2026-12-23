package e2e

// With localspool= in dserver.hosts dreaderd reads an article from the spool file that the spool
// server names (dreaderd/spool.c NNGetLocal1(), dreaderd/dfa.c). The client must get what it gets
// for an article fetched over NNTP: its age limit holds, STAT is one line, and an article that
// cannot be read ends in one answer.

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestLocalspoolAgeLimit (D-551): a real diablo (plain text spool) behind localspool=, and one
// article, asked for more than 2 s after it was stored. A reader without a limit gets it from the
// file. With maxagepolicy 1 ARTICLE, HEAD, BODY and STAT by Message-ID get 430 and ARTICLE and BODY
// by number 423, as over NNTP; with maxagepolicy 3600 the article is served. A request with a
// limit goes to the spool server with ARTICLE, which judges the age. Fails before the fix: the
// file was sent whatever its age.
func TestLocalspoolAgeLimit(t *testing.T) {
	f, dir := lsFeeder(t, SiteOptions{})
	art := newArticle(msgID(t), "e2e.test", "aged", "body")
	id := lsStore(t, f, art)[0]
	s, px := lsReader(t, f, dir, nil, "vserverdef DEFAULT\n    hostname "+PathHost+"\nend\n"+
		"readerdef short\n    read yes\n    maxagepolicy 1\nend\n"+
		"readerdef long\n    read yes\n    maxagepolicy 3600\nend\n"+
		"readerdef none\n    read yes\nend\nreaderdef feed\n    feed yes\nend\n"+
		"access 127.0.0.1 short\naccess 127.0.0.3 long\naccess 127.0.0.4 none\naccess "+PeerIP+" feed\n")
	lsStore(t, s, art) // for the requests by number
	time.Sleep(2500 * time.Millisecond)

	none := s.dialFrom(t, "127.0.0.4")
	none.ExpectCmd(220, "ARTICLE %s", id)
	none.ReadDotLines()
	if w, a := px.count("whereis"), px.count("article"); w != 1 || a != 0 {
		t.Fatalf("no limit: %d whereis and %d article sent, want 1 and 0 (served from the file)", w, a)
	}

	short := s.Reader(t)
	waitCount(t, short, "e2e.test", 1)
	for _, tc := range []struct {
		cmd  string
		want int
	}{
		{"ARTICLE " + id, 430}, {"HEAD " + id, 430}, {"BODY " + id, 430}, {"STAT " + id, 430},
		{"ARTICLE 1", 423}, {"BODY 1", 423},
	} {
		code, line := short.Cmd("%s", tc.cmd)
		if code != tc.want {
			t.Errorf("maxagepolicy 1, older than 2 s: %s: %q, want %d", tc.cmd, line, tc.want)
		}
		if code == 220 || code == 221 || code == 222 {
			short.ReadDotLines()
		}
	}

	long := s.dialFrom(t, "127.0.0.3")
	long.ExpectCmd(220, "ARTICLE %s", id)
	long.ReadDotLines()
}

// TestLocalspoolStat (D-552): STAT <message-id> through localspool= is answered with the 223 line
// alone, from the file, and a DATE sent with it gets the next line. Fails before the fix: the
// article and a "." follow the 223.
func TestLocalspoolStat(t *testing.T) {
	f, dir := lsFeeder(t, SiteOptions{})
	id := lsStore(t, f, newArticle(msgID(t), "e2e.test", "stat", "body"))[0]
	s, px := lsReader(t, f, dir, nil, "")
	c := s.Reader(t)
	c.MustSend("STAT " + id + "\r\nDATE\r\n")
	c.ExpectStatus(223, "STAT "+id)
	c.ExpectStatus(111, "DATE after STAT")
	if w, a := px.count("whereis"), px.count("article"); w != 1 || a != 0 {
		t.Errorf("%d whereis and %d article sent, want 1 and 0 (answered from the file)", w, a)
	}
}

// TestLocalspoolBlankFirstLine (D-553): an article whose first header line starts with a blank,
// which a peer can send and diablo stores, comes through localspool= byte for byte as over NNTP,
// from the file. Fails before the fix: ARTICLE gets no answer.
func TestLocalspoolBlankFirstLine(t *testing.T) {
	f, dir := lsFeeder(t, SiteOptions{})
	ids := lsStore(t, f, append([]string{" x"}, newArticle(msgID(t), "e2e.test", "blank", "body")...))
	if _, whereis, article := lsCompare(t, f, dir, nil, "", ids); whereis != 2 || article != 0 {
		t.Errorf("%d whereis and %d article sent, want 2 and 0 (served from the file)", whereis, article)
	}
}

// TestLocalspoolReadError (D-553): read() of the spool file fails (EIO), or finds its end too
// early, after nothing or 128 KiB of the article have been read. The client gets one answer: with
// nothing sent yet the article from the next spool server, or 430 when there is none, else a reply
// that ends with a line of its own that says so: byte for byte the 128 KiB, the end of their last
// line, and that line, also when a body with CRLF line ends is cut between the two. By number the
// headers come from the overview: with a header of over 64 KiB in the file and an error after that,
// nothing of the file has been sent either. The spool server is asked once, with WHEREIS and not
// with ARTICLE after it, the log names the article, and another article comes over the same
// connection to the spool server. Fails before the fix: the client gets no answer, or (after
// 128 KiB) no end of it.
func TestLocalspoolReadError(t *testing.T) {
	so := preloadShim(t, "readfail", readFailSource)
	const cut = "(spool server died prior to completion of the article dump)"
	for _, tc := range []struct{ name, call, eof, cmd, want string }{
		{"by message-id", "1", "", "ARTICLE <id>", "430 No such article"},
		{"next server", "1", "", "ARTICLE <id>", "body of server 2"},
		{"by number", "1", "", "ARTICLE 1", "(article not available)"},
		{"long header, next server", "2", "", "ARTICLE 1", "body of server 2"},
		{"after 128 KiB", "3", "", "ARTICLE <id>", cut},
		{"end of file after 128 KiB", "3", "READFAIL_EOF=1", "ARTICLE <id>", cut},
		{"after 128 KiB, CR of a CRLF", "3", "", "ARTICLE <id>", cut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			px := newLsProxy(t, localSpoolServer(t, dir, 0).Addr().String())
			_, port, _ := net.SplitHostPort(px.Addr)
			bad := newArticle(msgID(t), "e2e.test", "bad", strings.Split(strings.Repeat(strings.Repeat("x", 63)+"\n", 5000), "\n")...)
			good := newArticle(msgID(t), "e2e.test", "good", "body")
			var ids, texts []string
			for _, a := range [][]string{bad, good} {
				id := headerValue(a, "Message-ID")
				ids = append(ids, id)
				if strings.Contains(tc.name, "long header") {
					a = append(slices.Repeat([]string{"X-Pad: " + strings.Repeat("x", 70)}, 1000), a...)
				}
				text := strings.Join(a, "\n") + "\n"
				if strings.Contains(tc.name, "CRLF") && len(ids) == 1 {
					// CRLF in the body; a longer Subject moves the last CR of the first 128 KiB to their end
					head, body, _ := strings.Cut(text, "\n\n")
					text = head + "\n\n" + strings.ReplaceAll(body, "\n", "\r\n")
					text = strings.Replace(text, "bad\n", "bad"+strings.Repeat("d", 128<<10-1-strings.LastIndex(text[:128<<10], "\r"))+"\n", 1)
				}
				texts = append(texts, text)
				if err := os.WriteFile(filepath.Join(dir, strings.Trim(id, "<>")+".art"), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{lockFaultEnv(so), "READFAIL_CALL=" + tc.call, "READFAIL_PATH=/" + strings.Trim(ids[0], "<>") + ".art"}
			if tc.eof != "" {
				env = append(env, tc.eof)
			}
			hosts := "127.0.0.1\ts1p" + port + " localspool=" + dir + "\n"
			ready := func() bool { return px.count("mode") > 0 }
			if strings.Contains(tc.name, "next server") {
				next := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.2:0", Handler: fakeserver.LineHandler(
					func(_ *fakeserver.Conn, line string) ([]string, bool) {
						if strings.HasPrefix(line, "article ") {
							return []string{"220 0 article " + ids[0], "Message-ID: " + ids[0], "", tc.want, "."}, false
						}
						return []string{"500 unknown command"}, false
					})})
				hosts += fmt.Sprintf("127.0.0.2\ts2p%d\n", next.Port())
				ready = func() bool { return px.count("mode") > 0 && next.Count("MODE") > 0 }
			}
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: px.Addr, Env: env, Files: map[string]string{"dserver.hosts": hosts}})
			lsStore(t, s, bad)
			c := s.Reader(t)
			waitCount(t, c, "e2e.test", 1)
			testkit.WaitFor(t, 30*time.Second, "the spool servers to be connected", ready)
			time.Sleep(500 * time.Millisecond) // their replies to MODE
			fetchGood := func() {
				t.Helper()
				c.ExpectCmd(220, "ARTICLE %s", ids[1])
				c.ReadDotLines()
			}
			fetchGood()
			conns := px.count("mode") // sent once over each new connection

			code, last := c.Cmd("%s", strings.Replace(tc.cmd, "<id>", ids[0], 1))
			if code == 220 {
				raw := string(c.RawUntilDot())
				lines := strings.Split(strings.TrimSuffix(raw, "\r\n.\r\n"), "\r\n")
				last = lines[len(lines)-1]
				if tc.want == cut {
					sent := strings.ReplaceAll(strings.ReplaceAll(texts[0][:128<<10], "\r", ""), "\n", "\r\n")
					if !strings.HasSuffix(sent, "\r\n") {
						sent += "\r\n"
					}
					// the header is not compared: the reader puts its name into the Path
					_, body, _ := strings.Cut(raw, "\r\n\r\n")
					_, want, _ := strings.Cut(sent, "\r\n\r\n")
					if want += cut + "\r\n.\r\n"; body != want {
						t.Errorf("the body has %d octets and ends %q, want %d and %q", len(body), body[max(0, len(body)-80):], len(want), want[max(0, len(want)-80):])
					}
				}
			}
			if last != tc.want {
				t.Errorf("the last line of the reply to %s is %q, want %q", tc.cmd, last, tc.want)
			}
			fetchGood()
			if w, m := px.count("whereis"), px.count("mode"); w != 3 || m != conns {
				t.Errorf("%d whereis and %d new connections, want 3 (one for each request) and 0", w, m-conns)
			}
			if a := px.count("article"); a != 0 {
				t.Errorf("the spool server got %d article commands, want 0", a)
			}
			if log := generalLog(s); strings.Count(log, "cannot send article "+ids[0]+" from its file: ") != 1 {
				t.Errorf("no line for %s in general.log:\n%s", ids[0], log)
			}
		})
	}
}
