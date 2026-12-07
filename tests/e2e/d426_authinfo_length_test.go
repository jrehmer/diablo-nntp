package e2e

// D-426: AUTHINFO USER and PASS took at most 63 characters (501 for 64 or more), while an
// authdef of dreader.access takes a user and a password of up to 254: such an account could
// never log in. They now take up to 254 characters, as the authdef does; a longer one still
// gets 501 (the command line stays within RFC 3977's 512 octets).

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// longAuthName is a user or password of n characters: prefix, then x's.
func longAuthName(prefix string, n int) string {
	return prefix + strings.Repeat("x", n-len(prefix))
}

// longAuthAccess lets 127.0.0.1 read and post after a login through the authdef lines auth.
func longAuthAccess(auth string) string {
	return "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
		"authdef long\n" + auth + "end\n" +
		"readerdef userlong\n    read yes\n    post yes\n    auth long\nend\n" +
		"readerdef feed\n    feed yes\nend\n" +
		"access 127.0.0.1 userlong\naccess " + PeerIP + " feed\n"
}

// TestD426AuthinfoLength: an account of a 64- and of a 254-character user and password, in an
// authdef's user and pass or in a "file" authdef, logs in (381, 281) and can read; a user or
// a password of 255 characters gets 501, and the session goes on: a login on the same
// connection gets 281. Fails on e58dade1: the 64- and 254-character USER got 501.
func TestD426AuthinfoLength(t *testing.T) {
	type account struct{ user, pass string }
	a64 := account{longAuthName("u64", 64), longAuthName("p64", 64)}
	a254 := account{longAuthName("u254", 254), longAuthName("p254", 254)}
	for _, c := range []struct {
		name     string
		accounts []account
		file     bool // in a file authdef; else in the authdef's user and pass (one account)
	}{
		{"authdef_64", []account{a64}, false},
		{"authdef_254", []account{a254}, false},
		{"file", []account{a64, a254}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
			auth := "    user " + c.accounts[0].user + "\n    pass " + c.accounts[0].pass + "\n"
			if c.file {
				var f strings.Builder
				for _, a := range c.accounts {
					f.WriteString(a.user + ":" + a.pass + "\n")
				}
				s.WriteFile(t, "userpass", f.String())
				auth = "    file " + filepath.Join(s.Dir, "userpass") + "\n"
			}
			s.WriteFile(t, "dreader.access", longAuthAccess(auth))
			_, port, _ := strings.Cut(s.Addr, ":")
			startReader(t, s, "[127.0.0.1]:"+port)

			for _, a := range c.accounts {
				r := s.Reader(t)
				r.ExpectCmd(480, "GROUP e2e.test")
				if code, line := r.Cmd("AUTHINFO USER %s", a.user); code != 381 {
					t.Fatalf("AUTHINFO USER of %d characters: %q, want 381", len(a.user), line)
				}
				if code, line := r.Cmd("AUTHINFO PASS %s", a.pass); code != 281 {
					t.Fatalf("AUTHINFO PASS of %d characters (user of %d): %q, want 281", len(a.pass), len(a.user), line)
				}
				r.ExpectCmd(211, "GROUP e2e.test")
				r.ExpectCmd(205, "QUIT")
			}

			// 255 characters: 501, not cut to 254; then a login on the same connection
			a := c.accounts[len(c.accounts)-1]
			r := s.Reader(t)
			if code, line := r.Cmd("AUTHINFO USER %s", longAuthName(a.user, 255)); code != 501 {
				t.Errorf("AUTHINFO USER of 255 characters: %q, want 501", line)
			}
			r.ExpectCmd(381, "AUTHINFO USER %s", a.user)
			if code, line := r.Cmd("AUTHINFO PASS %s", longAuthName(a.pass, 255)); code != 501 {
				t.Errorf("AUTHINFO PASS of 255 characters: %q, want 501", line)
			}
			r.ExpectCmd(381, "AUTHINFO USER %s", a.user)
			r.ExpectCmd(281, "AUTHINFO PASS %s", a.pass)
			r.ExpectCmd(211, "GROUP e2e.test")
			r.ExpectCmd(205, "QUIT")
		})
	}
}

// TestD426CdbLongPassword: with CDB_ENABLED, a cdb record (the password) of 254 characters
// logs its user in, and for a record of 300 characters (longer than any AUTHINFO password)
// its first 63 or 254 characters do not. Fails on e58dade1: the record was read into 64
// bytes and cut to 63 characters, so the 254-character password got 481 and the record's
// first 63 characters got 281.
func TestD426CdbLongPassword(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(bin(t), "dreaderd"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("dns auth cdb")) {
		t.Skip("dreaderd is built without CDB support (CDB_ENABLED)")
	}
	p254 := longAuthName("p254", 254)
	p300 := longAuthName("p300", 300)
	db := filepath.Join(t.TempDir(), "users.cdb")
	writeCDB(t, db, map[string]string{"pat": p254, "sam": p300})
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: longAuthAccess("    cdb " + db + "\n")})
	for _, c := range []struct {
		user, pass string
		ok         bool
	}{{"pat", p254, true}, {"pat", p254[:63], false}, {"sam", p300[:63], false}, {"sam", p300[:254], false}} {
		r := s.Reader(t)
		r.ExpectCmd(381, "AUTHINFO USER %s", c.user)
		code, line := r.Cmd("AUTHINFO PASS %s", c.pass)
		if (code == 281) != c.ok {
			t.Errorf("%s with a password of %d characters: %q, want login %v", c.user, len(c.pass), line, c.ok)
		}
	}
}

// TestD426CanLockLongUser: Cancel-Lock with a canlockuser secret for a poster logged in with a
// 254-character user and a post with a 200-octet Message-ID: the user lock is made from the
// whole user-id and Message-ID (454 octets; libcanlock's input buffer held 377 before), so
// the article gets the admin and the user locks. Fails on e58dade1 (the login got 501).
func TestD426CanLockLongUser(t *testing.T) {
	skipWithoutCanLockGenerate(t)
	user, pass := longAuthName("u254", 254), longAuthName("p254", 254)
	access := strings.Replace(genAccess(true, vsBoth, ""), "    user fred\n    pass fredspass\n",
		"    user "+user+"\n    pass "+pass+"\n", 1)
	if access == genAccess(true, vsBoth, "") {
		t.Fatal("genAccess has no fred authdef to replace")
	}
	g := &genSite{auth: true}
	st, spool := spoolStore(t)
	g.st = st
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, wire []string) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.arts = append(g.arts, wire)
		},
	})})
	g.Site = NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: access})

	c := g.Reader(t)
	c.ExpectCmd(381, "AUTHINFO USER %s", user)
	c.ExpectCmd(281, "AUTHINFO PASS %s", pass)
	mid := "<" + strings.Repeat("m", 200-len("<@"+PathHost+">")) + "@" + PathHost + ">"
	if len(mid) != 200 {
		t.Fatalf("Message-ID of %d octets, want 200", len(mid))
	}
	head := g.post(t, c, "Message-ID: "+mid)
	want := sorted(wantLocks(genAdminSecret, "", mid, true), wantLocks(genUserSecret, user, mid, true))
	if got := elements(unfolded(head, "Cancel-Lock")); !slices.Equal(got, want) {
		t.Errorf("Cancel-Lock elements %q, want %q (admin and user locks)", got, want)
	}
}

// TestD426RadiusLongPassword: with RADIUS, the longest password the library sends whole in
// User-Password logs in, and the server gets all of it: 128 octets (RFC 2865 5.2) with
// libradius and with a radcli that sends that many, 112 with a radcli whose AUTH_PASS_LEN is
// 112 (Debian 13's; the radcli of the Fedora, openSUSE, Arch and Alpine CI jobs sent a
// password of 121 octets whole). The test learns which from a password of 128 octets: it
// logs in and arrives whole, or (radcli only) it is refused with the log line for 112 and
// not sent. A longer password whose first 112 (128) octets are the stored password is
// refused (481) and not sent: the library would cut it, and the server would accept the cut
// password. Skipped without RADIUS. Fails on e58dade1 (a password of 64 or more characters
// got 501); on 53d432c9 it failed where radcli sends 128 (it expected 112 of every radcli).
func TestD426RadiusLongPassword(t *testing.T) {
	ok, radcli := radiusBuild(t)
	if !ok {
		t.Skip("dreaderd is built without RADIUS support (RADIUS_ENABLED)")
	}
	if !radcli && radiusNoMsgAuth(t) {
		t.Skip("this libradius cannot add a Message-Authenticator: every RADIUS login is refused")
	}
	pass128 := longAuthName("rp", 128)
	pass112 := pass128[:112]
	srv := startFakeRadius(t, "testing123", map[string]radiusUser{
		"whole128": {pass: pass128}, "whole112": {pass: pass112},
		"prefix128": {pass: pass128}, "prefix112": {pass: pass112}})
	conf := filepath.Join(t.TempDir(), "radius.conf")
	if err := os.WriteFile(conf, []byte(fmt.Sprintf("auth 127.0.0.1:%d testing123 2 1\n", srv.port())), 0o644); err != nil {
		t.Fatal(err)
	}
	s := radiusSite(t, conf)
	login := func(user, pass string) int {
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(381, "AUTHINFO USER %s", user)
		code, _ := c.Cmd("AUTHINFO PASS %s", pass)
		return code
	}
	refused := func(user string, max int) string {
		return fmt.Sprintf("radius: the password of %s has more than %d octets, which RADIUS cannot send whole, login refused", user, max)
	}
	max := 128
	switch code := login("whole128", pass128); {
	case code == 281:
	case code == 481 && radcli && strings.Contains(generalLog(s), refused("whole128", 112)):
		max = 112
	default:
		t.Fatalf("a password of 128 octets: %d, want 281, or 481 and %q (a radcli that sends 112)", code, refused("whole128", 112))
	}
	t.Logf("this build sends a password of up to %d octets whole", max)
	whole, user, prefix := pass128, "whole128", "prefix128"
	if max == 112 {
		whole, user, prefix = pass112, "whole112", "prefix112"
		if code := login(user, whole); code != 281 {
			t.Errorf("a password of 112 octets: %d, want 281", code)
		}
	}
	if code := login(prefix, whole+"-too-long"); code != 481 {
		t.Errorf("a password of %d octets whose first %d are right: %d, want 481", max+9, max, code)
	}
	for _, r := range srv.requests() {
		switch r.user {
		case user:
			if r.pass != whole {
				t.Errorf("the server got a password of %d octets for %s, want %d", len(r.pass), user, max)
			}
		case "whole128", "prefix112", "prefix128":
			t.Errorf("the password of %s was sent (%d octets arrived)", r.user, len(r.pass))
		}
	}
	if line := refused(prefix, max); !strings.Contains(generalLog(s), line) {
		t.Errorf("no %q in the log", line)
	}
}

// TestD426RadiusLongUser: RADIUS's User-Name carries at most 253 octets (RFC 2865 5.1). A user
// of 253 octets logs in through RADIUS, and the server gets all of it. A user of 254 octets
// (AUTHINFO takes it) whose first 253 are that user, with the same password, is refused (481)
// and no request goes out: the library does not build one with a User-Name of more than 253
// octets, so the name is never sent cut (logged: "radius: cannot build the request" with
// radcli, "rad_put_string(RAD_USER_NAME) failed: ..." with libradius). Skipped without RADIUS. Fails on 96b09602 (a user of
// 64 or more characters got 501).
func TestD426RadiusLongUser(t *testing.T) {
	ok, radcli := radiusBuild(t)
	if !ok {
		t.Skip("dreaderd is built without RADIUS support (RADIUS_ENABLED)")
	}
	if !radcli && radiusNoMsgAuth(t) {
		t.Skip("this libradius cannot add a Message-Authenticator: every RADIUS login is refused")
	}
	user := longAuthName("ru", 253)
	srv := startFakeRadius(t, "testing123", map[string]radiusUser{user: {pass: "secret"}})
	conf := filepath.Join(t.TempDir(), "radius.conf")
	if err := os.WriteFile(conf, []byte(fmt.Sprintf("auth 127.0.0.1:%d testing123 2 1\n", srv.port())), 0o644); err != nil {
		t.Fatal(err)
	}
	s := radiusSite(t, conf)
	login := func(user string) int {
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(381, "AUTHINFO USER %s", user)
		code, _ := c.Cmd("AUTHINFO PASS secret")
		return code
	}
	if code := login(user); code != 281 {
		t.Errorf("a user of 253 octets: %d, want 281", code)
	}
	if code := login(user + "x"); code != 481 {
		t.Errorf("a user of 254 octets whose first 253 are a RADIUS user: %d, want 481", code)
	}
	n := 0
	for _, r := range srv.requests() {
		if r.user != user {
			t.Errorf("the server got a User-Name of %d octets, want only the user of 253", len(r.user))
		}
		n++
	}
	if n != 1 {
		t.Errorf("the server got %d requests, want 1 (the user of 253 octets)", n)
	}
	// radcli: rc_avpair_add() fails; libradius: rad_put_string() fails
	if log := generalLog(s); !strings.Contains(log, "radius: cannot build the request") &&
		!strings.Contains(log, "rad_put_string(RAD_USER_NAME) failed") {
		t.Errorf("no log line for the user of 254 octets:\n%s", log)
	}
}

// TestD426ServerLoginLength: dreaderd's own login to a spool server (dserver.hosts login= and
// password=) of 100 characters each is sent whole: the server (which wants that login) serves
// the article. A password of 255 characters is not used, with a log line, and no AUTHINFO PASS
// is sent. Fails on e58dade1: both were cut to 63 characters and sent cut (481).
func TestD426ServerLoginLength(t *testing.T) {
	user, pass := longAuthName("su", 100), longAuthName("sp", 100)
	for _, c := range []struct {
		name, pass string
		used       bool
	}{{"100", pass, true}, {"255", longAuthName("sp", 255), false}} {
		t.Run(c.name, func(t *testing.T) {
			st := fakeserver.NewStore()
			st.AddGroup("e2e.test", "e2e test group")
			srv := fakeserver.New(t, fakeserver.Options{Store: st,
				StoreOpts: fakeserver.StoreOptions{User: user, Pass: c.pass}})
			hosts := "127.0.0.1\ts1p" + strconv.Itoa(srv.Port()) + "\tlogin=" + user + " password=" + c.pass + "\n"
			s := NewReaderSite(t, ReaderOptions{Spool: srv, Files: map[string]string{"dserver.hosts": hosts}})
			if !c.used {
				line := "dserver.hosts: login or password for 127.0.0.1 has more than 254 octets, not used"
				testkit.WaitFor(t, 10*time.Second, "the refusal in the log", func() bool {
					return strings.Contains(generalLog(s), line)
				})
				for _, l := range srv.Lines() {
					if strings.HasPrefix(strings.ToLower(l), "authinfo pass") {
						t.Errorf("dreaderd sent AUTHINFO PASS with a password it does not use (%d characters)", len(l)-len("authinfo pass "))
					}
				}
				return
			}
			id := msgID(t)
			feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "server login", "body"))
			r := s.Reader(t)
			defer r.Close()
			r.Deadline = 20 * time.Second
			r.ExpectCmd(211, "GROUP e2e.test")
			r.ExpectCmd(220, "ARTICLE %s", id)
			r.ReadDotLines()
		})
	}
}
