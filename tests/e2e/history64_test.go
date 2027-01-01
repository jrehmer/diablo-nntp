package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Check every byte, including the reserved entry and a non-empty chain.
// The two hashes have the same low 18 bits after xor.
func TestHistoryIndexLayout(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "128"}})
		if out, err := s.TryRun("dhisctl", "-S"); err == nil || !strings.Contains(out, "historyindex") {
			t.Fatalf("want historyindex error, got %v %s", err, out)
		}
	})
	for _, tc := range []struct {
		method, width       string
		version, slot, hash int
	}{{"hash", "32", 2, 4, 0}, {"siphash", "32", 3, 4, 1}, {"hash", "64", 4, 8, 0}, {"siphash", "64", 4, 8, 1}} {
		t.Run(tc.method+tc.width, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"msgidhash": tc.method, "historyindex": tc.width}})
			hist := filepath.Join(s.Dir, "dhistory")
			dump := ""
			if tc.hash != 0 {
				dump = "MSGIDHASH siphash\n"
			}
			for _, i := range []int{1, 2} {
				dump += fmt.Sprintf("DUMP %08x.00000010.0003 gm=12345 ex=100 boff=27 bsize=199\n", i<<18|7)
			}
			if out, stderr, err := runWithStdin(s, dump, "diload", "-f", hist); err != nil {
				t.Fatalf("diload: %v %s %s", err, out, stderr)
			}
			const slots = 256 << 10
			size := tc.slot + 24
			start := 16 + slots*tc.slot
			want := make([]byte, start+3*size)
			ne := binary.NativeEndian
			ne.PutUint32(want, 0xa1b2c3d4+uint32(tc.version-2))
			ne.PutUint32(want[4:], slots)
			for i, x := range []int{tc.version, size, 16, tc.hash} {
				ne.PutUint16(want[8+2*i:], uint16(x))
			}
			put := func(at, n int) {
				if tc.slot == 8 {
					ne.PutUint64(want[at:], uint64(n))
				} else {
					ne.PutUint32(want[at:], uint32(n))
				}
			}
			put(16+(7^16)*tc.slot, 2)
			for i := 1; i <= 2; i++ {
				pos := start + i*size
				put(pos, i-1)
				b := want[pos+tc.slot:]
				ne.PutUint32(b, 12345)
				ne.PutUint32(b[4:], uint32(i<<18|7))
				ne.PutUint32(b[8:], 16)
				ne.PutUint16(b[12:], 3)
				ne.PutUint16(b[14:], 100)
				ne.PutUint32(b[16:], 27)
				ne.PutUint32(b[20:], 199)
			}
			if got, err := os.ReadFile(hist); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("v%d history differs from expected %d bytes (got %d, %v)", tc.version, len(want), len(got), err)
			}
			if out := s.Run(t, "didump", "-t", hist); !strings.Contains(out, "Index 23:  [2,1 ") || !strings.Contains(out, " [1,0 ") {
				t.Fatalf("chain: %s", out)
			}
		})
	}
}

// The chain head and its next link both cross the old limit. No linear
// scan of the sparse area, including in the tools used for verification.
func TestHistory64Sparse(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"historyindex": "64"}})
	hist := filepath.Join(s.Dir, "dhistory")
	p := s.Peer(t)
	send := func(id string) {
		t.Helper()
		if got := offer(t, p, id, newArticle(id, "e2e.test", "wide history", "body")); got != 235 {
			t.Fatalf("IHAVE %s: %d", id, got)
		}
	}
	send(msgID(t))
	if magic := histMagic(t, hist); magic != 0xa1b2c3d6 {
		t.Fatalf("magic %#x", magic)
	}
	const offset = 16 + 8*(256<<10) + 32*(1<<32+1)
	if err := os.Truncate(hist, offset); err != nil {
		t.Skipf("sparse file unavailable: %v", err)
	}
	id := msgID(t)
	send(id)
	p.ExpectCmd(435, "IHAVE %s", id)
	p.ExpectCmd(205, "QUIT")
	if out := s.Run(t, "didump", "-H", id, hist); !strings.Contains(out, "[4294967297,") {
		t.Fatal(out)
	}
	if _, ok := histExp(t, s, hist, id); !ok {
		t.Fatal("high entry missed")
	}
	dcancelRun(t, s, id+"\n", "-h", "-v")
	for _, flag := range []string{"", "-u", "-e"} {
		if flag != "" {
			s.Run(t, "dhisctl", flag, hist, id)
		}
		if exp, ok := histExp(t, s, hist, id); !ok || (exp&0x4000 != 0) != (flag != "-u") {
			t.Fatalf("after %q exp=%d found=%v", flag, exp, ok)
		}
	}
	if out, stderr, err := runWithStdin(s, dumpLine(7, 16)+dumpLine(7+1<<18, 16), "diload", hist); err != nil {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	if out := s.Run(t, "didump", "-H", "00000007.00000010", hist); !strings.Contains(out, "[4294967299,4294967298 ") {
		t.Fatal(out)
	}
	if _, ok := histExp(t, s, hist, "00000007.00000010"); !ok {
		t.Fatal("high next link lost")
	}
	if out := s.Run(t, "didump", "-n", fmt.Sprintf("@%d", int64(offset)), hist); strings.Count(out, "DUMP ") != 3 || !strings.Contains(out, "next=4294967298") {
		t.Fatal(out)
	}
	if out := s.Run(t, "dhisctl", "-h", hist); !strings.Contains(out, "Total Entries   : 4294967300") {
		t.Fatal(out)
	}
}

// Keep one connection across both replacements. A separate dilookup
// after each one rules out a hit from the feeder's short-term cache.
func TestHistory64Live(t *testing.T) {
	for _, method := range []string{"hash", "siphash"} {
		t.Run(method, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"historyindex": "32", "msgidhash": method}})
			hist := filepath.Join(s.Dir, "dhistory")
			s.WriteFile(t, "wide.config", s.ReadFile(t, "diablo.config")+"\nhistoryindex 64\n")
			p := s.Peer(t)
			var ids []string
			for i := 0; i < 3; i++ {
				if i == 1 {
					s.Run(t, "dhisexpire", "-C", filepath.Join(s.Dir, "wide.config"), "-a", hist)
				}
				if i == 2 {
					s.Run(t, "dhisexpire", "-a", hist)
				}
				id := msgID(t)
				if code := offer(t, p, id, newArticle(id, "e2e.test", "live switch", "body")); code != 235 {
					t.Fatalf("stage %d: IHAVE %d", i, code)
				}
				ids = append(ids, id)
				want := uint32(0xa1b2c3d4)
				if method == "siphash" {
					want++
				}
				if i == 1 {
					want = 0xa1b2c3d6
				}
				if got := histMagic(t, hist); got != want {
					t.Fatalf("stage %d: magic %#x, want %#x", i, got, want)
				}
				for _, old := range ids {
					p.ExpectCmd(435, "IHAVE %s", old)
					if _, found := histExp(t, s, hist, old); !found {
						t.Fatalf("stage %d: lost %s", i, old)
					}
				}
				if out := s.Run(t, "didump", hist); strings.Count(out, "DUMP ") != len(ids) {
					t.Fatalf("stage %d: %s", i, out)
				}
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}

func TestHistory64Bench(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "64"}})
	hist := filepath.Join(s.Dir, "dhistory")
	out := s.Run(t, "dhisbench", "-f", hist, "-af1", "-ac8", "-lf1", "-lc8")
	if !strings.Contains(out, "Lookups: 8") || !strings.Contains(out, "Adds: 8") || histMagic(t, hist) != 0xa1b2c3d6 {
		t.Fatal(out)
	}
	if dump := s.Run(t, "didump", hist); strings.Count(dump, "DUMP ") != 8 {
		t.Fatal(dump)
	}
}

// Make the destination report the first unavailable record number on
// append. This exercises the real narrowing check without a 120 GB copy.
func TestHistory64DowngradeFull(t *testing.T) {
	src := strings.ReplaceAll(lseekFailSource, "whence != SEEK_SET", "whence != SEEK_END")
	src = strings.ReplaceAll(src, "errno = EIO;\n\treturn -1;", "return 16 + 4*262144 + 28LL*4294967295LL;")
	so := preloadShim(t, "full", src)
	for _, method := range []string{"hash", "siphash"} {
		t.Run(method, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"historyindex": "64", "msgidhash": method}})
			hist := filepath.Join(s.Dir, "dhistory")
			p := s.Peer(t)
			send := func() string {
				t.Helper()
				id := msgID(t)
				if code := offer(t, p, id, newArticle(id, "e2e.test", "failed conversion", "body")); code != 235 {
					t.Fatalf("IHAVE %s: %d", id, code)
				}
				return id
			}
			old := send()
			info, err := os.Stat(hist)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(hist)
			if err != nil {
				t.Fatal(err)
			}
			s.WriteFile(t, "narrow.config", s.ReadFile(t, "diablo.config")+"\nhistoryindex 32\n")
			real, err := filepath.EvalSymlinks(hist)
			if err != nil {
				t.Fatal(err)
			}
			_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "LSEEKFAIL=" + real + ".new"}, "dhisexpire", "-a", "-C", filepath.Join(s.Dir, "narrow.config"), hist)
			in.Close()
			if err := <-done; err == nil || !strings.Contains(out.String(), "HistoryAdd: write failed") {
				t.Fatalf("expected full destination: %v %s", err, out)
			}
			if after, err := os.ReadFile(hist); err != nil || !bytes.Equal(before, after) || fileExists(hist+".new") {
				t.Fatalf("failed conversion left a different history or a partial copy: %v", err)
			}
			now, err := os.Stat(hist)
			if err != nil || !os.SameFile(info, now) {
				t.Fatalf("history replaced: %v", err)
			}
			p.ExpectCmd(435, "IHAVE %s", old)
			fresh := send()
			p.ExpectCmd(205, "QUIT")
			for _, id := range []string{old, fresh} {
				if _, ok := histExp(t, s, hist, id); !ok {
					t.Fatalf("missing %s after failed conversion", id)
				}
			}
		})
	}
}

// Pause a short slot write at the rollover to 2^32. The previous head
// and the new low half together would look like an empty bucket.
func TestHistory64Publication(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("requires aligned lock-free 64-bit slots, little endian")
	}
	src := strings.ReplaceAll(pwriteHoldSource, "n != 2", "n != 8")
	src = strings.ReplaceAll(src, "real(fd, b, n, o)", "real(fd, b, n == 8 ? 4 : n, o)")
	so := preloadShim(t, "shortslot", src)
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "64"}})
	hist := filepath.Join(s.Dir, "dhistory")
	if out, stderr, err := runWithStdin(s, dumpLine(7, 16), "diload", hist); err != nil {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	if err := os.Truncate(hist, 16+8*(256<<10)+32*(1<<32)); err != nil {
		t.Skipf("sparse file unavailable: %v", err)
	}
	dir := t.TempDir()
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "PWAFTER=1", "PWHOLD=" + dir}, "diload", hist)
	if _, err := io.WriteString(in, dumpLine(7+1<<18, 16)); err != nil {
		t.Fatal(err)
	}
	in.Close()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("diload: %v %s", err, out)
			}
			for _, id := range []string{"00000007.00000010", "00040007.00000010"} {
				if _, ok := histExp(t, s, hist, id); !ok {
					t.Errorf("missing %s after publication", id)
				}
			}
			return
		case <-deadline:
			t.Fatal("slot publication did not complete")
		case <-time.After(10 * time.Millisecond):
			if fileExists(filepath.Join(dir, "reached")) && !fileExists(filepath.Join(dir, "go")) {
				if _, ok := histExp(t, s, hist, "00000007.00000010"); !ok {
					t.Error("previous entry vanished during publication")
				}
				if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// A larger header places the first slot at offset 20, forcing the
// shared-lock fallback even where aligned loads are atomic.
func TestHistory64LookupLockError(t *testing.T) {
	so := lockFaultShim(t)
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "64"}})
	hist := tableHistory(t, s)
	b, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	binary.NativeEndian.PutUint16(b[12:], 20)
	if err := os.WriteFile(hist, slices.Insert(b, 16, 0, 0, 0, 0), 0644); err != nil {
		t.Fatal(err)
	}
	id := tableRecords[0].id
	if _, found := histExp(t, s, hist, id); !found {
		t.Fatal("unaligned lookup failed")
	}
	_, in, out, done := histCmd(t, s, []string{lockFaultEnv(so), "LOCKFAULT=enolck", "LOCKFAULT_FILE=dhistory"}, "dhisctl", "-e", hist, id)
	in.Close()
	if err := <-done; err == nil || !strings.Contains(out.String(), "hash chain read lock") {
		t.Fatalf("want lock error, got %v %s", err, out)
	}
	if exp, ok := histExp(t, s, hist, id); !ok || exp&expfExpired != 0 {
		t.Fatal("entry changed without lock")
	}
}

// A valid chain can exceed the old loop guard on a high-volume site.
func TestHistory64LongChain(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": "64"}})
	hist := filepath.Join(s.Dir, "dhistory")
	var data strings.Builder
	for i := uint32(0); i < 5003; i++ {
		data.WriteString(dumpLine(i<<18|7, 16))
	}
	if out, stderr, err := runWithStdin(s, data.String(), "diload", "-f", hist); err != nil || !strings.Contains(out, "5003/5003 entries loaded") {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	const id = "00000007.00000010"
	if _, ok := histExp(t, s, hist, id); !ok {
		t.Error("oldest entry missed")
	}
	if out, stderr, err := runWithStdin(s, dumpLine(7, 16), "diload", hist); err != nil || !strings.Contains(out, "0/1 entries loaded") {
		t.Errorf("duplicate: %v %s %s", err, out, stderr)
	}
	if out := s.Run(t, "didump", "-H", id, hist); !strings.Contains(out, " [1,0 ") {
		t.Error("trace omitted the oldest entry")
	}
}

// A short read of the first link does not mean the entry is gone.
func TestHistoryRecordShortRead(t *testing.T) {
	so := preloadShim(t, "shortrecord", withMark(shortReadSource))
	for _, tc := range []struct {
		width string
		slot  int
	}{{"32", 4}, {"64", 8}} {
		t.Run(tc.width, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Config: map[string]string{"historyindex": tc.width}})
			hist := tableHistory(t, s)
			first := 16 + (256<<10)*tc.slot + tc.slot + 24 // after the dummy
			mark := filepath.Join(t.TempDir(), "mark")
			s.Env = append(s.Env, lockFaultEnv(so), "SHIM_MARK="+mark, fmt.Sprintf("SHORT_RECORD=%d", first))
			r := tableRecords[0]
			if exp, ok := histExp(t, s, hist, r.id); !ok || exp != 100 {
				t.Errorf("short lookup: found=%t exp=%d", ok, exp)
			}
			if out, stderr, err := runWithStdin(s, dumpLine(r.h1, r.h2), "diload", hist); err != nil || !strings.Contains(out, "0/1 entries loaded") {
				t.Errorf("duplicate: %v %s %s", err, out, stderr)
			}
			if n := len(shimMarked(mark, "short record")); n != 2 {
				t.Fatalf("short reads: got %d, want one per command", n)
			}
		})
	}
}
