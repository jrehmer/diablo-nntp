package e2e

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// archiveSample returns a file of samples/archive, next to the dbin directory of the build.
func archiveSample(tb testing.TB, name string) string {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join(bin(tb), "..", "samples", "archive", name))
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

// archiveSetting returns the value of a directive in samples/archive/diablo.config.
func archiveSetting(tb testing.TB, key string) string {
	tb.Helper()
	for _, l := range strings.Split(archiveSample(tb, "diablo.config"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == key {
			return f[1]
		}
	}
	tb.Fatalf("samples/archive/diablo.config has no %s", key)
	return ""
}

func archiveOld(a []string, extra ...string) []string {
	for i, l := range a {
		if strings.HasPrefix(l, "Date: ") {
			a[i] = "Date: Mon, 01 Jan 2001 12:00:00 +0000"
		}
	}
	return append(extra, a...)
}

// TestArchiveSampleFeeder: with remember and dspool.ctl of samples/archive, diablo takes an
// article of 2001, and dexpire keeps it although its directory is not the newest one. It is still
// there after dhisexpire.
func TestArchiveSampleFeeder(t *testing.T) {
	s := NewSite(t, SiteOptions{
		Config:   map[string]string{"remember": archiveSetting(t, "remember")},
		SpoolCtl: archiveSample(t, "dspool.ctl"),
	})
	id := msgID(t)
	p := s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(archiveOld(newArticle(id, "e2e.test", "old article", "body"))))
	p.ExpectStatus(235, "IHAVE of an article of 2001")
	p.ExpectCmd(205, "QUIT")
	s.Dicmd(t, "flush")
	// dexpire never removes the newest directory
	newer := filepath.Join(s.Dir, "spool", "news", fmt.Sprintf("D.%08x", time.Now().Unix()/60+1))
	if err := os.Mkdir(newer, 0o755); err != nil {
		t.Fatal(err)
	}
	s.Run(t, "dexpire", "-a", "-h1")
	s.Run(t, "dhisexpire", "-a", filepath.Join(s.Dir, "dhistory"))
	p = s.Peer(t)
	p.ExpectCmd(223, "STAT %s", id)
	p.ExpectCmd(205, "QUIT")
}

// TestArchiveSampleReader: with dexpire.ctl of samples/archive 600 articles of 2001 stay in the
// overview (the default index has 512 places), before and after the dexpireover of its crontab.
// An old cancel, an old rmgroup and an old Supersedes with matching keys remove nothing, with
// readercanlock of the sample alone and with its dcontrol.ctl alone.
func TestArchiveSampleReader(t *testing.T) {
	// The age counts from the arrival, so no article here is old enough for x, l or j.
	for _, l := range strings.Split(archiveSample(t, "dexpire.ctl"), "\n") {
		if f := strings.Split(l, ":"); !strings.HasPrefix(l, "#") && slices.ContainsFunc(f[1:], func(o string) bool { return strings.ContainsAny(o, "xlj") }) {
			t.Errorf("dexpire.ctl limits the overview: %s", l)
		}
	}
	t.Run("readercanlock", func(t *testing.T) {
		archiveReader(t, archiveSetting(t, "readercanlock"), "cancel:*:*:doit,break\n")
	})
	t.Run("dcontrol", func(t *testing.T) { archiveReader(t, "all", archiveSample(t, "dcontrol.ctl")) })
}

func archiveReader(t *testing.T, canlock, dcontrol string) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Config: map[string]string{"readercanlock": canlock},
		Files:  map[string]string{"dexpire.ctl": archiveSample(t, "dexpire.ctl"), "dcontrol.ctl": dcontrol},
	})
	key := func(id string) string { return "sha256:" + canKey(sha256.New, "secret", "", id) }
	lock := func(id string) string { return "sha256:" + canLock(sha256.New, canKey(sha256.New, "secret", "", id)) }
	// The cancel and the replacement name both groups: a target is looked up in these only.
	const n = 600
	const all = n + 1 // with the replacement
	var arts [][]string
	var ids []string
	for i := 0; i < n; i++ {
		id := msgID(t)
		ids = append(ids, id)
		arts = append(arts, archiveOld(newArticle(id, "e2e.test", "old article", "body"), "Cancel-Lock: "+lock(id)))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	feedReader(t, s, st, "e2e.other",
		archiveOld(newArticle(msgID(t), "e2e.other,e2e.test", "cmsg cancel "+ids[0], "body"), "Control: cancel "+ids[0], "Cancel-Key: "+key(ids[0])),
		archiveOld(newArticle(msgID(t), "e2e.other", "cmsg rmgroup e2e.test", "body"), "Control: rmgroup e2e.test"),
		archiveOld(newArticle(msgID(t), "e2e.other,e2e.test", "replacement", "body"), "Supersedes: "+ids[1], "Cancel-Key: "+key(ids[1])),
		archiveOld(newArticle(msgID(t), "e2e.other", "the last one", "body")))

	check := func(when string) {
		c := s.Reader(t)
		defer c.ExpectCmd(205, "QUIT")
		testkit.WaitFor(t, testkit.Deadline(), "the articles "+when, func() bool {
			_, line := c.Cmd("GROUP e2e.other")
			f := strings.Fields(line)
			return len(f) > 3 && f[0] == "211" && f[3] == "2" // control messages go to control.*
		})
		_, line := c.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "211" || f[2] != "1" || f[3] != strconv.Itoa(all) {
			t.Fatalf("%s: GROUP e2e.test: %q, want articles 1 to %d", when, line, all)
		}
		c.ExpectCmd(224, "OVER 1-%d", all)
		if got := len(c.ReadDotLines()); got != all {
			t.Errorf("%s: OVER lists %d articles, want %d", when, got, all)
		}
		for i := 0; i < 2; i++ {
			c.ExpectCmd(220, "ARTICLE %d", i+1)
			c.ReadDotLines()
		}
	}
	// give a wrong removal time to show
	time.Sleep(2 * time.Second)
	check("after the import")
	_, args, ok := strings.Cut(archiveSample(t, "crontab"), "/news/dbin/dexpireover ")
	if !ok {
		t.Fatal("samples/archive/crontab runs no dexpireover")
	}
	args, _, _ = strings.Cut(args, "\n")
	s.Run(t, "dexpireover", strings.Fields(args)...)
	check("after the dexpireover of the crontab")
}
