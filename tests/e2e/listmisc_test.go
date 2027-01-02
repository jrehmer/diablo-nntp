package e2e

import (
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestReaderListModeratorsCRLF: LIST MODERATORS on a moderators file with CRLF line ends
// sends each line once with CRLF, not with the file's CR in front of it (CR CR LF). Before,
// only the LF was stripped.
func TestReaderListModeratorsCRLF(t *testing.T) {
	m := newModerationReader(t, ModOptions{Moderators: "e2e.mod:a@moderators.example.invalid\r\ne2e.mod2:b@moderators.example.invalid\r\n"})
	c := m.Reader(t)
	c.ExpectCmd(215, "LIST MODERATORS")
	lines := c.ReadDotLines()
	if len(lines) != 2 {
		t.Fatalf("LIST MODERATORS: %q, want 2 lines", lines)
	}
	for _, l := range lines {
		if strings.ContainsAny(l, "\r\n") {
			t.Errorf("LIST MODERATORS line %q holds a stray CR", l)
		}
	}
}

// TestReaderListArguments (D-793): every LIST keyword with no argument, with an argument it
// takes, and with one word too many. The last gets 501 and no list (RFC 3977 3.2.1 and
// 7.6.1; RFC 6048 2.6 for SUBSCRIPTIONS), and the next command on the connection is answered.
// Blanks and tabs alone are no argument. A client without read access still gets 480 for a
// group list. Before, the words left over were ignored: LIST MODERATORS foo gave the list.
func TestReaderListArguments(t *testing.T) {
	const access = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef all
    read yes
end
readerdef noread
    read no
    post yes
end
access 127.0.0.1 all
access 127.0.0.2 noread
`
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})

	// send sends one command line, wants the code, reads the list of a 202 or 215 that
	// comes (also in place of a 501, so the connection stays in step) and then DATE.
	send := func(c *client.Conn, cmd string, code int) []string {
		t.Helper()
		got, line, err := c.TryCmd("%s", cmd)
		if err != nil {
			t.Fatalf("%q: %q %v", cmd, line, err)
		}
		if got != code {
			t.Errorf("%q: %q, want %d", cmd, line, code)
		}
		var lines []string
		if got == 202 || got == 215 {
			lines = c.ReadDotLines()
		}
		c.ExpectCmd(111, "DATE")
		return lines
	}

	c := s.Reader(t)
	defer c.Close()
	send(c, "LIST", 215)
	for _, tc := range []struct {
		keyword string
		code    int      // the reply when the list comes
		fits    []string // arguments the keyword takes
		tooMany []string // 501
	}{
		{"ACTIVE", 215, []string{"e2e.*"}, []string{"e2e.* x", "e2e.*, e2e.test"}},
		{"ACTIVE.TIMES", 215, []string{"e2e.*"}, []string{"e2e.* x"}},
		{"NEWSGROUPS", 215, []string{"e2e.*"}, []string{"e2e.* x"}},
		{"SUBSCRIPTIONS", 215, []string{"e2e.*"}, []string{"e2e.* x"}},
		{"HEADERS", 215, []string{"MSGID", "range"}, []string{"MSGID x", "RANGE MSGID", "x"}},
		{"DISTRIBUTIONS", 215, nil, []string{"x"}},
		{"DISTRIB.PATS", 215, nil, []string{"x"}},
		{"OVERVIEW.FMT", 215, nil, []string{"x"}},
		{"MODERATORS", 215, nil, []string{"x", "x y"}},
		{"EXTENSIONS", 202, nil, []string{"x"}},
	} {
		cmd := "LIST " + tc.keyword
		send(c, cmd, tc.code)
		send(c, cmd+" \t ", tc.code)
		for _, arg := range tc.fits {
			send(c, cmd+" "+arg, tc.code)
			send(c, cmd+"\t"+arg+" \t", tc.code)
		}
		for _, arg := range tc.tooMany {
			send(c, cmd+" "+arg, 501)
		}
	}
	send(c, "list\tmoderators\tx", 501)

	// the commands behind a refused one in the same write are answered
	c.MustSend("LIST MODERATORS x\r\nLIST ACTIVE a b\r\nDATE\r\n")
	for _, want := range []int{501, 501, 111} {
		if code, line, err := c.ReadStatus(); err != nil || code != want {
			t.Fatalf("refused LIST commands in one write: %q %v, want %d", line, err, want)
		}
	}

	noread := s.dialFrom(t, "127.0.0.2")
	defer noread.Close()
	send(noread, "LIST ACTIVE a b", 480)
	send(noread, "LIST SUBSCRIPTIONS a b", 480)
	send(noread, "LIST MODERATORS x", 501)
}
