package e2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestFeederRefusedMessageID (D-677): an article that is refused as TooBig, NotInActive or
// Unapproved puts the offered Message-ID into the history only when it carries that ID in exactly
// one Message-ID: header. IHAVE and TAKETHIS, wireformat off and on, the default pre-commit cache.
// The header of the article is
//   - the offered ID (control): a second peer gets 438 to CHECK and 435 to IHAVE;
//   - another ID, the ID with its domain in upper case, the offered ID and then another one, another
//     one and then the offered ID, or no Message-ID: header: the refusal is the same, a second peer
//     gets 238 to CHECK at once, and the article that has this ID is taken from it.
//
// An article that passes feedermaxartsize (20000) in its header, before the Message-ID: line, is in
// the second group: the feeder has not read the ID.
//
// **Fails** on main 2d462d72: the second peer gets 438 to CHECK in every case.
func TestFeederRefusedMessageID(t *testing.T) {
	big := slices.Repeat([]string{strings.Repeat("b", 990)}, 25)
	fill := slices.Repeat([]string{"X-Fill: " + strings.Repeat("f", 990)}, 25)
	for _, wf := range []string{"off", "on"} {
		s := NewSite(t, refusedSite(map[string]string{"wireformat": wf, "feedermaxartsize": "20000"}))
		for _, why := range []struct {
			name, groups, reason string
			body                 []string
		}{
			{"TooBig", OpenGroup, "TooBig", big},
			{"NotInActive", "e2e.nogroup", "NotInActive", []string{"body"}},
			{"Unapproved", ModGroup, "Unapproved/" + ModGroup, []string{"body"}},
		} {
			for _, h := range []struct {
				name string
				ids  func(id, other string) []string // the lines in place of Message-ID:
				kept bool
			}{
				{"same", func(id, _ string) []string { return []string{"Message-ID: " + id} }, true},
				{"other", func(_, other string) []string { return []string{"Message-ID: " + other} }, false},
				{"upper-case", func(id, _ string) []string {
					local, domain, _ := strings.Cut(id, "@")
					return []string{"Message-ID: " + local + "@" + strings.ToUpper(domain)}
				}, false},
				{"same-then-other", func(id, other string) []string {
					return []string{"Message-ID: " + id, "Message-ID: " + other}
				}, false},
				{"other-then-same", func(id, other string) []string {
					return []string{"Message-ID: " + other, "Message-ID: " + id}
				}, false},
				{"none", func(_, _ string) []string { return nil }, false},
				{"after-the-limit", func(id, _ string) []string {
					return append(slices.Clone(fill), "Message-ID: "+id)
				}, false},
			} {
				if h.name == "after-the-limit" && why.name != "TooBig" {
					continue
				}
				for _, cmd := range []string{"IHAVE", "TAKETHIS"} {
					t.Run("wireformat-"+wf+"/"+why.name+"/"+h.name+"/"+cmd, func(t *testing.T) {
						id, other := msgID(t), msgID(t)
						art := newArticle(id, why.groups, "refused", why.body...)
						at := slices.Index(art, "Message-ID: "+id)
						art = slices.Concat(art[:at], h.ids(id, other), art[at+1:])
						p, q := s.Peer(t), s.Peer(t)
						p.ExpectCmd(203, "MODE STREAM")
						refused := 439
						if cmd == "IHAVE" {
							refused = 437
							p.ExpectCmd(335, "IHAVE %s", id)
							p.MustSend(client.Stuff(art))
						} else {
							p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
						}
						if line := p.ExpectStatus(refused, cmd); !strings.HasSuffix(line, " "+why.reason) {
							t.Errorf("%s: %q, want the reason %s", cmd, line, why.reason)
						}
						if h.kept {
							q.ExpectCmd(438, "CHECK %s", id)
							q.ExpectCmd(435, "IHAVE %s", id)
							return
						}
						q.ExpectCmd(238, "CHECK %s", id)
						q.ExpectCmd(335, "IHAVE %s", id)
						q.MustSend(client.Stuff(newArticle(id, OpenGroup, "right", "body")))
						q.ExpectStatus(235, "the article that has the ID, from the second peer")
						q.ExpectCmd(238, "CHECK %s", other)
					})
				}
			}
		}
	}
}
