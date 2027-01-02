package e2e

// localspool=: what dreaderd takes from a WHEREIS reply, and what it sends of a file
// (dreaderd/dfa.c), compared with the same article fetched over NNTP.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestLocalspoolWhereisTooLarge (D-422): a fake spool server names the file of an article with an
// offset or a length of 2^32 and more, a length of 2^31 and more, or both close to 2^63. The file is not used for the reply: the
// article is fetched with ARTICLE, the client gets all of it by message-id and its body by
// number, and the next command is answered. The control is the right offset and length: no
// ARTICLE. Fails before the fix with 2^32: the value lost its upper bits. A length then cut the
// article off inside a line, and the reply had no end; an offset into the body gave an empty
// body by number.
func TestLocalspoolWhereisTooLarge(t *testing.T) {
	id := msgID(t)
	art := newArticle(id, "e2e.test", "whereis", "first line", "last line")
	text := strings.Join(art, "\n") + "\n"
	size, body := int64(len(text)), int64(strings.Index(text, "\n\n")+2)
	for _, tc := range []struct {
		name           string
		offset, length int64
		article        int // ARTICLE commands that the spool server gets for the two requests
	}{
		{"right values", 0, size, 0},
		{"length over 2^32", 0, 1<<32 + size - 8, 2},
		{"offset over 2^32", 1<<32 + body, size - body, 2},
		{"length over 2^31", 0, 1<<31 + size, 2},
		{"both close to 2^63", 1<<63 - 1000, 1<<63 - 1000, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.art"), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			sp := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.LineHandler(
				func(_ *fakeserver.Conn, line string) ([]string, bool) {
					switch cmd, _, _ := strings.Cut(strings.ToLower(line), " "); cmd {
					case "whereis":
						return []string{fmt.Sprintf("223 0 whereis %s in a.art offset %d length %d", id, tc.offset, tc.length)}, false
					case "article":
						return slices.Concat([]string{"220 0 article " + id}, art, []string{"."}), false
					}
					return []string{"500 unknown command"}, false
				})})
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: sp.Addr(), Files: map[string]string{
				"dserver.hosts": fmt.Sprintf("127.0.0.1\ts1p%d localspool=%s\n", sp.Port(), dir)}})
			lsStore(t, s, art)
			c := s.Reader(t)
			waitCount(t, c, "e2e.test", 1)
			c.ExpectCmd(222, "BODY 1")
			if err := client.ExpectLines(c.ReadDotLines(), []string{"first line", "last line"}); err != nil {
				t.Errorf("BODY 1: %v", err)
			}
			c.ExpectCmd(220, "ARTICLE %s", id)
			if err := client.ExpectLines(c.ReadDotLines(), lsRewritten(art)); err != nil {
				t.Errorf("ARTICLE: %v", err)
			}
			c.ExpectCmd(111, "DATE")
			if w, a := sp.Count("WHEREIS"), sp.Count("ARTICLE"); w != 2 || a != tc.article {
				t.Errorf("the reader sent %d whereis and %d article, want 2 and %d", w, a, tc.article)
			}
		})
	}
}
