package e2e

import (
	"bytes"
	"compress/zlib"
	"errors"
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
		Config: map[string]string{"readerthreads": "32"},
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

// TestXzverHalfCloseFreesState (D-253): a client sends XZVER, shuts down its sending side and
// does not read. The list stops when the buffers are full, and the reader, which looks every
// 50 passes whether a client it only writes to is gone, closes the connection in the middle of
// the list. Before the fix the deflate state of the reply (about 260 KB) stayed in the reader
// process, one per connection. Eight clients at a time, after one round that sets up what the
// reader keeps; 40 of them must leave the reader's resident memory flat.
func TestXzverHalfCloseFreesState(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/PID/status")
	}
	// txbufsize 512: the reply must not fit into dreaderd's output buffer and the socket buffers.
	// Only here: FreeBSD sends less than 10 KB/s with it.
	s, busy := xzverSite(t, accessWith("txbufsize 512")) // busy's commands make the reader's loop turn
	reader := readerPids(t, s, 1)[0]
	exit := regexp.MustCompile(fmt.Sprintf(`\[%d/\d+\] \$ exit articles`, reader)) // not the feed's
	exits := func() int { return len(exit.FindAllString(generalLog(s), -1)) }
	round := func() {
		t.Helper()
		before := exits()
		var cs []*client.Conn
		for range 8 {
			c := s.Reader(t)
			nc := c.Conn.(*net.TCPConn)
			if err := nc.SetReadBuffer(4096); err != nil {
				t.Fatal(err)
			}
			c.ExpectCmd(211, "GROUP e2e.test")
			c.ExpectCmd(224, "XZVER 1-")
			if err := nc.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			cs = append(cs, c)
		}
		testkit.WaitFor(t, testkit.Deadline(), "the close of the clients that half-closed", func() bool {
			for range 50 {
				busy.ExpectCmd(111, "DATE")
			}
			return exits() == before+len(cs)
		})
		for _, c := range cs {
			if b, err := inflate(t, c); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("the scenario did not develop: XZVER gave %d inflated bytes and %v, want a list cut off", len(b), err)
			}
			c.Close()
		}
	}
	round()
	r0 := feederRSSKiB(t, reader)
	const rounds = 5
	for range rounds {
		round()
	}
	r1 := feederRSSKiB(t, reader)
	t.Logf("reader %d: %d KiB resident before, %d KiB after %d XZVER replies cut off", reader, r0, r1, 8*rounds)
	// a deflate state per reply would be 40 x 260 KB = 10 MB; a sanitizer build keeps freed
	// memory in quarantine, so its size says nothing
	if r1-r0 > 3*1024 && !asanBuild() {
		t.Errorf("%d XZVER replies cut off grew the reader's resident memory by %d KiB, want it flat", 8*rounds, r1-r0)
	}
}
