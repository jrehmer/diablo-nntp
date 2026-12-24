package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// A dreader.access that lets nobody in, because it has no access line (D-567): an editor that saves
// it in place leaves it empty for a moment, and dreaderd can read it then.

const noAccessLine = "dreader.access: no access line"

// TestAccessNoLineNoStart (D-567): such a file is an error, and dreaderd does not start with it. It
// started, and refused every client. A vserverdef needs an interface for its accessfile to count.
func TestAccessNoLineNoStart(t *testing.T) {
	for _, c := range []struct{ name, access string }{
		{"empty", ""},
		{"comments and definitions", "# access * rp\n\n" + accessRulesHead},
		{"interface without accessfile", accessRulesHead + "vserverdef v\n    interface 127.0.0.1\nend\n"},
		{"accessfile without interface", accessRulesHead + "vserverdef v\n    accessfile %s/access.own\nend\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true,
				Files: map[string]string{"access.own": "access * rp\n"}})
			s.WriteFile(t, "dreader.access", c.access)
			wantNoStart(t, s, nil, noAccessLine)
		})
	}
}

// TestAccessNoLineAccessFile (D-567): without an access line in dreader.access the accessfile of a
// vserverdef still lets the clients of its interface in, so that file is no error, at the start and
// at a reload (passes on main too).
func TestAccessNoLineAccessFile(t *testing.T) {
	access := vserverAccessDefs("    accessfile %s/access.own\n")
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: access,
		Files: map[string]string{"access.own": "access * ro\n"}})
	wantVserverGreeting(t, s, "201 own.example ", "start")
	replaceAccessAt(t, s, strings.Replace(access, "own.example", "new.example", 1), time.Now().Add(-10*time.Second))
	testkit.WaitFor(t, testkit.Deadline(), "the rules of the changed file", func() bool {
		return strings.HasPrefix(readerGreeting(s.Addr), "201 new.example ")
	})
}

// TestAccessNoLineKeepsRules (D-567): a running dreaderd that finds dreader.access empty, and then
// with an error in it, goes on with the rules it has. It took the empty file, refused the one with
// the error, and then every client. The files are put in place whole and are 10 seconds old and more,
// so that dreaderd does not wait 5 seconds before it reads the next one.
func TestAccessNoLineKeepsRules(t *testing.T) {
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1"})
	for i, c := range []struct{ name, access, log string }{
		{"empty", "", noAccessLine},
		{"with an error", DefaultReaderAccess + "acess 192.0.2.1 rp\n", "Invalid access definition : acess"},
	} {
		replaceAccessAt(t, s, c.access, time.Now().Add(time.Duration(i-20)*time.Second))
		// each connection makes dreaderd look at the file; the rules must hold before and after it did
		bad, after := "", 0
		testkit.WaitFor(t, testkit.Deadline(), fmt.Sprintf("the log line for dreader.access %s", c.name), func() bool {
			g := readerGreeting(s.Addr)
			if strings.HasPrefix(g, "502 ") {
				bad = g
				return true
			}
			if strings.HasPrefix(g, "200 "+PathHost+" ") && logLines(s, c.log) > 0 {
				after++
			}
			return after > 3
		})
		if bad != "" {
			t.Fatalf("dreader.access %s: greeting %q, want that of the old rules", c.name, strings.TrimSpace(bad))
		}
	}
	replaceAccessAt(t, s, fixedAccess("maxconnperhost 10"), time.Now().Add(-10*time.Second))
	testkit.WaitFor(t, testkit.Deadline(), "the rules of the correct dreader.access", func() bool {
		return strings.HasPrefix(readerGreeting(s.Addr), "200 fixed.example ")
	})
}
