package e2e

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestReaderProxyFromAllowlist (GHSA-cp62-cqpx-g9mx): a readerdef with useproxied takes the
// client address from the first line the client sends. With proxyfrom the line is accepted only
// from the listed proxy addresses; any other peer gets 400 and is closed.
func TestReaderProxyFromAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name, from string
		refused    bool
	}{
		{"other proxy", "192.0.2.1", true},
		{"network without the peer", "10.0.0.0/8", true},
		{"peer itself", "127.0.0.1", false},
		{"network with the peer", "127.0.0.0/8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := strings.Replace(DefaultReaderAccess, "readerdef rp\n",
				"readerdef rp\n    useproxied yes\n    proxyfrom "+tc.from+"\n", 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			c := s.Reader(t)
			code, line := c.Cmd("proxied 10.9.8.7:1234")
			t.Logf("reply %d %s", code, line)
			isRefusal := code == 400 && strings.Contains(line, "Proxy authentication failure")
			if isRefusal != tc.refused {
				t.Errorf("proxied line from the peer with proxyfrom %s: reply %d %q, refused=%v want %v",
					tc.from, code, line, isRefusal, tc.refused)
			}
		})
	}
}

// proxyRefusal is what a peer that may not send a proxied address gets, before the connection
// is closed: the same for useproxied and haproxy.
const proxyRefusal = "400 " + PathHost + ": Proxy authentication failure."

// badProxyFrom is a proxyfrom entry that dreaderd cannot use, and why.
type badProxyFrom struct{ entry, why string }

// proxyFromCase is a readerdef's proxyfrom entries, those of them that are errors, and, for a
// list without an error, whether the peer's proxied line must be refused.
type proxyFromCase struct {
	name    string
	entries []string
	bad     []badProxyFrom
	refused bool
}

const (
	notAnAddress = "not an IPv4 or IPv6 address"
	notBits32    = "the prefix length is not a number from 0 to 32"
)

// proxyFromCases: a list that holds an entry that cannot be used (bad address, a /bits that is
// no number or out of range, a 9th entry, a value of 64 characters) is an error, also when
// another entry holds the peer, and so is a readerdef without proxyfrom. Of the other lists,
// only one that holds the peer takes the line. peer is the address the test connects from.
func proxyFromCases(peer string) []proxyFromCase {
	nine := []string{peer}
	for i := 1; i <= 8; i++ {
		nine = append(nine, fmt.Sprintf("192.0.2.%d", i))
	}
	eight := append(append([]string{}, nine[2:]...), peer)
	// 64 characters, peer/0...032: one more than the 63 that main kept of a value, which made
	// it peer/0...03, a /3 that holds the peer
	long := peer + "/" + strings.Repeat("0", 64-len(peer)-3) + "32"
	return []proxyFromCase{
		{"peer not listed", []string{"192.0.2.1"}, nil, true},
		{"peer listed", []string{peer}, nil, false},
		{"eight entries, the peer last", eight, nil, false},
		{"comment and white space after the entries", []string{"192.0.2.1 ", peer + "/32\t# the proxy"}, nil, false},
		// 0.0.0.0/0 is the way to take the line from any IPv4 peer
		{"IPv4 /0 holds the peer", []string{"0.0.0.0/0"}, nil, false},
		{"IPv6 /0 holds no IPv4 peer", []string{"::/0"}, nil, true},
		// errors
		{"no proxyfrom", nil, nil, false},
		{"bad address next to the peer", []string{peer, "10.0.0.300"}, []badProxyFrom{{"10.0.0.300", notAnAddress}}, false},
		{"bad address before the peer", []string{"10.0.0.300", peer}, []badProxyFrom{{"10.0.0.300", notAnAddress}}, false},
		{"bad addresses only", []string{"10.0.0.300", "192.0.2.999"},
			[]badProxyFrom{{"10.0.0.300", notAnAddress}, {"192.0.2.999", notAnAddress}}, false},
		{"bits not a number", []string{"10.0.0.0/x"}, []badProxyFrom{{"10.0.0.0/x", notBits32}}, false},
		{"bits empty", []string{"10.0.0.0/"}, []badProxyFrom{{"10.0.0.0/", notBits32}}, false},
		{"bits above 32", []string{peer + "/33"}, []badProxyFrom{{peer + "/33", notBits32}}, false},
		{"negative bits next to the peer", []string{peer, "127.0.0.0/-8"}, []badProxyFrom{{"127.0.0.0/-8", notBits32}}, false},
		{"IPv6 bits above 128 next to the peer", []string{peer, "2001:db8::/129"},
			[]badProxyFrom{{"2001:db8::/129", "the prefix length is not a number from 0 to 128"}}, false},
		{"nine entries, the peer first", nine, []badProxyFrom{{"192.0.2.8", "more than 8 entries"}}, false},
		{"value of 64 characters", []string{long}, []badProxyFrom{{long, "too long"}}, false},
	}
}

// proxyFromCaseOf is the case name of proxyFromCases for the peer 127.0.0.1.
func proxyFromCaseOf(name string) proxyFromCase {
	cases := proxyFromCases("127.0.0.1")
	return cases[slices.IndexFunc(cases, func(tc proxyFromCase) bool { return tc.name == name })]
}

// proxyFromLines are the proxyfrom lines of a readerdef with entries.
func proxyFromLines(entries []string) string {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString("    proxyfrom " + e + "\n")
	}
	return b.String()
}

// proxyFromErrors are the lines that dreaderd writes for the list of tc in readerdef rd of
// access, which has option (useproxied or haproxy) on: one for each entry that it cannot use,
// or the one that there is no proxyfrom. None for a good list.
func proxyFromErrors(access, rd, option string, tc proxyFromCase) []string {
	lineNo := func(line string) int { return slices.Index(strings.Split(access, "\n"), line) + 1 }
	if tc.entries == nil {
		return []string{fmt.Sprintf("dreader.access: readerdef %s (line %d): %s without proxyfrom; write proxyfrom lines with "+
			"the addresses of the proxies, or proxyfrom 0.0.0.0/0 and proxyfrom ::/0 for any peer", rd, lineNo("readerdef "+rd), option)}
	}
	var lines []string
	for _, b := range tc.bad {
		lines = append(lines, fmt.Sprintf("dreader.access: readerdef %s: proxyfrom '%s' in line %d: %s; write the address of a proxy, "+
			"or address/bits for a network of them", rd, b.entry, lineNo("    proxyfrom "+b.entry), b.why))
	}
	return lines
}

// wantProxyFromNoStart checks that dreaderd does not start with access, and says errs and
// nothing else about proxyfrom.
func wantProxyFromNoStart(t *testing.T, access string, errs []string) {
	t.Helper()
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: access})
	wantNoStart(t, s, nil, errs...)
	if n := logLines(s, "proxyfrom"); n != len(errs) {
		t.Errorf("%d log lines about proxyfrom, want %d:\n%s", n, len(errs), generalLog(s))
	}
}

// TestReaderProxyFromRejectedEntry: readerdef rp (127.0.0.1) has useproxied and the case's
// proxyfrom lines; readerdef ro reads only, for 10.9.8.7. With an entry that cannot be used, or
// without proxyfrom, dreaderd does not start: it says which readerdef, line and entry, and what
// to write. With good entries only, "proxied 10.9.8.7:1234" from 127.0.0.1, after the greeting,
// gets the greeting for 10.9.8.7 (201, readerdef ro) when an entry holds 127.0.0.1, else
// "400 e2e.test: Proxy authentication failure.". Fails on main 41b34196: dreaderd started; an
// entry that did not parse was left out (a list of only bad entries took the line from any
// peer), "/x" and "/" were read as /0, /33 and /-8 as /32, and a 9th entry was dropped.
func TestReaderProxyFromRejectedEntry(t *testing.T) {
	for _, tc := range proxyFromCases("127.0.0.1") {
		t.Run(tc.name, func(t *testing.T) {
			access := rpProxyAccess(tc.entries...)
			if errs := proxyFromErrors(access, "rp", "useproxied", tc); errs != nil {
				wantProxyFromNoStart(t, access, errs)
				return
			}
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			got := proxiedReplyFrom(t, s, "127.0.0.1")
			t.Logf("proxyfrom %q: reply %q", tc.entries, got)
			switch {
			case tc.refused && got != proxyRefusal:
				t.Errorf("proxyfrom %q: proxied line from 127.0.0.1 got %q, want %q", tc.entries, got, proxyRefusal)
			case !tc.refused && !strings.HasPrefix(got, "201 "):
				t.Errorf("proxyfrom %q: proxied line from 127.0.0.1 got %q, want the 201 greeting for 10.9.8.7", tc.entries, got)
			}
		})
	}
}

// TestReaderHAProxyFromRejectedEntry: the same lists for a haproxy readerdef hp (127.0.0.3),
// with the proxyfrom lines before "haproxy yes". With good entries only,
// "PROXY TCP4 127.0.0.1 127.0.0.3 40000 119" from 127.0.0.3 gets the greeting for 127.0.0.1
// (200, readerdef rp) when an entry holds 127.0.0.3, else the 400 and no greeting. Fails on main
// 41b34196 as TestReaderProxyFromRejectedEntry does.
func TestReaderHAProxyFromRejectedEntry(t *testing.T) {
	const proxy = "127.0.0.3"
	for _, tc := range proxyFromCases(proxy) {
		t.Run(tc.name, func(t *testing.T) {
			access := DefaultReaderAccess + "readerdef hp\n    read yes\n" + proxyFromLines(tc.entries) +
				"    haproxy yes\nend\naccess " + proxy + " hp\n"
			if errs := proxyFromErrors(access, "hp", "haproxy", tc); errs != nil {
				wantProxyFromNoStart(t, access, errs)
				return
			}
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			got := rawLineFrom(t, proxy, s.Addr, "PROXY TCP4 127.0.0.1 "+proxy+" 40000 119\r\n")
			t.Logf("proxyfrom %q: reply %q", tc.entries, got)
			switch {
			case tc.refused && got != proxyRefusal:
				t.Errorf("proxyfrom %q: PROXY header from %s got %q, want %q", tc.entries, proxy, got, proxyRefusal)
			case !tc.refused && !strings.HasPrefix(got, "200 "):
				t.Errorf("proxyfrom %q: PROXY header from %s got %q, want the 200 greeting for 127.0.0.1", tc.entries, proxy, got)
			}
		})
	}
}

// proxiedReplyFrom connects from ip, reads the greeting, sends "proxied 10.9.8.7:1234" and
// returns the reply line ("" when there is none).
func proxiedReplyFrom(t *testing.T, s *Site, ip string) string {
	t.Helper()
	c := s.dialFrom(t, ip)
	defer c.Close()
	_, line, _ := c.TryCmd("proxied 10.9.8.7:1234")
	return strings.TrimRight(line, "\r\n")
}

// rpProxyAccess is DefaultReaderAccess with useproxied and the proxyfrom entries in readerdef
// rp (127.0.0.1), and readerdef ro, read only, for 10.9.8.7.
func rpProxyAccess(entries ...string) string {
	return strings.Replace(DefaultReaderAccess, "readerdef rp\n",
		"readerdef rp\n    useproxied yes\n"+proxyFromLines(entries), 1) +
		"readerdef ro\n    read yes\nend\naccess 10.9.8.7 ro\n"
}

// TestReaderProxyFromRejectedReload: dreaderd runs with readerdef rp (useproxied, proxyfrom
// 127.0.0.1), and "proxied 10.9.8.7:1234" from 127.0.0.1 gets the 201 greeting for 10.9.8.7.
// Then dreader.access is rewritten with a bad entry, with nine entries or without proxyfrom.
// The running dreaderd logs why, and that it does not update, and the old rules stay in force:
// the line still gets the 201. A new start is refused, although the access cache of the old
// rules is there. Fails on main 41b34196: the new file was installed and dreaderd started.
func TestReaderProxyFromRejectedReload(t *testing.T) {
	for _, name := range []string{"bad address next to the peer", "nine entries, the peer first", "no proxyfrom"} {
		tc := proxyFromCaseOf(name)
		t.Run(name, func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: rpProxyAccess("127.0.0.1")})
			if got := proxiedReplyFrom(t, s, "127.0.0.1"); !strings.HasPrefix(got, "201 ") {
				t.Fatalf("before the reload: proxied line from 127.0.0.1 got %q, want the 201 greeting for 10.9.8.7", got)
			}
			access := rpProxyAccess(tc.entries...)
			errs := proxyFromErrors(access, "rp", "useproxied", tc)
			s.WriteFile(t, "dreader.access", access)
			// every connection is a pass of dreaderd's main loop, which reads a changed file
			testkit.Poll(testkit.Deadline(), func() bool {
				readerGreeting(s.Addr)
				return logLines(s, "Errors in dreader.access file - not updating") > 0
			})
			for _, l := range append(errs, "Errors in dreader.access file - not updating") {
				if logLines(s, l) == 0 {
					t.Errorf("after the reload: no log line with %q:\n%s", l, generalLog(s))
				}
			}
			if got := proxiedReplyFrom(t, s, "127.0.0.1"); !strings.HasPrefix(got, "201 ") {
				t.Errorf("after the reload: proxied line from 127.0.0.1 got %q, want the 201 greeting for 10.9.8.7, as before", got)
			}
			s.Proc.Stop()
			wantNoStart(t, s, nil, errs...)
		})
	}
}

// TestReaderProxyFromRejectedDefault: readerdef DEFAULT, which is written over the built-in one
// in cache.readerdef, is checked as any other readerdef: with useproxied, a bad entry before the
// peer's, or no proxyfrom, keeps dreaderd from starting. Fails on main 41b34196: it started, and
// took the line from 127.0.0.1.
func TestReaderProxyFromRejectedDefault(t *testing.T) {
	for _, name := range []string{"bad address before the peer", "no proxyfrom"} {
		tc := proxyFromCaseOf(name)
		t.Run(name, func(t *testing.T) {
			access := "vserverdef DEFAULT\n    hostname " + PathHost + "\nend\n" +
				"readerdef DEFAULT\n    read yes\n    useproxied yes\n" + proxyFromLines(tc.entries) + "end\n" +
				"access 127.0.0.1 DEFAULT\n"
			wantProxyFromNoStart(t, access, proxyFromErrors(access, "DEFAULT", "useproxied", tc))
		})
	}
}

// maxProxyFrom is MAXPROXYFROM in dreaderd/defs.h; proxyFromSize (accesscache_header_test.go)
// is sizeof(ProxyFrom) (pf_Family, pf_Addr[16], pf_Bits). rd_NProxyFrom and
// rd_ProxyFrom[MAXPROXYFROM] are the last fields of ReaderDef.
const maxProxyFrom = 8

// TestReaderProxyFromOldCache: a dreaderd that cannot read dreader.access at its start serves
// with the access cache of the run before, and that can be an older dreaderd's: such a
// cache.readerdef (the same ReaderDef layout) can hold a readerdef with useproxied and a count
// of 0, which meant any peer there, or a count of 1 and entries of all zero bytes (one entry of
// family AF_UNSPEC, prefix length 0). Neither takes the line from a peer. Input: readerdef pfgood
// (useproxied, proxyfrom 127.0.0.1, for 127.0.0.1), whose list in cache.readerdef is replaced
// with one of the two; the caches are then loaded again. Expected: "proxied 10.9.8.7:1234" from
// 127.0.0.1 gets the 201 greeting with the record as built, before each of the two, and the 400
// with either form. Fails on main 41b34196 for the count of 0: the line was taken (201).
func TestReaderProxyFromOldCache(t *testing.T) {
	_, spool := spoolStore(t)
	access := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef pfgood
    read yes
    useproxied yes
    proxyfrom 127.0.0.1
end
readerdef ro
    read yes
end
access 127.0.0.1 pfgood
access 10.9.8.7 ro
`
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})

	path := filepath.Join(s.Dir, "cache.readerdef")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// records: the DEFAULT, pfgood, ro, after the file's header (accesscache_header_test.go); a
	// record starts with rd_Name. good is the offset of pfgood's in the whole file.
	h, _, hasHeader := readAccessCache(t, path)
	if !hasHeader {
		t.Fatalf("cache.readerdef has no access cache header")
	}
	hdr, size := accessCacheHeaderSize, int(h.RecordSize)
	good := bytes.Index(b, []byte("pfgood\x00"))
	if good != hdr+size || len(b) != hdr+3*size {
		t.Fatalf("cache.readerdef (%d bytes, header record size %d): pfgood at %d, want record 1 of 3 after the %d-byte header",
			len(b), size, good, hdr)
	}
	ne := binary.NativeEndian
	entry := make([]byte, proxyFromSize) // 127.0.0.1/32
	ne.PutUint32(entry[0:], uint32(syscall.AF_INET))
	copy(entry[4:], []byte{127, 0, 0, 1})
	ne.PutUint32(entry[20:], 32)
	off := bytes.Index(b[good:good+size], entry) // of rd_ProxyFrom[0] in a record
	const listSize = maxProxyFrom * proxyFromSize
	if off < 4 || off+listSize > size {
		t.Fatalf("pfgood in cache.readerdef has no entry 127.0.0.1/32 at the end (offset %d of %d)", off, size)
	}
	if n := ne.Uint32(b[good+off-4:]); n != 1 {
		t.Fatalf("pfgood in cache.readerdef: count %d, want 1", n)
	}

	// install writes img as cache.readerdef: a new file and a rename, as dreaderd installs its
	// caches, and a .accesslock with another time, so that the processes load them again;
	// then it waits up to 10 s for a proxied line from 127.0.0.1 that ok accepts.
	built := bytes.Clone(b)
	stamp := 0
	install := func(img []byte, ok func(string) bool) string {
		t.Helper()
		if err := os.WriteFile(path+".tmp", img, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
		stamp++
		when := time.Now().Add(time.Duration(stamp) * time.Hour)
		if err := os.Chtimes(filepath.Join(s.Dir, ".accesslock"), when, when); err != nil {
			t.Fatal(err)
		}
		var got string
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			got = proxiedReplyFrom(t, s, "127.0.0.1")
			if ok(got) || time.Now().After(end) {
				return got
			}
		}
	}
	greeted := func(l string) bool { return strings.HasPrefix(l, "201 ") }
	refused := func(l string) bool { return l == proxyRefusal }
	for _, form := range []struct {
		name  string
		count uint32
	}{
		{"count 0 and zero entries (no proxyfrom)", 0},
		{"count 1 and zero entries (one of family AF_UNSPEC)", 1},
	} {
		if got := install(built, greeted); !greeted(got) {
			t.Fatalf("pfgood as built, put back into the cache: proxied line from 127.0.0.1 got %q, want the 201 greeting for 10.9.8.7", got)
		}
		img := bytes.Clone(built)
		ne.PutUint32(img[good+off-4:], form.count)
		clear(img[good+off : good+off+listSize])
		if got := install(img, refused); !refused(got) {
			t.Errorf("pfgood with %s in the cache: proxied line from 127.0.0.1 got %q, want %q", form.name, got, proxyRefusal)
		}
	}
}

// TestReaderProxyFromAnyPeer: a readerdef px with useproxied (haproxy) and "proxyfrom 0.0.0.0/0"
// for 127.0.0.0/8 (127.0.0.1 stays rp, for the start-up check) and readerdef ro, read only, for
// 10.9.8.7: the way to take the line from any IPv4 peer, as a readerdef without proxyfrom did.
// Input, from each of 127.0.0.3, 127.0.0.5 and 127.0.0.9: useproxied, after the greeting,
// "proxied 10.9.8.7:1234"; haproxy, "PROXY TCP4 10.9.8.7 <peer> 40000 119". Expected: the 201
// greeting for 10.9.8.7 (readerdef ro). Passes on main 41b34196 too.
func TestReaderProxyFromAnyPeer(t *testing.T) {
	for _, mode := range []string{"useproxied", "haproxy"} {
		t.Run(mode, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef rp
    read yes
    post yes
end
readerdef px
    read yes
    ` + mode + ` yes
    proxyfrom 0.0.0.0/0
end
readerdef ro
    read yes
end
access 127.0.0.0/8 px
access 127.0.0.1 rp
access 10.9.8.7 ro
`
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			for _, peer := range []string{"127.0.0.3", "127.0.0.5", "127.0.0.9"} {
				var got string
				if mode == "useproxied" {
					got = proxiedReplyFrom(t, s, peer)
				} else {
					got = rawLineFrom(t, peer, s.Addr, "PROXY TCP4 10.9.8.7 "+peer+" 40000 119\r\n")
				}
				t.Logf("%s from %s: reply %q", mode, peer, got)
				if !strings.HasPrefix(got, "201 ") {
					t.Errorf("%s with proxyfrom 0.0.0.0/0: first line from %s got %q, want the 201 greeting for 10.9.8.7", mode, peer, got)
				}
			}
		})
	}
}

// TestReaderProxyFromPlainReaderdef: a readerdef without useproxied and haproxy needs no
// proxyfrom and takes no first line as a client address. Input: readerdef rp (127.0.0.1, read
// and post) as in DefaultReaderAccess, with "proxyfrom 192.0.2.1" (a list without the peer), and
// with both options on and then off again (the last line of an option counts); from 127.0.0.1
// the first line "proxied 10.9.8.7:1234", and on a second connection
// "PROXY TCP4 10.9.8.7 127.0.0.1 40000 119". Expected: dreaderd starts and logs nothing about
// proxyfrom; the 200 greeting, "500 What?" for either line (an unknown command, not the proxy
// refusal), then DATE gets 111. A control: passes on main 41b34196 too.
func TestReaderProxyFromPlainReaderdef(t *testing.T) {
	for _, tc := range []struct{ name, lines string }{
		{"no proxyfrom", ""},
		{"proxyfrom 192.0.2.1", "    proxyfrom 192.0.2.1\n"},
		{"options on, then off", "    useproxied yes\n    haproxy yes\n    useproxied no\n    haproxy no\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n"+tc.lines, 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			for _, first := range []string{"proxied 10.9.8.7:1234", "PROXY TCP4 10.9.8.7 127.0.0.1 40000 119"} {
				c := s.dialFrom(t, "127.0.0.1")
				if !strings.HasPrefix(c.Greeting, "200 ") {
					t.Errorf("greeting %q, want 200", c.Greeting)
				}
				code, line := c.Cmd("%s", first)
				t.Logf("%q: reply %d %s", first, code, line)
				if code != 500 || strings.Contains(line, "Proxy authentication failure") {
					t.Errorf("first line %q on a readerdef without useproxied/haproxy: reply %d %q, want 500 What?", first, code, line)
				}
				c.ExpectCmd(111, "DATE")
				c.Close()
			}
			if n := logLines(s, "proxyfrom"); n != 0 {
				t.Errorf("%d log lines about proxyfrom for rp, which has neither useproxied nor haproxy:\n%s", n, generalLog(s))
			}
		})
	}
}
