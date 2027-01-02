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

// ageEdge returns a Date 10 minutes inside limit, in the zone -1200: without its time it is 12 to
// 36 hours earlier for a server in UTC, and so outside.
func ageEdge(limit time.Duration) string {
	return time.Now().Add(10*time.Minute - limit).In(time.FixedZone("", -12*3600)).Format(time.RFC1123Z)
}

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

// agePair is a real diablo with a header feed to a dreaderd that executes cancels without a key.
type agePair struct{ feeder, reader *Site }

// newAgePair starts both; config goes into the diablo.config of dreaderd, and its
// readercontrolagecheck line into that of diablo too, as on a machine that runs both. "remember
// 30" lets diablo take an article dated 15 days ago now, as it did 15 days ago.
func newAgePair(t *testing.T, config map[string]string) agePair {
	t.Helper()
	conf := map[string]string{"remember": "30"}
	if v, ok := config["readercontrolagecheck"]; ok {
		conf["readercontrolagecheck"] = v
	}
	feeder := NewSite(t, SiteOptions{Newsfeeds: hdotFeeds(""), Config: conf})
	config["readercanlock"] = "all"
	return agePair{feeder, NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Groups: []string{"e2e.test"}, Config: config,
		Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit\n"}})}
}

// queue feeds arts to diablo and waits until they are in the queue for dreaderd.
func (p agePair) queue(t *testing.T, arts ...[]string) {
	t.Helper()
	c := p.feeder.Peer(t)
	for _, a := range arts {
		id := headerValue(a, "Message-ID")
		c.ExpectCmd(335, "IHAVE %s", id)
		c.MustSend(client.Stuff(a))
		c.ExpectStatus(235, "IHAVE "+id)
	}
	c.ExpectCmd(205, "QUIT")
	p.feeder.waitQueue(t, "reader", len(arts))
}

// send runs dnewslink for the queue and returns a new reader connection.
func (p agePair) send(t *testing.T) *client.Conn {
	t.Helper()
	_, port, _ := net.SplitHostPort(p.reader.Addr)
	p.feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", port, "-H", "-B", PeerIP)
	return p.reader.Reader(t)
}

// start starts dreaderd again.
func (p agePair) start(t *testing.T) {
	t.Helper()
	_, port, _ := net.SplitHostPort(p.reader.Addr)
	startReader(t, p.reader, "[127.0.0.1]:"+port)
}

// TestControlCancelAge: a real diablo feeds three articles to a dreaderd that executes cancels
// without a key. Then dreaderd is down, and diablo queues a cancel of article 1 dated 15 days
// ago, an article dated 15 days ago that supersedes article 2, and a current cancel of article
// 3; dreaderd starts again and dnewslink sends the queue. That is what dreaderd gets after an
// outage of 15 days.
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
			p := newAgePair(t, c.config)
			ids := []string{msgID(t), msgID(t), msgID(t)}
			var arts [][]string
			for _, id := range ids {
				arts = append(arts, newArticle(id, "e2e.test", "target", "body"))
			}
			p.queue(t, arts...)
			rd := p.send(t)
			testkit.WaitFor(t, testkit.Deadline(), "the three articles at the reader", func() bool {
				return hdotListed(t, rd, "e2e.test", ids[0]) && hdotListed(t, rd, "e2e.test", ids[1]) && hdotListed(t, rd, "e2e.test", ids[2])
			})
			rd.ExpectCmd(205, "QUIT")

			p.reader.Proc.Stop()
			p.queue(t, ageDated(cancelArticle(t, ids[0], "e2e.test"), ageAgo(15*ageDay)),
				ageDated(withHeaders(newArticle(msgID(t), "e2e.test", "new version", "body"), "Supersedes: "+ids[1]), ageAgo(15*ageDay)),
				cancelArticle(t, ids[2], "e2e.test"))
			p.start(t)
			rd = p.send(t)
			defer rd.ExpectCmd(205, "QUIT")
			// sent last, so the two before it have been handled
			testkit.WaitFor(t, testkit.Deadline(), "the current cancel", func() bool { return !hdotListed(t, rd, "e2e.test", ids[2]) })

			for i, want := range []bool{c.refuse, false} {
				if got := hdotListed(t, rd, "e2e.test", ids[i]); got != want {
					t.Errorf("article %d is there: %v, want %v", i+1, got, want)
				}
			}
			log := ageRefused(p.reader)
			if !c.refuse && len(log) != 0 {
				t.Errorf("control messages refused in the general log: %q", log)
			}
			if c.refuse && (len(log) != 1 || !strings.Contains(log[0], "control cancel "+ids[0]+" refused: Date: outside feedermaxacceptage: ")) {
				t.Errorf("the old cancel in the general log: %q", log)
			}
		})
	}
}

// TestControlAgeCheckRestart: diablo and a dreaderd with "readercontrolagecheck yes", and the
// articles 1 and 2. "drcmd config readercontrolagecheck off" on the running dreaderd, then a
// cancel of article 1 dated 15 days ago. dreaderd is stopped with "drcmd exit", diablo queues a
// cancel of article 2 dated 15 days ago, the option is set to off in diablo.config, dreaderd
// starts and dnewslink sends the queue. Expected: drcmd reports no change and still shows
// "*readercontrolagecheck: 1", and the cancel of article 1 is refused; after the restart article
// 2 is gone, article 1 is still there (a skipped cancel does not act later), and no more cancel is
// logged as refused. Fails when a live change is taken: drcmd says "Set" and shows 0, and before
// D-412: drcmd says "Invalid config command".
func TestControlAgeCheckRestart(t *testing.T) {
	p := newAgePair(t, map[string]string{"readercontrolagecheck": "yes"})
	ids := []string{msgID(t), msgID(t)}
	// each queue ends with a current article: when it is there, those before it have been handled
	send := func(arts ...[]string) *client.Conn {
		t.Helper()
		last := msgID(t)
		p.queue(t, append(arts, newArticle(last, "e2e.test", "last", "body"))...)
		rd := p.send(t)
		testkit.WaitFor(t, testkit.Deadline(), "the last article of the queue", func() bool { return hdotListed(t, rd, "e2e.test", last) })
		return rd
	}
	check := func(rd *client.Conn, when string, want ...bool) {
		t.Helper()
		for i := range want {
			if got := hdotListed(t, rd, "e2e.test", ids[i]); got != want[i] {
				t.Errorf("%s: article %d is there: %v, want %v", when, i+1, got, want[i])
			}
		}
		if log := ageRefused(p.reader); len(log) != 1 || !strings.Contains(log[0], "control cancel "+ids[0]+" refused: ") {
			t.Errorf("%s: control messages refused in the general log: %q", when, log)
		}
		rd.ExpectCmd(205, "QUIT")
	}
	send(newArticle(ids[0], "e2e.test", "target", "body"), newArticle(ids[1], "e2e.test", "target", "body")).ExpectCmd(205, "QUIT")

	out, _ := p.reader.TryRun("drcmd", "config", "readercontrolagecheck", "off")
	if out != notChanged("readercontrolagecheck") {
		t.Errorf("drcmd config readercontrolagecheck off: %q", out)
	}
	if out := p.reader.Run(t, "drcmd", "config", "readercontrolagecheck"); !strings.Contains(out, "*readercontrolagecheck: 1") {
		t.Errorf("drcmd config readercontrolagecheck: %q", out)
	}
	check(send(ageDated(cancelArticle(t, ids[0], "e2e.test"), ageAgo(15*ageDay))), "after drcmd config", true, true)

	p.reader.Run(t, "drcmd", "exit")
	select {
	case <-p.reader.Proc.Done():
	case <-time.After(testkit.Deadline()):
		t.Fatal("dreaderd still runs after drcmd exit")
	}
	conf := p.reader.ReadFile(t, "diablo.config")
	p.reader.WriteFile(t, "diablo.config", strings.Replace(conf, "readercontrolagecheck\tyes", "readercontrolagecheck\toff", 1))
	last := msgID(t)
	p.queue(t, ageDated(cancelArticle(t, ids[1], "e2e.test"), ageAgo(15*ageDay)), newArticle(last, "e2e.test", "last", "body"))
	p.start(t)
	rd := p.send(t)
	testkit.WaitFor(t, testkit.Deadline(), "the last article of the queue", func() bool { return hdotListed(t, rd, "e2e.test", last) })
	check(rd, "after the restart", true, false)
}

// TestControlMessageAge: a reader site with readercontrolagecheck on and a doit line for
// newgroups of e2e.* gets newgroups dated now, 6 hours inside and 6 hours outside the limit, in
// the past and the future, and one with a Date that cannot be read, by IHAVE. The limit is 14
// days without a line in diablo.config, then 2 days with strictdate yes. More newgroups, dated now
// and outside the limit, have a Date with 70 spaces before it, with a comment of 70 characters
// after it, folded before the time, and folded before the date. A diablo with the same limit and
// strictdate is offered each one too. Expected: a group is made for each message inside the
// limit; each one outside makes none and has one line in the general log that names the group and
// the reason; with strictdate yes that is so for the unreadable Date too. The spaces and the
// comment change nothing. A Date folded before the date is read too (D-797).
// diablo takes those whose group is made and refuses the others. All are
// stored in control.newgroup. An old newgroup that only a log line of dcontrol.ctl matches is not
// reported as refused. "drcmd config" shows the option. Fails when dreaderd has the option but
// does not check (every group is made), and when it reads the Date otherwise than diablo.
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
				Env:   []string{"TZ=UTC0"},
				Files: map[string]string{"dcontrol.ctl": "newgroup:*:e2e.*:doit\nnewgroup:*:local.*:log\n"}})
			if out := s.Run(t, "drcmd", "config", "readercontrolagecheck"); !strings.Contains(out, "readercontrolagecheck: 1") {
				t.Errorf("drcmd config readercontrolagecheck: %q", out)
			}
			// date is logged as it is, without the spaces before it and cut at the end of the line
			msgs := []struct{ group, before, date, after, why string }{
				{"e2e.now", "", ageAgo(0), "", ""},
				{"e2e.past-inside", "", ageAgo(c.limit - 6*time.Hour), "", ""},
				{"e2e.past-outside", "", ageAgo(c.limit + 6*time.Hour), "", outside},
				{"e2e.future-inside", "", ageAgo(6*time.Hour - c.limit), "", ""},
				{"e2e.future-outside", "", ageAgo(-6*time.Hour - c.limit), "", outside},
				{"e2e.unreadable", "", "banana", "", c.bad},
				{"e2e.fold-first-now", "\r\n ", "", ageAgo(0), ""},
				{"e2e.fold-first-old", "\r\n ", "", ageAgo(c.limit + 6*time.Hour), outside},
				{"e2e.fold-1023", "", "", ageFoldLimit(ageAgo(c.limit+6*time.Hour), 1023), outside},
				{"e2e.fold-1024", "", "", ageFoldLimit(ageAgo(c.limit+6*time.Hour), 1024), c.bad},
			}
			// weekday, date and time in a line each: the date alone would be midnight, outside
			edge := ageEdge(c.limit)
			msgs = append(msgs, struct{ group, before, date, after, why string }{
				"e2e.fold-parts-inside", edge[:4] + "\r\n ", edge[5:16], "\r\n " + edge[17:], ""})
			for name, at := range map[string]struct {
				age time.Duration
				why string
			}{"now": {0, ""}, "old": {c.limit + 2*ageDay, outside}, "ahead": {-c.limit - 2*ageDay, outside}} {
				day, clock := ageAgo(at.age)[:16], ageAgo(at.age)[17:]
				msgs = append(msgs, []struct{ group, before, date, after, why string }{
					{"e2e.spaces-" + name, strings.Repeat(" ", 70), ageAgo(at.age), "", at.why},
					{"e2e.comment-" + name, "", ageAgo(at.age), " (" + strings.Repeat("x", 70) + ")", at.why},
					{"e2e.fold-time-" + name, "", day, "\r\n " + clock, at.why},
				}...)
			}
			remember := "14"
			for _, k := range sortedKeys(c.config) {
				if k != "readercontrolagecheck" {
					remember += "\n" + k + " " + c.config[k]
				}
			}
			feeder := NewSite(t, SiteOptions{Env: []string{"TZ=UTC0"}, Config: map[string]string{"remember": remember}}).Peer(t)
			defer feeder.ExpectCmd(205, "QUIT")
			var arts [][]string
			for _, m := range msgs {
				art := ageDated(controlArticle(t, "newgroup "+m.group), m.before+m.date+m.after)
				arts = append(arts, art)
				want := 235
				if m.why != "" {
					want = 437
				}
				feeder.ExpectCmd(335, "IHAVE %s", headerValue(art, "Message-ID"))
				feeder.MustSend(client.Stuff(art))
				feeder.ExpectStatus(want, "IHAVE of "+m.group+" at diablo")
			}
			arts = append(arts, ageDated(controlArticle(t, "newgroup local.old"), ageAgo(c.limit+6*time.Hour)))
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			feedAndSettle(t, s, st, r, arts...)

			act, log, want := cgActive(t, s), ageRefused(s), 0
			for _, m := range msgs {
				if _, made := act[m.group]; made != (m.why == "") {
					t.Errorf("%s, Date: %q: made %v, want %v", m.group, m.before+m.date+m.after, made, m.why == "")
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

// TestControlCheckgroupsAgeMail: readercontrolagecheck on, and a mail line that matches the From: of
// a checkgroups but not its Sender:, which counts there. Expected: the control log says "mail not
// requested" for one dated 13 days ago and for a refused one dated 15 days ago, and why it was refused.
func TestControlCheckgroupsAgeMail(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Config: map[string]string{"readercontrolagecheck": "on"},
		Files:  map[string]string{"dcontrol.ctl": "checkgroups:from@e2e.test:e2e.*:mail,log=cg.log\n"}})
	r := s.Reader(t)
	defer r.ExpectCmd(205, "QUIT")
	for i, days := range []time.Duration{13, 15} {
		art := cgArticle(t, "from@e2e.test", []string{"Sender: sender@e2e.test"}, "e2e.b\tGroup b.")
		feedAndSettle(t, s, st, r, ageDated(art, ageAgo(days*ageDay)))
		if log := readLog(s, "cg.log"); strings.Count(log, ">> mail not requested") != i+1 || strings.Contains(log, ">> mail requested") ||
			strings.Count(log, ">> unable to execute control (Date: outside feedermaxacceptage)") != i {
			t.Errorf("after the checkgroups of %d days ago, the control log:\n%s", days, log)
		}
		if l := ageRefused(s); len(l) != i {
			t.Errorf("after the checkgroups of %d days ago, refused in the general log: %q", days, l)
		}
	}
}

// TestControlCheckgroupsAgeReport: a reader site with readercontrolagecheck on, where only log
// lines, or a log line and a drop line, match a checkgroups, gets one dated 15 days ago, then one
// dated 13 days ago. Expected: the first is logged as refused in the general log and the control
// log has no report of its groups; the second is not refused and its groups are reported. Fails
// when dreaderd has the option but does not check: the first is reported too.
func TestControlCheckgroupsAgeReport(t *testing.T) {
	for action, report := range map[string]string{
		"log":  ">> Checkgroups: not acted on (newsgroups e2e.*):\n>> e2e.b\tGroup b.\n",
		"drop": ">> Checkgroups: dropped (newsgroups e2e.*)\n",
	} {
		t.Run(action, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
				Config: map[string]string{"readercontrolagecheck": "on"},
				Files:  map[string]string{"dcontrol.ctl": cgLogLine + "checkgroups:*:e2e.*:" + action + "\n"}})
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			for _, c := range []struct {
				days    time.Duration
				reports int
			}{{15, 0}, {13, 1}} {
				feedAndSettle(t, s, st, r, ageDated(cgArticle(t, "", nil, "e2e.b\tGroup b."), ageAgo(c.days*ageDay)))
				if log := readLog(s, "cg.log"); strings.Count(log, report) != c.reports {
					t.Errorf("after the checkgroups of %d days ago, want %d of %q in the control log:\n%s", c.days, c.reports, report, log)
				}
				if l := ageRefused(s); len(l) != 1 || !strings.Contains(l[0], "control checkgroups  refused: Date: outside feedermaxacceptage") {
					t.Errorf("after the checkgroups of %d days ago, refused in the general log: %q", c.days, l)
				}
			}
		})
	}
}
