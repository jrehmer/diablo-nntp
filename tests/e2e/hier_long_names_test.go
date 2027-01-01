package e2e

// D-334: with readergrouphash hierarchy or hierarchy-full the over and data file names hold the
// whole group name ("o.0.<group>", "d.<artBase>.<group>[.gz]", and the temporary names of
// dexpireover with a "." in front), and a file name has at most 255 characters. The longest one,
// ".d.<artBase>.<group>.gz", has 26 characters beside the group name when artBase has the 19
// digits of the largest article number, so a group name may have at most 229 characters
// (HIER_GROUP_NAME_MAX, lib/defs.h). A longer group is not created in those layouts by any path
// that adds a group to the reader's active file; crc and md5 are not limited. A longer group that
// exists (made before, or under another layout) gets no overview record for an article whose
// over or data file name is too long, and the feed takes the article as for its other groups.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// hierNameMax is HIER_GROUP_NAME_MAX: 255 - len(".d.") - 19 - len(".") - len(".gz").
const hierNameMax = 229

// longName is a group name of n characters, e2e.long.<c...>.
func longName(n int, c byte) string {
	const p = "e2e.long."
	return p + strings.Repeat(string(c), n-len(p))
}

// longRefused is the reason a creator gives for a group of n characters under layout.
func longRefused(n int, layout string) string {
	return fmt.Sprintf("name of %d characters, readergrouphash %s allows at most %d", n, layout, hierNameMax)
}

// hierLayouts are the layouts of the tests: the two hierarchy ones, and crc (the default, not
// limited) as the control.
var hierLayouts = []string{"hierarchy", "hierarchy-full", "crc"}

func isHier(layout string) bool { return layout != "crc" }

// noFilesOf fails the test if a file below the group home holds group in its name.
func noFilesOf(t *testing.T, s *Site, group string) {
	t.Helper()
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	for _, f := range filesBelow(t, home) {
		if strings.Contains(filepath.Base(f), group) {
			t.Errorf("a file of the refused group %.20s... is there: %.40s...", group, f)
		}
	}
}

// TestHierLongNameDgrpctl: dgrpctl newgroup, dgrpctl checkgroups (with and without exec) and
// dsyncgroups -g with group names of 229 (the limit) and 230 characters. Expected with
// hierarchy and hierarchy-full: the 229-character groups are created ("Created new group",
// "Added group", "Creating"); the 230-character ones are not, and each says why: ">> Newgroup:
// group <g> not created: name of 230 characters, readergrouphash <layout> allows at most 229",
// ">> Checkgroups: Group <g> not added: ..." (also without exec, instead of a "dgrpctl newgroup"
// line that would fail), "Not creating <g>: ..."; no record for them. modgroup of a group of
// 230 characters that exists (made under crc) still changes it. With crc all are created.
// Fails on 40d63ede: the 230-character groups are created.
func TestHierLongNameDgrpctl(t *testing.T) {
	for _, layout := range hierLayouts {
		t.Run(layout, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true,
				Config: map[string]string{"readergrouphash": layout}})
			hier := isHier(layout)
			why := longRefused(hierNameMax+1, layout)
			check := func(what, out, group string, made bool, refusal string) {
				t.Helper()
				f := kpFields(t, s, group)
				switch {
				case made && f == nil:
					t.Errorf("%s: the group of %d characters was not created:\n%s", what, len(group), out)
				case !made && f != nil:
					t.Errorf("%s: the group of %d characters was created (%v):\n%s", what, len(group), f, out)
				case !made && !strings.Contains(out, refusal):
					t.Errorf("%s: no %q:\n%s", what, refusal, out)
				}
			}

			// dgrpctl newgroup
			g229, g230 := longName(hierNameMax, 'a'), longName(hierNameMax+1, 'a')
			out := s.Run(t, "dgrpctl", "newgroup", g229, "y")
			check("dgrpctl newgroup", out, g229, true, "")
			// refused in the hierarchy layouts: exit status 1 then (D-351)
			run := s.Run
			if hier {
				run = func(tb testing.TB, name string, args ...string) string {
					return runRefused(t, s, name, args...)
				}
			}
			out = run(t, "dgrpctl", "newgroup", g230, "y")
			check("dgrpctl newgroup", out, g230, !hier, ">> Newgroup: group "+g230+" not created: "+why+"\n")

			// dgrpctl checkgroups, then checkgroups exec
			c229, c230 := longName(hierNameMax, 'b'), longName(hierNameMax+1, 'b')
			cg := filepath.Join(s.Dir, "checkgroups")
			s.WriteFile(t, "checkgroups", "e2e.test\tThe test group.\n"+c229+"\tAt the limit.\n"+c230+"\tOne over.\n")
			out = s.Run(t, "dgrpctl", "checkgroups", cg)
			if hier {
				if strings.Contains(out, "dgrpctl newgroup '"+c230+"'") || !strings.Contains(out, ">> Checkgroups: Group "+c230+" not added: "+why+"\n") {
					t.Errorf("dgrpctl checkgroups: want \"not added\" for the group of 230 characters, not a newgroup command:\n%s", out)
				}
			} else if !strings.Contains(out, "dgrpctl newgroup '"+c230+"'") {
				t.Errorf("dgrpctl checkgroups (crc): no newgroup command for the group of 230 characters:\n%s", out)
			}
			out = run(t, "dgrpctl", "checkgroups", "exec", cg)
			check("dgrpctl checkgroups exec", out, c229, true, "")
			check("dgrpctl checkgroups exec", out, c230, !hier, ">> Checkgroups: Group "+c230+" not added: "+why+"\n")

			// dsyncgroups -g
			d229, d230 := longName(hierNameMax, 'c'), longName(hierNameMax+1, 'c')
			port := dsyncPeer{
				Active:     []string{"e2e.test 0 1 y", d229 + " 10 1 y", d230 + " 10 1 y"},
				Newsgroups: []string{d229 + "\tAt the limit.", d230 + "\tOne over."},
			}.listen(t)
			out = run(t, "dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-F", filepath.Join(s.Dir, "dactive.kp"), "-g", "-i")
			check("dsyncgroups -g", out, d229, true, "")
			check("dsyncgroups -g", out, d230, !hier, "Not creating "+d230+": "+why+"\n")

			// modgroup of an existing group of 230 characters (made under crc)
			if hier {
				m230 := longName(hierNameMax+1, 'm')
				base := s.ReadFile(t, "diablo.config")
				s.WriteFile(t, "diablo.config", base+"\nreadergrouphash crc\n")
				s.Run(t, "dgrpctl", "newgroup", m230, "y")
				s.WriteFile(t, "diablo.config", base)
				out = s.Run(t, "dgrpctl", "modgroup", m230, "m")
				if f := kpFields(t, s, m230); f == nil || f["S"] != "m" || !strings.Contains(out, "updated group") {
					t.Errorf("dgrpctl modgroup of an existing group of 230 characters: %v\n%s", f, out)
				}
			}
			noFilesOf(t, s, g230)
		})
	}
}

// TestHierLongNameDsyncgroupsFile: dsyncgroups -g with a group of 240 characters, readergrouphash
// hierarchy or hierarchy-full, and the active file it writes. Only the reader's active file has
// overview files, so only there is the group refused. Input: a peer listing e2e.test and the
// 240-character group. Expected: "-F <dir>/sdactive.kp" (another file, such as a server active
// file) creates the group there ("Creating <g>", a record); "-f <dir>/rlink.kp" (a symlink to
// the reader's dactive.kp) and no -f/-F (the reader's file) print "Not creating <g>: name of
// 240 characters, readergrouphash <layout> allows at most 229" and make no record in
// dactive.kp. The "other file" subtests fail on e1cdea7c (the group was refused whatever file
// dsyncgroups wrote).
func TestHierLongNameDsyncgroupsFile(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		for _, tc := range []struct {
			name string
			args []string // -f/-F, relative to s.Dir
			kp   string   // the file written, relative to s.Dir
			made bool
		}{
			{"other_file", []string{"-F", "sdactive.kp"}, "sdactive.kp", true},
			{"symlink", []string{"-f", "rlink.kp"}, "dactive.kp", false},
			{"reader_file", nil, "dactive.kp", false},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.test"}, NoStart: true,
					Config: map[string]string{"readergrouphash": layout}})
				if err := os.Symlink("dactive.kp", filepath.Join(s.Dir, "rlink.kp")); err != nil {
					t.Fatal(err)
				}
				g240 := longName(240, 'f')
				port := dsyncPeer{
					Active:     []string{"e2e.test 0 1 y", g240 + " 10 1 y"},
					Newsgroups: []string{g240 + "\tA long group."},
				}.listen(t)
				args := []string{"-h", "127.0.0.1", "-p", strconv.Itoa(port)}
				if tc.args != nil {
					args = append(args, tc.args[0], filepath.Join(s.Dir, tc.args[1]))
				}
				out, err := s.TryRun("dsyncgroups", append(args, "-g", "-i")...)
				want := 1 // refused: exit status 1 (D-351)
				if tc.made {
					want = 0
				}
				if got := exitCode(t, out, err); got != want {
					t.Errorf("dsyncgroups: exit status %d, want %d\n%s", got, want, out)
				}
				r, _ := s.TryRun("dkp", "-r", filepath.Join(s.Dir, tc.kp), g240)
				has := strings.HasPrefix(strings.TrimSpace(r), "key ")
				refusal := "Not creating " + g240 + ": " + longRefused(240, layout) + "\n"
				switch {
				case tc.made && (!has || strings.Contains(out, "Not creating")):
					t.Errorf("dsyncgroups -g into %s: the group of 240 characters was not created:\n%s", tc.kp, out)
				case !tc.made && has:
					t.Errorf("dsyncgroups -g into %s: the group of 240 characters was created: %s\n%s", tc.kp, r, out)
				case !tc.made && !strings.Contains(out, refusal):
					t.Errorf("dsyncgroups -g into %s: no %q:\n%s", tc.kp, refusal, out)
				}
				if tc.made && kpFields(t, s, g240) != nil {
					t.Errorf("dsyncgroups -g into %s: the reader's dactive.kp has the group of 240 characters", tc.kp)
				}
				noFilesOf(t, s, g240)
			})
		}
	}
}

// TestHierLongNameReaderCreate: the creators in dreaderd, with group names of 229 and 230
// characters: a checkgroups control message (doit), newgroup control messages, and an article
// with readerautoaddtoactive on. Expected with hierarchy and hierarchy-full: the 229-character
// groups are created (the article's group has it as OVER 1); the 230-character ones are not:
// the checkgroups log has ">> Checkgroups: Group <g> not added: name of 230 characters,
// readergrouphash <layout> allows at most 229" and counts 1 to add (the 229-character group),
// the newgroup log ">> Newgroup: group <g> not created: ..." and general.log "newgroup <g> not
// made: ..."; the article to e2e.test and the 230-character group is taken (235) and written
// to e2e.test, general.log has "group <g>: not added to the active file: ..."; an article to the
// 230-character group alone gets 437 with IHAVE and "439 <msgid> group name too long for
// overview" with TAKETHIS, and the detail log "- <msgid> <g> not added, name too long" (#535 r4
// review Haiku F2, r4 check N5); none of these groups has a record or a file below the group
// home. With crc all are created (the article alone 235/239). Fails on 40d63ede: the
// 230-character groups are created; the article-alone checks fail on 479a3324 (235).
func TestHierLongNameReaderCreate(t *testing.T) {
	for _, layout := range hierLayouts {
		t.Run(layout, func(t *testing.T) {
			hier := isHier(layout)
			why := longRefused(hierNameMax+1, layout)
			c229, c230 := longName(hierNameMax, 'b'), longName(hierNameMax+1, 'b')
			n229, n230 := longName(hierNameMax, 'a'), longName(hierNameMax+1, 'a')
			a229, a230 := longName(hierNameMax, 'd'), longName(hierNameMax+1, 'd')
			st, spool := spoolStore(t)
			st.AddGroup(a229, "auto")
			st.AddGroup(a230, "auto")
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: []string{"e2e.test"},
				Config: map[string]string{"readergrouphash": layout, "readerautoaddtoactive": "on"},
				Files: map[string]string{"dcontrol.ctl": "checkgroups:*:*:doit=checkgroups.log\n" +
					"newgroup:*:*:doit=newgroup.log\nrmgroup:*:*:doit\n"},
			})
			s.Run(t, "dgrpctl", "newgroup", "e2e.test", "y", `""`, "The test group.")

			// checkgroups first: it would remove the e2e groups it does not list
			feedReader(t, s, st, "e2e.test", controlArticle(t, "checkgroups", "e2e.test\tThe test group.",
				c229+"\tAt the limit.", c230+"\tOne over."))
			cgLog := filepath.Join(s.Dir, "log", "checkgroups.log")
			// c230's line comes after c229's (sorted), so wait for it: both may not be flushed at once
			testkit.WaitFor(t, 10*time.Second, "the checkgroups log", func() bool {
				b, _ := os.ReadFile(cgLog)
				return strings.Contains(string(b), "Group "+c230+" not added: ") || strings.Contains(string(b), "Added group "+c230)
			})
			b, _ := os.ReadFile(cgLog)
			if f := kpFields(t, s, c230); hier && f != nil {
				t.Errorf("checkgroups: the group of 230 characters was created: %v\n%s", f, b)
			} else if !hier && f == nil {
				t.Errorf("checkgroups (crc): the group of 230 characters was not created:\n%s", b)
			}
			if hier && (!strings.Contains(string(b), ">> Checkgroups: Group "+c230+" not added: "+why+"\n") ||
				!strings.Contains(string(b), ">> Checkgroups: 1 to add,")) {
				t.Errorf("checkgroups log: want \"not added\" for the group of 230 characters and 1 to add:\n%s", b)
			}

			for _, g := range []string{n230, n229} {
				feedReader(t, s, st, "e2e.test", controlArticle(t, "newgroup "+g, "For your newsgroups file:", g+"\tA long group."))
			}
			if kpFields(t, s, n229) == nil {
				t.Errorf("newgroup: the group of 229 characters was not created")
			}
			ngLog, _ := os.ReadFile(filepath.Join(s.Dir, "log", "newgroup.log"))
			if f := kpFields(t, s, n230); hier && f != nil {
				t.Errorf("newgroup: the group of 230 characters was created: %v", f)
			} else if !hier && f == nil {
				t.Errorf("newgroup (crc): the group of 230 characters was not created")
			}
			if hier && (!strings.Contains(string(ngLog), ">> Newgroup: group "+n230+" not created: "+why+"\n") ||
				!strings.Contains(generalLog(s), "newgroup "+n230+" not made: "+why)) {
				t.Errorf("newgroup: no \"not created\" in newgroup.log or no \"not made\" in general.log:\n%s", ngLog)
			}

			// readerautoaddtoactive
			id := msgID(t)
			feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test,"+a230, "auto add", "body"))
			feedReader(t, s, st, a229, newArticle(msgID(t), a229, "auto add at the limit", "body"))
			// an article to the 230-character group alone: stored in no group, so not wanted in the
			// hierarchy layouts (#535 r4 review, Haiku F2); taken with crc, where the group exists now
			want := "235"
			if hier {
				want = "437 Rejected, group name too long for overview"
			}
			aloneID := msgID(t)
			if line := offerOnce(t, s, st, "e2e.test", newArticle(aloneID, a230, "auto add alone", "body"), false); !strings.HasPrefix(line, want) {
				t.Errorf("readerautoaddtoactive, an article to the group of 230 characters alone: %q, want %q", line, want)
			}
			// the same with TAKETHIS, and the detail line of the refusal (#535 r4 check N5)
			streamID := msgID(t)
			want = "239 " + streamID
			if hier {
				want = "439 " + streamID + " group name too long for overview"
			}
			if line := offerOnce(t, s, st, "e2e.test", newArticle(streamID, a230, "auto add alone, stream", "body"), true); !strings.HasPrefix(line, want) {
				t.Errorf("readerautoaddtoactive, TAKETHIS of an article to the group of 230 characters alone: %q, want %q", line, want)
			}
			if n := strings.Count(generalLog(s), "- "+aloneID+" "+a230+" not added, name too long"); hier && n != 1 {
				t.Errorf("general.log has %d \"- <msgid> <group> not added, name too long\" lines, want 1", n)
			}
			if f := kpFields(t, s, a230); hier && f != nil {
				t.Errorf("readerautoaddtoactive: the group of 230 characters was created: %v", f)
			} else if !hier && f == nil {
				t.Errorf("readerautoaddtoactive (crc): the group of 230 characters was not created")
			}
			if hier && !strings.Contains(generalLog(s), "group "+a230+": not added to the active file: "+why) {
				t.Errorf("readerautoaddtoactive: no \"not added to the active file\" in general.log")
			}
			if over := readOver(t, s, a229, 1); len(over) != 1 {
				t.Errorf("OVER 1 of the group of 229 characters: %q", over)
			}
			if over := readOver(t, s, "e2e.test", 1); len(over) != 1 || !strings.Contains(over[0], id) {
				t.Errorf("OVER 1 of e2e.test: %q, want the article to e2e.test and the group of 230 characters", over)
			}
			if hier {
				for _, g := range []string{c230, n230, a230} {
					noFilesOf(t, s, g)
				}
			}
		})
	}
}

// TestHierLongNameFeederAutoAdd: diablo with feederautoaddtoactive on and the reader's active
// file (the same dactive.kp, the default). Input: an article to e2e.test, a group of 230 and a
// group of 229 characters. Expected with hierarchy: Xref "e2e.test:1 <229>:1", no record for the
// 230-character group, general.log "group <g>: not added to the active file: name of 230
// characters, readergrouphash hierarchy allows at most 229". With crc: all three in the Xref.
// Fails on 40d63ede: the 230-character group is created and in the Xref.
func TestHierLongNameFeederAutoAdd(t *testing.T) {
	for _, layout := range []string{"hierarchy", "crc"} {
		t.Run(layout, func(t *testing.T) {
			s := deepRevXrefSite(t, map[string]string{"readergrouphash": layout})
			g229, g230 := longName(hierNameMax, 'a'), longName(hierNameMax+1, 'a')
			p := s.Peer(t)
			id := msgID(t)
			x := deepRevXref(t, p, id, newArticle(id, "e2e.test,"+g230+","+g229, "feeder auto add", "body"))
			p.ExpectCmd(205, "QUIT")
			want := PathHost + " e2e.test:1 " + g230 + ":1 " + g229 + ":1"
			if isHier(layout) {
				want = PathHost + " e2e.test:1 " + g229 + ":1"
				if f := kpFields(t, s, g230); f != nil {
					t.Errorf("the group of 230 characters was created: %v", f)
				}
				if !strings.Contains(generalLog(s), "group "+g230+": not added to the active file: "+longRefused(hierNameMax+1, layout)) {
					t.Errorf("no \"not added to the active file\" in general.log")
				}
			}
			if x != want {
				t.Errorf("Xref: %q, want %q", x, want)
			}
		})
	}
}

// offerArticle offers art with IHAVE from PeerIP up to tries times, each time on a new connection
// after a reply other than 235 (dreaderd closes the connection after a 400), as a peer that
// retries does, and returns the replies. The article goes into the spool st first.
func offerArticle(t *testing.T, s *Site, st *fakeserver.Store, group string, art []string, tries int) []string {
	t.Helper()
	head, body := splitArticle(art)
	id := headerValue(head, "Message-ID")
	st.AddArticle(group, fakeserver.Article{MessageID: id, Headers: head, Body: body})
	var replies []string
	for range tries {
		p := s.dialFrom(t, PeerIP)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatalf("IHAVE %s: %v", id, err)
		}
		replies = append(replies, line)
		if code == 235 {
			p.ExpectCmd(205, "QUIT")
			break
		}
		p.Close()
	}
	return replies
}

// longOverLines returns OVER lo-hi of group (no lines for a reply other than 224).
func longOverLines(t *testing.T, s *Site, group string, lo, hi int64) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.ExpectCmd(205, "QUIT")
	if code, line := c.Cmd("GROUP %s", group); code != 211 {
		t.Fatalf("GROUP %.20s...: %q", group, line)
	}
	if code, _ := c.Cmd("OVER %d-%d", lo, hi); code != 224 {
		return nil
	}
	return c.ReadDotLines()
}

// TestHierLongNameExistingGroupFeed: groups made under crc whose names are too long for the
// hierarchy layouts, e2e.test, a group of 255 characters (no over file name fits: "o.0." + 255)
// and one of 251 (its over file and the data files of bases 0, 4 and 8 fit, "d.12." + 251 does
// not), dexpire.ctl e4, then readergrouphash set to the layout and dreaderd started. Input: an
// article to e2e.test and the 255-character group, offered up to 3 times (again after a 400);
// then 16 articles to e2e.test and the 251-character group. Expected: every article is taken
// with 235 at the first offer; e2e.test has every article once (OVER 1-17, the first one
// once); the 255-character group has no overview, the 251-character one articles 1-11 and not
// 12-16; general.log has "group <g>: no overview: a file name would be longer than 255
// characters" once for each of the two groups. Then, dreaderd stopped: dexpireover -a and
// doverctl clean exit 0; dexpireover -a -R exits 1 with "Rewrite of <251> data files failed,
// group left as it was" ("." + "d.0." + 251 is too long) and "Rewrite failed for 1 group(s)", as
// on 40d63ede; after a restart the same OVER. With crc (no switch) every group gets every article
// and -R exits 0. Fails on 40d63ede: "400 Error writing data" for the first article at every
// offer (3 replies), e2e.test has it 3 times, and the 251-character group's article 12 gets a 400
// too.
func TestHierLongNameExistingGroupFeed(t *testing.T) {
	for _, layout := range hierLayouts {
		t.Run(layout, func(t *testing.T) {
			hier := isHier(layout)
			g255, g251 := longName(255, 'z'), longName(251, 'y')
			st := fakeserver.NewStore()
			for _, g := range []string{"e2e.test", g255, g251} {
				st.AddGroup(g, "long group test")
			}
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g255, g251}, NoStart: true,
				Files: map[string]string{"dexpire.ctl": "*:x30:e4\n"}})
			if hier {
				s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\t"+layout+"\n")
			}
			restartReader(t, s)

			id := msgID(t)
			replies := offerArticle(t, s, st, "e2e.test", newArticle(id, "e2e.test,"+g255, "long 255", "body"), 3)
			if len(replies) != 1 || !strings.HasPrefix(replies[0], "235") {
				t.Errorf("the article to e2e.test and the group of 255 characters: replies %q, want one 235", replies)
			}
			for i := 1; i <= 16; i++ {
				r := offerArticle(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g251,
					fmt.Sprintf("long 251 %02d", i), "body"), 1)
				if !strings.HasPrefix(r[0], "235") {
					t.Errorf("article %d to e2e.test and the group of 251 characters: %q, want 235", i, r[0])
				}
			}
			n251 := 16
			if hier {
				n251 = 11
			}
			check := func(when string) {
				t.Helper()
				ov := longOverLines(t, s, "e2e.test", 1, 100)
				if len(ov) != 17 || strings.Count(strings.Join(ov, "\n"), id) != 1 {
					t.Errorf("%s: OVER of e2e.test has %d lines and the first article %d times, want 17 and once",
						when, len(ov), strings.Count(strings.Join(ov, "\n"), id))
				}
				want255 := 0
				if !hier {
					want255 = 1
				}
				if ov := longOverLines(t, s, g255, 1, 100); len(ov) != want255 {
					t.Errorf("%s: OVER of the group of 255 characters: %d lines, want %d", when, len(ov), want255)
				}
				if ov := longOverLines(t, s, g251, 1, 100); len(ov) != n251 {
					t.Errorf("%s: OVER of the group of 251 characters: %d lines, want %d", when, len(ov), n251)
				}
			}
			check("after the feed")
			if hier {
				gl := generalLog(s)
				for _, g := range []string{g255, g251} {
					if n := strings.Count(gl, "group "+g+": no overview: a file name would be longer than 255 characters"); n != 1 {
						t.Errorf("general.log has %d \"no overview\" lines for the group of %d characters, want 1", n, len(g))
					}
				}
			}

			s.Proc.Stop()
			for _, args := range [][]string{{"dexpireover", "-a", "-v"}, {"dexpireover", "-a", "-R", "-v"}, {"doverctl", "-v", "clean"}} {
				out, err := s.TryRun(args[0], args[1:]...)
				rewrite := args[0] == "dexpireover" && args[2] == "-R"
				switch {
				case hier && rewrite:
					if err == nil || !strings.Contains(out, "Rewrite of "+g251+" data files failed, group left as it was\n") ||
						!strings.Contains(out, "Rewrite failed for 1 group(s)\n") {
						t.Errorf("%s: %v, want exit 1 and the rewrite of the group of 251 characters left as it was:\n%s",
							strings.Join(args, " "), err, out)
					}
				case err != nil:
					t.Errorf("%s: %v\n%s", strings.Join(args, " "), err, out)
				}
			}
			restartReader(t, s)
			check("after dexpireover and doverctl clean")
		})
	}
}

// TestHierLongNameAtLimitOver: a group of 229 characters (the limit) in hierarchy and
// hierarchy-full, its numbers set to start at 9000000000000000000 (19 digits, as wide as an
// article number prints), dexpire.ctl e4:F1:Z1. Input: 12 articles to e2e.test and
// the group; then (dreaderd stopped, data files made old) dexpireover -a -z and dexpireover -a
// -R. Expected: GROUP 211 12 9000000000000000000 9000000000000000011 and OVER of all 12; the
// data files d.9000000000000000000.<g> (251 characters), d.9000000000000000004.<g> and
// d.9000000000000000008.<g>; -z makes d.9000000000000000000.<g>.gz (254 characters, through its
// temporary file ".d.9000000000000000000.<g>.gz", 255) and the same for base ...04; both runs
// exit 0 and report no failure; after a restart OVER of all 12 as before. Passes on 40d63ede
// too: the limit is the longest name that works (the control of the creation tests).
func TestHierLongNameAtLimitOver(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		t.Run(layout, func(t *testing.T) {
			g := longName(hierNameMax, 'a')
			ctl := "*:x30:e4:F1:Z1\n"
			st := fakeserver.NewStore()
			st.AddGroup("e2e.test", "test")
			st.AddGroup(g, "at the limit")
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g}, NoStart: true,
				Config: map[string]string{"readergrouphash": layout}, Files: map[string]string{"dexpire.ctl": ctl}})
			const first = int64(9000000000000000000)
			s.Run(t, "dgrpctl", "adjust", g, "NE", "="+strconv.FormatInt(first-1, 10))
			s.Run(t, "dgrpctl", "adjust", g, "NB", "="+strconv.FormatInt(first, 10))
			restartReader(t, s)
			var ids []string
			for i := 1; i <= 12; i++ {
				ids = append(ids, msgID(t))
				feedReader(t, s, st, "e2e.test", newArticle(ids[i-1], "e2e.test,"+g, fmt.Sprintf("at the limit %02d", i), "body"))
			}
			check := func(when string) {
				t.Helper()
				c := s.Reader(t)
				_, line := c.Cmd("GROUP %s", g)
				c.ExpectCmd(205, "QUIT")
				if want := fmt.Sprintf("211 12 %d %d ", first, first+11); !strings.HasPrefix(line, want) {
					t.Errorf("%s: GROUP: %.60q, want %q", when, line, want)
				}
				ov := longOverLines(t, s, g, first, first+11)
				if len(ov) != 12 {
					t.Fatalf("%s: OVER of the group of 229 characters: %d lines, want 12", when, len(ov))
				}
				for i, id := range ids {
					if !strings.Contains(ov[i], id) {
						t.Errorf("%s: OVER line %d has not %s", when, i+1, id)
					}
				}
			}
			check("after the feed")
			s.Proc.Stop()

			dir := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), filepath.Dir(hierListPath(t, s, g)))
			data := func(base int64) string { return filepath.Join(dir, fmt.Sprintf("d.%d.%s", base, g)) }
			old := time.Now().Add(-2 * time.Hour)
			for _, b := range []int64{first, first + 4, first + 8} {
				if l := len(filepath.Base(data(b))); l != 251 {
					t.Errorf("data file name of %d characters, want 251", l)
				}
				if err := os.Chtimes(data(b), old, old); err != nil {
					t.Fatalf("data file of base %d: %v", b, err)
				}
			}
			for _, args := range [][]string{{"-a", "-z", "-v"}, {"-a", "-R", "-v"}} {
				out, err := s.TryRun("dexpireover", args...)
				if err != nil || strings.Contains(out, "failed") || strings.Contains(out, "rror") {
					t.Errorf("dexpireover %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				if args[1] == "-z" {
					for _, b := range []int64{first, first + 4} {
						z := data(b) + ".gz"
						if _, err := os.Stat(z); err != nil || len(filepath.Base(z)) != 254 {
							t.Errorf("after -z: %v (name of %d characters, want 254)\n%s", err, len(filepath.Base(z)), out)
						}
					}
				}
			}
			restartReader(t, s)
			check("after dexpireover -z and -R")
		})
	}
}

// TestHierLongNameActiveSpelling: diablo with feederautoaddtoactive on and readergrouphash
// hierarchy, path_reader_dactive naming the server's dactive.kp by another spelling: a symlink
// (rlink.kp -> dactive.kp) or "%s/./dactive.kp". The two paths are one file (the same st_dev
// and st_ino), so diablo's active file is the reader's. Input: an article to e2e.test and a
// group of 230 characters; then "dgrpctl -s newgroup" of another group of 230 characters.
// Expected: Xref "e2e.test:1", no record for either group, general.log "group <g>: not added
// to the active file: name of 230 characters, readergrouphash hierarchy allows at most 229",
// dgrpctl ">> Newgroup: group <g> not created: ...". Control "separate": path_reader_dactive
// is another file (rdactive.kp), so the server's active file is not the reader's and gets both
// groups (Xref "e2e.test:1 <230>:1", "Created new group"), and the reader's file none. Fails on
// 4c48c66e in "symlink" and "dot" (the paths were compared as strings: both groups created);
// "separate" passes there too.
func TestHierLongNameActiveSpelling(t *testing.T) {
	for _, tc := range []struct{ name, reader string }{
		{"symlink", "%s/rlink.kp"},
		{"dot", "%s/./dactive.kp"},
		{"separate", "%s/rdactive.kp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			same := tc.name != "separate"
			s := NewSite(t, SiteOptions{
				Config: map[string]string{"active": "on", "feederautoaddtoactive": "on",
					"readergrouphash": "hierarchy", "path_reader_dactive": tc.reader},
				// diablo opens dactive.kp, it does not create it
				Files: map[string]string{"dactive.kp": "", "rdactive.kp": ""},
				Setup: func(tb testing.TB, s *Site) {
					if err := os.Symlink("dactive.kp", filepath.Join(s.Dir, "rlink.kp")); err != nil {
						tb.Fatal(err)
					}
				},
			})
			why := longRefused(hierNameMax+1, "hierarchy")
			g230, d230 := longName(hierNameMax+1, 'a'), longName(hierNameMax+1, 'd')
			p := s.Peer(t)
			id := msgID(t)
			x := deepRevXref(t, p, id, newArticle(id, "e2e.test,"+g230, "feeder auto add", "body"))
			p.ExpectCmd(205, "QUIT")
			want := PathHost + " e2e.test:1 " + g230 + ":1"
			if same {
				want = PathHost + " e2e.test:1"
				if !strings.Contains(generalLog(s), "group "+g230+": not added to the active file: "+why) {
					t.Errorf("no \"not added to the active file\" in general.log")
				}
			}
			if x != want {
				t.Errorf("Xref: %q, want %q", x, want)
			}
			if f := kpFields(t, s, g230); same && f != nil {
				t.Errorf("feederautoaddtoactive: the group of 230 characters was created: %v", f)
			} else if !same && f == nil {
				t.Errorf("feederautoaddtoactive (separate files): the group of 230 characters was not created in the server's active file")
			}

			var out string
			if same { // refused: exit status 1 (D-351)
				out = runRefused(t, s, "dgrpctl", "-s", "newgroup", d230, "y")
			} else {
				out = s.Run(t, "dgrpctl", "-s", "newgroup", d230, "y")
			}
			f := kpFields(t, s, d230)
			switch {
			case same && (f != nil || !strings.Contains(out, ">> Newgroup: group "+d230+" not created: "+why+"\n")):
				t.Errorf("dgrpctl -s newgroup: want the group of 230 characters refused, record %v:\n%s", f, out)
			case !same && f == nil:
				t.Errorf("dgrpctl -s newgroup (separate files): the group of 230 characters was not created:\n%s", out)
			}
			if !same {
				for _, g := range []string{g230, d230} {
					if r, _ := s.TryRun("dkp", "-r", filepath.Join(s.Dir, "rdactive.kp"), g); strings.HasPrefix(strings.TrimSpace(r), "key ") {
						t.Errorf("the reader's active file has the group of 230 characters: %s", r)
					}
				}
			}
		})
	}
}

// offerOnce offers art once, with IHAVE or (stream) TAKETHIS, on a new connection from PeerIP,
// and returns the status line. The article goes into the spool st first. After a reply that is
// not 400 the connection is still usable (QUIT gets 205).
func offerOnce(t *testing.T, s *Site, st *fakeserver.Store, group string, art []string, stream bool) string {
	t.Helper()
	head, body := splitArticle(art)
	id := headerValue(head, "Message-ID")
	st.AddArticle(group, fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p := s.dialFrom(t, PeerIP)
	if stream {
		p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(art))
	} else {
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
	}
	code, line, err := p.ReadStatus()
	if err != nil {
		t.Fatalf("offer of %s: %v", id, err)
	}
	if code != 400 {
		p.ExpectCmd(205, "QUIT")
	}
	return line
}

// TestHierLongNameOnlyLongGroup: a group of 255 characters made under crc (no hierarchy over
// file name fits: "o.0." + 255), then readergrouphash set to the layout. Input, each on its own
// connection: IHAVE and TAKETHIS of an article whose Newsgroups is only that group, IHAVE of one
// to a group that is not carried and that group, IHAVE of one to that group listed twice
// ("<g>,<g>"), and IHAVE and TAKETHIS of crossposts to
// e2e.test and that group; IHAVE of an article to a group that is not carried only. Expected
// with hierarchy and hierarchy-full: no overview record is written anywhere for the first
// four, so they are not wanted and must not be offered again (RFC 3977 section 6.3.2, RFC 4644
// section 2.5): "437 Rejected, group name too long for overview" and "439 <msgid> group name
// too long for overview", general.log "<msgid> rejected: no overview record written" once each;
// the crossposts are taken, 235 and "239 <msgid>", and e2e.test has each once; the group has no
// overview. The article to a group not carried only (no number anywhere) keeps 235. With crc
// every article is taken (235/239) and the group has 6 articles. Pre-existing checks: the
// group's NE stays 0 in the hierarchy layouts (#535 review F3; fails on ca229694, NE 5), and
// the group listed twice is looked up once, one "- <msgid> <g>" line in general.log (#535 r2
// review R2-6; fails on cc66a797, 2 lines). Fails on 4c48c66e: the articles to the long group
// only are answered 235 and 239.
func TestHierLongNameOnlyLongGroup(t *testing.T) {
	for _, layout := range hierLayouts {
		t.Run(layout, func(t *testing.T) {
			hier := isHier(layout)
			g255 := longName(255, 'z')
			st := fakeserver.NewStore()
			for _, g := range []string{"e2e.test", g255} {
				st.AddGroup(g, "long group test")
			}
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g255}, NoStart: true})
			if hier {
				s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\t"+layout+"\n")
			}
			restartReader(t, s)

			type offer struct {
				what, groups  string
				stream, taken bool
			}
			offers := []offer{
				{"IHAVE to the long group only", g255, false, !hier},
				{"TAKETHIS to the long group only", g255, true, !hier},
				{"IHAVE to a group not carried and the long group", "e2e.notcarried," + g255, false, !hier},
				{"IHAVE to the long group twice", g255 + "," + g255, false, !hier},
				{"IHAVE crosspost", "e2e.test," + g255, false, true},
				{"TAKETHIS crosspost", "e2e.test," + g255, true, true},
				{"IHAVE to a group not carried only", "e2e.notcarried", false, true},
			}
			var crossIDs, rejectedIDs []string
			twiceID := ""
			for _, o := range offers {
				id := msgID(t)
				if o.groups == g255+","+g255 {
					twiceID = id
				}
				line := offerOnce(t, s, st, "e2e.test", newArticle(id, o.groups, o.what, "body"), o.stream)
				var want string
				switch {
				case o.taken && o.stream:
					want = "239 " + id
				case o.taken:
					want = "235"
				case o.stream:
					want = "439 " + id + " group name too long for overview"
				default:
					want = "437 Rejected, group name too long for overview"
				}
				if !strings.HasPrefix(line, want) {
					t.Errorf("%s: %q, want %q", o.what, line, want)
				}
				if strings.HasPrefix(o.groups, "e2e.test,") {
					crossIDs = append(crossIDs, id)
				}
				if !o.taken {
					rejectedIDs = append(rejectedIDs, id)
				}
			}
			ov := strings.Join(longOverLines(t, s, "e2e.test", 1, 100), "\n")
			for _, id := range crossIDs {
				if n := strings.Count(ov, id); n != 1 {
					t.Errorf("OVER of e2e.test has the crosspost %s %d times, want once", id, n)
				}
			}
			want255 := 0
			if !hier {
				want255 = 6
			}
			if n := len(longOverLines(t, s, g255, 1, 100)); n != want255 {
				t.Errorf("OVER of the group of 255 characters: %d lines, want %d", n, want255)
			}
			gl := generalLog(s)
			for _, id := range rejectedIDs {
				// in the detail log, as the other 437/439 refusals (#535 r4 review, Opus F1)
				if n := strings.Count(gl, "- "+id+" rejected: no overview record written"); n != 1 {
					t.Errorf("general.log has %d \"rejected\" lines for %s, want 1", n, id)
				}
			}
			// pre-existing (#535 r2 review R2-6): a long group listed twice is looked up once
			if n := strings.Count(gl, "- "+twiceID+" "+g255+"\n"); hier && n != 1 {
				t.Errorf("general.log has %d \"- <msgid> <group>\" lines for the long group listed twice, want 1", n)
			}
			// pre-existing (#535 review F3): no article number is used up in the long group
			if f := kpFields(t, s, g255); f == nil {
				t.Errorf("the group of 255 characters has no record")
			} else if ne, _ := strconv.ParseInt(f["NE"], 10, 64); ne != int64(want255) {
				t.Errorf("NE of the group of 255 characters: %s, want %d", f["NE"], want255)
			}
		})
	}
}

// TestHierLongNameOnlyLongGroupSupersedes: pre-existing (#535 review F4). A group of 255
// characters made under crc, then readergrouphash hierarchy or hierarchy-full; readercanlock all
// and a dcontrol.ctl that executes cancels. Input: IHAVE of an article to that group only with
// "Supersedes: <old>", <old> not here; then IHAVE of <old> to e2e.test. Expected: the first is
// refused with 437 (no overview record anywhere) and its Supersedes is not executed, so <old>
// is not put in the pre-cancel cache and is taken with 235. With crc (control) the first is
// taken, its Supersedes runs (target not here yet, pre-cancel cached) and <old> gets "437 Article
// Already Cancelled". Fails on ca229694 in the hierarchy subtests (<old> refused with 437: the
// Supersedes of the refused article ran).
func TestHierLongNameOnlyLongGroupSupersedes(t *testing.T) {
	skipWithoutCanLockMode(t)
	for _, layout := range hierLayouts {
		t.Run(layout, func(t *testing.T) {
			hier := isHier(layout)
			g255 := longName(255, 'z')
			st := fakeserver.NewStore()
			for _, g := range []string{"e2e.test", g255} {
				st.AddGroup(g, "long group test")
			}
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g255}, NoStart: true,
				Config: map[string]string{"readercanlock": "all"},
				Files:  map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n"}})
			if hier {
				s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\t"+layout+"\n")
			}
			restartReader(t, s)

			old, newer := msgID(t), msgID(t)
			line := offerOnce(t, s, st, "e2e.test", withHeaders(newArticle(newer, g255, "supersedes", "body"), "Supersedes: "+old), false)
			want := "235"
			if hier {
				want = "437 Rejected, group name too long for overview"
			}
			if !strings.HasPrefix(line, want) {
				t.Errorf("the superseding article to the long group only: %q, want %q", line, want)
			}
			line = offerOnce(t, s, st, "e2e.test", newArticle(old, "e2e.test", "old", "body"), false)
			want = "437 Article Already Cancelled"
			if hier {
				want = "235"
			}
			if !strings.HasPrefix(line, want) {
				t.Errorf("the superseded article: %q, want %q", line, want)
			}
		})
	}
}

// TestHierLongNameNoteOnce: the note of a group not made or not written for the length of its
// name (D-334) is logged once per process while the note (group and kind) is one of the last 32
// notes logged, also when a feed of crossposts names several long groups in turn, and at most 32
// notes are logged in 60 seconds. Every dreaderd subtest sets readerfeedforks 1, so that all its
// connections go to one feed process. Input, dreaderd with readerautoaddtoactive on, a layout
// hierarchy or hierarchy-full, two groups of 255 characters made under crc (A and C) and a group
// of 230 characters that does not exist (B): IHAVE of 3 articles to e2e.test, A, C and B, each on
// its own connection. Expected: each is taken (235), general.log has "group <A>: no overview:
// ...", "group <C>: no overview: ..." and "group <B>: not added to the active file: ..." once
// each. Input "dreaderd/kinds": an article to e2e.test and a group G of 252 characters that does
// not exist, then G made under crc (dgrpctl), then a second article to e2e.test and G. Expected:
// "group <G>: not added to the active file: ..." and "group <G>: no overview: ..." once each.
// Input "dreaderd/many": a group of 255 characters made under crc, then hierarchy; 40 articles,
// each to e2e.test and its own new group of 230 characters, then one to e2e.test and the 255-
// character group. Expected: all 235, 32 "not added to the active file" notes, one line "more
// than 32 "not added to the active file" notes of groups with long names in 60 seconds", and the
// "no overview" note of the 255-character group (each kind of note has its own cap). Input, diablo with
// feederautoaddtoactive on, the reader's active file and hierarchy: 3 articles to e2e.test and two
// groups of 230 characters that do not exist, on one connection (one diablo process, which serves
// one connection). Expected: Xref "e2e.test:<n>", general.log "group <g>: not added to the active
// file: ..." once per group. On ca229694 (one static name remembered) the two dreaderd layout
// subtests fail with 3 notes per group; the diablo subtest fails there by the older feeder log
// format ("group <g> not added ...", 0 lines of the new one), and with the 32-name ring cut to one
// name (mutant) with 3 lines per group. "kinds" fails on 32807672 (the second note was not logged:
// the key was the group alone); "many" fails on 32807672 (40 notes) and on 4631a031 (one cap for
// both kinds: the "no overview" note held back; and the older cap line). Without 32807672 and
// 4631a031 (if Jesse drops them) read df54c7ab for 32807672 here.
func TestHierLongNameNoteOnce(t *testing.T) {
	for _, layout := range []string{"hierarchy", "hierarchy-full"} {
		t.Run("dreaderd/"+layout, func(t *testing.T) {
			gA, gC, gB := longName(255, 'z'), longName(255, 'y'), longName(hierNameMax+1, 'w')
			st := fakeserver.NewStore()
			for _, g := range []string{"e2e.test", gA, gC, gB} {
				st.AddGroup(g, "long group test")
			}
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", gA, gC}, NoStart: true,
				Config: map[string]string{"readerautoaddtoactive": "on", "readerfeedforks": "1"}})
			s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\t"+layout+"\n")
			restartReader(t, s)
			for i := 1; i <= 3; i++ {
				id := msgID(t)
				line := offerOnce(t, s, st, "e2e.test", newArticle(id, "e2e.test,"+gA+","+gC+","+gB,
					fmt.Sprintf("note once %d", i), "body"), false)
				if !strings.HasPrefix(line, "235") {
					t.Errorf("article %d: %q, want 235", i, line)
				}
			}
			if ov := longOverLines(t, s, "e2e.test", 1, 100); len(ov) != 3 {
				t.Errorf("OVER of e2e.test: %d lines, want 3", len(ov))
			}
			gl := generalLog(s)
			for _, n := range []struct{ g, what string }{
				{gA, "no overview: a file name would be longer than 255 characters"},
				{gC, "no overview: a file name would be longer than 255 characters"},
				{gB, "not added to the active file: " + longRefused(hierNameMax+1, layout)},
			} {
				if c := strings.Count(gl, "group "+n.g+": "+n.what); c != 1 {
					t.Errorf("general.log has %d \"%s\" lines for the group of %d characters, want 1", c, n.what, len(n.g))
				}
			}
		})
	}
	t.Run("dreaderd/kinds", func(t *testing.T) {
		g := longName(252, 'k')
		st := fakeserver.NewStore()
		for _, x := range []string{"e2e.test", g} {
			st.AddGroup(x, "long group test")
		}
		spool := fakeserver.New(t, fakeserver.Options{Store: st})
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
			Config: map[string]string{"readergrouphash": "hierarchy", "readerautoaddtoactive": "on", "readerfeedforks": "1"}})
		if line := offerOnce(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g, "kinds 1", "body"), false); !strings.HasPrefix(line, "235") {
			t.Errorf("article 1: %q, want 235", line)
		}
		base := s.ReadFile(t, "diablo.config")
		s.WriteFile(t, "diablo.config", base+"\nreadergrouphash crc\n")
		s.Run(t, "dgrpctl", "newgroup", g, "y")
		s.WriteFile(t, "diablo.config", base)
		if kpFields(t, s, g) == nil {
			t.Fatalf("the group of 252 characters was not made under crc")
		}
		if line := offerOnce(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g, "kinds 2", "body"), false); !strings.HasPrefix(line, "235") {
			t.Errorf("article 2: %q, want 235", line)
		}
		gl := generalLog(s)
		for _, what := range []string{"not added to the active file: " + longRefused(252, "hierarchy"),
			"no overview: a file name would be longer than 255 characters"} {
			if c := strings.Count(gl, "group "+g+": "+what); c != 1 {
				t.Errorf("general.log has %d \"%s\" lines for the group of 252 characters, want 1", c, what)
			}
		}
	})
	t.Run("dreaderd/many", func(t *testing.T) {
		g255 := longName(255, 'z')
		st := fakeserver.NewStore()
		st.AddGroup("e2e.test", "test")
		st.AddGroup(g255, "long group test")
		spool := fakeserver.New(t, fakeserver.Options{Store: st})
		// g255 is made under crc, then the layout is switched (it cannot be made under hierarchy)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g255}, NoStart: true,
			Config: map[string]string{"readerautoaddtoactive": "on", "readerfeedforks": "1"}})
		s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\thierarchy\n")
		restartReader(t, s)
		for i := 1; i <= 40; i++ {
			p := fmt.Sprintf("e2e.many%02d.", i)
			g := p + strings.Repeat("m", hierNameMax+1-len(p))
			if line := offerOnce(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g, fmt.Sprintf("many %d", i), "body"), false); !strings.HasPrefix(line, "235") {
				t.Errorf("article %d: %q, want 235", i, line)
			}
		}
		// the other kind of note has its own cap: not held back by the "not added" notes
		if line := offerOnce(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+g255, "many other kind", "body"), false); !strings.HasPrefix(line, "235") {
			t.Errorf("the article to e2e.test and the group of 255 characters: %q, want 235", line)
		}
		gl := generalLog(s)
		if c := strings.Count(gl, ": not added to the active file: "); c != 32 {
			t.Errorf("general.log has %d \"not added to the active file\" notes for 40 groups, want 32", c)
		}
		if c := strings.Count(gl, noteCapLine("not added to the active file")); c != 1 {
			t.Errorf("general.log has %d \"more than 32 ... notes\" lines, want 1", c)
		}
		if c := strings.Count(gl, "group "+g255+": no overview: "); c != 1 {
			t.Errorf("general.log has %d \"no overview\" notes for the group of 255 characters after the \"not added\" cap, want 1", c)
		}
	})
	t.Run("diablo/hierarchy", func(t *testing.T) {
		s := deepRevXrefSite(t, map[string]string{"readergrouphash": "hierarchy"})
		gA, gB := longName(hierNameMax+1, 'a'), longName(hierNameMax+1, 'b')
		p := s.Peer(t)
		for i := 1; i <= 3; i++ {
			id := msgID(t)
			x := deepRevXref(t, p, id, newArticle(id, "e2e.test,"+gA+","+gB, fmt.Sprintf("note once %d", i), "body"))
			if want := fmt.Sprintf("%s e2e.test:%d", PathHost, i); x != want {
				t.Errorf("Xref of article %d: %q, want %q", i, x, want)
			}
		}
		p.ExpectCmd(205, "QUIT")
		gl := generalLog(s)
		for _, g := range []string{gA, gB} {
			if c := strings.Count(gl, "group "+g+": not added to the active file: "); c != 1 {
				t.Errorf("general.log has %d \"not added\" lines for a group of 230 characters, want 1", c)
			}
		}
	})
}

// noteCapLine is the line HierLongGroupNote() logs once a kind of note reaches its cap in a window.
func noteCapLine(what string) string {
	return fmt.Sprintf("more than 32 %q notes of groups with long names in 60 seconds: no more for ", what)
}

// TestHierLongNameNoteWindow: the 60-second window of the note cap ends (D-334, #535 r3 review
// R3-6). dreaderd with readerautoaddtoactive on, hierarchy, readerfeedforks 1. Input: 33
// articles, each to e2e.test and its own new group of 230 characters, then, 64 seconds after the
// first, an article to e2e.test and the 33rd group again, and one to e2e.test and a 34th. Expected:
// 32 "not added to the active file" notes and one cap line in the first window (the 33rd is held
// back); after the window the 33rd and the 34th are logged, once each, and no second cap line.
// Waits 64 seconds (runs in parallel with the other parallel tests; skipped with -short).
// Coverage of the window reset, which 4631a031 already had: there only the cap-line check fails
// (the line's older text); the 33rd and 34th groups are logged after the window as here.
func TestHierLongNameNoteWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 64 seconds")
	}
	t.Parallel()
	st := fakeserver.NewStore()
	st.AddGroup("e2e.test", "test")
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
		Config: map[string]string{"readergrouphash": "hierarchy", "readerautoaddtoactive": "on", "readerfeedforks": "1"}})
	name := func(i int) string {
		p := fmt.Sprintf("e2e.win%02d.", i)
		return p + strings.Repeat("w", hierNameMax+1-len(p))
	}
	offer := func(i int) {
		t.Helper()
		if line := offerOnce(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test,"+name(i), fmt.Sprintf("window %d", i), "body"), false); !strings.HasPrefix(line, "235") {
			t.Errorf("article to group %d: %q, want 235", i, line)
		}
	}
	start := time.Now()
	for i := 1; i <= 33; i++ {
		offer(i)
	}
	gl := generalLog(s)
	if c := strings.Count(gl, ": not added to the active file: "); c != 32 {
		t.Errorf("first window: %d \"not added\" notes for 33 groups, want 32", c)
	}
	if c := strings.Count(gl, "group "+name(33)+": not added"); c != 0 {
		t.Errorf("first window: the 33rd group was logged %d times, want 0 (held back)", c)
	}
	time.Sleep(time.Until(start.Add(64 * time.Second)))
	offer(33)
	offer(34)
	gl = generalLog(s)
	for _, i := range []int{33, 34} {
		if c := strings.Count(gl, "group "+name(i)+": not added to the active file: "); c != 1 {
			t.Errorf("after the window: group %d logged %d times, want 1", i, c)
		}
	}
	if c := strings.Count(gl, noteCapLine("not added to the active file")); c != 1 {
		t.Errorf("%d cap lines, want 1 (one in the first window, none after it)", c)
	}
}

// TestHierLongNameSupersedesWhenStored: dreaderd runs an article's Supersedes only once the article
// is written and only when a group numbered it and was not skipped, with no error (#535 r4 review,
// Haiku F1 and Opus N1/N2). readercanlock all and a dcontrol.ctl that executes cancels. Input
// "data_name/<layout>": a group of 251 characters made under crc (dexpire.ctl e4), then the
// layout; 11 articles to e2e.test and the group (its articles 1-11; "d.12." + 251 is too long),
// then IHAVE of an article to that group alone with "Supersedes: <article 1>". Expected with
// hierarchy and hierarchy-full: "437 Rejected, group name too long for overview" (the pass-2
// data-name skip), and article 1 is still in the group's overview (11 lines); with crc (control)
// 235 and article 1 cancelled (11 lines without it). Then, in data_name, a crosspost to e2e.test
// and the group superseding article 2: 235, the crosspost is in e2e.test, and article 2 is gone
// from both groups. Input "moderated_unapproved" (crc): an approved article to the moderated
// group e2e.mod, then one without Approved: that supersedes it (dropped, 235). Expected: the
// first article stays. Input "self"
// (crc): an article to e2e.test whose Supersedes names itself. Expected: 235, the article is in
// e2e.test, and the detail log has "- <msgid> supersedes itself, not run". data_name and
// moderated_unapproved fail on 479a3324 (Supersedes ran before pass 2: the target cancelled);
// self fails on 281e6104 only by its log line (it guards the new order, where the written article
// would cancel itself); the crosspost part is coverage (passes on 281e6104 too, r5-old log).
func TestHierLongNameSupersedesWhenStored(t *testing.T) {
	skipWithoutCanLockMode(t)
	files := map[string]string{"dcontrol.ctl": "cancel:*:*:doit,break\n", "dexpire.ctl": "*:x30:e4\n"}
	for _, layout := range hierLayouts {
		t.Run("data_name/"+layout, func(t *testing.T) {
			hier := isHier(layout)
			g251 := longName(251, 'y')
			st := fakeserver.NewStore()
			for _, g := range []string{"e2e.test", g251} {
				st.AddGroup(g, "long group test")
			}
			spool := fakeserver.New(t, fakeserver.Options{Store: st})
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", g251}, NoStart: true,
				Config: map[string]string{"readercanlock": "all"}, Files: files})
			if hier {
				s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"readergrouphash\t"+layout+"\n")
			}
			restartReader(t, s)
			var ids []string
			for i := 1; i <= 11; i++ {
				id := msgID(t)
				ids = append(ids, id)
				if line := offerOnce(t, s, st, "e2e.test", newArticle(id, "e2e.test,"+g251, fmt.Sprintf("data name %02d", i), "body"), false); !strings.HasPrefix(line, "235") {
					t.Fatalf("article %d: %q, want 235", i, line)
				}
			}
			want := "235"
			if hier {
				want = "437 Rejected, group name too long for overview"
			}
			line := offerOnce(t, s, st, "e2e.test", withHeaders(newArticle(msgID(t), g251, "supersedes 1", "body"), "Supersedes: "+ids[0]), false)
			if !strings.HasPrefix(line, want) {
				t.Errorf("the superseding article to the group of 251 characters alone: %q, want %q", line, want)
			}
			ov := longOverLines(t, s, g251, 1, 100)
			has := strings.Contains(strings.Join(ov, "\n"), ids[0])
			if len(ov) != 11 || has != hier {
				t.Errorf("OVER of the group of 251 characters: %d lines, article 1 there: %v; want 11 lines and %v", len(ov), has, hier)
			}
			// a crosspost to e2e.test and the group, superseding article 2: written to e2e.test
			// (in the hierarchy layouts the group is skipped in pass 2), so taken and Supersedes runs
			// in both groups (#535 r4 check N5)
			crossID := msgID(t)
			if line := offerOnce(t, s, st, "e2e.test", withHeaders(newArticle(crossID, "e2e.test,"+g251, "supersedes 2", "body"), "Supersedes: "+ids[1]), false); !strings.HasPrefix(line, "235") {
				t.Errorf("the superseding crosspost: %q, want 235", line)
			}
			ov = longOverLines(t, s, g251, 1, 100)
			want251 := 11 // crc: 13 written, 2 cancelled
			if hier {
				want251 = 10 // 11 written, article 2 cancelled
			}
			if has2 := strings.Contains(strings.Join(ov, "\n"), ids[1]); len(ov) != want251 || has2 {
				t.Errorf("after the crosspost: OVER of the group of 251 characters: %d lines, article 2 there: %v; want %d lines and false", len(ov), has2, want251)
			}
			ovt := strings.Join(longOverLines(t, s, "e2e.test", 1, 100), "\n")
			if !strings.Contains(ovt, crossID) {
				t.Errorf("after the crosspost: the crosspost is not in e2e.test")
			}
			if strings.Contains(ovt, ids[1]) {
				t.Errorf("after the crosspost: article 2 is still in e2e.test")
			}
		})
	}
	t.Run("moderated_unapproved", func(t *testing.T) {
		st := fakeserver.NewStore()
		for _, g := range []string{"e2e.test", "e2e.mod"} {
			st.AddGroup(g, "test")
		}
		spool := fakeserver.New(t, fakeserver.Options{Store: st})
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test", "e2e.mod"}, NoStart: true,
			Config: map[string]string{"readercanlock": "all"}, Files: files})
		s.Run(t, "dgrpctl", "modgroup", "e2e.mod", "m")
		restartReader(t, s)
		old := msgID(t)
		if line := offerOnce(t, s, st, "e2e.mod", withHeaders(newArticle(old, "e2e.mod", "approved", "body"), "Approved: mod@example.invalid"), false); !strings.HasPrefix(line, "235") {
			t.Fatalf("the approved article: %q, want 235", line)
		}
		if line := offerOnce(t, s, st, "e2e.mod", withHeaders(newArticle(msgID(t), "e2e.mod", "unapproved", "body"), "Supersedes: "+old), false); !strings.HasPrefix(line, "235") {
			t.Errorf("the unapproved superseding article: %q, want 235 (dropped)", line)
		}
		if ov := longOverLines(t, s, "e2e.mod", 1, 100); len(ov) != 1 || !strings.Contains(ov[0], old) {
			t.Errorf("OVER of e2e.mod: %q, want the approved article only", ov)
		}
	})
	t.Run("self", func(t *testing.T) {
		st := fakeserver.NewStore()
		st.AddGroup("e2e.test", "test")
		spool := fakeserver.New(t, fakeserver.Options{Store: st})
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{"e2e.test"},
			Config: map[string]string{"readercanlock": "all"}, Files: files})
		id := msgID(t)
		if line := offerOnce(t, s, st, "e2e.test", withHeaders(newArticle(id, "e2e.test", "self", "body"), "Supersedes: "+id), false); !strings.HasPrefix(line, "235") {
			t.Errorf("the article superseding itself: %q, want 235", line)
		}
		if ov := longOverLines(t, s, "e2e.test", 1, 100); len(ov) != 1 || !strings.Contains(ov[0], id) {
			t.Errorf("OVER of e2e.test: %q, want the article", ov)
		}
		// the decision is in the detail log (#535 r4 check N2)
		if n := strings.Count(generalLog(s), "- "+id+" supersedes itself, not run"); n != 1 {
			t.Errorf("general.log has %d \"- <msgid> supersedes itself, not run\" lines, want 1", n)
		}
	})
}
