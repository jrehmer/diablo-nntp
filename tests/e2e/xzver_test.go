package e2e

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"math/rand"
	"net"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// xzverSite returns a reader site with the given dreader.access and 300 articles in e2e.test,
// and a reader connection that has selected the group. Each article has a subject of 900 random
// characters, so that the group's XZVER reply is over 200 KB compressed.
func xzverSite(t *testing.T, access string) (*Site, *client.Conn) {
	t.Helper()
	const n = 300
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+-"
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access,
		// glibc: keep the roughly 300 KiB deflate states below a fixed mmap threshold.
		// Retain the test heap so freed states can be reused across the measured groups.
		Env:    []string{"MALLOC_MMAP_THRESHOLD_=4194304", "MALLOC_TRIM_THRESHOLD_=1073741824"},
		Config: map[string]string{"readerthreads": "100"}, // one reader process: two groups of 32 clients and one more
		Files:  map[string]string{"dexpire.ctl": "*:x30:a1000\n"}})
	rnd := rand.New(rand.NewSource(1))
	var arts [][]string
	for range n {
		subj := make([]byte, 900)
		for i := range subj {
			subj[i] = chars[rnd.Intn(len(chars))]
		}
		arts = append(arts, newArticle(msgID(t), "e2e.test", string(subj), "body"))
	}
	feedReader(t, s, st, "e2e.test", arts...)
	c := s.Reader(t)
	testkit.WaitFor(t, testkit.Deadline(), "the articles in GROUP e2e.test", func() bool {
		_, line := c.Cmd("GROUP e2e.test")
		return strings.HasPrefix(line, "211 300 ")
	})
	return s, c
}

// inflate reads one zlib stream from c, no byte beyond its end (c.R is an io.ByteReader).
func inflate(t *testing.T, c *client.Conn) ([]byte, error) {
	t.Helper()
	if err := c.Conn.SetReadDeadline(time.Now().Add(testkit.Deadline())); err != nil {
		t.Fatal(err)
	}
	zr, err := zlib.NewReader(c.R)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// TestXzverReply (D-454): the XZVER reply is a 224 line and one zlib stream, which holds the
// lines XOVER sends and the final dot; the reply to the next command follows the stream.
func TestXzverReply(t *testing.T) {
	_, c := xzverSite(t, DefaultReaderAccess)
	c.ExpectCmd(224, "XOVER 1-")
	want := c.RawUntilDot()
	if n := bytes.Count(want, []byte("\r\n")); n != 301 {
		t.Fatalf("XOVER 1-: %d lines, want 300 and the dot", n)
	}
	c.MustSend("XZVER 1-\r\nDATE\r\n")
	c.ExpectStatus(224, "XZVER 1-")
	got, err := inflate(t, c)
	if err != nil {
		t.Fatalf("XZVER 1-: %v after %d inflated bytes", err, len(got))
	}
	if !bytes.Equal(got, want) {
		t.Errorf("XZVER 1- inflates to %d bytes that are not the %d bytes of XOVER 1-", len(got), len(want))
	}
	c.ExpectStatus(111, "DATE after XZVER")
}

// TestXzverLongHeaders (D-600): the articles have Subjects of 60000 times "a", of 14000 and then 59000
// random octets, and of 200000 random octets, more than the 64 KiB that dreaderd gives deflate() at a time.
// XZVER of one, of the middle two and of all inflates to the lines of XOVER, and the DATE sent with it is
// answered.
// **Fails** without the fix: a value of 60000 octets or more is missing. zlib keeps the 14000 octets
// until the 59000 come, which is more than 64 KiB then: that part was lost, and the list did not inflate.
func TestXzverLongHeaders(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	rnd := rand.New(rand.NewSource(1))
	random := func(n int) string {
		b := make([]byte, 0, n)
		for len(b) < n {
			if c := byte(rnd.Intn(256)); !strings.ContainsRune("\x00\t\r\n ", rune(c)) {
				b = append(b, c)
			}
		}
		return string(b)
	}
	for _, subj := range []string{strings.Repeat("a", 60000), random(14000), random(59000), random(200000)} {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", subj, "body"))
	}
	for _, tc := range []struct {
		ran    string
		octets int
	}{{"1", 60000}, {"2-3", 73000}, {"4", 200000}, {"1-", 333000}} {
		c := s.Reader(t) // a new one: after a list that does not inflate this one is out of step
		c.MaxLine = -1
		waitCount(t, c, "e2e.test", 4)
		c.ExpectCmd(224, "XOVER %s", tc.ran)
		want := c.RawUntilDot()
		c.MustSend("XZVER " + tc.ran + "\r\nDATE\r\n")
		c.ExpectStatus(224, "XZVER "+tc.ran)
		got, err := inflate(t, c)
		if err != nil || len(want) < tc.octets || !bytes.Equal(got, want) {
			t.Errorf("XZVER %s inflates to %d octets (%v), want the %d octets of XOVER, more than %d", tc.ran, len(got), err, len(want), tc.octets)
			continue
		}
		c.ExpectStatus(111, "DATE after XZVER "+tc.ran)
	}
}

// TestXzverHalfCloseFreesState (D-253): a client sends XZVER, shuts down its sending side and
// does not read. The list stops when the buffers are full, and the reader closes the connection in
// the middle of the list: at the latest when none of the output has gone out for idletimeout, which
// it checks every 30 seconds. Before the fix the deflate state of the reply (about 260 KB) stayed
// in the reader process, one per connection. The memory is compared between two groups of 32
// clients that close with a reset, whose lists are ended and freed. Between them, 32 clients are
// closed in the middle of the list: if they leave their states behind, the last group needs new
// memory, 8 MB.
func TestXzverHalfCloseFreesState(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/PID/status")
	}
	// txbufsize 512: the reply must not fit into dreaderd's output buffer and the socket buffers.
	// Only here: FreeBSD sends less than 10 KB/s with it.
	s, busy := xzverSite(t, accessWith("txbufsize 512\n    idletimeout 5\n    maxconnperhost 100")) // busy's commands make the reader's loop turn
	reader := readerPids(t, s, 1)[0]
	exit := regexp.MustCompile(fmt.Sprintf(`\[%d/\d+\] \$ exit articles`, reader)) // not the feed's
	exits := func() int { return len(exit.FindAllString(generalLog(s), -1)) }
	whole := func() int { return strings.Count(generalLog(s), "MZFinish:") } // the lists that came to their end
	const clients = 32
	group := func(halfClose bool) {
		t.Helper()
		ended, done := exits(), whole()
		var ncs []*net.TCPConn
		for range clients {
			c := s.Reader(t)
			nc := c.Conn.(*net.TCPConn)
			if err := nc.SetReadBuffer(4096); err != nil {
				t.Fatal(err)
			}
			c.ExpectCmd(211, "GROUP e2e.test")
			c.ExpectCmd(224, "XZVER 1-")
			ncs = append(ncs, nc)
		}
		for _, nc := range ncs {
			var err error
			if halfClose {
				err = nc.CloseWrite()
			} else if err = nc.SetLinger(0); err == nil {
				err = nc.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		testkit.WaitFor(t, 150*time.Second, "the reader to close the clients", func() bool {
			for range 50 {
				busy.ExpectCmd(111, "DATE")
			}
			return exits() == ended+clients
		})
		if !halfClose {
			return
		}
		if n := whole() - done; n != 0 {
			t.Fatalf("the scenario did not develop: %d of the %d lists came to their end", n, clients)
		}
		for _, nc := range ncs {
			nc.Close()
		}
	}
	group(false)
	r0 := feederRSSKiB(t, reader)
	group(true)
	group(false)
	r1 := feederRSSKiB(t, reader)
	t.Logf("reader %d: %d KiB resident before, %d KiB after %d XZVER replies cut off", reader, r0, r1, clients)
	// a sanitizer build keeps freed memory in quarantine, so its size says nothing
	if r1-r0 > 3*1024 && !asanBuild() {
		t.Errorf("%d XZVER replies cut off grew the reader's resident memory by %d KiB, want it flat", clients, r1-r0)
	}
}
