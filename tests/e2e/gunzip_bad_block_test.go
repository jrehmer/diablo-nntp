package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestCompressedArticleBeforeBadBlock (D-604): the disk has a bad block right behind a compressed
// article (spoolReadSource). diablo (ARTICLE), dreadart, dspoolrefeed and dnewslink still read the
// article. Only the next one, in the bad block, is missing, and dnewslink keeps its queue line alone.
// Before, each of them read on behind the article and lost it. Two articles of the same spool
// object that are not compressed, one with a spool header and one without (not by diablo), are
// read too. dspoolrefeed counts the missing one as gone. When the bad block is in its gzip data, there
// is a line about it, and none when it is in its spool header.
func TestCompressedArticleBeforeBadBlock(t *testing.T) {
	so := preloadShim(t, "badplace", withMark("#define NO_GUARD\n"+spoolReadSource))
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: OutNewsfeeds, SpoolCtl: compressedSpoolCtl, Setup: PrimeHostCache})
	dir := fmt.Sprintf("D.%08x/", rebuildSlot())
	ids := rebuildIDs(t, 4) // the last one is in the bad block
	var text []string
	for _, id := range ids {
		text = append(text, rebuildText(id, "Lines: 1"))
	}
	art, next := rebuildArt(text[0], true), rebuildArt(text[3], true)
	rebuildWrite(t, s, dir+"B.0001", art, next)
	rebuildWrite(t, s, dir+"B.0002", rebuildArt(text[1], false))
	rebuildWrite(t, s, dir+"B.0003", append([]byte(text[2]), 0))
	if _, stderr, exit := rebuildRun(t, s, s.Dir, "-a", "-f", "-F", filepath.Join(s.Dir, "dhistory")); exit != 0 || stderr != "" {
		t.Fatalf("setup: diloadfromspool: exit status %d, %q", exit, stderr)
	}
	mark := filepath.Join(t.TempDir(), "mark")
	s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, fmt.Sprintf("SHIM_AT=%d", len(art)+24))
	out := s.Run(t, "dspoolrefeed")
	if want := fmt.Sprintf("B.0001 @ %d: cannot uncompress the article: ", len(art)); strings.Count(out, "cannot uncompress") != 1 ||
		!strings.Contains(out, want) || !strings.Contains(out, " 3 written\n") || !strings.Contains(out, " 1 file or article gone, 0 damaged,") {
		t.Errorf("a bad block in the gzip data: want 3 written, 1 gone and a line %q...\n%s", want, out)
	}
	if n := len(shimMarked(mark, "bad place: 0")); n != 1 {
		t.Errorf("setup: %d programs have read the bad block in the gzip data, want 1", n)
	}
	os.Remove(mark)
	s.Env[len(s.Env)-1] = fmt.Sprintf("SHIM_AT=%d", len(art))

	rebuildStart(t, s)
	for i, id := range ids[:3] {
		if i < 2 {
			if reply, whole := rebuildServed(t, s, id); !whole {
				t.Errorf("article %d: diablo does not serve it: %s", i+1, reply)
			}
		}
		if out, err := s.TryRun("dreadart", id); err != nil || !strings.HasSuffix(out, text[i]) {
			t.Errorf("article %d: dreadart: %v\n%s", i+1, err, out)
		}
	}
	if n := len(shimMarked(mark, "bad place: 0")); n != 0 {
		t.Errorf("the bad block was read %d times for the articles before it", n)
	}

	out = s.Run(t, "dspoolrefeed", "-o", "dqueue/"+OutLabel)
	if strings.Contains(out, "cannot uncompress") || !strings.Contains(out, " 1 file or article gone, 0 damaged,") {
		t.Errorf("a bad block in the spool header: want 1 gone and no line about it\n%s", out)
	}
	var got []string
	for _, l := range refeedLines(t, s, "dqueue/"+OutLabel) {
		got = append(got, strings.Fields(l)[1])
	}
	if !slices.Equal(sorted(got), sorted(ids[:3])) {
		t.Errorf("dspoolrefeed wrote %q, want %q\n%s", got, ids[:3], out)
	}
	if n := len(shimMarked(mark, "bad place: 0")); n != 1 {
		t.Errorf("setup: %d programs have read the bad block, want 1 (dspoolrefeed)", n)
	}

	lines := s.ReadFile(t, "dqueue/"+OutLabel) + fmt.Sprintf("%sB.0001 %s %d,%d L1 C%d\n", dir, ids[3], len(art), 24+len(text[3]), len(next)-1)
	s.WriteFile(t, "dqueue/"+OutLabel, lines)
	peer, sent := newPeer(t, &fakeserver.PeerOptions{})
	out = s.dnewslink(t, peer, OutLabel, "-d")
	if !slices.Equal(sorted(sent.list()), sorted(ids[:3])) {
		t.Errorf("the peer got %q, want %q\n%s", sent.list(), ids[:3], out)
	}
	wantGoneLog(t, out, 0, 0, 1)
	left := strings.Join(s.queueFiles(t), "")
	for i, id := range ids {
		if n := strings.Count(left, id); n != i/3 {
			t.Errorf("article %d is queued %d times after the run, want %d:\n%s", i+1, n, i/3, left)
		}
	}
}
