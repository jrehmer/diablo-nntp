package e2e

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// loggedUsers are the users of the "connect to ... from <user>/127.0.0.1" lines of the log, one for
// each login, in order. A connection without a login has no user there.
func loggedUsers(s *Site) []string {
	var users []string
	for _, m := range regexp.MustCompile(`connect to \S+ from (\S+)/127\.0\.0\.1 \(`).FindAllStringSubmatch(generalLog(s), -1) {
		users = append(users, m[1])
	}
	return users
}

// TestAddRealmOtherLines (D-279): readerdefs with a password file each, "local" (names as the client
// sends them) and "a" and "b" (addrealm a.example and b.example, names with that realm); joe has
// another password in each file. For each order of the access lines joe logs in with each of the
// passwords and with a wrong one. The password decides which line takes the login, whatever the
// lines before and after it are, and the log names the user as that line has it: with the realm for
// a and b, as sent for local, and for "open", which takes any login without looking at it
// (ignoreauthinfo), as sent with a "!". A name that is sent with a realm stays as it is.
func TestAddRealmOtherLines(t *testing.T) {
	dir := t.TempDir()
	def := func(name, options, users string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(users+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return "authdef " + name + "\n" + options + "    file " + path + "\nend\n" +
			"readerdef " + name + "\n    read yes\n    auth " + name + "\nend\n"
	}
	defs := def("local", "", "joe:localpw") +
		def("a", "    addrealm a.example\n", "joe@a.example:apw") +
		def("b", "    addrealm b.example\n    realm b.example\n", "joe:bpw") +
		"readerdef open\n    read yes\n    ignoreauthinfo yes\nend\n"
	type login struct{ user, pass, logged string } // logged "": refused
	local, a, b := login{"joe", "localpw", "joe"}, login{"joe", "apw", "joe@a.example"}, login{"joe", "bpw", "joe@b.example"}
	sent, wrong := login{"joe@a.example", "apw", "joe@a.example"}, login{"joe", "wrong", ""}
	for _, c := range []struct {
		name, lines string
		logins      []login
	}{
		{"addrealm first", "access * a\naccess * local\n", []login{local, a, sent, wrong}},
		{"addrealm last", "access * local\naccess * a\n", []login{local, a, sent, wrong}},
		{"two realms", "access * a\naccess * b\naccess * local\n", []login{local, a, b, sent, wrong}},
		{"line that ignores the login", "access * a\naccess * open\n", []login{{"joe", "wrong", "!joe"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := accessRulesSite(t, defs+c.lines)
			for _, l := range c.logins {
				before, want := len(loggedUsers(s)), 281
				if l.logged == "" {
					want = 481
				}
				r := s.Reader(t)
				r.ExpectCmd(381, "AUTHINFO USER %s", l.user)
				code, line := r.Cmd("AUTHINFO PASS %s", l.pass)
				r.Close()
				if code != want {
					t.Errorf("%s with the password %s: %q, want %d", l.user, l.pass, line, want)
				}
				if code != 281 {
					continue
				}
				testkit.WaitFor(t, testkit.Deadline(), "the log line of the login", func() bool {
					return len(loggedUsers(s)) > before
				})
				if got := loggedUsers(s)[before]; got != l.logged {
					t.Errorf("%s with the password %s is %q in the log, want %q", l.user, l.pass, got, l.logged)
				}
			}
		})
	}
}
