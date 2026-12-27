package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReaderBackendUnknownReaderdef (D-681): a password file names the readerdef of a user in its
// third field. When dreader.access does not define that name, the login is refused and the name is
// logged. A name that is defined and a user without a third field log in, and so does one with an
// empty third field, with the rights of the readerdef DEFAULT, as before. **Fails** before: the
// user logged in with the rights of DEFAULT, and nothing was logged.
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
