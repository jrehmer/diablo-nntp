package e2e

// D-432: a dnewsfeeds label with a '/' (such as west/peer) is rejected when dnewsfeeds is
// loaded: the error names the label and its line, the label's block up to its end is skipped,
// and the labels after it load as before. Before the change such a label was accepted, and
// diablo queued its articles in the subdirectories dqueue/west and dqueue/.west. The legacy
// dnntpspool.ctl reader of dspoolout skips such a line the same way.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// slashLabelBlock is an outgoing label named name whose block has a line of each kind the
// parser checks: a host (also for incoming connections from 127.0.0.3), an alias, a group
// rule and a queue limit.
func slashLabelBlock(name string) string {
	return "label " + name + "\n    hostname 127.0.0.1\n    inhost 127.0.0.3\n    alias e2e.west\n" +
		"    addgroup *\n    maxqueue 3\nend\n"
}

// slashRejected is the error logged for a label with a '/' in dnewsfeeds line n.
func slashRejected(n int, label string) string {
	return fmt.Sprintf("Newsfeed config line %d, label %s contains '/', ignored (feed labels may not contain a slash)", n, label)
}

// lineOf is the line number at which the text after prefix starts.
func lineOf(prefix string) int { return strings.Count(prefix, "\n") + 1 }

// noDir fails the test when the directory rel of the site exists.
func noDir(t *testing.T, s *Site, rel string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(s.Dir, rel)); err == nil {
		t.Errorf("%s exists, want no such directory", rel)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// TestDnewsfeedsLabelWithSlashRejected: dnewsfeeds with the labels good, west/peer and good2
// on a running diablo. Expected: the general log has "Newsfeed config line 13, label
// west/peer contains '/', ignored (feed labels may not contain a slash)" and no other parser
// error; an article from the peer is queued for good and good2, and dqueue/west and
// dqueue/.west are not created; dfeedtest matches good and good2 only; 127.0.0.3, the inhost
// of west/peer, gets diablo's reply for a label that is not loaded ("502 e2e.test DIABLO
// misconfiguration, label missing in dnewsfeeds") and the log says "label west/peer not found
// in dnewsfeeds"; further peer connections, which load only their own label, log the error no
// more; dspoolout -n -v
// rotates good and good2 and would start their dnewslinks, and has no west/peer; doutq lists
// good and good2 and not west/peer.
// Fails before the change: no error is logged, diablo queues the article in dqueue/west/peer,
// dfeedtest matches west/peer, 127.0.0.3 is let in (200), dspoolout adds west/peer.S00000 and
// doutq lists west/peer.
func TestDnewsfeedsLabelWithSlashRejected(t *testing.T) {
	before := GlobalLabel + peerLabel + outLabel("good", "    addgroup *\n")
	newsfeeds := before + slashLabelBlock("west/peer") + outLabel("good2", "    addgroup *\n")
	rejected := slashRejected(lineOf(before), "west/peer")
	s := NewSite(t, SiteOptions{Newsfeeds: newsfeeds})

	ids := s.Inject(t, "e2e.test", 1)
	waitQueued(t, s, ids, func(int) []string { return []string{"good", "good2"} })
	noDir(t, s, "dqueue/west")
	noDir(t, s, "dqueue/.west")

	g := generalLog(s)
	if !strings.Contains(g, rejected) {
		t.Errorf("no %q in the general log:\n%s", rejected, g)
	}
	for _, bad := range []string{"command in unexpected position", "unknown command", "no end before"} {
		if strings.Contains(g, bad) {
			t.Errorf("%q in the general log: the rejected block was not skipped whole:\n%s", bad, g)
		}
	}

	// from the peer (its alias e2e.peer keeps the article off its own label)
	if got, want := matched(t, s, "e2e.test", 100, "e2e.peer"), []string{"good", "good2"}; !slices.Equal(got, want) {
		t.Errorf("dfeedtest matched %v, want %v", got, want)
	}

	// the host cache still maps 127.0.0.3 to west/peer, which is not loaded
	c := s.dialFrom(t, "127.0.0.3")
	const missing = "DIABLO misconfiguration, label missing in dnewsfeeds"
	if !strings.HasPrefix(c.Greeting, "502 ") || !strings.Contains(c.Greeting, missing) {
		t.Errorf("greeting to 127.0.0.3 (inhost of west/peer) %q, want 502 ... %s", c.Greeting, missing)
	} else {
		const notFound = "Diablo misconfiguration, label west/peer not found in dnewsfeeds"
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(generalLog(s), notFound) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if g := generalLog(s); !strings.Contains(g, notFound) {
			t.Errorf("no %q in the general log:\n%s", notFound, g)
		}
	}
	c.Close()

	// a connection's process loads only its own label: it does not log west/peer
	n := strings.Count(generalLog(s), rejected)
	for range 3 {
		p := s.Peer(t)
		p.ExpectCmd(205, "QUIT")
	}
	if m := strings.Count(generalLog(s), rejected); m != n {
		t.Errorf("the error was logged %d times before 3 peer connections and %d times after, want no more", n, m)
	}

	out, err := s.TryRun("dspoolout", "-n", "-v")
	noSanitizerReport(t, out)
	if err != nil {
		t.Fatalf("dspoolout -n -v: %v\n%.800s", err, out)
	}
	for _, want := range []string{"add good.S00000", "add good2.S00000", "run good.S00000", "run good2.S00000"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in the dspoolout output:\n%.1500s", want, out)
		}
	}
	if strings.Contains(out, "west") {
		t.Errorf("dspoolout worked on west/peer:\n%.1500s", out)
	}

	out = s.Run(t, "doutq")
	var labels []string
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			labels = append(labels, f[0])
		}
	}
	slices.Sort(labels)
	if want := []string{"good", "good2"}; !slices.Equal(labels, want) {
		t.Errorf("doutq lists %v, want %v:\n%s", labels, want, out)
	}
}

// TestDnewsfeedsLabelWithSlashBlockSkipped: where the block of a rejected label ends. Input:
// dnewsfeeds with good, a label with a '/' and good2, its block closed by end, left open
// before the next label, or left open at the end of the file (good2 then comes first), and
// the names west/peer, /peer, peer/ and a/b/c; and a block with a line longer than the
// parser's buffer (600 characters; at most 511 fit). Expected (dfeedtest, which loads
// dnewsfeeds the way diablo does): an article goes to good and good2 only, the error names
// the label and its line, and nothing else in the block is reported (not even "too long").
// Fails before the change: the label is matched too, and the rejection is not logged (main
// logs only its own "no end before" or "too long" errors in some cases). The long line
// fails on 8c473bb2 too, which logged "too long" for it.
func TestDnewsfeedsLabelWithSlashBlockSkipped(t *testing.T) {
	good := outLabel("good", "    addgroup *\n")
	good2 := outLabel("good2", "    addgroup *\n")
	open := func(name string) string { return strings.TrimSuffix(slashLabelBlock(name), "end\n") }
	for _, c := range []struct {
		name   string
		before string // the file up to the rejected label
		label  string
		block  string
		after  string
	}{
		{"with end", GlobalLabel + good, "west/peer", slashLabelBlock("west/peer"), good2},
		{"no end before the next label", GlobalLabel + good, "west/peer", open("west/peer"), good2},
		{"no end before a groupdef", GlobalLabel + good, "west/peer", open("west/peer"),
			"groupdef std\n    addgroup *\nend\n" + outLabel("good2", "    groupref std\n")},
		{"no end at the end of the file", GlobalLabel + good + good2, "west/peer", open("west/peer"), ""},
		{"leading slash", GlobalLabel + good, "/peer", slashLabelBlock("/peer"), good2},
		{"trailing slash", GlobalLabel + good, "peer/", slashLabelBlock("peer/"), good2},
		{"two slashes", GlobalLabel + good, "a/b/c", slashLabelBlock("a/b/c"), good2},
		{"over-long line in the block", GlobalLabel + good, "west/peer",
			strings.Replace(slashLabelBlock("west/peer"), "    alias e2e.west\n",
				"    addgroup "+strings.Repeat("x", 600)+"\n    alias e2e.west\n", 1), good2},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: c.before + c.block + c.after, NoStart: true})
			if got, want := matched(t, s, "e2e.test", 100, "x"), []string{"good", "good2"}; !slices.Equal(got, want) {
				t.Errorf("dfeedtest matched %v, want %v", got, want)
			}
			g := generalLog(s)
			if want := slashRejected(lineOf(c.before), c.label); !strings.Contains(g, want) {
				t.Errorf("no %q in the general log:\n%s", want, g)
			}
			for _, bad := range []string{"command in unexpected position", "unknown command", "no end before", "too long"} {
				if strings.Contains(g, bad) {
					t.Errorf("%q in the general log:\n%s", bad, g)
				}
			}
		})
	}
}

// TestDspooloutLegacyLabelWithSlash: the legacy dnntpspool.ctl (used when that file exists)
// with the lines good, west/peer and good2, and an entry in the queue file of each
// (dqueue/west/peer for west/peer). Expected from dspoolout -n: good and good2 are rotated
// (add good.S00000, add good2.S00000) and their dnewslinks would be started in pass 2 (run
// good.S00000, run good2.S00000), the line of west/peer is skipped with
// "<path>/dnntpspool.ctl line 2: label west/peer contains '/', ignored (feed labels may not
// contain a slash)" in its output and in the general log, and dqueue/west/peer stays as it
// was; doutq, which reads dnntpspool.ctl too, does not list west/peer. Fails before the
// change: dspoolout adds west/peer.S00000, and doutq lists west/peer.
func TestDspooloutLegacyLabelWithSlash(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Files: map[string]string{
		"dnntpspool.ctl": "good 127.0.0.1 5\nwest/peer 127.0.0.1 5\ngood2 127.0.0.1 5\n"}})
	if err := os.Mkdir(filepath.Join(s.Dir, "dqueue", "west"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"good", "west/peer", "good2"} {
		s.WriteFile(t, "dqueue/"+q, timerQueue)
	}

	out, err := s.TryRun("dspoolout", "-n")
	noSanitizerReport(t, out)
	if err != nil {
		t.Fatalf("dspoolout -n: %v\n%.800s", err, out)
	}
	// pass 1 rotates the queue files (add), pass 2 reads dnntpspool.ctl again and starts
	// the dnewslinks (run; with -n it does not start them)
	for _, want := range []string{"add good.S00000", "add good2.S00000", "run good.S00000", "run good2.S00000"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in the dspoolout output:\n%.1500s", want, out)
		}
	}
	if strings.Contains(out, "add west") || strings.Contains(out, "run west") {
		t.Errorf("dspoolout worked on west/peer:\n%.1500s", out)
	}
	rejected := "dnntpspool.ctl line 2: label west/peer contains '/', ignored (feed labels may not contain a slash)"
	if !strings.Contains(out, rejected) {
		t.Errorf("no %q in the dspoolout output:\n%.1500s", rejected, out)
	}
	if g := generalLog(s); !strings.Contains(g, rejected) {
		t.Errorf("no %q in the general log:\n%s", rejected, g)
	}
	if got, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", "west", "peer")); err != nil || string(got) != timerQueue {
		t.Errorf("dqueue/west/peer: %q (%v), want it unchanged (%q)", got, err, timerQueue)
	}

	out = s.Run(t, "doutq")
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "west") {
			t.Errorf("doutq lists west/peer: %q", l)
		}
	}
	for _, want := range []string{"good ", "good2 "} {
		if !strings.Contains(out, want) {
			t.Errorf("doutq does not list %s:\n%s", strings.TrimSpace(want), out)
		}
	}
}

// legacyLongRow is a dnntpspool.ctl row for label whose first 255 bytes (the reader's
// buffer holds 255 characters) end in blanks, followed by rest and a newline.
func legacyLongRow(label, rest string) string {
	row := label + " 127.0.0.1 5"
	return row + strings.Repeat(" ", 255-len(row)) + rest + "\n"
}

// TestDspooloutLegacyLongRow: a dnntpspool.ctl row longer than the reader's buffer, whose part
// after the first 255 bytes begins with "realtime nobatch 5", between the rows of good and
// good2, each with an entry in its queue file, and an entry in dqueue/realtime. The long row's
// label is west/peer, or the plain label long. Expected from dspoolout -n: the long row is
// skipped whole, with "<path>/dnntpspool.ctl line 2 too long (at most 255 characters),
// ignored" in the output and the general log; its rest is not read as a row of its own, so
// there is no .realtime.seq, dqueue/realtime stays as it was and nothing named realtime is
// added or run; good and good2 are rotated as before, and the long row's own queue is not;
// doutq lists good and good2 only. When the rest is only a comment, the row is not too long
// and is used. Fails on 8c473bb2: the rest was parsed as the row "realtime nobatch 5", so
// dspoolout rotated dqueue/realtime (add realtime.S00000) and doutq listed realtime; with
// the plain label it fails on main 244cc0a6 too, which split any long row the same way.
func TestDspooloutLegacyLongRow(t *testing.T) {
	for _, c := range []struct {
		name, label, rest string
		used              bool // the long row is used (its rest is a comment)
	}{
		{"label with a slash", "west/peer", "realtime nobatch 5", false},
		{"plain label", "long", "realtime nobatch 5", false},
		{"rest is a comment", "long", "# realtime nobatch 5", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Files: map[string]string{
				"dnntpspool.ctl": "good 127.0.0.1 5\n" + legacyLongRow(c.label, c.rest) + "good2 127.0.0.1 5\n"}})
			if dir := filepath.Dir(c.label); dir != "." {
				if err := os.Mkdir(filepath.Join(s.Dir, "dqueue", dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, q := range []string{"good", "good2", "realtime", c.label} {
				s.WriteFile(t, "dqueue/"+q, timerQueue)
			}

			out, err := s.TryRun("dspoolout", "-n")
			noSanitizerReport(t, out)
			if err != nil {
				t.Fatalf("dspoolout -n: %v\n%.800s", err, out)
			}
			want := []string{"add good.S00000", "add good2.S00000", "run good.S00000", "run good2.S00000"}
			if c.used {
				want = append(want, "add "+c.label+".S00000")
			}
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in the dspoolout output:\n%.1500s", w, out)
				}
			}
			if strings.Contains(out, "realtime.S") {
				t.Errorf("dspoolout worked on a queue named realtime:\n%.1500s", out)
			}
			tooLong := "dnntpspool.ctl line 2 too long (at most 255 characters), ignored"
			if c.used {
				if strings.Contains(out, "too long") {
					t.Errorf("the row whose rest is a comment was reported too long:\n%.1500s", out)
				}
			} else {
				if !strings.Contains(out, tooLong) {
					t.Errorf("no %q in the dspoolout output:\n%.1500s", tooLong, out)
				}
				if g := generalLog(s); !strings.Contains(g, tooLong) {
					t.Errorf("no %q in the general log:\n%s", tooLong, g)
				}
				if strings.Contains(out, "add "+c.label) {
					t.Errorf("dspoolout rotated the queue of the long row:\n%.1500s", out)
				}
			}
			if _, err := os.Stat(filepath.Join(s.Dir, "dqueue", ".realtime.seq")); err == nil {
				t.Errorf("dqueue/.realtime.seq exists: the rest of the long row was read as a row")
			}
			if got, err := os.ReadFile(filepath.Join(s.Dir, "dqueue", "realtime")); err != nil || string(got) != timerQueue {
				t.Errorf("dqueue/realtime: %q (%v), want it unchanged (%q)", got, err, timerQueue)
			}

			out = s.Run(t, "doutq")
			var labels []string
			for _, l := range strings.Split(out, "\n") {
				if f := strings.Fields(l); len(f) > 0 {
					labels = append(labels, f[0])
				}
			}
			slices.Sort(labels)
			wantLabels := []string{"good", "good2"}
			if c.used {
				wantLabels = []string{"good", "good2", c.label}
			}
			if !slices.Equal(labels, wantLabels) {
				t.Errorf("doutq lists %v, want %v:\n%s", labels, wantLabels, out)
			}
		})
	}
}
