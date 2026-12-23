package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// Helpers for overview expiry regression tests.

// expiryXref is an article of group with the number n in the Xref: of the site's Xref master.
func expiryXref(id, group string, n int) []string {
	return append([]string{fmt.Sprintf("Xref: %s %s:%d", PathHost, group, n)},
		newArticle(id, group, "article "+strconv.Itoa(n), "body")...)
}

// expiryIhave offers art on p; it must be accepted with 235.
func expiryIhave(t *testing.T, p *client.Conn, id string, art []string) {
	t.Helper()
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(235, "IHAVE "+id)
}

// expiryFeed feeds n articles to group, numbered by the reader, and returns their Message-IDs.
func expiryFeed(t *testing.T, s *Site, group string, n int) []string {
	t.Helper()
	p := s.dialFrom(t, PeerIP)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = msgID(t)
		expiryIhave(t, p, ids[i], newArticle(ids[i], group, "article "+strconv.Itoa(i+1), "body"))
	}
	p.ExpectCmd(205, "QUIT")
	return ids
}

// expiryOver is the reply to GROUP and the articles (number -> Message-ID) of OVER first-last.
func expiryOver(t *testing.T, s *Site, group string, first, last int) (string, map[int]string) {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	line := c.ExpectCmd(211, "GROUP %s", group)
	m := map[int]string{}
	if code, _ := c.Cmd("OVER %d-%d", first, last); code != 224 {
		return line, m
	}
	for _, l := range c.ReadDotLines() {
		f := strings.Split(l, "\t")
		n, err := strconv.Atoi(f[0])
		if err != nil || len(f) < 5 {
			t.Fatalf("OVER line %q", l)
		}
		m[n] = f[4]
	}
	return line, m
}

// expiryMissing are the numbers of first..first+len(ids)-1 that over does not give with their
// Message-ID, as ranges ("1-130 200"), and their count.
func expiryMissing(over map[int]string, first int, ids []string) (string, int) {
	var out []string
	count := 0
	for i := 0; i < len(ids); i++ {
		if over[first+i] == ids[i] {
			continue
		}
		j := i
		for j+1 < len(ids) && over[first+j+1] != ids[j+1] {
			j++
		}
		count += j - i + 1
		if i == j {
			out = append(out, strconv.Itoa(first+i))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", first+i, first+j))
		}
		i = j
	}
	return strings.Join(out, " "), count
}

// expiryRecord is the group's record in dactive.kp.
func expiryRecord(t *testing.T, s *Site, group string) string {
	t.Helper()
	return strings.TrimSpace(s.Run(t, "dkp", "-r", s.Dir+"/dactive.kp", group))
}

// expiryDirs are the groups aa.test .. (hierarchy layout, each in its directory aa ..) in the order
// in which readdir() gives their directories, which is the order dexpireover scans them in.
func expiryDirs(t *testing.T, home string, groups []string) []string {
	t.Helper()
	d, err := os.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	names, err := d.Readdirnames(-1) // not sorted
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range names {
		for _, g := range groups {
			if strings.HasPrefix(g, n+".") {
				out = append(out, g)
			}
		}
	}
	if len(out) != len(groups) {
		t.Fatalf("directories %q for the groups %q", names, groups)
	}
	return out
}

// expiryLock takes an exclusive lock on the 4 bytes at off of path, as another process that writes
// to the file would, and returns the function that gives it back. It waits for up to 10 s.
func expiryLock(t *testing.T, path string, off int64) (unlock func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: off, Len: 4}
	if !expiryEventually(10, func() bool { return syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk) == nil }) {
		t.Fatalf("no lock on %s", path)
	}
	done := false
	unlock = func() {
		if !done {
			done = true
			f.Close()
		}
	}
	t.Cleanup(unlock)
	return unlock
}

// expiryWaits: a process waits for a lock (a "->" line of /proc/locks) on the file path.
func expiryWaits(t *testing.T, path string) bool {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile("/proc/locks")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "-> ") && strings.Contains(l, fmt.Sprintf(":%d ", st.Ino)) {
			return true
		}
	}
	return false
}

// expiryStart starts a Diablo program in the background; the result gives its output when it ends.
func expiryStart(t *testing.T, s *Site, name string, args ...string) (wait func() (string, error)) {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.Bin, name), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waited sync.Once
	var waitErr error
	t.Cleanup(func() {
		waited.Do(func() {
			cmd.Process.Kill()
			waitErr = cmd.Wait()
		})
	})
	return func() (string, error) {
		waited.Do(func() { waitErr = cmd.Wait() })
		return out.String(), waitErr
	}
}

func expiryRange(first, last int) (out []int) {
	for n := first; n <= last; n++ {
		out = append(out, n)
	}
	return out
}

func expiryEventually(sec int, ok func() bool) bool {
	for end := time.Now().Add(time.Duration(sec) * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return false
}

func expiryCanReadLock(f *os.File) bool {
	lk := syscall.Flock_t{Type: syscall.F_RDLCK, Start: 4, Len: 4}
	if syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk) != nil {
		return false
	}
	lk.Type = syscall.F_UNLCK
	return syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk) == nil
}
