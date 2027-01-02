package e2e

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newnewsTurnsNames is how many names of groups that do not exist newnewsTurnsLine puts between
// the two groups: 1000 turns of 100 groups, and the line stays under CLIENT_MAXLINE (1 MiB).
const newnewsTurnsNames = 100000

// newnewsTurnsLine returns a NEWNEWS line for e2e.test, n missing groups and
// e2e.other. A list of plain names is walked from its end: e2e.other first, e2e.test last.
func newnewsTurnsLine(n int) string {
	var sb strings.Builder
	sb.WriteString("NEWNEWS e2e.test")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, ",x%07d", i)
	}
	sb.WriteString(",e2e.other 000101 000000 GMT\r\n")
	return sb.String()
}

// newnewsTurnsDial connects to the reader and reads the greeting.
func newnewsTurnsDial(t *testing.T, s *Site) (net.Conn, *bufio.Reader) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", s.Addr, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	nc.SetDeadline(time.Now().Add(120 * time.Second))
	r := bufio.NewReaderSize(nc, 1<<16)
	if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "20") {
		t.Fatalf("greeting %q %v", l, err)
	}
	return nc, r
}

// newnewsTurnsArrived returns what r's connection has received and nobody has read yet, without
// waiting for more.
func newnewsTurnsArrived(t *testing.T, nc net.Conn, r *bufio.Reader) string {
	t.Helper()
	buf := make([]byte, 1<<16)
	n, err := r.Read(buf[:r.Buffered()])
	if err != nil {
		t.Fatal(err)
	}
	rc, err := nc.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Read(func(fd uintptr) bool {
		if m, err := syscall.Read(int(fd), buf[n:]); err == nil && m > 0 {
			n += m
		}
		return true // also when nothing is there: do not wait
	}); err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

// TestReaderNewnewsTurns (D-250): readerforks 1, one article each in e2e.other and e2e.test. A
// client sends NEWNEWS for these two with 100,000 names of missing groups between them, and a
// DATE, in one write, and reads the 230. Then another client of the same reader process sends
// DATE. Its 111 must come while the list is still going on: when it is there, the final "." of
// the list has not arrived at the first client. The list then has the two message-ids, in the
// order of the walk, and nothing else, and the DATE after it is answered after its ".".
//
// Without the turns the walk is one pass, which sends the 230 and the whole list together, before
// any other client is served: the "." is there each time, on a host of any speed. With them some
// 1000 turns are left when the 230 arrives. Only a test process that gets no CPU until all of
// them are done can miss that, so the test tries it up to five times.
//
// Then a client leaves in the middle of such a list: the reader process goes on serving the others.
func TestReaderNewnewsTurns(t *testing.T) {
	st, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	idTest, idOther := msgID(t), msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(idTest, "e2e.test", "newnews turns", "body"))
	feedReader(t, s, st, "e2e.other", newArticle(idOther, "e2e.other", "newnews turns", "body"))
	largeGroupHighIn(t, s, "e2e.test", 1)
	largeGroupHighIn(t, s, "e2e.other", 1)

	line := newnewsTurnsLine(newnewsTurnsNames)
	other, otherR := newnewsTurnsDial(t, s)
	date := func(when string) {
		t.Helper()
		fmt.Fprintf(other, "DATE\r\n")
		if l, err := otherR.ReadString('\n'); err != nil || !strings.HasPrefix(l, "111 ") {
			t.Fatalf("the other client's DATE %s: %q %v, want 111", when, l, err)
		}
	}
	start := func() (net.Conn, *bufio.Reader) {
		t.Helper()
		nc, r := newnewsTurnsDial(t, s)
		if _, err := nc.Write([]byte(line + "DATE\r\n")); err != nil {
			t.Fatalf("writing the NEWNEWS line (%d bytes): %v", len(line), err)
		}
		if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, "230 ") {
			t.Fatalf("NEWNEWS: %q %v, want 230", l, err)
		}
		return nc, r
	}

	served := false
	for try := 1; try <= 5 && !served; try++ {
		nc, r := start()
		date("during the NEWNEWS")
		list := newnewsTurnsArrived(t, nc, r)
		served = !strings.Contains("\r\n"+list, "\r\n.\r\n")
		for !strings.Contains(list, "\r\n111 ") || !strings.HasSuffix(list, "\r\n") {
			l, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("the NEWNEWS list and the DATE after it: %v after %q", err, list+l)
			}
			list += l
		}
		if want := idOther + "\r\n" + idTest + "\r\n.\r\n111 "; !strings.HasPrefix(list, want) || strings.Count(list, "\r\n") != 4 {
			t.Fatalf("the NEWNEWS list and the DATE after it: %q, want %q", list, want)
		}
		nc.Close()
	}
	if !served {
		t.Errorf("the other client of the reader process got its DATE only after the whole NEWNEWS list, in five tries")
	}

	nc, _ := start()
	nc.Close()
	for i := 0; i < 20; i++ {
		date("after the client of a NEWNEWS list left")
	}
}

// TestReaderNewnewsAfterIdle (D-250): idletimeout 5, and a client that sends NEWNEWS after 6 quiet
// seconds. The idle check runs every 30 seconds, so the command is mostly there before it; its line
// is short, as it also runs when only a part of a line has come. The walk, which takes four passes,
// must not be taken for idle time in the first of them: the list
// comes, and the DATE after it is answered. Passes before the turns too. When the idle check came
// before the command, the client gets its 400 and tries again.
func TestReaderNewnewsAfterIdle(t *testing.T) {
	_, spool := spoolStore(t)
	access := strings.Replace(DefaultReaderAccess, "readerdef rp\n", "readerdef rp\n    allownewnews yes\n    idletimeout 5\n", 1)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	for try := 1; try <= 3; try++ {
		nc, r := newnewsTurnsDial(t, s)
		time.Sleep(6 * time.Second)
		if _, err := nc.Write([]byte(newnewsTurnsLine(300) + "DATE\r\n")); err != nil {
			continue // closed by the idle check
		}
		l, err := r.ReadString('\n')
		if err != nil || strings.HasPrefix(l, "400 ") {
			continue
		}
		if !strings.HasPrefix(l, "230 ") {
			t.Fatalf("NEWNEWS after 6 quiet seconds: %q, want 230", l)
		}
		for _, want := range []string{".", "111 "} {
			if l, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(l, want) {
				t.Fatalf("after the 230: %q %v, want %q", l, err, want)
			}
		}
		return
	}
	t.Fatal("the idle check came before the command in three tries")
}
