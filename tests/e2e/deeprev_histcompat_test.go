package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/proc"
)

// TestDeepRevHistoryCompatHashRefused (D-437): "hash crc/prime", a second method after "/" that
// HistoryLookup() tried when the first found nothing (samples/diablo.config recommended it when
// moving from the hash method of Diablo 1.13 and older), is no longer supported. Before, this
// test (NEW-1) checked that the article the second lookup found was the one given to STAT and
// HEAD.
//
// A site stores three articles with "hash prime" and stops. Started with "hash crc/prime",
// diablo exits with status 1 and says `diablo.config: hash crc/prime: a second method after "/"
// is no longer supported: use "hash crc" (history entries written with prime are no longer
// found)`. Started again with "hash prime" on the same history and spool, IHAVE of the three
// gets 435 and STAT 223: prime itself stays. Fails on 9b74c4d8: diablo started with "hash
// crc/prime".
func TestDeepRevHistoryCompatHashRefused(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"hash": "prime"}})
	ids := s.Inject(t, "e2e.test", 3)

	s.Dicmd(t, "exit")
	select {
	case <-s.Proc.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("diablo still running 20 s after dicmd exit")
	}
	conf := s.ReadFile(t, "diablo.config")
	if !strings.Contains(conf, "hash\tprime\n") {
		t.Fatalf("diablo.config has no \"hash prime\" line:\n%s", conf)
	}
	s.WriteFile(t, "diablo.config", strings.Replace(conf, "hash\tprime\n", "hash\tcrc/prime\n", 1))
	out := diabloStartRefused(t, s)
	for _, want := range []string{secondHashRefused + "\n", configParseRefused} {
		if !strings.Contains(out, want) {
			t.Errorf("diablo with hash crc/prime: no %q in its output:\n%s", want, out)
		}
	}

	s.WriteFile(t, "diablo.config", conf)
	l := listenFree(t)
	s.Addr = l.Addr().String()
	s.Proc = startOnListener(t, l, proc.Options{
		Path: filepath.Join(s.Bin, "diablo"),
		Args: []string{"-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "-b", listenFDArg, "server"},
		Env:  slices.Clone(s.Env),
		Dir:  s.Dir,
	}, s.Addr)
	t.Cleanup(func() { s.shutdown(t) })

	p := s.Peer(t)
	for _, id := range ids {
		p.ExpectCmd(435, "IHAVE %s", id)
		if code, line := p.Cmd("STAT %s", id); code != 223 {
			t.Errorf("STAT %s: %q, want 223 (IHAVE says the article is known)", id, line)
		}
	}
	p.ExpectCmd(205, "QUIT")
}
