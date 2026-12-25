package e2e

// D-396: with readercontrolagecheck on, dreaderd acts on a control message only when its Date is
// within feedermaxacceptage, as the feeder takes an article only then. The option is off by
// default: then dreaderd acts on one of any age, as before.

import (
	"net"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// ageDated returns art with the Date: header date.
func ageDated(art []string, date string) []string {
	for i, l := range art {
		if strings.HasPrefix(l, "Date: ") {
			art[i] = "Date: " + date
			break
		}
	}
	return art
}

// ageAgo returns the Date of d ago (a negative d: ahead).
func ageAgo(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC1123Z) }

const ageDay = 24 * time.Hour

// ageRefused returns the lines of the general log about control messages refused for their Date.
func ageRefused(s *Site) []string {
	var out []string
	for _, l := range strings.Split(readLog(s, "general.log"), "\n") {
		if strings.Contains(l, "refused: Date:") {
			out = append(out, l)
		}
	}
	return out
}

// TestControlCancelAge: a real diablo feeds three articles to a dreaderd that executes cancels
// without a key. Then dreaderd is down, and diablo queues a cancel of article 1 dated 15 days
// ago, an article dated 15 days ago that supersedes article 2, and a current cancel of article
// 3; dreaderd starts again and dnewslink sends the queue. That is what dreaderd gets after an
// outage of 15 days ("remember 30" lets diablo take the old ones now).
// Expected: with readercontrolagecheck left out, with "no", and with "yes" and feedermaxacceptage
// 0, all three articles are gone and nothing is logged as refused. With "yes" and the default
// limit of 14 days article 1 stays, with one line in the general log that names it, and 2 (a
// Supersedes: header is not checked) and 3 are gone. Fails when dreaderd has the option but does
// not check: "yes" cancels article 1.
func TestControlCancelAge(t *testing.T) {
	for _, c := range []struct {
		name   string
		config map[string]string
		refuse bool // the old cancel is refused
	}{
		{"left out", map[string]string{}, false},
		{"no", map[string]string{"readercontrolagecheck": "no"}, false},
		{"yes", map[string]string{"readercontrolagecheck": "yes"}, true},
		{"yes, feedermaxacceptage 0", map[string]string{"readercontrolagecheck": "yes", "feedermaxacceptage": "0"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			feeder := NewSite(t, SiteOptions{Newsfeeds: hdotFeeds(""), Config: map[string]string{"remember": "30"}})
			c.config["readercanlock"] = "all"
			r := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Groups: []string{"e2e.test"}, Config: c.config,
				Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit\n"}})
			queue := func(arts ...[]string) {
				p := feeder.Peer(t)
				for _, a := range arts {
					id := headerValue(a, "Message-ID")
					p.ExpectCmd(335, "IHAVE %s", id)
					p.MustSend(client.Stuff(a))
					p.ExpectStatus(235, "IHAVE "+id)
				}
				p.ExpectCmd(205, "QUIT")
				feeder.waitQueue(t, "reader", len(arts))
			}
			send := func() *client.Conn {
				_, port, _ := net.SplitHostPort(r.Addr)
				feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", port, "-H", "-B", PeerIP)
				return r.Reader(t)
			}

			ids := []string{msgID(t), msgID(t), msgID(t)}
			var arts [][]string
			for _, id := range ids {
				arts = append(arts, newArticle(id, "e2e.test", "target", "body"))
			}
			queue(arts...)
			rd := send()
			testkit.WaitFor(t, testkit.Deadline(), "the three articles at the reader", func() bool {
				return hdotListed(t, rd, "e2e.test", ids[0]) && hdotListed(t, rd, "e2e.test", ids[1]) && hdotListed(t, rd, "e2e.test", ids[2])
			})
			rd.ExpectCmd(205, "QUIT")

			r.Proc.Stop()
			queue(ageDated(cancelArticle(t, ids[0], "e2e.test"), ageAgo(15*ageDay)),
				ageDated(withHeaders(newArticle(msgID(t), "e2e.test", "new version", "body"), "Supersedes: "+ids[1]), ageAgo(15*ageDay)),
				cancelArticle(t, ids[2], "e2e.test"))
			_, port, _ := net.SplitHostPort(r.Addr)
			startReader(t, r, "[127.0.0.1]:"+port)
			rd = send()
			defer rd.ExpectCmd(205, "QUIT")
			// sent last, so the two before it have been handled
			testkit.WaitFor(t, testkit.Deadline(), "the current cancel", func() bool { return !hdotListed(t, rd, "e2e.test", ids[2]) })

			for i, want := range []bool{c.refuse, false} {
				if got := hdotListed(t, rd, "e2e.test", ids[i]); got != want {
					t.Errorf("article %d is there: %v, want %v", i+1, got, want)
				}
			}
			log := ageRefused(r)
			if !c.refuse && len(log) != 0 {
				t.Errorf("control messages refused in the general log: %q", log)
			}
			if c.refuse && (len(log) != 1 || !strings.Contains(log[0], "control cancel "+ids[0]+" refused: Date: outside feedermaxacceptage: ")) {
				t.Errorf("the old cancel in the general log: %q", log)
			}
		})
	}
}

// TestControlMessageAge: a reader site with readercontrolagecheck on and a doit line for
// newgroups of e2e.* gets newgroups dated now, 6 hours inside and 6 hours outside the limit, in
// the past and the future, and one with a Date that cannot be read, by IHAVE. The limit is 14
// days without a line in diablo.config, then 2 days with strictdate yes. Expected: a group is
// made for each message inside the limit; each one outside makes none and has one line in the
// general log that names the group and the reason; with strictdate yes that is so for the
// unreadable Date too. All are stored in control.newgroup. An old newgroup that only a log line
// of dcontrol.ctl matches is not reported as refused. "drcmd config" shows the option. Fails when
// dreaderd has the option but does not check: every group is made.
func TestControlMessageAge(t *testing.T) {
	const outside = "Date: outside feedermaxacceptage"
	for _, c := range []struct {
		name   string
		config map[string]string
		limit  time.Duration
		bad    string // why the unreadable Date is refused, "" when it is acted on
	}{
		{"default", map[string]string{}, 14 * ageDay, ""},
		{"feedermaxacceptage 2, strictdate yes", map[string]string{"feedermaxacceptage": "2", "strictdate": "yes"},
			2 * ageDay, "Date: cannot be read (strictdate)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			c.config["readercontrolagecheck"] = "on"
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "control.newgroup"}, Config: c.config,
				Files: map[string]string{"dcontrol.ctl": "newgroup:*:e2e.*:doit\nnewgroup:*:local.*:log\n"}})
			if out := s.Run(t, "drcmd", "config", "readercontrolagecheck"); !strings.Contains(out, "readercontrolagecheck: 1") {
				t.Errorf("drcmd config readercontrolagecheck: %q", out)
			}
			msgs := []struct{ group, date, why string }{
				{"e2e.now", ageAgo(0), ""},
				{"e2e.past-inside", ageAgo(c.limit - 6*time.Hour), ""},
				{"e2e.past-outside", ageAgo(c.limit + 6*time.Hour), outside},
				{"e2e.future-inside", ageAgo(6*time.Hour - c.limit), ""},
				{"e2e.future-outside", ageAgo(-6*time.Hour - c.limit), outside},
				{"e2e.unreadable", "banana", c.bad},
			}
			var arts [][]string
			for _, m := range msgs {
				arts = append(arts, ageDated(controlArticle(t, "newgroup "+m.group), m.date))
			}
			arts = append(arts, ageDated(controlArticle(t, "newgroup local.old"), ageAgo(c.limit+6*time.Hour)))
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			feedAndSettle(t, s, st, r, arts...)

			act, log, want := cgActive(t, s), ageRefused(s), 0
			for _, m := range msgs {
				if _, made := act[m.group]; made != (m.why == "") {
					t.Errorf("%s, Date: %s: made %v, want %v", m.group, m.date, made, m.why == "")
				}
				if m.why == "" {
					continue
				}
				want++
				line := "control newgroup " + m.group + " refused: " + m.why + ": " + m.date
				if !strings.Contains(strings.Join(log, "\n"), line) {
					t.Errorf("no line %q in the general log: %q", line, log)
				}
			}
			if len(log) != want {
				t.Errorf("%d control messages refused in the general log, want %d: %q", len(log), want, log)
			}
			r.ExpectCmd(211, "GROUP control.newgroup")
			for n := 1; n <= len(arts); n++ {
				r.ExpectCmd(223, "STAT %d", n)
			}
		})
	}
}

// TestControlCheckgroupsAge: a reader site with readercontrolagecheck on, e2e.a and e2e.old and a
// doit line for the checkgroups of e2e.* gets a checkgroups of e2e.a and e2e.b dated 15 days ago,
// then the same list dated 13 days ago. Expected: the first changes no group and is logged as
// refused; the second makes e2e.b and removes e2e.old. Fails when dreaderd has the option but
// does not check: the first did that.
func TestControlCheckgroupsAge(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.a", "e2e.old"},
		Config: map[string]string{"readercontrolagecheck": "on"},
		Files:  map[string]string{"dcontrol.ctl": "checkgroups:*:e2e.*:doit\n" + cgGroupLines}})
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	list := func(age time.Duration) []string {
		return ageDated(cgArticle(t, "", nil, "e2e.test\tTest.", "e2e.a\tGroup a.", "e2e.b\tGroup b."), ageAgo(age))
	}
	feedAndSettle(t, s, st, r, list(15*ageDay))
	cgWant(t, s, "", []string{"e2e.a", "e2e.old"}, []string{"e2e.b"})
	if l := ageRefused(s); len(l) != 1 || !strings.Contains(l[0], "control checkgroups  refused: Date: outside feedermaxacceptage") {
		t.Errorf("the old checkgroups in the general log: %q", l)
	}
	feedAndSettle(t, s, st, r, list(13*ageDay))
	cgWant(t, s, "", []string{"e2e.a", "e2e.b"}, []string{"e2e.old"})
}
