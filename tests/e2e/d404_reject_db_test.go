package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeRejectDB writes a Berkeley DB btree file at path with each user as a key, as the reject
// database of REJECT_DB is read (dbopen(..., DB_BTREE), the user name without a NUL as the
// key). Go has no writer for the format, so perl's DB_File writes it; it uses the host's
// Berkeley DB, as dreaderd does. The test is skipped where perl has no DB_File.
func writeRejectDB(t *testing.T, path string, users ...string) {
	t.Helper()
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("no perl to write the Berkeley DB file")
	}
	args := append([]string{"-MDB_File", "-MFcntl", "-e",
		`tie my %h, "DB_File", shift, O_RDWR|O_CREAT, 0644, $DB_BTREE or die "tie: $!\n"; $h{$_} = "x" for @ARGV; untie %h`,
		path}, users...)
	if out, err := exec.Command(perl, args...).CombinedOutput(); err != nil {
		if bytes.Contains(out, []byte("DB_File.pm")) {
			t.Skipf("perl has no DB_File to write the Berkeley DB file: %s", out)
		}
		t.Fatalf("writing %s: %v\n%s", path, err, out)
	}
}

// TestD404RejectDbInPathHome (D-404): with REJECT_DB (./configure, option db), dreaderd reads the
// reject database from <path_home>/db/reject.db, the file of the default layout (path_home /news:
// /news/db/reject.db), under the site's own path_home: a user listed there is refused at
// AUTHINFO before any authentication method, another user logs in. Controls, each listing the
// other user and not read: with the default path_db (path_home), <path_db>/reject.db; with a
// path_db of its own, <path_db>/db/reject.db. Fails on main 1ba00238, which read the fixed
// /news/db/reject.db of the main installation (absent on a test host): the listed user logged in
// (281). Skipped when dreaderd is built without REJECT_DB.
func TestD404RejectDbInPathHome(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("found in reject db")) {
		t.Skip("dreaderd is built without REJECT_DB (./configure option db, Berkeley DB with dbopen)")
	}
	users := filepath.Join(t.TempDir(), "users")
	if err := os.WriteFile(users, []byte("pat:patspass\nsam:samspass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	access := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
authdef byfile
    file ` + users + `
end
readerdef userrp
    read yes
    post yes
    auth byfile
end
access 127.0.0.1 userrp
`
	for _, c := range []struct {
		name  string
		ownDb bool
	}{{"default_path_db", false}, {"own_path_db", true}} {
		t.Run(c.name, func(t *testing.T) {
			conf := map[string]string{}
			control := "" // a reject.db listing sam that is not the site's
			if c.ownDb {
				db := t.TempDir()
				// NewReaderSite writes an empty dactive.kp in path_home; dgrpctl and
				// dreaderd use the one in path_db, which gets its header at the first
				// open as well.
				if err := os.WriteFile(filepath.Join(db, "dactive.kp"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				conf["path_db"] = db
				control = filepath.Join(db, "db", "reject.db")
			}
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Config: conf})
			if control == "" {
				control = filepath.Join(s.Dir, "reject.db") // path_db is path_home
			}
			reject := filepath.Join(s.Dir, "db", "reject.db")
			for _, f := range []struct{ path, user string }{{reject, "pat"}, {control, "sam"}} {
				if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
					t.Fatal(err)
				}
				writeRejectDB(t, f.path, f.user)
			}

			for _, u := range []struct {
				user, pass string
				ok         bool
			}{{"pat", "patspass", false}, {"sam", "samspass", true}} {
				r := s.Reader(t)
				r.ExpectCmd(381, "AUTHINFO USER %s", u.user)
				code, line := r.Cmd("AUTHINFO PASS %s", u.pass)
				if (code == 281) != u.ok {
					t.Errorf("%s: %s, want login %v (%s lists pat, %s lists sam)", u.user, line, u.ok, reject, control)
				}
				r.TryCmd("QUIT")
				r.Close()
			}
			if log := generalLog(s); !strings.Contains(log, "User pat found in reject db, denying access") {
				t.Errorf("no \"User pat found in reject db\" in the log:\n%s", log)
			}
		})
	}
}
