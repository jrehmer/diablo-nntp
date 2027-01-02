package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestFeederQuotaTryAgain (D-419): the preloaded shim of TestFeederFullDiskTryAgain, with EDQUOT
// (a quota is used up) instead of ENOSPC, fails the creation of every spool file. As on a full
// disk, IHAVE gets 436 and TAKETHIS 431, after 10 such articles in a row the session answers 400
// and ends, and once there is room the first article is taken.
// **Fails** on main 444ea729: the session ends at the first article without a reply.
func TestFeederQuotaTryAgain(t *testing.T) {
	spoolCreateFails(t, "EDQUOT")
}

// TestFeederReadOnlyDiskTryAgain (D-796): the same with EROFS, as on a disk that the system made
// read-only after an error, when the directory for the spool files is there already.
// **Fails** on main 6fc1ba42: the session ends at the first article without a reply.
func TestFeederReadOnlyDiskTryAgain(t *testing.T) {
	spoolCreateFails(t, "EROFS")
}

// spoolCreateFails is the test with the error name from errno.h.
func spoolCreateFails(t *testing.T, name string) {
	t.Helper()
	so := preloadShim(t, "create"+name, strings.ReplaceAll(fullDiskSource, "ENOSPC", name))
	flag := filepath.Join(t.TempDir(), "full")
	s := NewSite(t, SiteOptions{Env: []string{lockFaultEnv(so), "FULLDISK_FLAG=" + flag}})
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	id := msgID(t)
	art := newArticle(id, "e2e.test", "no room", "body")
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(436, "IHAVE with "+name)
	if l := feederLogs(s); !strings.Contains(l, "unable to open/create article file") || strings.Contains(l, "aborting") {
		t.Errorf("want a log line about the spool file that does not say \"aborting\", as the session goes on:\n%s", l)
	}
	for i := 1; i < spoolBackOffAfter; i++ {
		id := msgID(t)
		fullSpoolTake(t, p, 431, id, newArticle(id, "e2e.test", "no room", "body"), "IOError", "TAKETHIS with "+name)
	}
	fullSpoolEnded(t, p)

	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	p = s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	fullSpoolTake(t, p, 239, id, art, "", "TAKETHIS after room was made")
	p.ExpectCmd(205, "QUIT")
}

// TestFeederDuplicateHeaderReason (D-386): the reason of a refused article (437 to IHAVE, 439 to
// TAKETHIS) and of its line in the incoming log. A header that may be there once and is there
// twice: DuplicateHeader. A missing one, also when another one is there twice, and a Path:
// without a value: MissingHeader.
// **Fails** on main 444ea729: MissingHeader for the doubled ones too.
func TestFeederDuplicateHeaderReason(t *testing.T) {
	type refused struct {
		name string
		head func(head []string) []string
		want string
	}
	double := func(name string) func([]string) []string {
		return func(head []string) []string { return append(head, name+": "+headerValue(head, name)) }
	}
	without := func(name string) func([]string) []string {
		return func(head []string) []string {
			return slices.DeleteFunc(head, func(l string) bool { return strings.HasPrefix(l, name+":") })
		}
	}
	var cases []refused
	for _, h := range []string{"Message-ID", "Date", "Subject", "Path", "Newsgroups"} {
		cases = append(cases, refused{"two " + h, double(h), "DuplicateHeader"},
			refused{"no " + h, without(h), "MissingHeader"})
	}
	cases = append(cases,
		refused{"two Xref", func(head []string) []string {
			return append(head, "Xref: other.example e2e.test:1", "Xref: other.example e2e.test:2")
		}, "DuplicateHeader"},
		refused{"two Date, no Subject", func(head []string) []string {
			return without("Subject")(double("Date")(head))
		}, "MissingHeader"},
		refused{"empty Path, two Date", func(head []string) []string {
			return append(without("Path")(double("Date")(head)), "Path:")
		}, "MissingHeader"})
	s := NewSite(t, SiteOptions{})
	p := s.Peer(t)
	p.ExpectCmd(203, "MODE STREAM")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			head, body := splitArticle(newArticle(id, "e2e.test", "header count", "body"))
			art := slices.Concat(tc.head(slices.Clone(head)), []string{""}, body)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(art))
			if line := p.ExpectStatus(437, "IHAVE"); !strings.HasSuffix(line, " "+tc.want) {
				t.Errorf("IHAVE: %q, want the reason %s", line, tc.want)
			}
			fullSpoolTake(t, p, 439, id, art, " "+tc.want, "TAKETHIS")
			logged := 0
			for l := range strings.Lines(feederLogs(s)) {
				if strings.Contains(l, " - "+id+" ") && strings.HasSuffix(strings.TrimSpace(l), " "+tc.want) {
					logged++
				}
			}
			if logged != 2 {
				t.Errorf("%d lines with %s and the reason %s in the incoming log, want 2:\n%s", logged, id, tc.want, feederLogs(s))
			}
		})
	}
	p.ExpectCmd(205, "QUIT")
}

// TestFeederLongCommandLine (D-386): a peer sends TAKETHIS with its article, a command line that
// is longer than the input buffer of the connection (one page) and another command, all at once.
// It reads the 239 of the article, then "400 Line too long", then the end of the connection: the
// rest of the line, the article of a TAKETHIS and the command after it get no reply.
// **Fails** on main 444ea729: the connection ends after the 239 without a reply.
func TestFeederLongCommandLine(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	long := "<" + strings.Repeat("x", 2*os.Getpagesize()) + "@e2e.test>"
	for _, tc := range []struct{ name, send string }{
		{"CHECK", "CHECK " + long + "\r\n"},
		{"TAKETHIS", "TAKETHIS " + long + "\r\n" + client.Stuff(newArticle(long, "e2e.test", "long id", "DATE"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := s.Peer(t)
			p.ExpectCmd(203, "MODE STREAM")
			id := msgID(t)
			p.MustSend("TAKETHIS " + id + "\r\n" + client.Stuff(newArticle(id, "e2e.test", "before the long line", "body")) +
				tc.send + "DATE\r\n")
			p.ExpectStatus(239, "TAKETHIS before the long line")
			if line, err := p.ReadLine(); err != nil || line != "400 Line too long" {
				t.Fatalf("the reply to the long line is %q (%v), want 400 Line too long", line, err)
			}
			connEnded(t, p)
		})
	}
}
