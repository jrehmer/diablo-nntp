package e2e

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestOverviewLowMark (D-671) fills eight overview slots with articles 3
// through 10. Refusing two oversized records must leave the high mark at 10
// and all eight records readable, including after expiry. Cancelling the
// oldest record by Message-ID must remove only that record.
func TestOverviewLowMark(t *testing.T) {
	const group = "e2e.test"
	const accepted = 10
	const oldest = 3
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{group},
		Config: map[string]string{"readermaxartsize": "10m"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:a8:i8:j8:e4\n"},
	})
	ls := &largeSite{s: s, first: 1}
	var articles [][]string
	for i := range accepted {
		id := msgID(t)
		ls.ids = append(ls.ids, id)
		articles = append(articles, newArticle(id, group, subjectOf(i), "body"))
	}
	feedReader(t, s, st, group, articles...)
	largeGroupHigh(t, s, accepted)

	p := s.dialFrom(t, PeerIP)
	defer p.Close()
	longHeader := "X-Long: " + numberedLine(524288)
	oversized := func(id string) string {
		return client.Stuff(append([]string{longHeader}, newArticle(id, group, "refused", "body")...))
	}
	ihave, takethis := msgID(t), msgID(t)
	p.ExpectCmd(335, "IHAVE %s", ihave)
	p.MustSend(oversized(ihave))
	if line := p.ExpectStatus(437, "IHAVE with oversized overview"); !strings.Contains(line, "headers too large for overview") {
		t.Errorf("IHAVE: %q, want the overview size refusal", line)
	}
	p.ExpectCmd(203, "MODE STREAM")
	p.MustSend("TAKETHIS " + takethis + "\r\n" + oversized(takethis))
	if line := p.ExpectStatus(439, "TAKETHIS with oversized overview"); !strings.HasPrefix(line, "439 "+takethis+" headers too large for overview") {
		t.Errorf("TAKETHIS: %q, want the overview size refusal for %s", line, takethis)
	}
	p.ExpectCmd(205, "QUIT")

	check := func(t *testing.T, low int) {
		t.Helper()
		if got, want := kpFields(t, s, group)["NE"], fmt.Sprintf("%010d", accepted); got != want {
			t.Errorf("active NE: %q, want %q", got, want)
		}

		c := s.Reader(t)
		defer c.Close()
		wantGroup := fmt.Sprintf("211 %d %d %d %s", accepted-oldest+1, oldest, accepted, group)
		line := c.ExpectCmd(211, "GROUP %s", group)
		if low == oldest {
			if line != wantGroup {
				t.Errorf("GROUP: %q, want %q", line, wantGroup)
			}
			ls.wantStat(t, c, "STAT", oldest-1)
		}
		for n := 1; n < low; n++ {
			c.ExpectCmd(423, "STAT %d", n)
		}
		var numbers []string
		for n := low; n <= accepted; n++ {
			number := strconv.Itoa(n)
			numbers = append(numbers, number)
			ls.wantStat(t, c, "STAT "+number, n-1)
		}
		c.ExpectCmd(423, "STAT %d", accepted+1)
		c.ExpectCmd(423, "STAT %d", accepted+2)
		if line, want := c.ExpectCmd(211, "LISTGROUP %s", group), wantGroup+" list follows"; low == oldest && line != want {
			t.Errorf("LISTGROUP: %q, want %q", line, want)
		}
		if got := c.ReadDotLines(); !slices.Equal(got, numbers) {
			t.Errorf("LISTGROUP: %q, want %q", got, numbers)
		}
		c.ExpectCmd(205, "QUIT")
	}

	t.Run("after_refusals", func(t *testing.T) { check(t, oldest) })
	s.Proc.Stop()
	expireOver(t, s, "-a", "-v")
	restartReader(t, s)
	t.Run("after_expiry", func(t *testing.T) { check(t, oldest) })

	out, err := runWith(t, s, ls.ids[oldest-1]+"\n", nil, "dgrpctl", "masscancel", group)
	if err != nil || !strings.Contains(out, ">> cancelled "+group+":3\n") {
		t.Fatalf("masscancel article 3: %v\n%s", err, out)
	}
	t.Run("after_cancel", func(t *testing.T) { check(t, oldest+1) })
}
