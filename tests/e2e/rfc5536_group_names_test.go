package e2e

// D-342: a new group gets a name of RFC 5536 section 3.1.4 only:
//
//	newsgroup-name = component *( "." component )
//	component      = 1*component-char
//	component-char = ALPHA / DIGIT / "+" / "-" / "_"
//
// Every creator of groups (newgroup and checkgroups, by control message and by dgrpctl,
// dsyncgroups -g, readerautoaddtoactive and feederautoaddtoactive) refuses another name;
// "legacygroupnames on" in diablo.config gives the old, wider set back. A group that
// exists keeps working whatever its name (articles, GROUP, ARTICLE, modgroup, rmgroup,
// a checkgroups that lists it), and dreaderd logs such groups once when it starts.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// Names RFC 5536 does not allow (a character outside component-char), and names it does,
// including the component-chars '+', '_' and digits that must stay allowed.
var (
	nonRfcNames = []string{"foo~bar.x", "a!b.c", "x.y*z"}
	rfcNames    = []string{"+e2e.plus", "_x.y", "a.bcd", "e2e.123"}
)

// existingGroups writes records of groups to the site's dactive.kp with dkp -w, as a site
// that made them before D-342 (or with legacygroupnames) has them: NB=1 NE=0, a description,
// CTS, LMTS and S=y. Their names need not be of RFC 5536.
func existingGroups(t *testing.T, s *Site, groups ...string) {
	t.Helper()
	ts := fmt.Sprintf("%08x", time.Now().Unix())
	var in strings.Builder
	for _, g := range groups {
		for _, f := range []string{"NB=0000000001", "NE=0000000000", "GD=An.old.group", "CTS=" + ts, "LMTS=" + ts, "S=y"} {
			fmt.Fprintf(&in, "%s %s\n", g, f)
		}
	}
	cmd := exec.Command(filepath.Join(s.Bin, "dkp"), "-w", filepath.Join(s.Dir, "dactive.kp"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(in.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dkp -w: %v\n%s", err, out)
	}
	for _, g := range groups {
		if kpFields(t, s, g) == nil {
			t.Fatalf("dkp -w did not write the existing group %s", g)
		}
	}
}

// wantGroups fails the test unless each of the groups exists (want) or does not.
func wantGroups(t *testing.T, s *Site, what string, want bool, groups ...string) {
	t.Helper()
	for _, g := range groups {
		if got := kpFields(t, s, g) != nil; got != want {
			if want {
				t.Errorf("%s: group %s was not created", what, g)
			} else {
				t.Errorf("%s: group %s was created, its name is not one of RFC 5536", what, g)
			}
		}
	}
}

// TestGroupNamesDgrpctlNewgroup: dgrpctl newgroup foo~bar.x, a!b.c, x.y*z -> ">> Newgroup:
// Illegal newsgroup name for a new group (RFC 5536)", no record; +e2e.plus, _x.y, a.bcd,
// e2e.123 -> created. Fails on 3833fd2a: every name was created.
func TestGroupNamesDgrpctlNewgroup(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	for _, g := range nonRfcNames {
		out := s.Run(t, "dgrpctl", "newgroup", g, "y")
		if !strings.Contains(out, "Illegal newsgroup name for a new group (RFC 5536): "+g) {
			t.Errorf("dgrpctl newgroup %s: %q, want the RFC 5536 refusal", g, out)
		}
	}
	wantGroups(t, s, "dgrpctl newgroup", false, nonRfcNames...)
	for _, g := range rfcNames {
		s.Run(t, "dgrpctl", "newgroup", g, "y")
		wantFresh(t, s, g, "dgrpctl newgroup")
	}
}

// TestGroupNamesDgrpctlCheckgroups: dgrpctl checkgroups exec with a list of e2e.test, the
// existing e2e.old~x, the three names RFC 5536 does not allow and the four it does: the
// four are added, the three are reported and not added, e2e.old~x stays (it is listed) and
// gets the list's description, e2e.gone~x (not listed, hierarchy e2e) is deleted. The dry
// run (no exec) reports the three the same way instead of a "dgrpctl newgroup" line. Fails on
// 3833fd2a: the three were added.
func TestGroupNamesDgrpctlCheckgroups(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true})
	existingGroups(t, s, "e2e.old~x", "e2e.gone~x")
	lines := []string{"e2e.test\tThe test group.", "e2e.old~x\tListed"}
	for _, g := range append(slices.Clone(nonRfcNames), rfcNames...) {
		lines = append(lines, g+"\tGroup "+g+".")
	}
	s.WriteFile(t, "checkgroups", strings.Join(lines, "\n")+"\n")
	cg := filepath.Join(s.Dir, "checkgroups")

	dry := s.Run(t, "dgrpctl", "checkgroups", cg)
	for _, g := range nonRfcNames {
		if !strings.Contains(dry, "Illegal newsgroup name for a new group (RFC 5536), not added: "+g) {
			t.Errorf("dry run: no RFC 5536 refusal of %s:\n%s", g, dry)
		}
		if strings.Contains(dry, "dgrpctl newgroup "+g+" ") {
			t.Errorf("dry run: proposes dgrpctl newgroup %s:\n%s", g, dry)
		}
	}

	out := s.Run(t, "dgrpctl", "checkgroups", "exec", cg)
	wantGroups(t, s, "dgrpctl checkgroups exec", false, nonRfcNames...)
	wantGroups(t, s, "dgrpctl checkgroups exec", true, rfcNames...)
	for _, g := range nonRfcNames {
		if !strings.Contains(out, "Illegal newsgroup name for a new group (RFC 5536), not added: "+g) {
			t.Errorf("exec: no RFC 5536 refusal of %s:\n%s", g, out)
		}
	}
	if f := kpFields(t, s, "e2e.old~x"); f == nil {
		t.Errorf("the existing e2e.old~x, which the list names, was deleted:\n%s", out)
	} else if !strings.Contains(out, "Modified group e2e.old~x") {
		t.Errorf("the description of the existing e2e.old~x was not updated:\n%s", out)
	}
	if kpFields(t, s, "e2e.gone~x") != nil {
		t.Errorf("e2e.gone~x, which the list lacks, was not deleted:\n%s", out)
	}
}

// TestGroupNamesControlNewgroup: newgroup control messages for foo~bar.x, a!b.c and x.y*z
// -> not created, ">> Newgroup: Illegal newsgroup name for a new group (RFC 5536): <name>" in
// the control log; then for +e2e.plus, _x.y, a.bcd and e2e.123 -> created. Fails on
// 3833fd2a: the three were created.
func TestGroupNamesControlNewgroup(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Files:  map[string]string{"dcontrol.ctl": "newgroup:*:*:doit=ctl.log\n"},
	})
	var arts [][]string
	for _, g := range append(slices.Clone(nonRfcNames), rfcNames...) {
		arts = append(arts, controlArticle(t, "newgroup "+g, "For your newsgroups file:", g+"\tGroup "+g+"."))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	for _, g := range rfcNames {
		testkit.WaitFor(t, 10*time.Second, "the new group "+g, func() bool {
			f := kpFields(t, s, g)
			return f != nil && f["S"] != ""
		})
	}
	wantGroups(t, s, "newgroup control message", false, nonRfcNames...)
	log := s.ReadFile(t, "log/ctl.log")
	for _, g := range nonRfcNames {
		if !strings.Contains(log, ">> Newgroup: Illegal newsgroup name for a new group (RFC 5536): "+g) {
			t.Errorf("control log lacks the RFC 5536 refusal of %s:\n%s", g, log)
		}
	}
}

// TestGroupNamesControlCheckgroups: a checkgroups control message with the list of
// TestGroupNamesDgrpctlCheckgroups: the four RFC names are added, the three others are not
// (">> Checkgroups: Illegal newsgroup name for a new group (RFC 5536), not added: <name>"),
// the existing e2e.old~x is kept with the list's description, e2e.gone~x is removed. Fails on
// 3833fd2a: the three were added.
func TestGroupNamesControlCheckgroups(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Files:  map[string]string{"dcontrol.ctl": "checkgroups:*:*:doit=checkgroups.log\n" + cgGroupLines},
	})
	s.Run(t, "dgrpctl", "newgroup", "e2e.test", "y", `""`, "The test group.")
	existingGroups(t, s, "e2e.old~x", "e2e.gone~x")
	lines := []string{"e2e.test\tThe test group.", "e2e.old~x\tListed"}
	for _, g := range append(slices.Clone(nonRfcNames), rfcNames...) {
		lines = append(lines, g+"\tGroup "+g+".")
	}
	feedReader(t, s, st, "e2e.test", controlArticle(t, "checkgroups", lines...))
	logFile := filepath.Join(s.Dir, "log", "checkgroups.log")
	testkit.WaitFor(t, 10*time.Second, "the checkgroups result in its log", func() bool {
		b, _ := os.ReadFile(logFile)
		return strings.Contains(string(b), "Deleted group e2e.gone~x")
	})
	wantGroups(t, s, "checkgroups control message", false, nonRfcNames...)
	wantGroups(t, s, "checkgroups control message", true, rfcNames...)
	b, _ := os.ReadFile(logFile)
	for _, g := range nonRfcNames {
		if !strings.Contains(string(b), ">> Checkgroups: Illegal newsgroup name for a new group (RFC 5536), not added: "+g) {
			t.Errorf("the log lacks the RFC 5536 refusal of %s:\n%s", g, b)
		}
	}
	if f := kpFields(t, s, "e2e.old~x"); f == nil {
		t.Errorf("the existing e2e.old~x, which the list names, was removed:\n%s", b)
	} else if f["GD"] != "Listed" {
		t.Errorf("e2e.old~x has GD=%q, want the list's description Listed", f["GD"])
	}
	if kpFields(t, s, "e2e.gone~x") != nil {
		t.Errorf("e2e.gone~x, which the list lacks, was not removed:\n%s", b)
	}
}

// TestGroupNamesReaderAutoAdd: with readerautoaddtoactive on, articles crossposted to
// e2e.test and foo~bar.x (a!b.c, x.y*z) -> IHAVE 235, numbered in e2e.test, the other group
// not created; an article to each of +e2e.plus, _x.y, a.bcd, e2e.123 -> the group is created
// with NE=1. Fails on 3833fd2a: the three were created.
func TestGroupNamesReaderAutoAdd(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Config: map[string]string{"readerautoaddtoactive": "on"},
	})
	for i, g := range nonRfcNames {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g, "to "+g, "body"))
		waitNE(t, s, "e2e.test", fmt.Sprintf("%010d", i+1), "the article to e2e.test,"+g)
	}
	wantGroups(t, s, "readerautoaddtoactive", false, nonRfcNames...)
	for _, g := range rfcNames {
		st.AddGroup(g, g)
		feedReader(t, s, st, g, newArticle(msgID(t), g, "to "+g, "body"))
		waitNE(t, s, g, "0000000001", "the article to "+g)
	}
}

// autoAddPostReader starts dreaderd with e2e.test, the existing groups (written with dkp -w),
// the diablo.config directives cfg and an outgoing server that records what dreaderd passes
// on (a modSite without moderated groups).
func autoAddPostReader(t *testing.T, cfg map[string]string, existing ...string) (*modSite, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	m := &modSite{}
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, wire []string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.posted = append(m.posted, wire)
		},
	})})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Groups: []string{"e2e.test"}, Config: cfg, NoStart: true})
	if len(existing) > 0 {
		existingGroups(t, s, existing...)
	}
	_, port, _ := net.SplitHostPort(s.Addr)
	startReader(t, s, "[127.0.0.1]:"+port)
	m.Site = s
	return m, st
}

// postAndQuit POSTs an article to groups, then QUITs (dreaderd serves a few connections per
// reader process, so the many posts of a test must not keep theirs open); it returns the
// Message-ID and the reply line after the article.
func postAndQuit(t *testing.T, s *Site, groups string) (string, string) {
	t.Helper()
	c := s.Reader(t)
	id := msgID(t)
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff([]string{
		"From: E2E Poster <poster@example.invalid>",
		"Newsgroups: " + groups,
		"Subject: group name test",
		"Message-ID: " + id,
		"Path: not-for-mail",
		"",
		"body",
	}))
	line, err := c.ReadLine()
	if err != nil {
		t.Fatalf("reply to the POST to %s: %v", groups, err)
	}
	c.ExpectCmd(205, "QUIT")
	return id, line
}

// TestGroupNamesReaderAutoAddPost: with readerautoaddtoactive on, a POST to an absent group is
// taken only when dreaderd may create the group (ValidGroupName()); another absent group is
// refused as without readerautoaddtoactive. readerautoaddtoactive off: POST to foo~bar.x,
// e2e.new.ok or e2e.test,foo~bar.x -> "441 Nonexistent newsgroup(s)". On: POST to foo~bar.x
// (a!b.c, x.y*z) and the crosspost e2e.test,foo~bar.x -> the same 441, nothing passed on;
// POST to e2e.new.ok and to e2e.test,e2e.new.two -> 240 and passed on, and when the first comes
// back from the feeder e2e.new.ok is created with NE=1; POST to the existing e2e.old~x -> 240.
// With legacygroupnames on as well, POST to foo~bar.x -> 240 as before D-342. Fails on
// 41441e77: foo~bar.x, a!b.c, x.y*z and e2e.test,foo~bar.x got 240 and were passed on.
func TestGroupNamesReaderAutoAddPost(t *testing.T) {
	const refused = "441 Nonexistent newsgroup(s)"
	t.Run("autoadd off", func(t *testing.T) {
		m, _ := autoAddPostReader(t, nil)
		for _, g := range []string{"foo~bar.x", "e2e.new.ok", "e2e.test,foo~bar.x"} {
			if _, line := postAndQuit(t, m.Site, g); line != refused {
				t.Errorf("POST to %s without readerautoaddtoactive: %q, want %q", g, line, refused)
			}
		}
		m.noPost(t, "posts to absent groups without readerautoaddtoactive")
	})
	t.Run("autoadd on", func(t *testing.T) {
		m, st := autoAddPostReader(t, map[string]string{"readerautoaddtoactive": "on"}, "e2e.old~x")
		for _, g := range append(slices.Clone(nonRfcNames), "e2e.test,foo~bar.x") {
			if _, line := postAndQuit(t, m.Site, g); line != refused {
				t.Errorf("POST to %s with readerautoaddtoactive: %q, want %q", g, line, refused)
			}
		}
		m.noPost(t, "posts to absent groups RFC 5536 does not allow")
		wantGroups(t, m.Site, "POST with readerautoaddtoactive", false, nonRfcNames...)
		n := len(m.Posted()) // 0, or the refused posts that went out anyway
		for i, g := range []string{"e2e.new.ok", "e2e.test,e2e.new.two", "e2e.old~x"} {
			id, line := postAndQuit(t, m.Site, g)
			if !strings.HasPrefix(line, "240 ") {
				t.Errorf("POST to %s with readerautoaddtoactive: %q, want 240", g, line)
				continue
			}
			p := m.waitPost(t, n+i+1, "the post to "+g+" at the outgoing server")
			if head, _ := splitArticle(p[n+i]); headerValue(head, "Message-ID") != id {
				t.Errorf("outgoing server got %q, want %s (the post to %s)", headerValue(head, "Message-ID"), id, g)
			}
			if i == 0 {
				// The feeder sends the posted article back; dreaderd makes the group.
				st.AddGroup(g, g)
				feedReader(t, m.Site, st, g, p[n])
				waitNE(t, m.Site, g, "0000000001", "the posted article to "+g)
			}
		}
	})
	t.Run("legacygroupnames", func(t *testing.T) {
		m, _ := autoAddPostReader(t, map[string]string{"readerautoaddtoactive": "on", "legacygroupnames": "on"})
		if _, line := postAndQuit(t, m.Site, "foo~bar.x"); !strings.HasPrefix(line, "240 ") {
			t.Errorf("POST to foo~bar.x with legacygroupnames on: %q, want 240", line)
		}
		m.waitPost(t, 1, "the post to foo~bar.x with legacygroupnames on")
	})
}

// TestGroupNamesFeederAutoAdd: with feederautoaddtoactive on, articles crossposted to
// e2e.test and foo~bar.x (a!b.c, x.y*z) -> IHAVE 235, "Xref: e2e.test e2e.test:<n>", the
// other group not created; an article to +e2e.plus (_x.y, a.bcd, e2e.123) -> "Xref: e2e.test
// +e2e.plus:1", the group created. Fails on 3833fd2a: the three were created and numbered
// (Xref "e2e.test e2e.test:1 foo~bar.x:1").
func TestGroupNamesFeederAutoAdd(t *testing.T) {
	s := deepRevXrefSite(t, nil)
	p := s.Peer(t)
	for i, g := range nonRfcNames {
		id := msgID(t)
		x := deepRevXref(t, p, id, newArticle(id, "e2e.test,"+g, "to "+g, "body"))
		if want := fmt.Sprintf("%s e2e.test:%d", PathHost, i+1); x != want {
			t.Errorf("Xref of the article to e2e.test,%s: %q, want %q", g, x, want)
		}
	}
	for _, g := range rfcNames {
		id := msgID(t)
		x := deepRevXref(t, p, id, newArticle(id, g, "to "+g, "body"))
		if want := PathHost + " " + g + ":1"; x != want {
			t.Errorf("Xref of the article to %s: %q, want %q", g, x, want)
		}
	}
	p.ExpectCmd(205, "QUIT")
	wantGroups(t, s, "feederautoaddtoactive", false, nonRfcNames...)
	wantGroups(t, s, "feederautoaddtoactive", true, rfcNames...)
}

// TestGroupNamesDsyncgroups: dsyncgroups -g -i -D with a remote that lists e2e.test,
// e2e.other, the existing e2e.old~x, the three names RFC 5536 does not allow and the four it
// does -> the four are created, the three are not ("Group name not allowed by RFC 5536 - not
// created : <name>"), e2e.old~x is kept (the remote lists it, so -D does not delete it). The
// same from a -G file: e2e.gfile~x is not created, e2e.gfile.ok is. Fails on 3833fd2a: the
// three (and e2e.gfile~x) were created.
func TestGroupNamesDsyncgroups(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	existingGroups(t, s, "e2e.old~x")
	db := filepath.Join(s.Dir, "dactive.kp")
	var active, descr []string
	for _, g := range append([]string{"e2e.test", "e2e.other", "e2e.old~x"}, append(slices.Clone(nonRfcNames), rfcNames...)...) {
		active = append(active, g+" 10 1 y")
		descr = append(descr, g+"\tGroup "+g+".")
	}
	port := dsyncPeer{Active: active, Newsgroups: descr}.listen(t)
	out := s.Run(t, "dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-F", db, "-g", "-i", "-D")
	wantGroups(t, s, "dsyncgroups -g", false, nonRfcNames...)
	wantGroups(t, s, "dsyncgroups -g", true, rfcNames...)
	wantGroups(t, s, "dsyncgroups -g -D", true, "e2e.test", "e2e.other", "e2e.old~x")
	for _, g := range nonRfcNames {
		if !strings.Contains(out, "Group name not allowed by RFC 5536 - not created : "+g) {
			t.Errorf("dsyncgroups does not report %s:\n%s", g, out)
		}
	}
	if t.Failed() {
		t.Logf("dsyncgroups -g -i -D:\n%s", out)
	}

	list := filepath.Join(s.Dir, "gfile")
	s.WriteFile(t, "gfile", "e2e.gfile~x 10 1 y\ne2e.gfile.ok 10 1 y\n.\n")
	out = s.Run(t, "dsyncgroups", "-G", list, "-F", db, "-g")
	wantGroups(t, s, "dsyncgroups -G -g", false, "e2e.gfile~x")
	wantGroups(t, s, "dsyncgroups -G -g", true, "e2e.gfile.ok")
	if t.Failed() {
		t.Logf("dsyncgroups -G -g:\n%s", out)
	}
}

// TestGroupNamesExistingGroups: groups of dactive.kp made under the old rule (foo~bar.x,
// a!b.c, e2e.old~x) keep working on a site of the new one: dreaderd logs each once at its
// start and their number, an article to foo~bar.x is taken (IHAVE 235) and numbered, GROUP
// foo~bar.x answers 211 1 1 1 and ARTICLE 1 220; dgrpctl groupinfo, adjust and modgroup work
// on them, a newgroup control message updates e2e.old~x; an rmgroup control message removes
// foo~bar.x and dgrpctl rmgroup a!b.c. Fails on 3833fd2a: dreaderd logs nothing at its start
// (the rest works there too).
func TestGroupNamesExistingGroups(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:   spool,
		Groups:  []string{"e2e.test"},
		Files:   map[string]string{"dcontrol.ctl": "newgroup:*:*:doit=ctl.log\nrmgroup:*:*:doit=ctl.log\n"},
		NoStart: true,
	})
	old := []string{"foo~bar.x", "a!b.c", "e2e.old~x"}
	existingGroups(t, s, old...)
	_, port, _ := net.SplitHostPort(s.Addr)
	startReader(t, s, "[127.0.0.1]:"+port)

	testkit.WaitFor(t, 10*time.Second, "the count of such groups in the general log", func() bool {
		return strings.Contains(generalLog(s), "dactive.kp: 3 groups have names RFC 5536 does not allow (3 logged; they keep working, rmgroup them if unwanted)")
	})
	g := generalLog(s)
	for _, n := range old {
		if c := strings.Count(g, "dactive.kp: group "+n+" has a name RFC 5536 does not allow"); c != 1 {
			t.Errorf("%s is logged %d times at the start, want once:\n%s", n, c, g)
		}
	}
	if c := strings.Count(g, "has a name RFC 5536 does not allow"); c != 3 {
		t.Errorf("%d groups logged, want 3 (e2e.test is one of RFC 5536):\n%s", c, g)
	}

	st.AddGroup("foo~bar.x", "old")
	id := msgID(t)
	feedReader(t, s, st, "foo~bar.x", newArticle(id, "foo~bar.x", "to an old group", "old body"))
	waitNE(t, s, "foo~bar.x", "0000000001", "the article to foo~bar.x")
	c := s.Reader(t)
	if code, line := c.Cmd("GROUP foo~bar.x"); code != 211 || !strings.HasPrefix(line, "211 1 1 1 ") {
		t.Errorf("GROUP foo~bar.x: %d %q, want 211 1 1 1", code, line)
	}
	c.ExpectCmd(220, "ARTICLE 1")
	if a := c.ReadDotLines(); !slices.Contains(a, "old body") {
		t.Errorf("ARTICLE 1 of foo~bar.x: %q", a)
	}
	c.ExpectCmd(205, "QUIT")

	if out := s.Run(t, "dgrpctl", "groupinfo", "foo~bar.x"); strings.Contains(out, "Illegal") {
		t.Errorf("dgrpctl groupinfo foo~bar.x: %s", out)
	}
	if out := s.Run(t, "dgrpctl", "adjust", "a!b.c", "NB", "=1"); strings.Contains(out, "Illegal") {
		t.Errorf("dgrpctl adjust a!b.c: %s", out)
	}
	if out := s.Run(t, "dgrpctl", "modgroup", "a!b.c", "m"); !strings.Contains(out, "updated group a!b.c") {
		t.Errorf("dgrpctl modgroup a!b.c: %s", out)
	} else if f := kpFields(t, s, "a!b.c"); f["S"] != "m" {
		t.Errorf("a!b.c after modgroup m: %v", f)
	}

	feedReader(t, s, st, "e2e.test",
		controlArticle(t, "newgroup e2e.old~x m", "For your newsgroups file:", "e2e.old~x\tNow moderated. (Moderated)"),
		controlArticle(t, "rmgroup foo~bar.x"))
	testkit.WaitFor(t, 10*time.Second, "the rmgroup of foo~bar.x", func() bool { return kpFields(t, s, "foo~bar.x") == nil })
	if f := kpFields(t, s, "e2e.old~x"); f == nil || f["S"] != "m" {
		t.Errorf("e2e.old~x after a newgroup control message with m: %v\n%s", f, s.ReadFile(t, "log/ctl.log"))
	}
	out := s.Run(t, "dgrpctl", "rmgroup", "a!b.c")
	if kpFields(t, s, "a!b.c") != nil {
		t.Errorf("dgrpctl rmgroup a!b.c did not remove it: %s", out)
	}
}

// TestGroupNamesStartupWarning: dreaderd logs the groups of dactive.kp whose names RFC 5536
// does not allow once when it starts. 25 such groups (beside e2e.test, +e2e.plus, _x.y,
// e2e.123 and Upper.Case, whose names fit the grammar) -> 20 lines "dactive.kp: group <name>
// has a name RFC 5536 does not allow", each name once, then "dactive.kp: 25 groups have
// names RFC 5536 does not allow (20 logged; ...)". The same dactive.kp with legacygroupnames
// on, and a dactive.kp of RFC names only -> no such line. Fails on 3833fd2a: no line at all
// (and the option is unknown).
func TestGroupNamesStartupWarning(t *testing.T) {
	var bad []string
	for i := 0; i < 25; i++ {
		bad = append(bad, fmt.Sprintf("e2e.bad~%02d", i))
	}
	good := []string{"e2e.test", "+e2e.plus", "_x.y", "e2e.123", "Upper.Case"}

	t.Run("capped", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: good, NoStart: true})
		existingGroups(t, s, bad...)
		_, port, _ := net.SplitHostPort(s.Addr)
		startReader(t, s, "[127.0.0.1]:"+port)
		count := "dactive.kp: 25 groups have names RFC 5536 does not allow (20 logged; they keep working, rmgroup them if unwanted)"
		testkit.WaitFor(t, 10*time.Second, "the count line in the general log", func() bool {
			return strings.Contains(generalLog(s), count)
		})
		g := generalLog(s)
		seen := map[string]bool{}
		for _, l := range strings.Split(g, "\n") {
			_, rest, ok := strings.Cut(l, "dactive.kp: group ")
			if !ok {
				continue
			}
			name, ok := strings.CutSuffix(rest, " has a name RFC 5536 does not allow")
			if !ok || !slices.Contains(bad, name) || seen[name] {
				t.Errorf("unexpected line %q", l)
			}
			seen[name] = true
		}
		if len(seen) != 20 {
			t.Errorf("%d groups logged by name, want 20 (the cap):\n%s", len(seen), g)
		}
		if strings.Count(g, count) != 1 {
			t.Errorf("the count line is logged %d times, want once:\n%s", strings.Count(g, count), g)
		}
	})

	t.Run("legacygroupnames", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append(slices.Clone(good), bad...),
			Config: map[string]string{"legacygroupnames": "on"}})
		wantGroups(t, s, "dgrpctl newgroup with legacygroupnames on", true, bad...)
		c := s.Reader(t) // the master has logged what it logs at the start
		c.ExpectCmd(205, "QUIT")
		if g := generalLog(s); strings.Contains(g, "RFC 5536") {
			t.Errorf("with legacygroupnames on, dreaderd logs:\n%s", g)
		}
	})

	t.Run("clean", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: good})
		c := s.Reader(t)
		c.ExpectCmd(205, "QUIT")
		if g := generalLog(s); strings.Contains(g, "RFC 5536") {
			t.Errorf("with a dactive.kp of RFC 5536 names only, dreaderd logs:\n%s", g)
		}
	})
}

// TestGroupNamesLegacyOption: with "legacygroupnames on" the old, wider set is back for new
// groups: dgrpctl newgroup foo~bar.x, a newgroup control message for a!b.c and an article to
// x.y*z under readerautoaddtoactive create the group. Fails on 3833fd2a: dgrpctl and dreaderd
// exit at "Unknown diablo.config command: legacygroupnames on".
func TestGroupNamesLegacyOption(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "foo~bar.x"},
		Files:  map[string]string{"dcontrol.ctl": "newgroup:*:*:doit=ctl.log\n"},
		Config: map[string]string{"legacygroupnames": "on", "readerautoaddtoactive": "on"},
	})
	wantFresh(t, s, "foo~bar.x", "dgrpctl newgroup with legacygroupnames on")
	st.AddGroup("x.y*z", "x")
	feedReader(t, s, st, "e2e.test", controlArticle(t, "newgroup a!b.c", "For your newsgroups file:", "a!b.c\tA legacy group."))
	feedReader(t, s, st, "x.y*z", newArticle(msgID(t), "x.y*z", "to x.y*z", "body"))
	testkit.WaitFor(t, 10*time.Second, "the group a!b.c of the newgroup control message", func() bool {
		f := kpFields(t, s, "a!b.c")
		return f != nil && f["S"] != ""
	})
	waitNE(t, s, "x.y*z", "0000000001", "the article to x.y*z")
}
