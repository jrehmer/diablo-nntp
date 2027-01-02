package e2e

// A folded Date: header, one that goes on over continuation lines (util/diablo.c, DateUnfold()).

import (
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// TestFeederFoldedDate: feedermaxacceptage and strictdate apply to a Date whose first line
// alone is no date. Before, only that line was read: strictdate refused a current article and,
// without it, an old one passed the age limit. A first line that is a date counts alone, as
// before, so a continuation line cannot make it unreadable.
func TestFeederFoldedDate(t *testing.T) {
	now, old := ageAgo(0), ageAgo(30*ageDay)
	// 10 minutes inside the limit of 14 days; midnight of that day is mostly outside.
	edge := ageAgo(14*ageDay - 10*time.Minute)
	fri := now[:4] // the weekday with its comma: no date
	fold := func(date string, at int) string { return date[:at] + "\r\n " + date[at:] }
	for _, strict := range []string{"no", "yes"} {
		t.Run("strictdate "+strict, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"remember": "14", "strictdate": strict}})
			p := s.Peer(t)
			for _, c := range []struct {
				name, date string
				want       int
			}{
				{"after the colon", "\r\n " + now, 235},
				{"after the colon, by a TAB", "\r\n\t" + now, 235},
				{"before the time", now[:16] + "\r\n " + now[17:], 235},
				{"in three lines", fold(fold(now, 17), 4), 235},
				{"weekday, date and time in a line each", edge[:4] + "\r\n " + edge[5:16] + "\r\n " + edge[17:], 235},
				{"nothing, date and time in a line each", "\r\n " + edge[5:16] + "\r\n " + edge[17:], 235},
				{"after 60 spaces", fri + "\r\n" + strings.Repeat(" ", 60) + now[5:], 235},
				{"after 60 tabs", fri + "\r\n" + strings.Repeat("\t", 60) + now[5:], 235},
				{"after a long comment", "(" + strings.Repeat("x", 46) + ")\r\n " + now, 235},
				{"old, weekday, day and the rest", old[:4] + "\r\n " + old[5:7] + "\r\n " + old[8:], 437},
				{"old, after the colon", "\r\n " + old, 437},
				{"old, in three lines", "\r\n " + fold(old, 17), 437},
				{"a date with a line that is none", now[:16] + "\r\n +", 235},
				{"a long comment on the next line", strings.TrimSuffix(now, "+0000") + "GMT\r\n (" + strings.Repeat("x", 70) + ")", 235},
			} {
				id := msgID(t)
				art := ageDated(newArticle(id, "e2e.test", c.name, "body"), c.date)
				p.ExpectCmd(335, "IHAVE %s", id)
				p.MustSend(client.Stuff(strings.Split(strings.Join(art, "\r\n"), "\r\n")))
				p.ExpectStatus(c.want, c.name+": "+id)
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}
