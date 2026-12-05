package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// nestedMime returns the headers and body of an article whose parts are in a multipart nested
// depth levels deep: the article is a multipart/mixed with boundary lvl01, whose one part is a
// multipart/mixed with boundary lvl02, and so on; the parts are those of the innermost one.
func nestedMime(depth int, parts ...[]string) (extra, body []string) {
	bnd := func(k int) string { return fmt.Sprintf("lvl%02d", k) }
	body = mpBody(bnd(depth), parts...)
	for k := depth - 1; k >= 1; k-- {
		body = mpBody(bnd(k), append([]string{"Content-Type: multipart/mixed; boundary=" + bnd(k+1), ""}, body...))
	}
	return []string{"Mime-Version: 1.0", "Content-Type: multipart/mixed; boundary=" + bnd(1)}, body
}

// TestArttypeNestedMimeDepth: the article type (lib/arttype.c) follows MIME multiparts through
// 64 levels (BND_NUM) and classifies an article nested deeper as a binary. An article with a
// binary part in a multipart nested 1 to 8 or 64 levels deep (a base64 application/octet-stream
// part of 3 lines, a base64 text/plain part that decodes to random data) is a binary: dfeedtest
// -a gives the binary bit, and the IFILTER label with `arttypes binary` refuses it (437). An
// article with only text parts (plain, and a base64 text/plain part that decodes to text) at
// the same depths is text and is accepted (235). An article with a multipart nested 65 deep is
// a binary, also when all its parts are text.
//
// With `textbinary 4k` in the label as well, a text part with a uuencoded file of 732 bytes is
// measured at depths 1, 8 and 64 (TextBinaryType 001100, TextBinarySize 732) and the article is
// accepted, also when that part is in the outermost multipart before a chain 64 deep. An article
// with a multipart nested 65 deep is a binary that textbinary does not measure (TBOther:
// TextBinaryType none) and is refused, with or without the file, and also when the file and its
// text are in the outermost multipart.
func TestArttypeNestedMimeDepth(t *testing.T) {
	ifilter := func(extra string) string {
		return DefaultNewsfeeds + "label IFILTER\n    addgroup *\n    delgroup *.bina*\n    arttypes binary\n" + extra + "end\n"
	}
	s := NewSite(t, SiteOptions{Newsfeeds: ifilter("")})
	plain := []string{"Content-Type: text/plain; charset=UTF-8", "", "Notes on the attached file.", "They are plain text."}
	octet := append([]string{"Content-Type: application/octet-stream; name=\"data.bin\"", "Content-Transfer-Encoding: base64", ""}, b64Wrap(randBytes(150, 21), 76)...)
	b64Data := append([]string{"Content-Type: text/plain; charset=UTF-8", "Content-Transfer-Encoding: base64", ""}, b64Wrap(randBytes(150, 22), 76)...)
	check := func(t *testing.T, binary bool, depth int, parts ...[]string) {
		t.Helper()
		extra, body := nestedMime(depth, parts...)
		got := artTypeOf(t, s, atArticle(extra, body))
		if (got&atBinary != 0) != binary {
			t.Errorf("ArtType=%06x, want binary=%v", got, binary)
		}
		if got&(atMIME|atMultipart) != atMIME|atMultipart {
			t.Errorf("ArtType=%06x, want the MIME and multipart bits", got)
		}
		want := "235"
		if binary {
			want = "437"
		}
		if line := offerHeaders(t, s, "comp.test", extra, body); !strings.HasPrefix(line, want) {
			t.Errorf("IHAVE: %q, want %s", line, want)
		}
	}
	for depth := 1; depth <= 8; depth++ {
		t.Run(fmt.Sprintf("octet-stream/depth=%d", depth), func(t *testing.T) {
			check(t, true, depth, plain, octet)
		})
		t.Run(fmt.Sprintf("base64 data in text/depth=%d", depth), func(t *testing.T) {
			check(t, true, depth, plain, b64Data)
		})
		t.Run(fmt.Sprintf("plain text/depth=%d", depth), func(t *testing.T) {
			check(t, false, depth, plain, plain)
		})
		t.Run(fmt.Sprintf("base64 text/depth=%d", depth), func(t *testing.T) {
			check(t, false, depth, plain, b64TextPart())
		})
	}
	t.Run("plain text/depth=64", func(t *testing.T) {
		check(t, false, 64, plain, plain)
	})
	t.Run("base64 text/depth=64", func(t *testing.T) {
		check(t, false, 64, plain, b64TextPart())
	})
	t.Run("octet-stream/depth=64", func(t *testing.T) {
		check(t, true, 64, plain, octet)
	})
	t.Run("base64 data in text/depth=64", func(t *testing.T) {
		check(t, true, 64, plain, b64Data)
	})
	t.Run("plain text/depth=65", func(t *testing.T) {
		check(t, true, 65, plain, plain)
	})

	// textbinary: the same type and IFILTER checks, and the measure dfeedtest -a shows.
	tb := NewSite(t, SiteOptions{Newsfeeds: ifilter("    textbinary 4k\n")})
	measure := func(t *testing.T, lines []string) (tbType, tbSize string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(tb.Bin, "dfeedtest"), "-a")
		cmd.Dir = tb.Dir
		cmd.Env = append(os.Environ(), tb.Env...)
		cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("dfeedtest -a: %v\n%s", err, out)
		}
		tbType, tbSize = "-", "-"
		for _, l := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "TextBinaryType: "); ok {
				tbType = v
			}
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "TextBinarySize: "); ok {
				tbSize = v
			}
		}
		return tbType, tbSize
	}
	// a text part with a uuencoded file of 12 lines of 61 characters (732 bytes)
	uuPart := append([]string{"Content-Type: text/plain", "", "Here is the small program I mentioned, uuencoded.", "begin 644 prog.bin"},
		atLines(12, 60, uuAlphabet, "M")...)
	uuPart = append(uuPart, "end")
	for _, c := range []struct {
		name   string
		depth  int
		outer  []string // a part of the outermost multipart, before the nested ones
		parts  [][]string
		binary bool
		tbType string // TextBinaryType of dfeedtest -a: the type the label is checked again with
		tbSize string // TextBinarySize: the bytes of encoded data measured
		want   string
	}{
		{"text with a small uuencoded file", 1, nil, [][]string{plain, uuPart}, true, "001100", "732", "235"},
		{"text with a small uuencoded file", 8, nil, [][]string{plain, uuPart}, true, "001100", "732", "235"},
		{"text with a small uuencoded file", 64, nil, [][]string{plain, uuPart}, true, "001100", "732", "235"},
		{"text with a small uuencoded file", 65, nil, [][]string{plain, uuPart}, true, "none", "-1", "437"},
		{"outer text with a small uuencoded file", 64, uuPart, [][]string{plain, plain}, true, "001100", "732", "235"},
		{"outer text with a small uuencoded file", 65, uuPart, [][]string{plain, plain}, true, "none", "-1", "437"},
		{"plain text", 64, nil, [][]string{plain, plain}, false, "none", "-1", "235"},
		{"plain text", 65, nil, [][]string{plain, plain}, true, "none", "-1", "437"},
	} {
		t.Run(fmt.Sprintf("textbinary/%s/depth=%d", c.name, c.depth), func(t *testing.T) {
			extra, body := nestedMime(c.depth, c.parts...)
			if c.outer != nil {
				// body starts with the first delimiter of the outermost multipart, lvl01
				body = append(append([]string{body[0]}, c.outer...), body...)
			}
			lines := atArticle(extra, body)
			got := artTypeOf(t, tb, lines)
			if (got&atBinary != 0) != c.binary {
				t.Errorf("ArtType=%06x, want binary=%v", got, c.binary)
			}
			if got&(atMIME|atMultipart) != atMIME|atMultipart {
				t.Errorf("ArtType=%06x, want the MIME and multipart bits", got)
			}
			if typ, size := measure(t, lines); typ != c.tbType || size != c.tbSize {
				t.Errorf("TextBinaryType %s, TextBinarySize %s; want %s, %s", typ, size, c.tbType, c.tbSize)
			}
			if line := offerHeaders(t, tb, "comp.test", extra, body); !strings.HasPrefix(line, c.want) {
				t.Errorf("IHAVE: %q, want %s", line, c.want)
			}
		})
	}
}
