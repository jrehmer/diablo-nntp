package e2e

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// The accessfile of a vserverdef: a file with access lines of its own for the clients of one
// interface. A DNS worker of dreaderd reads it at each connection there.

// vserverAccessDefs is dreader.access without its access lines: the vserver "own" is on
// 127.0.0.1, vs are further lines of its vserverdef. none has no rights, ro greets with 201, rp
// with 200, and joe has to log in.
func vserverAccessDefs(vs string) string {
	return "vserverdef own\n    hostname own.example\n    interface 127.0.0.1\n" + vs + "end\n" +
		"authdef joe\n    user joe\n    pass pw\nend\n" +
		"readerdef none\nend\n" +
		"readerdef joe\n    read yes\n    auth joe\nend\n" +
		"readerdef ro\n    read yes\nend\n" +
		"readerdef rp\n    read yes\n    post yes\nend\n"
}

// vserverAccessFileAccess is a dreader.access whose vserver takes its access lines from
// access.own. Its own access line lets everyone read and post: a 201 or a 502 is not from it.
var vserverAccessFileAccess = vserverAccessDefs("    accessfile %s/access.own\n") + "access * rp\n"

// vserverAccessFileSite starts a reader with vserverAccessFileAccess and lines in access.own.
func vserverAccessFileSite(t *testing.T, lines string) *Site {
	t.Helper()
	return NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: vserverAccessFileAccess,
		Files: map[string]string{"access.own": lines}})
}

// wantVserverGreeting connects from 127.0.0.1 and checks the start of the first line.
func wantVserverGreeting(t *testing.T, s *Site, want, when string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", s.Addr, testkit.Deadline())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(testkit.Deadline()))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Errorf("%s: %q and then %v, want a line %q", when, line, err, want)
	} else if !strings.HasPrefix(line, want) {
		t.Errorf("%s: %q, want %q", when, strings.TrimSpace(line), want)
	}
}

// waitLogLines waits for n lines with all of subs in the log.
func waitLogLines(t *testing.T, s *Site, n int, subs ...string) {
	t.Helper()
	testkit.WaitFor(t, testkit.Deadline(), fmt.Sprintf("%d log lines with %q", n, subs), func() bool {
		return logLines(s, subs...) >= n
	})
}

// TestVserverAccessFileCannotBeOpened (D-475): the clients of a vserver whose accessfile is
// missing get a 502, and the DNS worker lives on. It crashed (fclose(NULL)), and the
// connection was closed without a reply.
func TestVserverAccessFileCannotBeOpened(t *testing.T) {
	const conns = 3
	s := vserverAccessFileSite(t, "access * ro\n")
	wantVserverGreeting(t, s, "201 own.example ", "with the accessfile")
	if err := os.Remove(filepath.Join(s.Dir, "access.own")); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= conns; i++ {
		wantVserverGreeting(t, s, "502 own.example", fmt.Sprintf("connection %d without the accessfile", i))
	}
	s.WriteFile(t, "access.own", "access * ro\n")
	wantVserverGreeting(t, s, "201 own.example ", "with the accessfile again")
	if t.Failed() {
		return // no use in waiting for the log
	}
	waitLogLines(t, s, conns, "Unable to open", "access.own")
	if n := strings.Count(s.logOutput(), "Lost dns resolver"); n != 0 {
		t.Errorf("%d DNS workers were lost, want none", n)
	}
}

// TestVserverAccessFileStop (D-476): "|" before the readerdef of a matching line ends the
// search in an accessfile as it does in dreader.access. It was read as part of the name: the
// line gave the rights of the DEFAULT readerdef, and the lines after it still counted.
func TestVserverAccessFileStop(t *testing.T) {
	cases := []struct{ name, lines, want string }{
		{"none first", "access 127.0.0.1 |none\naccess * rp\n", "502 own.example"},
		{"ro first", "access 127.0.0.1 |ro\naccess * rp\n", "201 own.example "},
		{"ro last", "access * none\naccess 127.0.0.* |ro\n", "201 own.example "},
		{"no match", "access 192.0.2.1 |none\naccess * ro\n", "201 own.example "},
	}
	s := vserverAccessFileSite(t, "access * ro\n")
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s.WriteFile(t, "access.own", c.lines)
			wantVserverGreeting(t, s, c.want, "accessfile")
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: vserverAccessDefs("") + c.lines})
			wantVserverGreeting(t, main, c.want, "the same lines in dreader.access")
		})
	}
}

// vserverAccessBadLines are lines an accessfile must not have (any other word than access), and
// what the log says of them.
var vserverAccessBadLines = []struct{ name, line, log string }{
	{"misspelled access", "acess 192.0.2.1 rp\n", "Invalid command acess in"},
	{"accesses", "accesses 127.0.0.1 none\n", "Invalid command accesses in"},
	{"accessx", "accessx\t192.0.2.1\tnone\n", "Invalid command accessx in"},
	{"comma after access", "access, 192.0.2.1 none\n", "Invalid command access, in"},
	{"no space after access", "access127.0.0.1 none\n", "Invalid command access127.0.0.1 in"},
	{"other definition", "readerdef x\n", "Invalid command readerdef in"},
	{"other word alone", "end\n", "Invalid command end in"},
}

// TestVserverAccessFileBadLine (D-477): a bad line ended the reading of the accessfile like the
// end of the file, and the lines before it decided: here "access * rp", although the last line
// gives 127.0.0.1 no rights. Now the client is refused. The number of the bad line in the log is
// right for each client (it went on counting from the client before). A longer word that starts
// with "access" is a bad line too: only its first six letters were looked at, and the rest was
// read as another pattern, without a word in the log.
func TestVserverAccessFileBadLine(t *testing.T) {
	for _, c := range vserverAccessBadLines {
		t.Run(c.name, func(t *testing.T) {
			s := vserverAccessFileSite(t, "access 127.0.0.1 ro\n")
			s.WriteFile(t, "access.own", "access * rp\n# the next line is bad\n"+c.line+"access 127.0.0.1 none\n")
			wantVserverGreeting(t, s, "502 own.example", "first client")
			wantVserverGreeting(t, s, "502 own.example", "second client")
			if t.Failed() {
				return // no use in waiting for the log
			}
			waitLogLines(t, s, 2, "access.own: "+c.log, "in line 3")
			waitLogLines(t, s, 2, "access.own: not read to its end, client 127.0.0.1 refused")
		})
	}
}

// TestVserverAccessFileBadLastLine (D-477): the client is refused as well when no line comes
// after the bad one: dreaderd cannot know what the bad line was meant to do. A bad line after a
// matching "|" line is not read.
func TestVserverAccessFileBadLastLine(t *testing.T) {
	s := vserverAccessFileSite(t, "access * ro\n")
	for _, c := range vserverAccessBadLines {
		s.WriteFile(t, "access.own", "access * rp\n"+c.line)
		wantVserverGreeting(t, s, "502 own.example", c.name)
	}
	s.WriteFile(t, "access.own", "access * |ro\n"+vserverAccessBadLines[0].line)
	wantVserverGreeting(t, s, "201 own.example ", "bad line after a matching | line")
}

// vserverAccessUnusableLines are access lines dreaderd cannot use, and what the log says of them
// in an accessfile and in dreader.access.
var vserverAccessUnusableLines = []struct{ name, line, log, logMain string }{
	{"access alone", "access\n", "Invalid readerdef in", "Missing value/label for access"},
	{"access alone, CRLF", "access\r\n", "Invalid readerdef in", "Missing value/label for access in"},
	{"no readerdef", "access 127.0.0.1\n", "Invalid readerdef in", "Invalid readerdef for access 127.0.0.1"},
	{"no readerdef, CRLF", "access 127.0.0.1\r\n", "Invalid readerdef in", "Invalid readerdef for access 127.0.0.1"},
	{"hash for the readerdef", "access 127.0.0.1 # rp\n", "Invalid readerdef in", `readerdef "#" is not defined`},
	{"unknown readerdef", "access 127.0.0.1 nosuch\n", `readerdef "nosuch" is not defined`, `readerdef "nosuch" is not defined`},
	{"unknown readerdef after |", "access 127.0.0.1 |nosuch\n", `readerdef "nosuch" is not defined`, `readerdef "nosuch" is not defined`},
	{"no readerdef after |", "access 127.0.0.1 |\n", "Invalid readerdef in", "Invalid readerdef for access 127.0.0.1"},
	{"long readerdef", "access 127.0.0.1 " + strings.Repeat("r", 128) + "\n",
		"readerdef name too long in", "Invalid readerdef for access 127.0.0.1"},
	{"long readerdef after |", "access 127.0.0.1 |" + strings.Repeat("r", 128) + "\n",
		"readerdef name too long in", "Invalid readerdef for access 127.0.0.1"},
	{"long ident user", "access abcdefghijklmnop@127.0.0.1 none\n",
		"Bad length for ident user abcdefghijklmnop in", "Bad length for ident user abcdefghijklmnop in"},
	{"long pattern", "access " + strings.Repeat("a", 100) + " none\n", "Bad length for access aaa", "Bad length for access aaa"},
}

// TestVserverAccessFileUnusableLine (D-477, D-529): an access line that cannot be used is logged
// and left out of an accessfile, and the lines after it count. Such a line ended the reading of
// an accessfile. With the same line in dreader.access dreaderd does not start.
func TestVserverAccessFileUnusableLine(t *testing.T) {
	for _, c := range vserverAccessUnusableLines {
		t.Run(c.name, func(t *testing.T) {
			lines := "access * none\n" + c.line + "access 127.0.0.1 ro\n" + c.line
			s := vserverAccessFileSite(t, "access 127.0.0.1 ro\n")
			s.WriteFile(t, "access.own", lines)
			wantVserverGreeting(t, s, "201 own.example ", "first client")
			wantVserverGreeting(t, s, "201 own.example ", "second client")
			if t.Failed() {
				return // no use in waiting for the log
			}
			waitLogLines(t, s, 2, "access.own: ", c.log, "in line 2")
			waitLogLines(t, s, 2, "access.own: ", c.log, "in line 4")
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: vserverAccessDefs("") + lines})
			wantNoStart(t, main, nil, c.logMain)
		})
	}
}

// TestVserverAccessFileEmptyIdentUser: "@" without an ident user before the host pattern of an
// accessfile stands for any user: the line counts as one without the "@", whether it restricts the
// client or lets it in (passes on main too).
func TestVserverAccessFileEmptyIdentUser(t *testing.T) {
	s := vserverAccessFileSite(t, "access * rp\naccess @127.0.0.1 none\n")
	wantVserverGreeting(t, s, "502 own.example", "the last line gives no rights")
	s.WriteFile(t, "access.own", "access * none\naccess @127.0.0.1 ro\n")
	wantVserverGreeting(t, s, "201 own.example ", "the last line lets the client read")
}

// TestVserverAccessFileOnlyAccessAtEnd (D-477): a last line that is only "access", without a
// newline, is an access line without a readerdef: left out. It took the rest of the line from
// what an earlier one had left in the buffer, here a line that is commented out.
func TestVserverAccessFileOnlyAccessAtEnd(t *testing.T) {
	s := vserverAccessFileSite(t, "access * ro\n")
	s.WriteFile(t, "access.own", "#access * rp\naccess")
	wantVserverGreeting(t, s, "502 own.example", "no other access line")
	s.WriteFile(t, "access.own", "access * ro\n#access * rp\naccess")
	wantVserverGreeting(t, s, "201 own.example ", "after another access line")
}

// TestVserverAccessFileDefaultReaderdef (D-476): the name DEFAULT stands for the readerdef of that
// name in an accessfile as in dreader.access, also after a "|".
func TestVserverAccessFileDefaultReaderdef(t *testing.T) {
	const def = "readerdef DEFAULT\n    read yes\nend\n"
	const lines = "access * none\naccess 127.0.0.1 |DEFAULT\naccess * none\n"
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: def + vserverAccessFileAccess,
		Files: map[string]string{"access.own": lines}})
	wantVserverGreeting(t, s, "201 own.example ", "accessfile")
	main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: def + vserverAccessDefs("") + lines})
	wantVserverGreeting(t, main, "201 own.example ", "the same lines in dreader.access")
}

// TestVserverAccessFileLongestReaderdef (D-529): a readerdef name can have 127 characters, also with
// a "|" before it, in an accessfile and in dreader.access. The "|" counted as one of them: the line
// was left out of an accessfile, and with it in dreader.access dreaderd did not start.
func TestVserverAccessFileLongestReaderdef(t *testing.T) {
	name := strings.Repeat("r", 127)
	def := "readerdef " + name + "\n    read yes\nend\n"
	for _, mark := range []string{"", "|"} {
		t.Run("mark "+mark, func(t *testing.T) {
			lines := "access * none\naccess 127.0.0.1 " + mark + name + "\n"
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: def + vserverAccessFileAccess,
				Files: map[string]string{"access.own": lines}})
			wantVserverGreeting(t, s, "201 own.example ", "accessfile")
			main := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: def + vserverAccessDefs("") + lines})
			wantVserverGreeting(t, main, "201 own.example ", "the same lines in dreader.access")
		})
	}
}

// TestVserverAccessFileBadLineAtLogin (D-477): the accessfile is read again when a client logs
// in: a right password got 281 although a bad line follows the line of its readerdef. Now the
// login is refused.
func TestVserverAccessFileBadLineAtLogin(t *testing.T) {
	s := vserverAccessFileSite(t, "access * joe\n")
	for _, c := range []struct {
		lines string
		want  int
	}{
		{"access * joe\n", 281},
		{"access * joe\n" + vserverAccessBadLines[0].line, 481},
	} {
		s.WriteFile(t, "access.own", "access * joe\n")
		r := s.Reader(t)
		s.WriteFile(t, "access.own", c.lines)
		r.ExpectCmd(381, "AUTHINFO USER joe")
		r.ExpectCmd(c.want, "AUTHINFO PASS pw")
		r.Close()
	}
}

// TestVserverAccessFileGoodLines: what an accessfile may have besides plain access lines:
// comments and empty lines (also with CRLF), white space, a note after the readerdef, and a
// last line without a newline.
func TestVserverAccessFileGoodLines(t *testing.T) {
	s := vserverAccessFileSite(t, "\n  \n\r\n# access * none\n# note\r\n\taccess\t*\t\trp\n   # note\n"+
		"access 127.0.0.1 none # note\naccess 192.0.2.1 none\naccess 127.0.0.0/8 ro")
	wantVserverGreeting(t, s, "201 own.example ", "first client")
	wantVserverGreeting(t, s, "201 own.example ", "second client")
}

// TestVserverAccessFileCRLF (D-477): the CR at the end of a line is not part of the readerdef's
// name (it named no readerdef, which gave the DEFAULT one).
func TestVserverAccessFileCRLF(t *testing.T) {
	s := vserverAccessFileSite(t, "access * none\r\naccess 127.0.0.1 ro\r\n")
	wantVserverGreeting(t, s, "201 own.example ", "lines that end in CRLF")
}

// TestVserverAccessFileLongComment (D-477): a comment line longer than the read buffer is left
// out as a whole. Its rest was read as a line of its own, one with another word than access.
func TestVserverAccessFileLongComment(t *testing.T) {
	s := vserverAccessFileSite(t, "# "+strings.Repeat("c", 9000)+" x\naccess * ro\n")
	wantVserverGreeting(t, s, "201 own.example ", "access line after a long comment")
}

// TestVserverAccessFileReadError (D-477): a read error after the first line of the accessfile
// (from the fault injector of the dreader.access tests) counted as the end of the file. Now the
// error is logged and the client refused, and the next client that can read the file is let in.
func TestVserverAccessFileReadError(t *testing.T) {
	s, flag, mark := installSite(t, installFaultSource, vserverAccessFileAccess,
		"ACFAULT_FGETS=access.own", "ACFAULT_FGETS_AFTER=1")
	s.WriteFile(t, "access.own", "access * ro\naccess 192.0.2.1 none\n")
	startReader(t, s, "[127.0.0.1]:"+strings.TrimPrefix(s.Addr, "127.0.0.1:"))
	wantVserverGreeting(t, s, "201 own.example ", "without the fault")
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	wantVserverGreeting(t, s, "502 own.example", "with a read error after line 1")
	if n := len(shimMarked(mark, "refused fgets")); n == 0 {
		t.Fatal("the fault injector refused no read")
	}
	if t.Failed() {
		return // no use in waiting for the log
	}
	waitLogLines(t, s, 1, "Unable to read", "access.own")
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	wantVserverGreeting(t, s, "201 own.example ", "after the fault")
}
