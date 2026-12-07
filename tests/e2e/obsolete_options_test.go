package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// D-436: options that the code took and did nothing with.

// TestReaderSpoolHeadersIgnored: the readerdef option spoolheaders never did anything (its
// value went into a field nothing read; the field is gone). An unknown dreader.access option
// keeps the file from being installed, so an old file with it must still load, and the option
// is logged as ignored once per read of the file, as posttrailer is. Input: "spoolheaders yes"
// in the readerdef the client gets and "spoolheaders no" in a second readerdef. Expected, on a
// first start (no older access cache could serve): service, GROUP e2e.test 211, and one
// "dreader.access: spoolheaders is no longer supported; ignored (line 5)" in the general log
// (the first of the two lines). **Fails** on 9b74c4d8: the file loads, but nothing is logged.
func TestReaderSpoolHeadersIgnored(t *testing.T) {
	_, spool := spoolStore(t)
	access := accessWith("spoolheaders yes") + "readerdef other\n    read yes\n    spoolheaders no\nend\n"
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	if g := readerGreeting(s.Addr); !isService(g) {
		t.Fatalf("dreader.access with spoolheaders was not installed: greeting %q\n%s", strings.TrimSpace(g), generalLog(s))
	}
	c := s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	c.ExpectCmd(205, "QUIT")
	c.Close()

	n := 0
	for i, line := range strings.Split(access, "\n") {
		if strings.TrimSpace(line) == "spoolheaders yes" {
			n = i + 1
		}
	}
	want := fmt.Sprintf("dreader.access: spoolheaders is no longer supported; ignored (line %d)", n)
	log := generalLog(s)
	if !strings.Contains(log, want) {
		t.Errorf("no %q in the general log:\n%s", want, log)
	}
	if k := strings.Count(log, "spoolheaders is no longer supported"); k != 1 {
		t.Errorf("spoolheaders logged %d times, want once per read of dreader.access:\n%s", k, log)
	}
	if strings.Contains(log, "Invalid readerdef option") {
		t.Errorf("spoolheaders refused as an invalid option:\n%s", log)
	}
}

// TestDnewsfeedsAllowReadonlyUnknown: the dnewsfeeds option allow_readonly only logged that it
// was ignored (read-only peers have the R flag in dserver.hosts). It is gone: like any unknown
// command it is logged at LOG_CRIT and the rest of the file is loaded. Input: allow_readonly in
// the label good, before its addgroup, and a label good2 after it. Expected (dfeedtest loads
// dnewsfeeds the way diablo does): an article matches good and good2, and the general log has
// "Newsfeed config line N, unknown command" for that line and not the old message. **Fails**
// on 9b74c4d8: the log has "allow_readonly ignored, use R flag in dserver.hosts" instead.
func TestDnewsfeedsAllowReadonlyUnknown(t *testing.T) {
	before := GlobalLabel + "label good\n    hostname 127.0.0.1\n    alias e2e.good\n"
	feeds := before + "    allow_readonly yes\n    addgroup *\nend\n" + outLabel("good2", "    addgroup *\n")
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
	if got, want := matched(t, s, "e2e.test", 100, "x"), []string{"good", "good2"}; !slices.Equal(got, want) {
		t.Errorf("dfeedtest matched %v, want %v", got, want)
	}
	g := generalLog(s)
	if want := fmt.Sprintf("Newsfeed config line %d, unknown command", lineOf(before)); !strings.Contains(g, want) {
		t.Errorf("no %q in the general log:\n%s", want, g)
	}
	if strings.Contains(g, "allow_readonly ignored") {
		t.Errorf("the old allow_readonly message is still logged:\n%s", g)
	}
}
