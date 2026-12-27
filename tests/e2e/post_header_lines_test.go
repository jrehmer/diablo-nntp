package e2e

// What POST says about a header that has a NUL, or that begins with a continuation line.
//
// dreaderd puts its own Path line before the header of a post and passes the lines of the post on
// as they came, so the post server (a real diablo here) reads other bytes than the copies of the
// values that dreaderd checks.

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	plineNul  = "441 Header contains a NUL"
	plineFold = "441 First header line starts with a space or TAB"
)

// plineFeeds: the reader (127.0.0.1) posts; staff takes e2e.staff only, and far all groups, but
// nothing that has far.example in its Path.
const plineFeeds = GlobalLabel + `label peer
    inhost ` + PeerIP + `
    addgroup *
end
label reader
    inhost 127.0.0.1
    alias dummy
    addgroup *
end
label staff
    alias staff.example
    addgroup e2e.staff
end
label far
    alias far.example
    addgroup *
end
`

// plineQueued: does the queue of the label have the article id?
func plineQueued(t *testing.T, feeder *Site, label, id string) bool {
	t.Helper()
	return strings.Contains(strings.Join(feeder.queue(t, label), "\n"), id)
}

// TestPostHeaderNulOrFold: posts with a NUL in a header line, or whose first line starts with a
// space or TAB, get 441, and nothing of them reaches the post server. The poster may post to e2e.test
// only.
// Controls: the plain post, one with a NUL in its body, one with folded header lines, and one with a
// folded Path line of its own, which dreaderd takes out: 240, the post is queued for far and not for staff,
// and its Path is the one that dreaderd and the feeder made.
// **Fails** without the check: 240, the post with e2e.staff behind the NUL is queued for staff, and the
// one whose first line names far.example is not queued for far.
func TestPostHeaderNulOrFold(t *testing.T) {
	r, feeder := hdotChain(t, plineFeeds, nil, hdotPostAccess, nil)
	for _, tc := range []struct {
		name  string
		ng    string   // Newsgroups:
		at    int      // where lines go in: after that many of From, Newsgroups, Subject, Message-ID
		lines []string // further header lines
		body  string
		want  string // the start of the reply
	}{
		{"control-plain", "e2e.test", 0, nil, "body", "240"},
		{"control-nul-body", "e2e.test", 0, nil, "a\x00b", "240"},
		{"control-nul-body-first", "e2e.test", 0, nil, "\x00", "240"},
		{"control-folded", "e2e.test", 3, []string{" of folded", "\tlines"}, "body", "240"},
		{"control-own-path", "e2e.test", 0, []string{"Path: a!b", "\t!far.example!c"}, "body", "240"},
		{"control-group", "e2e.test,", 2, []string{"\te2e.staff"}, "body", "441 Nonexistent"},

		{"nul-group-behind", "e2e.test\x00", 2, []string{"\t,e2e.staff"}, "body", plineNul},
		{"nul-group-fold", "e2e.test,\x00", 2, []string{" e2e.staff"}, "body", plineNul},
		{"nul-group-same-line", "e2e.test\x00,e2e.staff", 0, nil, "body", plineNul},
		{"nul-group-status-n", "e2e.test\x00", 2, []string{"\t,e2e.nopost"}, "body", plineNul},
		{"nul-group-moderated", "e2e.test\x00", 2, []string{"\t,e2e.mod"}, "body", plineNul},
		{"nul-subject", "e2e.test", 3, []string{"\ta\x00b"}, "body", plineNul},
		{"nul-distribution", "e2e.test", 2, []string{"Distribution: a\x00", " ,b"}, "body", plineNul},
		{"nul-cancel", "e2e.test", 2, []string{"Control: cancel <a@b.example>\x00", "\tx"}, "body", plineNul},
		{"nul-supersedes", "e2e.test", 2, []string{"Supersedes: <a@b.example>\x00x"}, "body", plineNul},
		{"nul-unknown", "e2e.test", 2, []string{"X-Note: \x00"}, "body", plineNul},
		{"nul-name", "e2e.test", 2, []string{"X-\x00Note: x"}, "body", plineNul},
		{"nul-line", "e2e.test", 2, []string{"\x00"}, "body", plineNul},
		{"nul-cr-line", "e2e.test", 2, []string{"\r\x00"}, "body", plineNul},
		{"nul-bare-LF", "e2e.test", 2, []string{"X-Note: a\x00\n"}, "body", plineNul},
		{"nul-first-line", "e2e.test", 0, []string{"\x00X-Note: x"}, "body", plineNul},
		{"nul-last-line", "e2e.test", 4, []string{"X-Note: x\x00"}, "body", plineNul},

		{"fold-space", "e2e.test", 0, []string{" far.example!x"}, "body", plineFold},
		{"fold-tab", "e2e.test", 0, []string{"\t!far.example!x"}, "body", plineFold},
		{"fold-two-lines", "e2e.test", 0, []string{" x", " !far.example"}, "body", plineFold},
		{"fold-blank", "e2e.test", 0, []string{" "}, "body", plineFold},
		{"fold-bare-LF", "e2e.test", 0, []string{" far.example!x\n"}, "body", plineFold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			head := hdotPut([]string{"From: Poster <poster@example.invalid>", "Newsgroups: " + tc.ng,
				"Subject: header lines", "Message-ID: " + id}, tc.at, tc.lines...)
			_, line := hdotPost(t, r, hdotRaw(append(head, "", tc.body)...))
			if !strings.HasPrefix(line, tc.want) {
				t.Errorf("POST with %q, Newsgroups %q: %q, want %s", tc.lines, tc.ng, line, tc.want)
			}
			p := feeder.Peer(t)
			defer p.Close()
			code, _ := p.Cmd("STAT %s", id)
			if !strings.HasPrefix(line, "240") {
				if code == 223 {
					t.Errorf("the post was refused, but the feeder has it")
				}
				return
			}
			if code != 223 {
				t.Fatalf("the post was taken, but the feeder does not have it: %d", code)
			}
			if !hdotEventually(5, func() bool { return plineQueued(t, feeder, "far", id) }) {
				t.Errorf("the post is not queued for far")
			}
			time.Sleep(200 * time.Millisecond)
			if plineQueued(t, feeder, "staff", id) {
				t.Errorf("the post is queued for staff, which takes e2e.staff only")
			}
			got := hdotHead(p, id)
			i := slices.IndexFunc(got, func(l string) bool { return strings.HasPrefix(l, "Path: ") })
			if i < 0 || i+1 >= len(got) || strings.HasPrefix(got[i+1], " ") || strings.HasPrefix(got[i+1], "\t") ||
				strings.Contains(got[i], "far.example") || !strings.HasSuffix(got[i], "not-for-mail") {
				t.Errorf("the Path at the feeder is not dreaderd's own: %q", got)
			}
			if strings.HasPrefix(tc.name, "control-nul") {
				p.ExpectCmd(222, "BODY %s", id)
				if body := p.ReadDotLines(); !slices.Equal(body, []string{tc.body}) {
					t.Errorf("the body at the feeder: %q, want %q", body, tc.body)
				}
			}
		})
	}
}
