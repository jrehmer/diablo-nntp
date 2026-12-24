package e2e

// Cancel-Lock with copies of one Message-ID in several groups: dreaderd looks for the target of
// a cancel or supersede in the groups the cancel names. Each copy found is checked against its
// own Cancel-Lock, and only the copies that pass are cancelled; one copy's result is never
// applied to another copy. Once a copy is found, a later group its Xref does not list is not
// searched (the bound of the Message-ID search, CANCEL_MSGID_SCAN): a second article with the
// same Message-ID in such a group stays until dreaderd has a Message-ID index.

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// copiesSite starts a reader site with readercanlock mode, a dcontrol.ctl that executes
// cancels, and the general log in the site's log directory; extra adds settings.
func copiesSite(t *testing.T, mode string, extra map[string]string) (*Site, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	cfg := map[string]string{"readercanlock": mode, "path_generallog": "%s/general.log"}
	for k, v := range extra {
		cfg[k] = v
	}
	s := NewReaderSite(t, ReaderOptions{
		Spool:   spool,
		Config:  cfg,
		Files:   map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"},
		NoStart: true,
	})
	_, port, _ := strings.Cut(s.Addr, ":")
	startReader(t, s, "[127.0.0.1]:"+port)
	return s, st
}

// copyPresent reports whether article 1 of group g is there (STAT 1).
func copyPresent(c *client.Conn, g string) bool {
	if code, _ := c.Cmd("GROUP %s", g); code != 211 {
		return false
	}
	code, _ := c.Cmd("STAT 1")
	return code == 223
}

// copyArticle is the copy of id in group g, with a Cancel-Lock header lock ("" = none).
func copyArticle(id, g, lock string) []string {
	a := newArticle(id, g, "copy in "+g, "body of the copy in "+g)
	if lock != "" {
		a = withHeaders(a, "Cancel-Lock: "+lock)
	}
	return a
}

// TestCancelLockEachCopy: the article <X> is article 1 of e2e.test with the Cancel-Lock
// lockTest, and a second article with the same Message-ID is article 1 of e2e.other with
// lockOther; each copy's Xref lists its own group only. A cancel (or a Supersedes: header)
// naming groups is then fed. The copy in the first group named is cancelled only if its own
// Cancel-Lock allows it; the copy in the second group is not searched (its group is not in the
// first copy's Xref) and stays, whatever the first copy's result. On 9531fcb4 the first copy's
// result was applied to the other copy (the cases whose first copy is cancelled cancelled
// both copies there); on 0f4a0fc1 both groups are searched.
func TestCancelLockEachCopy(t *testing.T) {
	const otherSecret = "e2e-canlock-other-secret"
	adminLock := func(id string) string {
		return "sha256:" + canLock(sha256.New, canKey(sha256.New, adminSecret, "", id))
	}
	otherLock := func(id string) string {
		return "sha256:" + canLock(sha256.New, canKey(sha256.New, otherSecret, "", id))
	}
	noLock := func(string) string { return "" }
	adminKey := func(id string) string { return "sha256:" + canKey(sha256.New, adminSecret, "", id) }
	otherKey := func(id string) string { return "sha256:" + canKey(sha256.New, otherSecret, "", id) }
	bothKeys := func(id string) string { return adminKey(id) + " " + otherKey(id) }

	type tc struct {
		name      string
		mode      string
		strict    bool // a Cancel-Key must be verified: needs libcanlock
		lockTest  func(id string) string
		lockOther func(id string) string
		groups    string                 // Newsgroups of the cancel or the superseding article
		key       func(id string) string // Cancel-Key; nil = none
		supersede bool                   // a Supersedes: header instead of a cancel
		keepTest  bool                   // the e2e.test copy stays
		keepOther bool                   // the e2e.other copy stays
		log       string                 // in the general log after "cancel <X>: " ("supersede <X> by <new>: ")
	}
	for _, c := range []tc{
		// auth: a copy without Cancel-Lock is cancelled, one with a Cancel-Lock is not (no key)
		{name: "auth/unlocked copy first", mode: "auth", lockTest: adminLock, lockOther: noLock,
			groups: "e2e.other,e2e.test", keepTest: true,
			log: "target has no Cancel-Lock, executed (readercanlock auth), 1 item(s)"},
		{name: "auth/locked copy first", mode: "auth", lockTest: adminLock, lockOther: noLock,
			groups: "e2e.test,e2e.other", keepTest: true, keepOther: true,
			log: "refused, no Cancel-Key, 0 item(s)"},
		// require-auth: the key matches the e2e.other copy's lock only
		{name: "require-auth/matching copy first", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.other,e2e.test", key: otherKey, keepTest: true,
			log: "Cancel-Key verified, 1 item(s)"},
		{name: "require-auth/other copy first", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.test,e2e.other", key: otherKey,
			keepTest: true, keepOther: true,
			log: "refused, Cancel-Key does not match, 0 item(s)"},
		{name: "require-auth/supersede/matching copy first", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.other,e2e.test", key: otherKey, supersede: true,
			keepTest: true,
			log:      "Cancel-Key verified, 1 item(s)"},
		// a key for each lock: the first copy is cancelled, the second is still not searched;
		// one group cancels or keeps its copy and never looks at the other group
		{name: "require-auth/key matches both", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.other,e2e.test", key: bothKeys, keepTest: true,
			log: "Cancel-Key verified, 1 item(s)"},
		{name: "require-auth/one group/matching key", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.test", key: adminKey, keepOther: true,
			log: "Cancel-Key verified, 1 item(s)"},
		{name: "require-auth/one group/other key", mode: "require-auth", strict: true,
			lockTest: adminLock, lockOther: otherLock, groups: "e2e.test", key: otherKey,
			keepTest: true, keepOther: true,
			log: "refused, Cancel-Key does not match, 0 item(s)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.strict {
				skipWithoutCanLock(t)
			} else {
				skipWithoutCanLockMode(t)
			}
			s, st := copiesSite(t, c.mode, nil)
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			id := msgID(t)
			feedAndSettle(t, s, st, r, copyArticle(id, "e2e.test", c.lockTest(id)))
			feedReader(t, s, st, "e2e.other", copyArticle(id, "e2e.other", c.lockOther(id)))
			testkit.WaitFor(t, testkit.Deadline(), "the copy as article 1 of e2e.other", func() bool {
				return copyPresent(r, "e2e.other")
			})
			if !copyPresent(r, "e2e.test") {
				t.Fatal("the copy is not article 1 of e2e.test")
			}

			var hdrs []string
			if c.key != nil {
				hdrs = append(hdrs, "Cancel-Key: "+c.key(id))
			}
			prefix := "cancel " + id + ": "
			if c.supersede {
				newer := msgID(t)
				prefix = "supersede " + id + " by " + newer + ": "
				art := withHeaders(newArticle(newer, c.groups, "new version", "the new version"),
					append([]string{"Supersedes: " + id}, hdrs...)...)
				feedAndSettle(t, s, st, r, art)
			} else {
				feedAndSettle(t, s, st, r, cancelArticle(t, id, c.groups, hdrs...))
			}

			if got := copyPresent(r, "e2e.test"); got != c.keepTest {
				t.Errorf("copy in e2e.test (Cancel-Lock %q) there: %v, want %v", c.lockTest(id), got, c.keepTest)
			}
			if got := copyPresent(r, "e2e.other"); got != c.keepOther {
				t.Errorf("copy in e2e.other (Cancel-Lock %q) there: %v, want %v", c.lockOther(id), got, c.keepOther)
			}
			want := prefix + c.log
			var log string
			testkit.WaitFor(t, 5*time.Second, "the decision in the general log", func() bool {
				log = generalLog(s)
				return strings.Contains(log, prefix)
			})
			if !strings.Contains(log, want) {
				var got []string
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, prefix) {
						got = append(got, l)
					}
				}
				t.Errorf("general log lacks %q; its lines for %s:\n%s", want, id, strings.Join(got, "\n"))
			}
		})
	}
}

// TestCancelLockEachCopyXref: two copies of one Message-ID that the cancel finds both, and
// decides differently. In xref slave mode (readerxrefslavehost) the copy in e2e.test has a
// Cancel-Lock and the copy in e2e.other has none; each is article 1 of its group and each
// Xref: lists both, so whichever copy the cancel finds first, the other is looked up by its
// Xref number. With readercanlock auth and no Cancel-Key, a cancel naming both groups, in
// either order, must cancel the copy without a lock, keep the locked one and log
// "partly executed (...; 1 of 2 refused, ...), 1 item(s)". If the first copy's result were
// applied to the other (the bug #546 fixed), e2e.test first would keep both copies and
// e2e.other first would cancel both.
func TestCancelLockEachCopyXref(t *testing.T) {
	adminLock := func(id string) string {
		return "sha256:" + canLock(sha256.New, canKey(sha256.New, adminSecret, "", id))
	}
	for _, groups := range []string{"e2e.test,e2e.other", "e2e.other,e2e.test"} {
		t.Run(groups, func(t *testing.T) {
			skipWithoutCanLockMode(t)
			s, st := copiesSite(t, "auth", map[string]string{"readerxrefslavehost": PathHost})
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			id := msgID(t)
			feedReader(t, s, st, "e2e.test", withHeader(copyArticle(id, "e2e.test", adminLock(id)),
				"Xref: "+PathHost+" e2e.test:1 e2e.other:1"))
			feedReader(t, s, st, "e2e.other", withHeader(copyArticle(id, "e2e.other", ""),
				"Xref: "+PathHost+" e2e.other:1 e2e.test:1"))
			for _, g := range []string{"e2e.test", "e2e.other"} {
				testkit.WaitFor(t, testkit.Deadline(), "the copy as article 1 of "+g, func() bool {
					return copyPresent(r, g)
				})
			}

			p := s.dialFrom(t, PeerIP)
			defer p.ExpectCmd(205, "QUIT")
			sendCancel(t, p, id, groups)

			if !copyPresent(r, "e2e.test") {
				t.Error("the copy in e2e.test (with a Cancel-Lock) is gone, want it kept")
			}
			if copyPresent(r, "e2e.other") {
				t.Error("the copy in e2e.other (no Cancel-Lock) is there, want it cancelled")
			}
			prefix := "cancel " + id + ": "
			want := prefix + "partly executed (target has no Cancel-Lock, executed (readercanlock auth); 1 of 2 refused, no Cancel-Key), 1 item(s)"
			var log string
			testkit.WaitFor(t, 5*time.Second, "the decision in the general log", func() bool {
				log = generalLog(s)
				return strings.Contains(log, prefix)
			})
			if !strings.Contains(log, want) {
				t.Errorf("general log lacks %q; it has:\n%s", want, log)
			}
		})
	}
}
