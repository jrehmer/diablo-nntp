package e2e

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A malformed range must leave its 501 reply line complete before the answer
// to a following command. Check both sides of the output buffer edge.
func TestReaderBadRangeReplyTerminated(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})

	for _, command := range []string{"OVER ", "HDR Subject ", "LISTGROUP e2e.test "} {
		for _, n := range []int{495, 496, 497, 1007, 1008, 1009} {
			t.Run(strings.TrimSpace(command)+"/"+strconv.Itoa(n), func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", s.Addr, 3*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				r := bufio.NewReader(conn)
				read := func() string {
					t.Helper()
					line, err := r.ReadString('\n')
					if err != nil {
						t.Fatalf("reply before line end: %q: %v", line, err)
					}
					if !strings.HasSuffix(line, "\r\n") {
						t.Fatalf("reply lacks CRLF: %q", line)
					}
					return line
				}

				if line := read(); !strings.HasPrefix(line, "200 ") {
					t.Fatalf("greeting: %q", line)
				}
				if _, err := io.WriteString(conn, "GROUP e2e.test\r\n"); err != nil {
					t.Fatal(err)
				}
				if line := read(); !strings.HasPrefix(line, "211 ") {
					t.Fatalf("GROUP: %q", line)
				}
				if _, err := io.WriteString(conn, command+strings.Repeat("x", n)+"\r\nDATE\r\n"); err != nil {
					t.Fatal(err)
				}
				expected := "501 Bad range " + strings.Repeat("x", min(n, 496)) + "\r\n"
				line := read()
				if len(line) > 512 {
					t.Fatalf("malformed range reply exceeds 512 octets: %d", len(line))
				}
				if line != expected {
					t.Fatalf("malformed range reply: got %q, want %q", line, expected)
				}
				if line := read(); !strings.HasPrefix(line, "111 ") {
					t.Fatalf("DATE reply: %q", line)
				}
			})
		}
	}
}
