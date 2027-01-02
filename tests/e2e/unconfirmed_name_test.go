package e2e

import (
	"strings"
	"testing"
)

// TestUnconfirmedNameNotLogged (D-275): the client is let in by its address, through a readerdef
// with useverifieddns, or through one without it when a later access line for a host name fits its
// reverse name. When that name does not lead back to the address (another one, or the forward lookup
// fails; resolver shim) the log and the NNTP-Posting-Host of a post have the address; when it does,
// they have the name.
func TestUnconfirmedNameNotLogged(t *testing.T) {
	sh := buildDNSShim(t)
	const defs = "vserverdef DEFAULT\n    hostname " + PathHost + "\n    postpath " + PathHost + "\n    rfc5537 no\nend\n" +
		"readerdef rp\n    read yes\n    post yes\nend\n" +
		"readerdef verified\n    read yes\n    post yes\n    useverifieddns yes\nend\n"
	for _, c := range []struct{ name, lines string }{
		{"useverifieddns", "access 127.0.0.0/8 verified\n"},
		{"later line for a host name", "access 127.0.0.0/8 rp\naccess *.bench.test rp\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			pc, post := newPostCapture(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: defs + c.lines,
				Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_COUNT=" + sh.log}})
			for _, cl := range []struct{ ip, want string }{
				{"127.7.1.1", "127.7.1.1"}, // x-7-1-1.bench.test, which has another address
				{"127.6.1.1", "127.6.1.1"}, // t-6-1-1.bench.test, whose lookup fails
				{denyGoodIP, "h-1-0-1.bench.test"},
			} {
				conn := s.dialFrom(t, cl.ip)
				if !strings.HasPrefix(conn.Greeting, "200") {
					t.Fatalf("from %s: greeting %q, want 200", cl.ip, conn.Greeting)
				}
				mid := msgID(t)
				head := pc.post(t, conn, "Message-ID: "+mid)
				conn.ExpectCmd(205, "QUIT")
				if got := headerValue(head, "NNTP-Posting-Host"); got != cl.want {
					t.Errorf("from %s: NNTP-Posting-Host %q, want %q", cl.ip, got, cl.want)
				}
				waitLogLines(t, s, 1, "post ok "+mid)
				if logLines(s, "post ok "+mid, " "+cl.want+" ("+cl.ip+":") != 1 {
					t.Errorf("from %s: no \"post ok\" line with %q:\n%s", cl.ip, cl.want, generalLog(s))
				}
			}
		})
	}
}
