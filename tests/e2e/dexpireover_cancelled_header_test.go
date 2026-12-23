package e2e

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// With the overview data still in retention, expiry must leave the header of
// a cancelled slot readable. A retry can then follow its Xref to a group
// where the article is still present.
func TestOverviewExpiryKeepsCancelledHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resize bool
	}{
		{"unchanged_index", false},
		{"resize", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newNocemKeys(t)
			groups := []string{"e2e.test", "e2e.other", "e2e.third"}
			newsgroups := strings.Join(groups, ",")
			const originalPolicy = "*:x30:a512:i512:j512\n"
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: groups,
				Files:  map[string]string{"dexpire.ctl": originalPolicy},
			})
			k.install(t, s, nocemCtl)
			first, cancelled, last := msgID(t), msgID(t), msgID(t)
			feedReader(t, s, st, groups[0],
				newArticle(first, newsgroups, "first", "body"),
				newArticle(cancelled, newsgroups, "cancelled in two groups", "body"),
				newArticle(last, newsgroups, "last", "body"))

			checkCopies := func(stage string, targetGroups ...string) {
				t.Helper()
				for _, group := range groups {
					want := map[int]string{1: first, 3: last}
					if slices.Contains(targetGroups, group) {
						want[2] = cancelled
					}
					if _, got := expiryOver(t, s, group, 1, 3); !maps.Equal(got, want) {
						t.Fatalf("%s: OVER %s = %v, want %v", stage, group, got, want)
					}
				}
			}
			checkCopies("before cancellation", groups...)

			// Set up the same partial progress as a notice awaiting retry,
			// using the local overview command on the first two groups.
			out, err := runWith(t, s, "e2e.test:2\ne2e.other:2\n", nil, "dcancel", "-r")
			if err != nil || !strings.Contains(out, "2 in e2e.test cancelled") ||
				!strings.Contains(out, "2 in e2e.other cancelled") {
				t.Fatalf("set up cancelled slots: %v\n%s", err, out)
			}
			notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, cancelled+" e2e.test")))
			const summary = "reader: 1 cancelled (0 in the groups named, 1 by Xref number, 0 by scan of other groups), 0 not found"
			checkRetry := func(stage, out string) {
				t.Helper()
				if !strings.Contains(out, summary) ||
					!strings.Contains(out, "2 cancelled before") ||
					!strings.Contains(out, "e2e.other:2 "+cancelled+" was cancelled before (Xref)") {
					t.Fatalf("%s: want two confirmed cancellations and one live copy found by Xref\n%s", stage, out)
				}
			}
			checkRetry("before expiry (dry run)", mustDnocem(t, s, k, notice, "-r", "-n", "-v"))
			checkCopies("before expiry", "e2e.third")

			if tc.resize {
				s.WriteFile(t, "dexpire.ctl", "*:x30:a512:i1000:j1000\n")
			}
			s.Proc.Stop()
			out = s.Run(t, "dexpireover", "-a", "-v")
			if resized := strings.Contains(out, "resized maxArts from 512 to 1000 grp=e2e.test"); resized != tc.resize {
				t.Fatalf("named group resized = %v, want %v\n%s", resized, tc.resize, out)
			}
			restartReader(t, s)
			checkCopies("after expiry, before retry", "e2e.third")
			checkRetry("after expiry", mustDnocem(t, s, k, notice, "-r", "-v"))
			checkCopies("after retry")
		})
	}
}
