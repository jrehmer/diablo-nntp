package e2e

// dclient -f: the lines of a dump file are sent as they are, each ending in CR LF.

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func dumpSent(t *testing.T, file string) string {
	t.Helper()
	dump := filepath.Join(t.TempDir(), "dump.txt")
	if err := os.WriteFile(dump, []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	sent, out, errOut, err := runDumpFile(t, dump)
	if err != nil {
		t.Fatalf("dclient -f: %v\n%s%s", err, out, errOut)
	}
	return sent
}

// runDumpFile records the bytes sent to a loopback server. The server replies
// to QUIT or stops reading when dclient closes its connection early.
func runDumpFile(t *testing.T, dump string, env ...string) (sent, stdout, stderr string, runErr error) {
	t.Helper()
	dclient := filepath.Join(bin(t), "dclient")
	if _, err := os.Stat(dclient); err != nil {
		t.Skipf("no dclient in %s", bin(t))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- nil
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(20 * time.Second))
		c.Write([]byte("200 fake server ready\r\n"))
		var buf bytes.Buffer
		b := make([]byte, 4096)
		for !bytes.HasSuffix(buf.Bytes(), []byte("QUIT\r\n")) {
			n, err := c.Read(b)
			buf.Write(b[:n])
			if err != nil {
				break
			}
		}
		c.Write([]byte("205 bye\r\n"))
		got <- buf.Bytes()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, dclient, "-f", dump, "-p", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), "127.0.0.1")
	cmd.Env = append(cmd.Environ(), env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	runErr = cmd.Run()
	ln.Close() // unblock Accept if the child did not connect
	return string(<-got), out.String(), errOut.String(), runErr
}

func diffAt(g, want string) (int, string, string) {
	i := 0
	for i < len(g) && i < len(want) && g[i] == want[i] {
		i++
	}
	lo := func(s string) string {
		a, b := max(i-20, 0), min(i+20, len(s))
		return strconv.Quote(s[a:b])
	}
	return i, lo(g), lo(want)
}

// TestDclientDumpFileLines: a dump file with a blank line, a line with CR LF, a line longer than
// 16383 bytes (the most fgets reads into the 16384-byte line buffer; also ones that split at the
// piece edge, with the CR LF split too) and a
// last line without a newline reaches the server whole: no byte is cut, no CR LF is added inside
// a long line, each line ends in CR LF, and the blank line stays blank. Fails on main: dclient
// cut the last byte of the last line and the last byte of each full piece of the long line, and
// added a CR LF after each piece.
func TestDclientDumpFileLines(t *testing.T) {
	const piece = 16383 // the buffer holds 16384 bytes, fgets reads at most 16383
	long := strings.Repeat("abcdefghi", 2223)[:20000]
	edgeLF := strings.Repeat("e", piece) + "\n"        // exactly one full piece, then LF
	edgeCRLF := strings.Repeat("f", piece-1) + "\r\n"  // CR is the last byte of the piece
	edgeCRX := strings.Repeat("g", piece-1) + "\rhi\n" // CR at the end of the piece is not part of a CR LF
	file := "alpha\n\ncrlf\r\n" + long + "\n" + edgeLF + edgeCRLF + edgeCRX + "tail"
	want := "alpha\r\n\r\ncrlf\r\n" + long + "\r\n" +
		strings.Repeat("e", piece) + "\r\n" +
		strings.Repeat("f", piece-1) + "\r\n" +
		strings.Repeat("g", piece-1) + "\rhi\r\n" +
		"tail\r\n" + "QUIT\r\n"
	if g := dumpSent(t, file); g != want {
		i, a, b := diffAt(g, want)
		t.Errorf("dclient -f sent %d bytes, want %d; first difference at byte %d: got %s, want %s", len(g), len(want), i, a, b)
	}
}

// TestDclientDumpFileLastLineSizes: a file that is one line without a final newline, of 16383
// bytes (exactly one fgets read), 16384, 16385, 2 x 16383 and 2 x 16383 + 1 bytes, or one
// that ends in a CR, is sent whole and ended by CR LF, so the QUIT that follows is a line of its
// own. Fails on main: the last byte was cut. A last line of exactly 16383 (or 2 x 16383) bytes
// must still be ended by CR LF, or QUIT would follow on the same line.
func TestDclientDumpFileLastLineSizes(t *testing.T) {
	for _, tc := range []struct {
		name, line string
	}{
		{"16383", strings.Repeat("a", 16383)},
		{"16384", strings.Repeat("b", 16384)},
		{"16385", strings.Repeat("c", 16385)},
		{"2x16383", strings.Repeat("d", 2*16383)},
		{"2x16383+1", strings.Repeat("e", 2*16383+1)},
		{"16383 ending in CR", strings.Repeat("f", 16382) + "\r"},
		{"16384 ending in CR", strings.Repeat("g", 16383) + "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.line + "\r\nQUIT\r\n"
			if g := dumpSent(t, tc.line); g != want {
				i, a, b := diffAt(g, want)
				t.Errorf("dclient -f sent %d bytes, want %d; first difference at byte %d: got %s, want %s", len(g), len(want), i, a, b)
			}
		})
	}
}

// TestDclientDumpFileReadError (D-291): after a complete command and a full
// piece of the next command, the third fgets gets a real read error. dclient
// must report the input file and exit 1 without sending its held CR, a line
// ending, or QUIT. Before #670 it treated the failure as EOF and sent all three.
// With #670 alone a read that also returned a byte still sent the held CR,
// that byte and a line ending before reporting the error.
func TestDclientDumpFileReadError(t *testing.T) {
	so := preloadShim(t, "dumpreadfault", withMark(installFaultSource))
	t.Run("no bytes", func(t *testing.T) { checkDumpReadError(t, so, false) })
	t.Run("partial line", func(t *testing.T) { checkDumpReadError(t, so, true) })
}

func checkDumpReadError(t *testing.T, so string, returnByte bool) {
	t.Helper()
	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.txt")
	mark := filepath.Join(dir, "mark")
	flag := filepath.Join(dir, "fail")
	const first = "MODE READER"
	partial := strings.Repeat("a", 16382)
	tail := "\n"
	if returnByte {
		tail = "more\n"
	}
	if err := os.WriteFile(dump, []byte(first+"\n"+partial+"\r"+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		lockFaultEnv(so),
		"SHIM_MARK=" + mark, "ACFAULT_FLAG=" + flag,
		"ACFAULT_FGETS=/dump.txt", "ACFAULT_FGETS_AFTER=2",
	}
	wantMark := "refused fgets"
	if returnByte {
		env = append(env, "ACFAULT_FGETS_PARTIAL=1")
		wantMark = "partial fgets"
	}
	got, out, errOut, err := runDumpFile(t, dump, env...)
	if hits := shimMarked(mark, wantMark); len(hits) != 1 {
		t.Fatalf("read fault triggered %d times, want 1: %v\n%s%s", len(hits), err, out, errOut)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("dclient -f after a read error: %v, want exit status 1\n%s%s", err, out, errOut)
	}
	if prefix := "Error reading " + dump + ": "; !strings.HasPrefix(errOut, prefix) || strings.TrimSpace(strings.TrimPrefix(errOut, prefix)) == "" {
		t.Errorf("dclient -f stderr = %q, want a read error naming %s", errOut, dump)
	}
	if want := first + "\r\n" + partial; got != want {
		i, a, b := diffAt(got, want)
		t.Errorf("dclient -f sent %d bytes, want %d; first difference at byte %d: got %s, want %s", len(got), len(want), i, a, b)
	}
}
