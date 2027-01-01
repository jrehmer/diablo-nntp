package e2e

import (
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestReaderPostEmptyHeader (D-770): a post whose Newsgroups names no group, or whose From is
// empty, passed the checks of dreaderd and went to the post server, which takes all here.
func TestReaderPostEmptyHeader(t *testing.T) {
	for name, access := range map[string]string{"default": DefaultReaderAccess, "rfc5537_no": plainAccess("    rfc5537 no\n")} {
		t.Run(name, func(t *testing.T) { postEmptyHeader(t, newDatePoster(t, access, nil)) })
	}
}

func postEmptyHeader(t *testing.T, d *datePoster) {
	const from, groups = "From: E2E Poster <poster@example.invalid>", "Newsgroups: e2e.test"
	for _, c := range []struct {
		name, from, groups, want string
	}{
		{"good", from, groups, "240 "},
		{"folded", "From:\x20\r\n E2E Poster <poster@example.invalid>", groups, "240 "},
		{"no_group", from, "Newsgroups: ", "441 Invalid newsgroup(s) line"},
		{"commas", from, "Newsgroups: , ,", "441 Invalid newsgroup(s) line"},
		{"no_from", "From: ", groups, `441 Required "From" header is missing`},
		{"two_from", "From: \r\n" + from, groups, "441 "},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := d.s.Reader(t)
			defer r.Close()
			r.ExpectCmd(340, "POST")
			lines := strings.Split(c.from, "\r\n")
			r.MustSend(client.Stuff(append(lines, c.groups, "Subject: empty header", "Message-ID: "+msgID(t), "", "body")))
			if _, line, err := r.ReadStatus(); err != nil || !strings.HasPrefix(line, c.want) {
				t.Errorf("POST: %q, %v, want %q", line, err, c.want)
			}
		})
	}
}

// TestAccessIgnoreAuthInfoLine (D-771): ignoreauthinfo counts for a login when the line that
// applies has it. dreaderd looked at the last line with the client's address, also when the auth
// of that line did not fit.
func TestAccessIgnoreAuthInfoLine(t *testing.T) {
	const defs = "authdef a\n    user alice\n    pass pwa\nend\n"
	for _, c := range []struct {
		name, access string
		want         int
	}{
		{"line_has_it", "readerdef open\n    read yes\n    ignoreauthinfo yes\nend\n" +
			"readerdef login\n    read yes\n    auth a\nend\n", 281},
		{"later_line_has_it", "readerdef open\n    read yes\nend\n" +
			"readerdef login\n    read yes\n    ignoreauthinfo yes\n    auth a\nend\n", 481},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := accessRulesSite(t, defs+c.access+"access 127.0.0.1 open\naccess 127.0.0.1 login\n")
			r := s.Reader(t)
			defer r.Close()
			r.ExpectCmd(381, "AUTHINFO USER alice")
			if code, line := r.Cmd("AUTHINFO PASS wrong"); code != c.want {
				t.Errorf("a wrong password: %q, want %d", line, c.want)
			}
		})
	}
}
