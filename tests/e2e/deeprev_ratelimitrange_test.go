package e2e

import "testing"

// TestDeepRevRatelimitRangeEqualBounds (L4-03): "ratelimitrange low-high" in a readerdef
// varies the rate limit of a session between low and high percent. dreader.access accepted
// low == high ("80-80"), and the reader then computed "random % (high - low)" for every write
// to such a client (dreaderd/mbuf.c, MBFlush()): a division by zero, SIGFPE on x86, which
// ends the reader process and with it every client it serves; the next client of that
// readerdef ends the next reader.
//
// Such a range is an error in dreader.access, and dreaderd does not start with it (D-529).
func TestDeepRevRatelimitRangeEqualBounds(t *testing.T) {
	access := `vserverdef DEFAULT
    hostname ` + PathHost + `
end
readerdef rp
    read yes
    post yes
end
readerdef limited
    read yes
    ratelimit 100000
    ratelimitrange 80-80
end
access 127.0.0.1 rp
access ` + PeerIP + ` limited
`
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true, Access: access})
	wantNoStart(t, s, nil, "dreader.access: bad 'ratelimitrange' in line 11")
}
