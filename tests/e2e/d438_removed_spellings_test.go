package e2e

import (
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// D-438: two spellings that main had for a few weeks after the last tag, and no release had,
// are removed: the dcontrol.ctl "maxcheckgroups:" limit lines (replaced by /maxdocheckgroups/)
// and the dreader.access vserverdef option "legacytrace" (replaced by rfc5537).

// TestCheckgroupsMaxcheckgroupsLeftover: a leftover "maxcheckgroups:" line of dcontrol.ctl is
// not used, and dreaderd logs that it is no longer read: the 11 additions of the checkgroups
// are over the default limit of 10 and are not made. Fails before the removal: the line raised
// the limit to 20, the additions were made and nothing was logged.
func TestCheckgroupsMaxcheckgroupsLeftover(t *testing.T) {
	lines := []string{"e2e.test\tDescribed."}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		lines = append(lines, "e2e.new"+n+"\tNew group "+n+".")
	}
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test"},
		Files:  map[string]string{"dcontrol.ctl": cgLogLine + "maxcheckgroups:*:*:20\ncheckgroups:*:*:doit\n" + cgGroupLines},
		Config: map[string]string{"path_generallog": "%s/general.log"},
	})
	feedReader(t, s, st, "e2e.test", cgArticle(t, "", nil, lines...))
	log := cgDone(t, s)
	cgWant(t, s, log, []string{"e2e.test"}, []string{"e2e.newa", "e2e.newk"})
	if !strings.Contains(log, "11 to add, 0 to change, 0 to remove (limit 10): NOT made") {
		t.Errorf("control log:\n%s", log)
	}
	var g string
	testkit.WaitFor(t, 5*time.Second, "the leftover maxcheckgroups: line in the general log", func() bool {
		g = generalLog(s)
		return strings.Contains(g, "maxcheckgroups: lines are no longer read") && strings.Contains(g, "use /maxdocheckgroups/")
	})
}

// TestReaderAccessLegacytraceRefused: "legacytrace", the older spelling of "rfc5537 no", is no
// longer a vserverdef option: like any unknown option it is logged and dreader.access is not
// installed, so on a first start, with no other access cache, every client gets the refusal of
// an empty access cache (accessCacheRefusal). Fails before the removal: nothing was logged, the
// file was installed and dreaderd served (200).
func TestReaderAccessLegacytraceRefused(t *testing.T) {
	for _, v := range []string{"yes", "no"} {
		t.Run(v, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: plainAccess("    legacytrace " + v + "\n"), NoStart: true,
				Config: map[string]string{"path_generallog": "%s/general.log"}})
			startReaderNoWait(t, s)
			// the error comes first, "not updating" after it: wait for both, and go on to the
			// client check without them too, so that a failure shows what clients get
			logged := func(log string) bool {
				return strings.Contains(log, "Invalid vserverdef option : legacytrace") && strings.Contains(log, "not updating")
			}
			var log string
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if log = generalLog(s); logged(log) {
					break
				}
			}
			for i := 0; i < 2; i++ {
				if g := strings.TrimSpace(waitGreeting(s.Addr, 10*time.Second)); !isAccessCacheRefusal(g) {
					t.Errorf("client %d with legacytrace %s: %q, want %q (with or without a period)", i, v, g, accessCacheRefusal)
				}
			}
			if !logged(log) {
				t.Errorf("legacytrace %s is not logged as an invalid vserverdef option with \"not updating\":\n%s", v, log)
			}
		})
	}
}
