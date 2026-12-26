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
