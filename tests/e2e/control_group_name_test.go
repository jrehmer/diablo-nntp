package e2e

// The group a reader files a control message under: "control." and the leading letters of the
// command, as the feeder names the group it adds to the article's list. Before, dreaderd took
// the value of Control: up to its first space or TAB, and a comma in it named another group.
// POST takes a Control: or Also-Control: header as a cancel only when "cancel" is a whole word
// (D-384). The feeder and the reader find the command wherever it starts: after a fold, a CR or
// a long run of blanks.

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// ctlgLetters is a command of 70 letters: the group has the first 63.
var ctlgLetters = strings.Repeat("abcdefg", 10)

// ctlgGroups are the groups of the feeder and of the reader.
var ctlgGroups = []string{"e2e.test", "e2e.other", "e2e.closed", "control", "control.cancel",
	"control.Cancel", "control.newgroup", "control." + ctlgLetters[:63]}

// ctlgListed returns the groups that list id at the reader, once there is one, or nil when
// there is none within 10 s.
func ctlgListed(t *testing.T, r *Site, id string) []string {
	t.Helper()
	c := r.Reader(t)
	defer c.Close()
	var in []string
	hdotEventually(10, func() bool {
		in = nil
		for _, g := range ctlgGroups {
			if ids, _ := readerIds(t, c, g); hasString(ids, id) {
				in = append(in, g)
			}
		}
		return in != nil
	})
	return in
}

// TestControlGroupName: a control message that goes from a peer over the feeder to the reader is
// listed there in one group, control.<leading letters of the command>, and that is the group
// the feeder has added (its Xref: names it, next to e2e.test of Newsgroups:). The command
// counts in any letter case, the group is in small letters. Controls: a plain cancel and a
// newgroup.
func TestControlGroupName(t *testing.T) {
	feeder := NewSite(t, SiteOptions{
		Config: map[string]string{"active": "on", "xrefhost": PathHost},
		Newsfeeds: GlobalLabel + `label peer
    inhost ` + PeerIP + `
    alias e2e.peer
    addgroup *
end
label reader
    inhost 127.0.0.1
    hostname 127.0.0.1
    alias dummy
    addgroup *
end
`,
		Setup: func(tb testing.TB, s *Site) {
			s.WriteFile(tb, "dactive.kp", "")
			for _, g := range ctlgGroups {
				s.Run(tb, "dgrpctl", "-s", "newgroup", g, "y")
			}
		}})
	r := NewReaderSite(t, ReaderOptions{SpoolAddr: feeder.Addr, Groups: ctlgGroups})
	r.Run(t, "dgrpctl", "newgroup", "e2e.closed", "n")
	_, port, _ := net.SplitHostPort(r.Addr)
	for _, tc := range []struct{ name, value, want string }{
		{"control-cancel", "cancel <none@e2e.test>", "control.cancel"},
		{"capitals", "Cancel <none@e2e.test>", "control.cancel"},
		{"control-newgroup", "newgroup e2e.new", "control.newgroup"},
		{"control-tab", "\tcancel\t<none@e2e.test>", "control.cancel"},
		{"comma-status-n", "cancel,e2e.closed <none@e2e.test>", "control.cancel"},
		{"comma-other", "cancel,e2e.other <none@e2e.test>", "control.cancel"},
		{"commas", "cancel,,e2e.other,e2e.closed,control.newgroup <none@e2e.test>", "control.cancel"},
		{"newgroup-comma", "newgroup,e2e.other e2e.new", "control.newgroup"},
		{"digit", "cancel2 <none@e2e.test>", "control.cancel"},
		{"dot", "cancel.e2e <none@e2e.test>", "control.cancel"},
		{"70-letters", ctlgLetters + " x", "control." + ctlgLetters[:63]},
		{"fold", "\r\n newgroup e2e.new", "control.newgroup"},
		{"two-folds", "\r\n \t\r\n\tcancel <none@e2e.test>", "control.cancel"},
		{"fold-ends-it", "cancel\r\n newgroup e2e.new", "control.cancel"},
		{"second-header-folded", "cancel <none@e2e.test>\r\nControl:\r\n newgroup e2e.new", "control.newgroup"},
		// the feeder's input buffer (splitDataMaxes) ends inside the 70 letters
		{"70-letters-in-pieces", strings.Repeat(" ", os.Getpagesize()-100) + ctlgLetters + " x", "control." + ctlgLetters[:63]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			head, body := splitArticle(newArticle(id, "e2e.test", "control group", "body"))
			p := feeder.Peer(t)
			defer p.Close()
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(slices.Concat(head, []string{"Control: " + tc.value, ""}, body)))
			p.ExpectStatus(235, "IHAVE with Control: "+tc.value)
			p.ExpectCmd(221, "HEAD %s", id)
			xref := headerValue(p.ReadDotLines(), "Xref")
			if !strings.Contains(xref, " "+tc.want+":") {
				t.Errorf("Xref at the feeder: %q, want %s in it", xref, tc.want)
			}
			feeder.waitQueue(t, "reader", 1)
			feeder.Run(t, "dnewslink", "-b", "reader", "-h", "127.0.0.1", "-P", port, "-B", PeerIP)
			if in := ctlgListed(t, r, id); !slices.Equal(in, []string{tc.want}) {
				t.Errorf("Control: %s: the reader lists the article in %q, want %s alone", tc.value, in, tc.want)
			}
		})
	}
}

// TestControlCommandFolded: a newgroup whose command is not at the start of the Control: line: it
// is on the continuation line, a CR comes before it or in it, or so many blanks that it lies past
// the feeder's input buffer; or it has capital letters. The feeder reads the command as the reader
// behind it does, with wireformat off and on: a label with "filter control.newgroup" refuses the
// article (439), so the reader never gets it (when it is taken, the test says whether the reader
// made the group); without the filter the feeder's Xref: names control.newgroup, the reader lists
// the article there and makes the group, and dnewslink sends the body of the message in a
// header-only feed too. Control: a plain Control: line.
func TestControlCommandFolded(t *testing.T) {
	for _, site := range []struct{ name, wf, filter string }{
		{"wireformat-off", "off", ""},
		{"wireformat-on", "on", ""},
		{"wireformat-off-filter", "off", "    filter control.newgroup\n"},
		{"wireformat-on-filter", "on", "    filter control.newgroup\n"},
	} {
		t.Run(site.name, func(t *testing.T) {
			r, feeder := hdotChain(t, hdotFeeds(site.filter),
				map[string]string{"wireformat": site.wf, "active": "on", "xrefhost": PathHost}, "",
				map[string]string{"dcontrol.ctl": cgLogLine + "newgroup:*:e2e.*:doit\n"})
			for _, tc := range []struct{ name, value string }{
				{"control-plain", " newgroup "},
				{"fold", "\r\n newgroup "},
				{"cr-before", " \rnewgroup "},
				{"cr-inside", " new\rgroup "},
				{"blanks", strings.Repeat(" ", os.Getpagesize()) + "newgroup "},
				{"capitals", " NewGroup "},
			} {
				t.Run(tc.name, func(t *testing.T) {
					id, group := msgID(t), "e2e.via-"+tc.name
					code, line := feedTakethis(t, feeder, id, crlfHead(id, "control command")+
						"Control:"+tc.value+group+"\r\n\r\nbody\r\n.\r\n")
					if site.filter != "" {
						if code != 439 || !strings.HasSuffix(line, " GroupFilter") {
							t.Errorf("TAKETHIS: %q, want 439 ... GroupFilter", line)
						}
						if code != 239 {
							return
						}
						hdotToReader(t, r, feeder) // taken: what comes of it
						if hdotEventually(10, func() bool { return cgActive(t, r)[group] != "" }) {
							t.Errorf("the reader has made the group %s", group)
						}
						return
					}
					if code != 239 {
						t.Fatalf("TAKETHIS: %q, want 239", line)
					}
					head, _ := splitArticle(blockLines([]byte(hdotAsk(t, feeder, "ARTICLE", id))))
					if xref := headerValue(head, "Xref"); !strings.Contains(xref, " control.newgroup:") {
						t.Errorf("Xref at the feeder: %q, want control.newgroup in it", xref)
					}
					feeder.WriteFile(t, "dqueue/copy", strings.Join(feeder.waitQueue(t, "reader", 1), "\n")+"\n")
					fp := newFramingPeer(t)
					feeder.TryRun("dnewslink", "-b", "copy", "-h", "127.0.0.1", "-P", strconv.Itoa(fp.Port()), "-t", "10", "-H")
					testkit.WaitFor(t, 10*time.Second, "the peer's connections to end", func() bool {
						fp.mu.Lock()
						defer fp.mu.Unlock()
						return fp.ended == fp.Accepted()
					})
					if _, arts, other := fp.result(); len(arts) != 1 || len(other) != 0 {
						t.Errorf("header-only feed: the peer read %d articles and %d other lines, want one article", len(arts), len(other))
					} else if _, body := splitArticle(blockLines(arts[0].raw)); !slices.Equal(body, []string{"body"}) {
						t.Errorf("header-only feed: the body of the control message is %q, want it sent", body)
					}
					hdotToReader(t, r, feeder)
					if !hdotEventually(10, func() bool { return cgActive(t, r)[group] != "" }) {
						t.Errorf("the reader has not made the group %s", group)
					}
					c := r.Reader(t)
					defer c.Close()
					if !hdotListed(t, c, "control.newgroup", id) || hdotListed(t, c, "e2e.test", id) {
						t.Errorf("the reader does not list the article in control.newgroup alone")
					}
				})
			}
		})
	}
}

// TestControlCommandLongList: the group of a control message has room behind the longest Newsgroups:
// list the feeder takes (D-368), also when its command is on the continuation line. With "filter
// control.*" on the peer's label, wireformat off and on, a newgroup is refused for its group
// (GroupFilter) with a list of 16364 bytes, of 16365 (from there on control.newgroup does not fit
// in the 16384 bytes the list is limited to) and with the longest one, and with one byte more for
// its list (NoNewsgroups). Control: the same lists without a Control: header, taken up to the
// longest one.
func TestControlCommandLongList(t *testing.T) {
	for _, wf := range []string{"off", "on"} {
		s := NewSite(t, SiteOptions{Newsfeeds: hdotFeeds("    filter control.*\n"), Config: map[string]string{"wireformat": wf}})
		p := s.Peer(t)
		for _, n := range []int{16364, 16365, ngLimitMax, ngLimitMax + 1} {
			ng := ngLimitFold(ngLimitList(t, n, "e2e.test", "e2e.other", false))
			for _, c := range []struct {
				name   string
				header []string
			}{
				{"no control message", nil},
				{"control message", []string{"Control: newgroup e2e.new"}},
				{"folded control message", []string{"Control:", " newgroup e2e.new"}},
			} {
				code, reason := "235", ""
				if c.header != nil {
					code, reason = "437", " GroupFilter"
				}
				if n > ngLimitMax {
					code, reason = "437", " NoNewsgroups"
				}
				id := msgID(t)
				ngLimitReply(t, fmt.Sprintf("wireformat %s, %s, list of %d bytes", wf, c.name, n),
					ngOffer(t, p, id, foldedArticle(id, ng, c.header...)), code, reason)
			}
		}
		p.ExpectCmd(205, "QUIT")
	}
}

// TestControlGroupNameNoLetters: a Control: value that starts with no letter gives the group
// "control", whatever else is in it.
func TestControlGroupNameNoLetters(t *testing.T) {
	st, spool := spoolStore(t)
	r := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: ctlgGroups})
	for _, value := range []string{"1,e2e.other x", ",e2e.other x"} {
		id := msgID(t)
		head, body := splitArticle(newArticle(id, "e2e.test", "control group", "body"))
		feedReader(t, r, st, "e2e.test", slices.Concat(head, []string{"Control: " + value, ""}, body))
		if in := ctlgListed(t, r, id); !slices.Equal(in, []string{"control"}) {
			t.Errorf("Control: %s: the article is listed in %q, want control alone", value, in)
		}
	}
}

// ctlgAccess is a reader that may post to e2e.test, with controlpost as given.
func ctlgAccess(controlpost string) string {
	return `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef testonly
    group e2e.test
end
readerdef rp
    read yes
    post yes
    postgroups testonly
    controlpost ` + controlpost + `
end
readerdef feed
    feed yes
end
access 127.0.0.1 rp
access ` + PeerIP + ` feed
`
}

// TestPostControlCancelWord (D-384): with "controlpost no" a post is taken as a cancel only when
// the word "cancel" ends there (a space, a TAB, the end of the line or a fold, not a CR inside the
// line); any other command gets 441 and does not reach the post server. With "controlpost yes" all are taken.
func TestPostControlCancelWord(t *testing.T) {
	for _, cp := range []string{"no", "yes"} {
		t.Run("controlpost-"+cp, func(t *testing.T) {
			var mu sync.Mutex
			got := map[string]bool{}
			post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
				OnArticle: func(id string, wire []string) {
					mu.Lock()
					defer mu.Unlock()
					got[id] = true
				},
			})})
			_, spool := spoolStore(t)
			r := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: ctlgAccess(cp)})
			for _, tc := range []struct {
				name   string
				header []string
				cancel bool // a cancel: taken without the controlpost right
			}{
				{"control-cancel", []string{"Control: cancel <none@e2e.test>"}, true},
				{"control-case", []string{"control: CANCEL <none@e2e.test>"}, true},
				{"control-tab", []string{"Control: cancel\t<none@e2e.test>"}, true},
				{"control-fold", []string{"Control: cancel", " <none@e2e.test>"}, true},
				{"control-also", []string{"Also-Control: cancel <none@e2e.test>"}, true},
				{"control-newgroup", []string{"Control: newgroup e2e.new"}, false},
				{"control-also-newgroup", []string{"Also-Control: newgroup e2e.new"}, false},
				{"cancelx", []string{"Control: cancelx <none@e2e.test>"}, false},
				{"comma", []string{"Control: cancel,e2e.other <none@e2e.test>"}, false},
				{"no-space", []string{"Control: cancel<none@e2e.test>"}, false},
				{"also-cancelx", []string{"Also-Control: cancelx <none@e2e.test>"}, false},
				// the feeder and dreaderd leave out a CR inside a line and read "cancelx"
				{"cr-x", []string{"Control: cancel\rx <none@e2e.test>"}, false},
				{"also-cr-x", []string{"Also-Control: cancel\rx <none@e2e.test>"}, false},
				{"cr-space", []string{"Control: cancel\r <none@e2e.test>"}, false},
				{"also-tab", []string{"Also-Control: cancel\t<none@e2e.test>"}, true},
				{"also-fold", []string{"Also-Control: cancel", " <none@e2e.test>"}, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					id := msgID(t)
					c := r.Reader(t)
					defer c.Close()
					c.ExpectCmd(340, "POST")
					c.MustSend(client.Stuff(slices.Concat([]string{"From: Poster <poster@example.invalid>",
						"Newsgroups: e2e.test", "Subject: control word", "Message-ID: " + id}, tc.header, []string{"", "body"})))
					_, line, err := c.ReadStatus()
					if err != nil {
						t.Fatal(err)
					}
					want := "441 Illegal \"Control\" message rejected"
					if tc.cancel || cp == "yes" {
						want = "240"
					}
					if !strings.HasPrefix(line, want) {
						t.Errorf("POST with %q: %q, want %s", tc.header, line, want)
					}
					mu.Lock()
					defer mu.Unlock()
					if got[id] != strings.HasPrefix(line, "240") {
						t.Errorf("POST with %q: %q, but at the post server: %v", tc.header, line, got[id])
					}
				})
			}
		})
	}
}
