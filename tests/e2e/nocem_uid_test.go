package e2e

// dnocem takes a good signature as the notice's Issuer's only when the address of the signing
// key's user id is the Issuer's address: the text inside the user id's <...>, or the whole user
// id when it is a bare address. An address that is only mentioned in the user id (in the
// comment, after the '>', or in a second <...>) is not the key's address.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// genKey makes a key with user id uid in k's GnuPG home and returns its fingerprint (gpg
// --local-user and --export take a user id as a substring, so the keys are named by it).
func (k *nocemKeys) genKey(t *testing.T, uid string) string {
	t.Helper()
	out, err := k.run("", "--status-fd", "1", "--quick-gen-key", uid, "default", "default", "never")
	if err != nil {
		t.Fatalf("gpg --quick-gen-key %q: %v\n%s", uid, err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) >= 4 && f[0] == "[GNUPG:]" && f[1] == "KEY_CREATED" {
			return f[3]
		}
	}
	t.Fatalf("gpg --quick-gen-key %q: no KEY_CREATED status line\n%s", uid, out)
	return ""
}

// TestDnocemIssuerUid: nocem.ctl lists issuer@example.org (and is%suer@example.org); the keyring
// has one key per case, and each notice, signed with that key and naming the case's Issuer, is
// for its own article. Refused, with "signed by <user id> instead of <Issuer>", and the article
// stays:
//   - "Name (issuer@example.org) <other@example.net>" and "Other <other@example.net>
//     (issuer@example.org)": the key's address is other@example.net;
//   - "Other <other@example.net> <issuer@example.org>": two <...>, no address;
//   - "Issuer Name issuer@example.org": no <...> and not a bare address;
//   - "Name <xissuer@example.org>" and "Name <issuer@example.org.example>": other addresses.
//
// Accepted, the article hidden: "Issuer Name <issuer@example.org>", the bare
// "issuer@example.org", "Issuer <ISSUER@Example.ORG>" (case does not matter), "Issuer
// <issuer@example.org> (comment)", and "Name <is%suer@example.org>" for Issuer
// is%suer@example.org (gpgv writes the '%' of the user id as %25).
func TestDnocemIssuerUid(t *testing.T) {
	k := newNocemKeys(t)
	const issuer = "issuer@example.org"
	cases := []struct {
		uid, issuer string
		hidden      bool
	}{
		{"Name (issuer@example.org) <other@example.net>", issuer, false},
		{"Other <other@example.net> (issuer@example.org)", issuer, false},
		{"Other <other@example.net> <issuer@example.org>", issuer, false},
		{"Issuer Name issuer@example.org", issuer, false},
		{"Name <xissuer@example.org>", issuer, false},
		{"Name <issuer@example.org.example>", issuer, false},
		{"Issuer Name <issuer@example.org>", issuer, true},
		{"issuer@example.org", issuer, true},
		{"Issuer <ISSUER@Example.ORG>", issuer, true},
		{"Issuer <issuer@example.org> (comment)", issuer, true},
		{"Name <is%suer@example.org>", "is%suer@example.org", true},
	}
	ids := make([]string, len(cases))
	arts := make([][]string, len(cases))
	fprs := make([]string, len(cases))
	for i, tc := range cases {
		ids[i] = msgID(t)
		arts[i] = newArticle(ids[i], "e2e.test", fmt.Sprintf("article %d", i+1), "body")
		fprs[i] = k.genKey(t, tc.uid)
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", len(cases))

	pub, err := k.run("", append([]string{"--export"}, fprs...)...)
	if err != nil || len(pub) == 0 {
		t.Fatalf("gpg --export: %v\n%s", err, pub)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "pgp", "ncmring.gpg"), pub, 0o644); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "nocem.ctl", issuer+":spam\nis%suer@example.org:spam\n")

	for i, tc := range cases {
		t.Run(tc.uid, func(t *testing.T) {
			notice := nocemArticle(k.clearsign(t, fprs[i],
				nocemText(nocemFields{issuer: tc.issuer, id: fmt.Sprintf("uid-%d", i)}, ids[i]+" e2e.test")))
			out := mustDnocem(t, s, k, notice, "-r", "-v")
			want := "reader: 1 cancelled"
			if !tc.hidden {
				want = "signed by " + tc.uid + " instead of " + tc.issuer
			}
			if !strings.Contains(out, want) {
				t.Errorf("user id %q, Issuer %s: output does not say %q", tc.uid, tc.issuer, want)
			}
			if got, _ := readerIds(t, c, "e2e.test"); hasString(got, ids[i]) == tc.hidden {
				t.Errorf("user id %q, Issuer %s: %s hidden %v, want %v", tc.uid, tc.issuer, ids[i],
					!tc.hidden, tc.hidden)
			}
		})
	}
}

// TestDnocemIssuerUidEscapes: gpgv writes '%', control characters and DEL in the user id of
// its GOODSIG line as %XX; dnocem decodes them before it takes the address. A stand-in gpgv
// (-G) prints one GOODSIG line per case, for user ids gpg does not make: "Name
// <issuer@example.org%00>" (a NUL byte ends the address in C) and "Name
// <issuer@example.org%0Ax>" (a line feed in it) have no address and are refused, the article
// staying; "%09issuer@example.org%0A", a bare address with a tab before and a line feed after
// it, is issuer@example.org's and hides its article.
func TestDnocemIssuerUidEscapes(t *testing.T) {
	k := newNocemKeys(t)
	const issuer = "issuer@example.org"
	cases := []struct {
		uid    string
		hidden bool
	}{
		{"Name <issuer@example.org%00>", false},
		{"Name <issuer@example.org%0Ax>", false},
		{"%09issuer@example.org%0A", true},
	}
	ids := make([]string, len(cases))
	arts := make([][]string, len(cases))
	for i := range cases {
		ids[i] = msgID(t)
		arts[i] = newArticle(ids[i], "e2e.test", fmt.Sprintf("article %d", i+1), "body")
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", len(cases))
	s.WriteFile(t, "nocem.ctl", issuer+":spam\n")

	for i, tc := range cases {
		t.Run(tc.uid, func(t *testing.T) {
			gpgv := filepath.Join(s.Dir, fmt.Sprintf("gpgv-uid-%d", i))
			script := "#!/bin/sh\nprintf '%s\\n' '[GNUPG:] NEWSIG' '[GNUPG:] GOODSIG 0123456789ABCDEF " +
				tc.uid + "'\nexit 0\n"
			if err := os.WriteFile(gpgv, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			notice := nocemArticle(k.clearsign(t, nocemIssuer,
				nocemText(nocemFields{issuer: issuer, id: fmt.Sprintf("esc-%d", i)}, ids[i]+" e2e.test")))
			// the stand-in gpgv comes last: the -G of runDnocem is the real one
			out := mustDnocem(t, s, k, notice, "-G", gpgv, "-r", "-v")
			want := "reader: 1 cancelled"
			if !tc.hidden {
				want = "signed by " + tc.uid + " instead of " + issuer
			}
			if !strings.Contains(out, want) {
				t.Errorf("user id %q: output does not say %q", tc.uid, want)
			}
			if got, _ := readerIds(t, c, "e2e.test"); hasString(got, ids[i]) == tc.hidden {
				t.Errorf("user id %q: %s hidden %v, want %v", tc.uid, ids[i], !tc.hidden, tc.hidden)
			}
		})
	}
}
