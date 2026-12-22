package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// cancelOffsetSite leaves a closed spool file and an ordinary, unconsumed feed queue.
// A stopped feeder makes byte comparisons independent of background history writes.
func cancelOffsetSite(t *testing.T, compressed, equal bool) (*Site, []string, string, []byte) {
	t.Helper()
	o := SiteOptions{Newsfeeds: OutNewsfeeds}
	if compressed {
		o.SpoolCtl = compressedSpoolCtl
	}
	s := NewSite(t, o)
	p := s.Peer(t)
	var ids []string
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("<offset-%d-%s@e2e.test>", i, strings.Repeat("m", 60))
		ids = append(ids, id)
		n := 1
		if !equal {
			n += i * 4
		}
		body := make([]string, n)
		for j := range body {
			body[j] = "queued body of " + id
		}
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "queued", body...)))
		p.ExpectStatus(235, "IHAVE "+id)
	}
	p.ExpectCmd(205, "QUIT")
	q := s.waitQueue(t, OutLabel, 3)
	file := strings.Fields(q[0])[0]
	for _, line := range q {
		if fields := strings.Fields(line); len(fields) < 3 || fields[0] != file {
			t.Fatalf("articles are not all in one spool file: %q", q)
		}
	}
	s.shutdown(t)
	select {
	case <-s.Proc.Done():
	default:
		t.Fatal("test feeder did not stop before snapshots")
	}
	path := filepath.Join(s.Dir, "spool", "news", file)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recs := spoolRecs(t, old)
	if len(recs) != 3 {
		t.Fatalf("spool has %d records, want 3", len(recs))
	}
	if equal && (recs[0].end-recs[0].off != recs[1].end-recs[1].off ||
		recs[1].end-recs[1].off != recs[2].end-recs[2].off) {
		t.Fatal("equal-size fixture did not produce equal physical records")
	}
	return s, ids, path, old
}

// TestDcancelPreservesQueuedOffsets checks refusal for first/middle cancellation,
// safe tail/whole-file removal, and the chosen -a versus -s history policy. Queued
// canceled articles may still be sent; every retained article must arrive intact.
func TestDcancelPreservesQueuedOffsets(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, mode := range []string{"-a", "-s", "-h"} {
			for _, target := range []int{0, 1, 2, 3} { // 3 means all records
				if mode == "-h" && target != 0 {
					continue
				}
				t.Run(fmt.Sprintf("compressed_%t/%s/target_%d", compressed, mode, target), func(t *testing.T) {
					s, ids, path, old := cancelOffsetSite(t, compressed, false)
					recs := spoolRecs(t, old)
					root := filepath.Join(s.Dir, "spool")
					before := filesWithBytes(t, root)
					hist := filepath.Join(s.Dir, "dhistory")
					history, err := os.ReadFile(hist)
					if err != nil {
						t.Fatal(err)
					}
					in := strings.Join(ids, "\n") + "\n"
					if target < 3 {
						in = ids[target] + "\n"
					}
					refused := mode != "-h" && target < 2
					out, code := dcancelStatus(t, s, in, mode)
					t.Logf("dcancel %s exit %d:\n%s", mode, code, out)
					wantCode := 0
					if refused {
						wantCode = 1
					}
					if code != wantCode {
						t.Errorf("exit %d, want %d", code, wantCode)
					}
					if refused || mode == "-h" {
						if !reflect.DeepEqual(filesWithBytes(t, root), before) {
							t.Error("refusal/history-only cancellation changed spool bytes or left a temporary file")
						}
						if !strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") {
							t.Errorf("incorrect physical-removal counters:\n%s", out)
						}
					} else if target == 3 {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Fatalf("whole-file cancellation did not remove spool: %v", err)
						}
						if !strings.Contains(out, "Rewrote 1 spool files with 3 articles removed") {
							t.Errorf("incorrect whole-file counters:\n%s", out)
						}
					} else {
						now, err := os.ReadFile(path)
						if err != nil || !bytes.Equal(now, old[:recs[2].off]) {
							t.Fatalf("safe tail removal did not preserve retained record offsets/bytes: %v", err)
						}
						if !strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
							t.Errorf("incorrect tail-removal counters:\n%s", out)
						}
					}
					if refused {
						if !strings.Contains(out, "Refusing to rewrite") || !strings.Contains(out, "spool file unchanged") {
							t.Errorf("missing offset-refusal diagnostic:\n%s", out)
						}
						// Retrying must not turn a refusal into a compaction or change offsets.
						out, code = dcancelStatus(t, s, in, mode)
						if code != 1 || !strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") ||
							!reflect.DeepEqual(filesWithBytes(t, root), before) {
							t.Errorf("retry changed refused file or reported success (exit %d):\n%s", code, out)
						}
						if mode == "-s" {
							if now, err := os.ReadFile(hist); err != nil || !bytes.Equal(now, history) {
								t.Errorf("refused -s changed history: %v", err)
							}
						}
					}
					for i, id := range ids {
						selected := target == 3 || i == target
						expired := selected && (!refused || mode == "-a")
						exp, found := histExp(t, s, hist, id)
						if !found || (exp&expfExpired != 0) != expired {
							t.Errorf("history %s: found=%t exp=%d, want expired=%t", id, found, exp, expired)
						}
						if !selected {
							art := s.Run(t, "dreadart", id)
							if !strings.Contains(art, "Message-ID: "+id) || !strings.Contains(art, "queued body of "+id) {
								t.Errorf("retained article not readable under its own history offset:\n%s", art)
							}
						}
					}
					if target == 3 {
						return
					}
					var mu sync.Mutex
					arts := map[string][]string{}
					peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
						OnArticle: func(id string, lines []string) {
							mu.Lock()
							defer mu.Unlock()
							arts[id] = append([]string(nil), lines...)
						},
					})})
					t.Logf("dnewslink:\n%s", s.dnewslink(t, peer, OutLabel))
					mu.Lock()
					defer mu.Unlock()
					for i, id := range ids {
						if i == target {
							t.Logf("canceled article was queued and may still be sent: %s sent=%t", id, arts[id] != nil)
							continue
						}
						h, _ := splitArticle(arts[id])
						if headerValue(h, "Message-ID") != id || !containsLine(arts[id], "queued body of "+id) {
							t.Errorf("peer lost or misidentified retained article %s: %q", id, arts[id])
						}
					}
				})
			}
		}
	}
}

func TestDcancelEqualSizeRefusal(t *testing.T) {
	s, ids, _, _ := cancelOffsetSite(t, false, true)
	before := filesWithBytes(t, filepath.Join(s.Dir, "spool"))
	out, code := dcancelStatus(t, s, ids[0]+"\n", "-s")
	if code != 1 || !strings.Contains(out, "Refusing to rewrite") ||
		!reflect.DeepEqual(filesWithBytes(t, filepath.Join(s.Dir, "spool")), before) {
		t.Fatalf("equal-sized records were compacted (exit %d):\n%s", code, out)
	}
}

// A file-size limit causes an ordinary write failure without filling a filesystem.
func TestDcancelFailedTempWritePreservesSpool(t *testing.T) {
	s, ids, _, _ := cancelOffsetSite(t, false, false)
	root := filepath.Join(s.Dir, "spool")
	before := filesWithBytes(t, root)
	hist := filepath.Join(s.Dir, "dhistory")
	history, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `trap '' XFSZ; ulimit -f 0 || exit 99; exec "$0" -s`, filepath.Join(s.Bin, "dcancel"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(ids[2] + "\n")
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 ||
		!strings.Contains(string(out), "Error writing article") ||
		!strings.Contains(string(out), "Rewrote 0 spool files with 0 articles removed") {
		t.Fatalf("temp-write failure: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(filesWithBytes(t, root), before) {
		t.Fatal("failed temporary write changed spool or left temporary file")
	}
	if now, err := os.ReadFile(hist); err != nil || !bytes.Equal(now, history) {
		t.Fatalf("failed temporary write changed history: %v", err)
	}
}
