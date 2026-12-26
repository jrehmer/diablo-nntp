package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loginWant sends AUTHINFO for user with the password pw and wants the reply code want.
func loginWant(t *testing.T, s *Site, user string, want int, what string) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(381, "AUTHINFO USER %s", user)
	if code, line := c.Cmd("AUTHINFO PASS pw"); code != want {
		t.Errorf("%s: %s: %q, want %d", what, user, line, want)
	}
}

// TestReaderUnreadableDenyList (D-682): a list of refused users in an authdef ("file !..." or
// "cdb !...") that cannot be read refuses the login, and the log says so. Here the list is a
// directory, which opens and cannot be read. An empty file lists nobody and the login goes through.
// **Fails** before: the login went through with the list that cannot be read.
func TestReaderUnreadableDenyList(t *testing.T) {
	bin, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"file", "cdb"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "cdb" && !bytes.Contains(bin, []byte("dns auth cdb")) {
				t.Skip("dreaderd is built without CDB_ENABLED")
			}
			if _, err := os.ReadFile(t.TempDir()); err == nil {
				t.Skip("a directory can be read here, as on NetBSD with FFS: no read error")
			}
			list := t.TempDir()
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead +
				"authdef a\n    " + kind + " !" + list + "\n    user pat\n    pass pw\nend\n" +
				"readerdef a\n    read yes\n    auth a\nend\naccess 127.0.0.1 a\n"})
			loginWant(t, s, "pat", 481, "list that cannot be read")
			if log := generalLog(s); !strings.Contains(log, "login of pat refused") || !strings.Contains(log, list) {
				t.Errorf("no \"login of pat refused\" with %s in the log:\n%s", list, log)
			}
			if err := os.Remove(list); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(list, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			loginWant(t, s, "pat", 281, "empty list")
		})
	}
}

// TestReaderUnreadableRejectDb (D-682): with REJECT_DB, a reject.db that is there and cannot be
// read refuses every login, and the log says so. Without the file, or with an empty one, nobody is
// rejected, and a database that does not list the user lets the login through. **Fails** before: a reject.db
// that could not be read rejected nobody.
func TestReaderUnreadableRejectDb(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("found in reject db")) {
		t.Skip("dreaderd is built without REJECT_DB")
	}
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: accessRulesHead +
		"authdef a\n    user pat\n    pass pw\nend\nreaderdef a\n    read yes\n    auth a\nend\naccess 127.0.0.1 a\n"})
	reject := filepath.Join(s.Dir, "db", "reject.db")
	if err := os.MkdirAll(filepath.Dir(reject), 0o755); err != nil {
		t.Fatal(err)
	}
	loginWant(t, s, "pat", 281, "no reject.db")
	s.WriteFile(t, "db/reject.db", "")
	loginWant(t, s, "pat", 281, "empty reject.db")
	s.WriteFile(t, "db/reject.db", "this is not a database\n")
	loginWant(t, s, "pat", 481, "reject.db that is no database")
	if os.Geteuid() != 0 {
		if err := os.Chmod(reject, 0); err != nil {
			t.Fatal(err)
		}
		loginWant(t, s, "pat", 481, "reject.db with no read permission")
	}
	if err := os.Remove(reject); err != nil {
		t.Fatal(err)
	}
	if n := logLines(s, "cannot read the reject database"); n == 0 {
		t.Errorf("no \"cannot read the reject database\" in the log:\n%s", generalLog(s))
	}
	writeRejectDB(t, reject, "sam")
	loginWant(t, s, "pat", 281, "reject.db that lists another user")
	if log := generalLog(s); !strings.Contains(log, "cannot read the reject database "+reject) {
		t.Errorf("no \"cannot read the reject database\" in the log:\n%s", log)
	}
}
