package e2e

// D-426: AUTHINFO USER and PASS took at most 63 characters (501 for 64 or more), while an
// authdef of dreader.access takes a user and a password of up to 254: such an account could
// never log in. They now take up to 254 characters, as the authdef does; a longer one still
// gets 501 (the command line stays within RFC 3977's 512 octets).

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
