package e2e

// A running diablo and a changed dnewsfeeds: the master and each open connection look at the
// file once a minute.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newsfeedsLoaded returns when a dnewsfeeds written just now has been looked at: at the first
// turn of a minute at which it is at least 10 s old, plus the 5 s an idle master sleeps.
func newsfeedsLoaded(t *testing.T) {
	t.Helper()
	sleepUntilWall(t, newsfeedsCheck().Add(7*time.Second))
}

func newsfeedsCheck() time.Time {
	now := time.Now()
	at := now.Truncate(time.Minute).Add(time.Minute)
	if at.Sub(now) < 11*time.Second {
		at = at.Add(time.Minute)
	}
	return at
}

func queueLabel(name string) string {
	return "label " + name + "\n    hostname 127.0.0.1\n    alias e2e." + name + "\n    addgroup *\nend\n"
}

// expectQueued feeds an article on a new connection and wants it in dqueue/label.
func expectQueued(t *testing.T, s *Site, label string) {
	t.Helper()
	p := s.Peer(t)
	id := feedQueueArticle(t, p)
	p.ExpectCmd(205, "QUIT")
	expectInQueue(t, s, label, id)
}

func expectInQueue(t *testing.T, s *Site, label, id string) {
	t.Helper()
	if q := deepRevWaitQueue(t, s, label, 1, 5*time.Second); len(deepRevMissing(q, []string{id})) > 0 {
		t.Errorf("article %s is not in dqueue/%s: %q", id, label, q)
	}
}

// blockedID is a new message-id that the line "offerfilter <blocked.*" refuses.
func blockedID() string { return fmt.Sprintf("<blocked.%d@%s>", time.Now().UnixNano(), PathHost) }

// filteredPeer is the label of the peer PeerIP with that line.
const filteredPeer = "label peer\n    inhost " + PeerIP + "\n    addgroup *\n    offerfilter <blocked.*\nend\n"

// expectFiltered wants a new connection of PeerIP to be greeted and filtered.
func expectFiltered(t *testing.T, s *Site) {
	t.Helper()
	p := s.Peer(t)
	defer p.Close()
	if code, line, err := p.TryCmd("CHECK %s", blockedID()); code != 438 {
		t.Errorf("a new connection: greeting %q, then %q, %v to an offer the label filters; want 438", p.Greeting, line, err)
	}
}

// TestNewsfeedsGoneNewConnection (D-536): dnewsfeeds, or an included file with the label of
// the peer, is deleted. A new connection of that peer goes on with the label diablo has, and
// dprimehostcache names the file and fails.
func TestNewsfeedsGoneNewConnection(t *testing.T) {
	for _, gone := range []string{"dnewsfeeds", "more.feeds"} {
		t.Run(gone, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + "%include \"@home@/more.feeds\"\n",
				Files: map[string]string{"more.feeds": filteredPeer}})
			if err := os.Remove(filepath.Join(s.Dir, gone)); err != nil {
				t.Fatal(err)
			}
			expectFiltered(t, s)
			if out, err := s.TryRun("dprimehostcache", "-prime"); err == nil || !strings.Contains(out, "/"+gone) {
				t.Errorf("dprimehostcache -prime: %v\n%s\nwant an error that names %s", err, out, gone)
			}
		})
	}
}

// TestNewsfeedsReload: takes up to two and a half minutes (include missing, include back); the
// other cases run at the same time.
func TestNewsfeedsReload(t *testing.T) {
	t.Fatal("planted failure, goes with the next push")
	const include = "%include \"@home@/more.feeds\"\n"

	// D-478: the label of an open connection is removed. Its filter and offerfilter lines are
	// gone then, so the connection must end; one of another label goes on.
	t.Run("label removed", func(t *testing.T) {
		t.Parallel()
		other := "label other\n    inhost 127.0.0.1\n    addgroup *\n    offerfilter <blocked.*\nend\n"
		s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + other + filteredPeer})
		p, o := s.Peer(t), s.Stranger(t)
		p.ExpectCmd(438, "CHECK %s", blockedID())
		o.ExpectCmd(438, "CHECK %s", blockedID())
		time.Sleep(1100 * time.Millisecond) // a new modification time
		s.WriteFile(t, "dnewsfeeds", GlobalLabel+other)
		newsfeedsLoaded(t)
		p.ExpectCmd(400, "CHECK %s", blockedID())
		if line, err := p.ReadLine(); err == nil {
			t.Errorf("the connection is still open after the 400: %q", line)
		}
		o.ExpectCmd(438, "CHECK %s", blockedID())
	})

	// D-488: an %include line is taken out, its file deleted, and a label added.
	t.Run("include removed", func(t *testing.T) {
		t.Parallel()
		s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", "", include),
			Files: map[string]string{"more.feeds": queueLabel("old")}})
		expectQueued(t, s, "old")
		time.Sleep(1100 * time.Millisecond)
		s.WriteFile(t, "dnewsfeeds", outqFeeds(9, "", "", queueLabel("new")))
		if err := os.Remove(filepath.Join(s.Dir, "more.feeds")); err != nil {
			t.Fatal(err)
		}
		newsfeedsLoaded(t)
		expectQueued(t, s, "new")
	})

	// The same without taking the line out: the feeds of the deleted file stay in use. Once it
	// is back, the peer of a label that was new in dnewsfeeds gets in: its host is in the host
	// cache, which is otherwise made again once an hour.
	t.Run("include missing", func(t *testing.T) {
		t.Parallel()
		s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", "", include),
			Files: map[string]string{"more.feeds": queueLabel("old")}})
		time.Sleep(1100 * time.Millisecond)
		s.WriteFile(t, "dnewsfeeds", s.expand(outqFeeds(9, "", "", include+"label new\n    inhost 127.0.0.1\n    addgroup *\nend\n")))
		if err := os.Remove(filepath.Join(s.Dir, "more.feeds")); err != nil {
			t.Fatal(err)
		}
		newsfeedsLoaded(t)
		expectQueued(t, s, "old")
		if log := generalLog(s); !strings.Contains(log, "dnewsfeeds not loaded") {
			t.Errorf("the general log does not say that dnewsfeeds was not loaded:\n%s", log)
		}
		s.WriteFile(t, "more.feeds", queueLabel("old"))
		var greeting string
		if !outqWithin(80*time.Second, func() bool {
			time.Sleep(time.Second)
			p := s.Stranger(t)
			defer p.Close()
			greeting = p.Greeting
			return strings.HasPrefix(greeting, "200 ")
		}) {
			t.Errorf("a new peer 80 s after the file is back: %q, want 200", greeting)
		}
	})

	// The same after a start without any label: the label in the part that can be read is not
	// there before the missing file is.
	t.Run("no label before", func(t *testing.T) {
		t.Parallel()
		s := NewSite(t, SiteOptions{Newsfeeds: "# no label yet\n"})
		time.Sleep(1100 * time.Millisecond)
		s.WriteFile(t, "dnewsfeeds", s.expand(DefaultNewsfeeds+include))
		newsfeedsLoaded(t)
		if out := s.Dicmd(t, "dumpfeed", "peer"); strings.Contains(out, "label peer") {
			t.Errorf("a part of dnewsfeeds is in use while a file is missing:\n%s", out)
		}
		s.WriteFile(t, "more.feeds", queueLabel("old"))
		newsfeedsLoaded(t)
		if out := s.Dicmd(t, "dumpfeed", "peer"); !strings.Contains(out, "label peer") {
			t.Errorf("dumpfeed peer after the file is back: %q", out)
		}
	})

	// The same with a change in another included file, so that the time of dnewsfeeds does not
	// change; then the file comes back without the filter and with a new label. The host cache
	// is made again every 10 s meanwhile.
	t.Run("include back", func(t *testing.T) {
		t.Parallel()
		s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + include + "%include \"@home@/last.feeds\"\n",
			Files:  map[string]string{"more.feeds": filteredPeer, "last.feeds": "# none\n"},
			Config: map[string]string{"hostcacherebuildtime": "10"}})
		p := s.Peer(t)
		p.ExpectCmd(438, "CHECK %s", blockedID())
		time.Sleep(1100 * time.Millisecond)
		s.WriteFile(t, "last.feeds", "# changed\n")
		if err := os.Remove(filepath.Join(s.Dir, "more.feeds")); err != nil {
			t.Fatal(err)
		}
		newsfeedsLoaded(t)
		p.ExpectCmd(438, "CHECK %s", blockedID())
		expectFiltered(t, s)
		s.WriteFile(t, "more.feeds", strings.Replace(filteredPeer, "    offerfilter <blocked.*\n", "", 1)+queueLabel("new"))
		newsfeedsLoaded(t)
		p.ExpectCmd(238, "CHECK %s", blockedID())
		expectQueued(t, s, "new")
	})

	// D-560: dnewsfeeds does not change. A connection that is open while a minute turns still
	// measures a small binary in a text article for the textbinary limit of a feed.
	t.Run("textbinary", func(t *testing.T) {
		t.Parallel()
		s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", "    arttypes !binary\n    textbinary 1k\n", "")})
		p := s.Peer(t)
		newsfeedsLoaded(t)
		id := msgID(t)
		body := append([]string{"Here is the small program I mentioned.", "begin 644 prog.bin"}, atLines(12, 60, uuAlphabet, "M")...)
		if got := offerOn(t, p, newArticle(id, "e2e.test", "a program", append(body, "end")...)); got != "235" {
			t.Fatalf("IHAVE: %s, want 235", got)
		}
		expectInQueue(t, s, OutLabel, id)
	})

	// D-536: dnewsfeeds has changed and the master has no free descriptor to open it with.
	t.Run("no descriptor", func(t *testing.T) {
		t.Parallel()
		if _, err := exec.LookPath("prlimit"); err != nil {
			t.Skip("no prlimit(1)")
		}
		s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, "", "", "")})
		limit := func(soft string) string {
			t.Helper()
			out, err := exec.Command("prlimit", append([]string{"--pid", strconv.Itoa(s.Proc.Pid()),
				"--noheadings", "--output", "SOFT"}, soft)...).CombinedOutput()
			if err != nil {
				t.Fatalf("prlimit %s: %v\n%s", soft, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		old := limit("--nofile")
		time.Sleep(1100 * time.Millisecond)
		s.WriteFile(t, "dnewsfeeds", outqFeeds(9, "", "", queueLabel("new")))
		at := newsfeedsCheck()
		sleepUntilWall(t, at.Add(-2*time.Second))
		limit("--nofile=3:")
		sleepUntilWall(t, at.Add(7*time.Second))
		limit("--nofile=" + old + ":")
		if log := generalLog(s); !strings.Contains(log, "Too many open files") &&
			!strings.Contains(log, "No file descriptors available") { // musl
			t.Fatalf("setup: the master could open its files:\n%s", log)
		}
		expectQueued(t, s, OutLabel)
	})
}

// TestFeederNeedsNewsfeeds (D-536): when dnewsfeeds or a file it includes cannot be read, diablo
// does not start, and the general log says why.
func TestFeederNeedsNewsfeeds(t *testing.T) {
	for name, feeds := range map[string]string{"no file": "",
		"include missing": DefaultNewsfeeds + "%include \"@home@/more.feeds\"\n",
		"read error":      DefaultNewsfeeds + "%include \"@home@/log\"\n",        // a directory
		"feeds file":      DefaultNewsfeeds + "label tbl\n    addgroup *\nend\n", // feeds/tbl: a directory
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: feeds})
			if (name == "read error" || name == "feeds file") && !dirReadFails(t) {
				t.Skip("read() of a directory works here, so it gives no read error")
			}
			if feeds == "" {
				if err := os.Remove(filepath.Join(s.Dir, "dnewsfeeds")); err != nil {
					t.Fatal(err)
				}
			}
			if name == "feeds file" {
				if err := os.MkdirAll(filepath.Join(s.Dir, "feeds", "tbl"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			out, err := s.TryRun("diablo", "-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
			if err == nil {
				t.Errorf("diablo: exit 0\n%s", out)
			}
			if log := generalLog(s); !strings.Contains(log, "not started: dnewsfeeds") {
				t.Errorf("general log:\n%s", log)
			}
		})
	}
}
