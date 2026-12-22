package e2e

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// What the definitions and access lines of dreader.access give a client, above all when a line
// is not quite right: no client may get more than the file says, and the log names the line.
// 127.0.0.1 is the client that every file here serves; PeerIP is the one in question.

// accessRulesStart starts a reader with access as its dreader.access, which serves 127.0.0.1,
// and waits until 127.0.0.1 is served or the log says that the file is not installed. It tells
// which.
func accessRulesStart(t *testing.T, o ReaderOptions) (s *Site, installed bool) {
	t.Helper()
	o.NoStart = true
	if o.Spool == nil {
		o.SpoolAddr = "127.0.0.1:1"
	}
	s = NewReaderSite(t, o)
	startReaderNoWait(t, s)
	testkit.WaitFor(t, testkit.Deadline(), "a greeting for 127.0.0.1 or a refused dreader.access", func() bool {
		if logLines(s, "Errors in dreader.access file - not updating") > 0 {
			return true
		}
		installed = served(readerGreeting(s.Addr))
		return installed
	})
	return s, installed
}

// greetingFrom returns the first line that dreaderd sends a client from ip.
func greetingFrom(t *testing.T, s *Site, ip string) string {
	t.Helper()
	nc, _, line, err := rawDialFrom(t, s.Addr, ip, testkit.Deadline())
	if err != nil {
		t.Fatalf("greeting for %s: %q %v", ip, line, err)
	}
	nc.Close()
	return line
}

// wantAccessLog waits for a log line with all of subs.
func wantAccessLog(t *testing.T, s *Site, subs ...string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); logLines(s, subs...) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("no log line with %q", subs)
			return
		}
	}
}

// accessLineNumber is the number of the line of access that is line.
func accessLineNumber(t *testing.T, access, line string) int {
	t.Helper()
	n := slices.Index(strings.Split(access, "\n"), line)
	if n < 0 {
		t.Fatalf("no line %q in\n%s", line, access)
	}
	return n + 1
}

const accessRulesHead = "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
	"readerdef rp\n    read yes\n    post yes\nend\n"

// authNameAccess: PeerIP is for the readerdef members, who have to log in as u: def is the line
// that starts their authdef, auth the one that names it.
func authNameAccess(def, auth string) string {
	return accessRulesHead + "readerdef members\n    read yes\n    post yes\n" + auth + "\nend\n" +
		def + "\n    user u\n    pass p\nend\naccess 127.0.0.1 rp\naccess " + PeerIP + " members\n"
}

// wantLoginNeeded checks that a client from PeerIP gets nothing before it logs in as u.
func wantLoginNeeded(t *testing.T, s *Site, when string) {
	t.Helper()
	c := s.dialFrom(t, PeerIP)
	defer c.Close()
	for _, cmd := range []string{"GROUP e2e.test", "LIST ACTIVE", "POST"} {
		if code, line := c.Cmd("%s", cmd); code != 480 {
			t.Errorf("%s: %s without a login: %q, want 480", when, cmd, line)
			return // a list or a post may be under way
		}
	}
	c.ExpectCmd(381, "AUTHINFO USER u")
	c.ExpectCmd(281, "AUTHINFO PASS p")
	c.ExpectCmd(211, "GROUP e2e.test")
}

// TestAccessAuthNotDefined (D-512): a readerdef whose auth names no authdef makes dreader.access
// invalid: the log names the readerdef, its line and the name, and the file is not installed.
// It was installed without a word, and the clients of the readerdef needed no login. A blank
// after the name of the authdef, where it is defined or used, is not part of the name.
func TestAccessAuthNotDefined(t *testing.T) {
	for _, c := range []struct{ name, def, auth, refused string }{
		{"defined", "authdef staff", "    auth staff", ""},
		{"blank after auth", "authdef staff", "    auth staff ", ""},
		{"blank after authdef", "authdef staff \t", "    auth staff", ""},
		{"not defined", "authdef staff", "    auth staffx", "staffx"},
		{"note after auth", "authdef staff", "    auth staff # members", "staff # members"},
	} {
		t.Run(c.name, func(t *testing.T) {
			access := authNameAccess(c.def, c.auth)
			s, installed := accessRulesStart(t, ReaderOptions{Access: access})
			if c.refused == "" && !installed {
				t.Fatalf("dreader.access is not installed:\n%s", generalLog(s))
			}
			if installed {
				wantLoginNeeded(t, s, "first start")
				if c.refused != "" {
					t.Errorf("dreader.access is installed with %q", strings.TrimSpace(c.auth))
				}
				return
			}
			wantAccessLog(t, s, fmt.Sprintf("dreader.access: readerdef members (line %d): auth %s is not an authdef",
				accessLineNumber(t, access, "readerdef members"), c.refused))
			for _, ip := range []string{"127.0.0.1", PeerIP} {
				if g := greetingFrom(t, s, ip); !strings.HasPrefix(g, "502 ") {
					t.Errorf("greeting for %s with no access rules: %q, want 502", ip, g)
				}
			}
		})
	}
}

// TestAccessAuthNotDefinedReload (D-512): the authdef goes away while dreaderd runs: the rules in
// use stay, and the members still have to log in.
func TestAccessAuthNotDefinedReload(t *testing.T) {
	s, _ := accessRulesStart(t, ReaderOptions{Access: authNameAccess("authdef staff", "    auth staff")})
	wantLoginNeeded(t, s, "before the change")
	renameAccess(t, s, authNameAccess("authdef crew", "    auth staff"))
	open := false
	testkit.WaitFor(t, testkit.Deadline(), "the changed dreader.access to be judged", func() bool {
		c := s.dialFrom(t, PeerIP)
		defer c.Close()
		code, _ := c.Cmd("GROUP e2e.test")
		open = code == 211
		return open || logLines(s, "auth staff is not an authdef") > 0
	})
	if open {
		t.Fatal("GROUP e2e.test without a login: 211 after the authdef of the readerdef is gone, want 480")
	}
	wantLoginNeeded(t, s, "after the change")
	if g := greetingFrom(t, s, "127.0.0.1"); !strings.HasPrefix(g, "200 ") {
		t.Errorf("greeting for 127.0.0.1 after the change: %q, want 200", g)
	}
}

// groupsFrom returns the groups that LIST ACTIVE gives a client from ip, and those of e2e.test and
// e2e.other that it can select.
func groupsFrom(t *testing.T, s *Site, ip string) (listed, selected []string) {
	t.Helper()
	c := s.dialFrom(t, ip)
	defer c.Close()
	c.ExpectCmd(215, "LIST ACTIVE")
	listed = activeNames(c.ReadDotLines())
	for _, g := range []string{"e2e.other", "e2e.test"} {
		if code, line := c.Cmd("GROUP %s", g); code == 211 {
			selected = append(selected, g)
		} else if code != 411 {
			t.Errorf("GROUP %s from %s: %q, want 211 or 411", g, ip, line)
		}
	}
	return listed, selected
}

func wantGroupsFrom(t *testing.T, s *Site, ip string, want ...string) {
	t.Helper()
	listed, selected := groupsFrom(t, s, ip)
	if !slices.Equal(listed, want) || !slices.Equal(selected, want) {
		t.Errorf("client %s: LIST ACTIVE gives %q, GROUP selects %q, want %q for both", ip, listed, selected, want)
	}
}

// TestAccessGroupdefDefault (D-513): a groupdef DEFAULT takes the place of the built-in list of
// every group, for a readerdef without a groups line and one that names it. It had no effect. Of
// two of them the first one counts, as for the other names; a list with another name and the
// built-in one (without a groupdef DEFAULT) stay as they were.
func TestAccessGroupdefDefault(t *testing.T) {
	const testOnly = "groupdef DEFAULT\n    group e2e.test\nend\n"
	const all = "groupdef all\n    group *\nend\n"
	for _, c := range []struct {
		name, defs, groups string
		want               []string
	}{
		{"no groups line", testOnly + all, "", []string{"e2e.test"}},
		{"groups DEFAULT", all + testOnly, "    groups DEFAULT\n", []string{"e2e.test"}},
		{"the first of two", testOnly + "groupdef DEFAULT\n    group *\nend\n", "", []string{"e2e.test"}},
		{"another list", testOnly + all, "    groups all\n", []string{"e2e.other", "e2e.test"}},
		{"built-in", all, "", []string{"e2e.other", "e2e.test"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, installed := accessRulesStart(t, ReaderOptions{Access: accessRulesHead + c.defs +
				"readerdef lim\n    read yes\n" + c.groups + "end\naccess 127.0.0.1 rp\naccess " + PeerIP + " lim\n"})
			if !installed {
				t.Fatalf("dreader.access is not installed:\n%s", generalLog(s))
			}
			wantGroupsFrom(t, s, PeerIP, c.want...)
		})
	}
}

// TestAccessGroupdefEmpty (D-514): a groupdef without a group line allows no group, for reading,
// listing and posting, and the log names it and its line. It allowed every group.
func TestAccessGroupdefEmpty(t *testing.T) {
	for _, c := range []struct{ name, line string }{
		{"no group line", ""},
		{"commented out", "#    group e2e.other\n"},
		{"only !*", "    group !*\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			post, posted := newPeer(t, &fakeserver.PeerOptions{})
			access := accessRulesHead + "groupdef nothing\n" + c.line + "end\n" +
				"readerdef noread\n    read yes\n    groups nothing\nend\n" +
				"readerdef nopost\n    read yes\n    post yes\n    postgroups nothing\nend\n" +
				"access 127.0.0.1 nopost\naccess " + PeerIP + " noread\n"
			s, installed := accessRulesStart(t, ReaderOptions{Post: post, Access: access})
			if !installed {
				t.Fatalf("dreader.access is not installed:\n%s", generalLog(s))
			}
			wantGroupsFrom(t, s, PeerIP)
			wantGroupsFrom(t, s, "127.0.0.1", "e2e.other", "e2e.test")
			r := s.Reader(t)
			r.ExpectCmd(340, "POST")
			r.MustSend(client.Stuff([]string{"From: poster@example.invalid", "Newsgroups: e2e.test", "Subject: x",
				"Message-ID: " + msgID(t), "", "body"}))
			if code, line, err := r.ReadStatus(); err != nil || code != 441 {
				t.Errorf("POST with postgroups nothing: %q %v, want 441; the outgoing server got %d article(s)", line, err, len(posted.list()))
			}
			if !strings.Contains(c.line, "!*") {
				wantAccessLog(t, s, fmt.Sprintf("dreader.access: groupdef nothing (line %d) has no group line",
					accessLineNumber(t, access, "groupdef nothing")))
			}
		})
	}
}

// TestAccessGroupPatternBlank (D-515): white space, or a note after white space, is not part of
// a group pattern: a list with such a line still leaves the group out. The pattern was kept as
// it stands and matched no group, so the group could be listed and read. White space after the
// name of a groupdef or readerdef is not part of the name either.
func TestAccessGroupPatternBlank(t *testing.T) {
	for _, c := range []struct{ name, def, pattern, rd string }{
		{"nothing after it", "most", "!e2e.oth*", "lim"},
		{"blank", "most", "!e2e.oth* ", "lim"},
		{"tabs", "most", "!e2e.oth*\t\t", "lim"},
		{"CR", "most", "!e2e.oth*\r", "lim"},
		{"note", "most", "!e2e.oth*  # not for readers", "lim"},
		{"whole name", "most", "!e2e.other ", "lim"},
		{"blank after the names", "most ", "!e2e.other", "lim\t"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, installed := accessRulesStart(t, ReaderOptions{Access: accessRulesHead + "groupdef " + c.def + "\n    group *\n    group " +
				c.pattern + "\nend\nreaderdef " + c.rd + "\n    read yes\n    groups most\nend\n" +
				"access 127.0.0.1 rp\naccess " + PeerIP + " lim\n"})
			if !installed {
				t.Fatalf("dreader.access is not installed:\n%s", generalLog(s))
			}
			if g := greetingFrom(t, s, PeerIP); !strings.HasPrefix(g, "201 ") {
				t.Fatalf("greeting for %s: %q, want 201", PeerIP, g)
			}
			wantGroupsFrom(t, s, PeerIP, "e2e.test")
		})
	}
}

// accessLineSite starts a reader whose readerdefs are rp (200), ro (201) and none (502), with
// the lines given; 127.0.0.1 is served by a last line that ends the search.
func accessLineSite(t *testing.T, lines string) (*Site, string) {
	t.Helper()
	access := accessRulesHead + "readerdef ro\n    read yes\nend\nreaderdef none\nend\n" +
		"access 127.0.0.1 |rp\n" + lines
	s, installed := accessRulesStart(t, ReaderOptions{Access: access})
	if !installed {
		t.Fatalf("dreader.access is not installed:\n%s", generalLog(s))
	}
	return s, access
}

// TestAccessPatternList (D-516): white space next to a comma belongs to the list of host
// patterns: every pattern gets the readerdef. The first word after "pattern, " was taken for the
// readerdef, nothing was logged, and its clients kept the rights of the line before. An ident user
// counts for its own pattern only, and an empty one stands for any user.
func TestAccessPatternList(t *testing.T) {
	const wide = "access 127.0.0.0/8 rp\n"
	for _, c := range []struct{ name, lines, want string }{
		{"no blank", wide + "access 192.0.2.1," + PeerIP + " none\n", "502 "},
		{"blank after the comma", wide + "access 192.0.2.1, " + PeerIP + " none\n", "502 "},
		{"blank before the comma", wide + "access 192.0.2.1 ," + PeerIP + " none\n", "502 "},
		{"blanks and a tab", wide + "access 192.0.2.1 , 192.0.2.2,\t" + PeerIP + "\tnone # note\n", "502 "},
		{"the first of the list", "access " + PeerIP + ", 192.0.2.1 ro\n", "201 "},
		{"stop mark", "access 192.0.2.1, " + PeerIP + " |none\n" + wide, "502 "},
		{"comma, readerdef", wide + "access " + PeerIP + ", none\n", "502 "},
		{"other's ident user", wide + "access joe@192.0.2.1," + PeerIP + " none\n", "502 "},
		{"empty ident user", wide + "access @" + PeerIP + " none\n", "502 "},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := accessLineSite(t, c.lines)
			if g := greetingFrom(t, s, PeerIP); !strings.HasPrefix(g, c.want) {
				t.Errorf("greeting for %s with %q: %q, want %q", PeerIP, c.lines, g, c.want)
			}
			if n := logLines(s, "dreader.access: ", "in line"); n != 0 {
				t.Errorf("%d complaints in the log about a good line, want none", n)
			}
		})
	}
}

// TestAccessLineUnusable (D-516): the clients of an access line that has no readerdef, or a name
// or a host pattern that is too long, get the readerdef DEFAULT (no rights unless the file
// defines it), and the log names the line. It was logged and left out, so they kept the rights
// of the line before. A readerdef that is not defined gave the readerdef DEFAULT without a word;
// it is logged now, and so is text after the readerdef.
func TestAccessLineUnusable(t *testing.T) {
	const def = "readerdef DEFAULT\n    read yes\nend\n"
	long := PeerIP + strings.Repeat("*", 100-len(PeerIP))
	for _, c := range []struct{ name, line, want, wantDefault, log string }{
		{"no readerdef", "access " + PeerIP, "502 ", "201 ", "Invalid readerdef for access " + PeerIP + " in line %d"},
		{"only a stop mark", "access " + PeerIP + " |", "502 ", "201 ", "Invalid readerdef for access " + PeerIP + " in line %d"},
		{"list without readerdef", "access 192.0.2.1 ," + PeerIP, "502 ", "201 ", "Invalid readerdef for access 192.0.2.1," + PeerIP + " in line %d"},
		{"long readerdef", "access " + PeerIP + " " + strings.Repeat("n", 128), "502 ", "201 ", "Invalid readerdef for access " + PeerIP + " in line %d"},
		{"long pattern", "access " + long + " ro", "502 ", "201 ", "Bad length for access " + long + " in line %d"},
		{"unknown readerdef", "access " + PeerIP + " nosuch", "502 ", "201 ", "access in line %d: nosuch is not a readerdef"},
		{"text after it", "access " + PeerIP + " none 192.0.2.1", "502 ", "502 ", "Text after the readerdef none ignored in line %d"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, d := range []struct{ defs, want string }{{"", c.want}, {def, c.wantDefault}} {
				s, access := accessLineSite(t, d.defs+"access 127.0.0.0/8 rp\n"+c.line+"\n")
				if g := greetingFrom(t, s, PeerIP); !strings.HasPrefix(g, d.want) {
					t.Errorf("greeting for %s after a line that lets it read and post, and then %.60q: %q, want %q", PeerIP, c.line, g, d.want)
				}
				wantAccessLog(t, s, fmt.Sprintf(c.log, accessLineNumber(t, access, c.line)))
			}
		})
	}
}

// needIPv6Loopback skips where the servers of the tests cannot be on ::1.
func needIPv6Loopback(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback address: %v", err)
	}
	l.Close()
	if !hasNonLoopbackIPv6() {
		t.Skip("no IPv6 address outside loopback (some resolvers then do not take ::1)")
	}
}

// TestAccessIPv6Capitals (D-517): the letters of an IPv6 pattern on an access line may be
// capitals, as RFC 4291 writes them: ::A/124 holds ::1, the client here. Such a pattern was
// taken for a host name, and the line had no effect. The same for the interface of a vserverdef,
// which was left out with a log line.
func TestAccessIPv6Capitals(t *testing.T) {
	needIPv6Loopback(t)
	const ro = accessRulesHead + "readerdef ro\n    read yes\nend\naccess ::/0 rp\naccess "
	for _, c := range []struct{ name, access, want string }{
		{"small", ro + "::a/124 ro\n", "201 "},
		{"capital", ro + "::A/124 ro\n", "201 "},
		{"interface", accessRulesHead + "vserverdef six\n    hostname six.example\n    interface ::A/124\nend\naccess ::/0 rp\n", "200 six.example "},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := d403Reader(t, "::1", c.access)
			if g := greetingFrom(t, s, "::1"); !strings.HasPrefix(g, c.want) {
				t.Errorf("greeting for ::1: %q, want %q", g, c.want)
			}
		})
	}
}

// TestFeederInhostIPv6Capitals (D-517): the same for the inhost line of a dnewsfeeds label: the
// peer was refused.
func TestFeederInhostIPv6Capitals(t *testing.T) {
	needIPv6Loopback(t)
	for _, pattern := range []string{"::a/124", "::A/124"} {
		t.Run(pattern[2:3], func(t *testing.T) {
			s, _ := d403Feeder(t, "::1", GlobalLabel+"label six\n    inhost "+pattern+"\n    addgroup *\nend\n")
			if g := greetingFrom(t, s, "::1"); !strings.HasPrefix(g, "200 ") {
				t.Errorf("inhost %s: greeting for ::1: %q, want 200", pattern, g)
			}
		})
	}
}

// TestAccessStopOtherRealm (D-518): "|" before the readerdef ends the search only when the auth
// of the line matches too: a user of another realm logs in through a later line. The search
// ended at the first line whose pattern matched, and the right password got 481. A wrong password,
// a user of no realm and a user who is only in the list of the other realm are refused, and
// a login that matches the "|" line still ends the search.
func TestAccessStopOtherRealm(t *testing.T) {
	for _, c := range []struct{ name, first, second, last string }{ // short names: they are in the path of a socket
		{"none", "a", "b", ""},
		{"both", "|a", "|b", ""},
		{"swapped", "|b", "|a", ""},
		{"first", "|a", "b", ""},
		{"no login", "|a", "|b", "open"}, // then a line that needs no login
	} {
		for file, own := range map[string]bool{"main": false, "own": true} { // own: in an accessfile
			t.Run(c.name+" "+file, func(t *testing.T) {
				s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Files: map[string]string{
					"users.a": "alice:pwa\nboth:pwa\n", "users.b": "bob:pwb\nboth:pwb\n"}})
				defs, lines := "readerdef open\n    read yes\nend\n", ""
				for _, r := range []string{"a", "b"} {
					defs += "authdef " + r + "\n    file " + filepath.Join(s.Dir, "users."+r) + "\n    realm " + r + ".example\nend\n" +
						"readerdef " + r + "\n    read yes\n    auth " + r + "\nend\n"
				}
				lines = "access 127.0.0.1 " + c.first + "\naccess 127.0.0.1 " + c.second + "\n"
				if c.last != "" {
					lines += "access 127.0.0.1 " + c.last + "\n"
				}
				head := "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n"
				if own {
					head += "vserverdef own\n    interface 127.0.0.1\n    accessfile %s/access.own\nend\n"
					s.WriteFile(t, "access.own", lines)
					lines = "access 127.0.0.1 open\n"
				}
				s.WriteFile(t, "dreader.access", head+defs+lines)
				restartReader(t, s)
				for _, u := range []struct {
					user, pass string
					want       int
				}{
					{"alice@a.example", "pwa", 281}, {"bob@b.example", "pwb", 281},
					{"both@a.example", "pwa", 281}, {"both@b.example", "pwb", 281},
					{"both@a.example", "pwb", 481}, {"bob@b.example", "wrong", 481},
					{"alice@b.example", "pwa", 481}, {"alice@c.example", "pwa", 481}, {"alice", "pwa", 481},
				} {
					r := s.Reader(t)
					r.ExpectCmd(381, "AUTHINFO USER %s", u.user)
					if code, line := r.Cmd("AUTHINFO PASS %s", u.pass); code != u.want {
						t.Errorf("%s with the password %s: %q, want %d", u.user, u.pass, line, u.want)
					} else if code == 281 {
						r.ExpectCmd(211, "GROUP e2e.test")
					}
					r.Close()
				}
			})
		}
	}
}
