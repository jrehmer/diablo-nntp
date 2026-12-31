package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReaderBackendUnknownReaderdef (D-681): a password file names the readerdef of a user in its
// third field. When dreader.access does not define that name, the login is refused and the name is
// logged. A name that is defined, a user without a third field and one with an empty third field
// log in. **Fails** before: the user logged in with the rights of DEFAULT, and nothing was logged.
func TestReaderBackendUnknownReaderdef(t *testing.T) {
	users := filepath.Join(t.TempDir(), "users")
	if err := os.WriteFile(users, []byte("pat:pw:nosuchdef\nsam:pw:named\nkim:pw\nlee:pw:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead +
		"authdef byfile\n    file " + users + "\nend\nreaderdef DEFAULT\n    read yes\nend\nreaderdef named\n    read yes\n    auth byfile\nend\n" +
		"readerdef line\n    read yes\n    auth byfile\nend\naccess 127.0.0.1 line\n"})
	for _, u := range []struct {
		user string
		want int
	}{{"pat", 481}, {"sam", 281}, {"kim", 281}, {"lee", 281}} {
		c := s.Reader(t)
		c.ExpectCmd(381, "AUTHINFO USER %s", u.user)
		if code, line := c.Cmd("AUTHINFO PASS pw"); code != u.want {
			t.Errorf("%s: %q, want %d", u.user, line, u.want)
		}
		c.Close()
	}
	const want = `login of pat refused: the authentication backend names the readerdef "nosuchdef", which dreader.access does not define`
	if log := generalLog(s); !strings.Contains(log, want) {
		t.Errorf("no %q in the log:\n%s", want, log)
	}
}

// TestReaderBackendEmptyReaderdef (D-761): a login whose backend names no readerdef gets the one of
// its access line, also when the place for the name is there but empty: "user:password:" in a
// password file, or the answer "110 " of a Perl script. The readerdef DEFAULT of dreader.access has
// post and all groups here, the one of the line has neither. A name that is defined still counts,
// and one that is not is still refused, also when it is only a blank or the CR of a file with CR LF
// line ends. **Fails** before: the user with the empty name had 340 for POST and 211 for e2e.other.
func TestReaderBackendEmptyReaderdef(t *testing.T) {
	const line, named, refused = "line", "named", ""
	run := func(t *testing.T, backend string, users map[string]string) {
		t.Helper()
		s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead +
			"authdef backend\n    " + backend + "\nend\ngroupdef own\n    group e2e.test\nend\n" +
			"readerdef DEFAULT\n    read yes\n    post yes\nend\n" +
			"readerdef named\n    read yes\n    post yes\n    groups own\n    auth backend\nend\n" +
			"readerdef line\n    read yes\n    groups own\n    auth backend\nend\naccess 127.0.0.1 line\n"})
		for user, want := range users {
			c := s.Reader(t)
			c.ExpectCmd(381, "AUTHINFO USER %s", user)
			if want == refused {
				c.ExpectCmd(481, "AUTHINFO PASS pw")
				c.Close()
				continue
			}
			c.ExpectCmd(281, "AUTHINFO PASS pw")
			if code, l := c.Cmd("GROUP e2e.test"); code != 211 {
				t.Errorf("%s: GROUP e2e.test: %q, want 211", user, l)
			}
			if code, l := c.Cmd("GROUP e2e.other"); code != 411 {
				t.Errorf("%s: GROUP e2e.other: %q, want 411", user, l)
			}
			post := 440
			if want == named {
				post = 340
			}
			if code, l := c.Cmd("POST"); code != post {
				t.Errorf("%s: POST: %q, want %d", user, l, post)
			}
			c.Close()
		}
	}
	t.Run("file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "users")
		if err := os.WriteFile(f, []byte("empty:pw:\nnone:pw\nmore:pw::x\nnamed:pw:named\nunknown:pw:nosuch\n"+
			"blank:pw: \ncr:pw:\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run(t, "file "+f, map[string]string{"empty": line, "none": line, "more": line, "named": named,
			"unknown": refused, "blank": refused, "cr": refused})
	})
	t.Run("perl", func(t *testing.T) {
		builtWith(t, "PERL auth request", "Perl support (PERL_ENABLED)")
		f := filepath.Join(t.TempDir(), "auth.pl")
		if err := os.WriteFile(f, []byte(`my %ans = ("empty" => "110 ", "none" => "100 Success", "named" => "110 named", "unknown" => "110 nosuch");
sub checkuser {
    my ($user, $pass) = @_;
    return "0" unless $pass eq "pw" && exists $ans{$user};
    return $ans{$user};
}
1;
`), 0o600); err != nil {
			t.Fatal(err)
		}
		run(t, "perl "+f, map[string]string{"empty": line, "none": line, "named": named, "unknown": refused})
	})
}

// TestReaderBackendLongReaderdef (D-681): a readerdef name has at most 127 characters. A backend's
// name that is longer is refused and logged, also when its first 127 characters are a defined
// readerdef whose name starts with three digits. Such a readerdef itself, a short one, and a
// refusal of the backend that is longer than a name ("NNN text") work as before. **Fails** before:
// the longer name got the defined readerdef.
func TestReaderBackendLongReaderdef(t *testing.T) {
	long := "123" + strings.Repeat("a", 124) // 127 characters
	users := filepath.Join(t.TempDir(), "users")
	refusal := "502 Account closed " + strings.Repeat("z", 140)
	if err := os.WriteFile(users, []byte("exact:pw:"+long+"\nover:pw:"+long+"a\nshort:pw:123short\n"+
		"none:pw:123none\nclosed:pw:"+refusal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead +
		"authdef byfile\n    file " + users + "\nend\nreaderdef " + long + "\n    read yes\n    auth byfile\nend\n" +
		"readerdef 123short\n    read yes\n    auth byfile\nend\n" +
		"readerdef line\n    read yes\n    auth byfile\nend\naccess 127.0.0.1 line\n"})
	for _, u := range []struct {
		user string
		want int
		text string
	}{{"exact", 281, ""}, {"over", 481, ""}, {"short", 281, ""}, {"none", 502, ""}, {"closed", 502, "502 Account closed zzz"}} {
		c := s.Reader(t)
		c.ExpectCmd(381, "AUTHINFO USER %s", u.user)
		if code, line := c.Cmd("AUTHINFO PASS pw"); code != u.want || !strings.HasPrefix(line, u.text) {
			t.Errorf("%s: %q, want %d %s", u.user, line, u.want, u.text)
		}
		c.Close()
	}
	const want = "login of over refused: the authentication backend names a readerdef that is longer than 127 characters"
	if log := generalLog(s); !strings.Contains(log, want) {
		t.Errorf("no %q in the log:\n%s", want, log)
	}
}
