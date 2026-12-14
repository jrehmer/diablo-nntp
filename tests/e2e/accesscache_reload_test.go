package e2e

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// modTime returns the modification time of path (with nanoseconds where the file system keeps
// them).
func modTime(t *testing.T, path string) time.Time {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

// renameAccess puts dreader.access text in place of the site's by rename: one install, no
// truncated read.
func renameAccess(t *testing.T, s *Site, text string) {
	t.Helper()
	tmp := filepath.Join(s.Dir, "dreader.access.new-e2e")
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(s.Dir, "dreader.access")); err != nil {
		t.Fatal(err)
	}
}

// waitGroups waits up to 15 s until list gives want, and returns what it gave last and whether
// that was want.
func waitGroups(list func() []string, want []string) ([]string, bool) {
	var got []string
	deadline := time.Now().Add(15 * time.Second)
	for {
		got = list()
		if slices.Equal(got, want) {
			return got, true
		}
		if time.Now().After(deadline) {
			return got, false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// handoffBound is how soon after dreader.access B was put in place A must be: B's install
// fails after that, and the main process starts no install, of any file, until 5 s after a
// failure (AccessInstallFailed()), so with A in place within 4.5 s, the next install reads A.
const handoffBound = 4500 * time.Millisecond

// checkHandoff fails the test when A was put in place later than handoffBound after B (put in
// place at tB): B's install may then have been tried again first, and the test shows nothing.
func checkHandoff(t *testing.T, tB time.Time) {
	t.Helper()
	if d := time.Since(tB); d >= handoffBound {
		t.Fatalf("A was put in place %v after B, not within %v: B's failed install may have been tried again first, "+
			"the test shows nothing", d, handoffBound)
	}
}

// TestAccessCacheSameTickInstall (D-446): dreaderd's processes load a new access cache when
// the access lock file's stamp (time, size, inode) changed; the main process writes one byte
// to it after each install, which changes only its time. That time comes from the kernel's
// file time clock, which moves in ticks of a few milliseconds (later under load), so a second
// install within the same tick left the stamp as it was, and the processes kept the earlier
// rules until a later install. The main process now moves the time past that of the last
// stamp it wrote.
//
// The access cache fault injector puts the lock file's time back after the stamp write
// (ACFAULT_KEEPTIME), as when the install comes within the same tick as the one before;
// dreader.access B then replaces A by rename (one install). The client must get B's group
// within 15 s, and the lock file's time must be later than before.
func TestAccessCacheSameTickInstall(t *testing.T) {
	s, flag, mark, list := accessFaultSite(t, "ACFAULT_KEEPTIME=/.accesslock")
	lock := filepath.Join(s.Dir, ".accesslock")
	before := modTime(t, lock)
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	renameAccess(t, s, accessSetB)
	if got, ok := waitGroups(list, []string{"e2e.other"}); !ok {
		t.Fatalf("15 s after dreader.access B was put in place the client gets %q, want B's [e2e.other]: "+
			"the running processes did not load the install (%d installs logged; lock file time %v, before %v; injector: %q)",
			got, strings.Count(generalLog(s), "Installing access cache"), modTime(t, lock), before, shimMarks(mark))
	}
	if len(shimMarked(mark, "kept the time of")) == 0 {
		t.Fatalf("the injector did not put the lock file's time back after the stamp write: the test shows nothing (marks %q)",
			shimMarks(mark))
	}
	if after := modTime(t, lock); !after.After(before) {
		t.Errorf("the lock file's time is %v after the install, not later than %v before it", after, before)
	}
}

// TestAccessCacheStampNotReadBack (D-446): when the main process could not read the lock
// file's time back after its stamp write, it did not know the stamp it had published, which
// the running processes may load all the same. It kept the stamp before as the last one, so a
// later install within the same clock tick as the unknown stamp was not moved past it, and
// the processes that had loaded the unknown stamp kept its rules. It now counts this host's
// clock as the last stamp (the file's time is not later where the file system sets it at the
// write; TestAccessCacheStampLaterThanClock covers where it can be) and tries the install
// again.
//
// While dreader.access B is installed, the injector refuses the main process's fstat() of the
// lock file once after its stamp write (ACFAULT_FSTATAFTERWRITE); the client gets B. Then the
// injector puts the lock file's time back after each stamp write (ACFAULT_KEEPTIME, with its
// own flag), as when the next install comes within the same tick, and A is put in place
// again: the client must get A's group within 15 s.
func TestAccessCacheStampNotReadBack(t *testing.T) {
	accessStampNotReadBack(t, false)
}

// TestAccessCacheStampLaterThanClock (D-446): as TestAccessCacheStampNotReadBack, but the
// lock file's time ends up later than this host's clock was when the main process counted it
// as the last stamp. BSD FFS/UFS do that: they set a written file's time only at its next stat
// or inode update, and a reader process can look at the lock file after the main process read
// its clock (NetBSD CI). A's install then kept B's time, and the running processes kept B. After
// a stamp whose time it could not read back, the main process now reads the lock file's time
// before the next stamp write, under the lock, and moves the new stamp past it.
//
// The injector sets the lock file's time 1 s past the clock when it refuses the fstat() after
// B's stamp write (ACFAULT_LATETIME). The client must get A's group within 15 s.
func TestAccessCacheStampLaterThanClock(t *testing.T) {
	accessStampNotReadBack(t, true)
}

// accessStampNotReadBack runs TestAccessCacheStampNotReadBack, with late: the injector sets
// the lock file's time later than the clock when it refuses the fstat().
func accessStampNotReadBack(t *testing.T, late bool) {
	keep := filepath.Join(t.TempDir(), "keep")
	env := []string{"ACFAULT_FSTATAFTERWRITE=/.accesslock", "ACFAULT_KEEPTIME=/.accesslock", "ACFAULT_KEEPTIMEFLAG=" + keep}
	if late {
		env = append(env, "ACFAULT_LATETIME=1")
	}
	s, flag, mark, list := accessFaultSite(t, env...)
	lock := filepath.Join(s.Dir, ".accesslock")
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tB := time.Now()
	renameAccess(t, s, accessSetB)
	if got, ok := waitGroups(list, []string{"e2e.other"}); !ok {
		t.Fatalf("15 s after dreader.access B was put in place the client gets %q, want B's [e2e.other] (injector: %q)",
			got, shimMarks(mark))
	}
	if len(shimMarked(mark, "refused fstat after write")) == 0 {
		t.Fatalf("the injector refused no fstat() of the lock file after the stamp write: the test shows nothing (marks %q)",
			shimMarks(mark))
	}
	if late && len(shimMarked(mark, "set a later time of")) == 0 {
		t.Fatalf("the injector did not set the lock file's time later than the clock: the test shows nothing (marks %q)",
			shimMarks(mark))
	}
	stampB := modTime(t, lock)
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	renameAccess(t, s, accessSetA)
	// A's install must be the first after B's: B's install is tried again 5 s after its
	// failure, and when that came before A was in place (a slow test), B's time was read back
	// then, and the code before passed as well
	checkHandoff(t, tB)
	if got, ok := waitGroups(list, []string{"e2e.test"}); !ok {
		t.Fatalf("15 s after dreader.access A was put in place again the client gets %q, want A's [e2e.test]: "+
			"the running processes did not load the install (%d installs logged; lock file time %v, B's stamp %v; injector: %q)",
			got, strings.Count(generalLog(s), "Installing access cache"), modTime(t, lock), stampB, shimMarks(mark))
	}
	if len(shimMarked(mark, "kept the time of")) == 0 {
		t.Fatalf("the injector did not put the lock file's time back after the stamp write of A: the test shows nothing (marks %q)",
			shimMarks(mark))
	}
	if !strings.Contains(generalLog(s), "after writing its stamp") {
		t.Errorf("the refused fstat() after the stamp write is not in the log")
	}
}

// TestAccessCacheStampStillUnread (D-446): after a stamp whose time it could not read back, the
// main process reads the lock file's time at the next install, under the lock. When that read
// failed as well, it had already put the five new cache files in place under the stamp before,
// wrote no stamp and tried again: the running processes kept the set before, while a process
// that loaded for the first time got the new one. It now reads the time before it replaces any
// file, so a failed read leaves the set in place with its stamp until a later try works.
//
// B is installed while the injector refuses the main process's fstat() of the lock file once
// after the stamp write (ACFAULT_FSTATAFTERWRITE); the client gets B. Then every fstat() of the
// lock file is refused (ACFAULT_FSTAT) and A is put in place: once the main process logged that
// it could not read the time, the five cache files and the lock file must be as they were
// (inode, size, time). When fstat() works again, the client must get A within 15 s.
func TestAccessCacheStampStillUnread(t *testing.T) {
	fstatFlag := filepath.Join(t.TempDir(), "fstatfail")
	s, flag, mark, list := accessFaultSite(t, "ACFAULT_FSTATAFTERWRITE=/.accesslock",
		"ACFAULT_FSTAT=/.accesslock", "ACFAULT_FSTATFLAG="+fstatFlag)
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tB := time.Now()
	renameAccess(t, s, accessSetB)
	if got, ok := waitGroups(list, []string{"e2e.other"}); !ok {
		t.Fatalf("15 s after dreader.access B was put in place the client gets %q, want B's [e2e.other] (injector: %q)",
			got, shimMarks(mark))
	}
	if len(shimMarked(mark, "refused fstat after write")) == 0 {
		t.Fatalf("the injector refused no fstat() of the lock file after the stamp write: the test shows nothing (marks %q)",
			shimMarks(mark))
	}
	if err := os.WriteFile(fstatFlag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	names := append(slices.Clone(accessCacheFiles), ".accesslock")
	before := fileIds(t, s.Dir, names...)
	renameAccess(t, s, accessSetA)
	// no install between B's and A's: B's install is tried again 5 s after its failure, and when
	// that began before fstat() was refused or before A was in place (a slow test), it read the
	// time or logged its failed read with B, and the test shows nothing
	checkHandoff(t, tB)
	testkit.WaitFor(t, 15*time.Second, "the failed read of the lock file's time in the log", func() bool {
		return strings.Contains(generalLog(s), "before writing its stamp")
	})
	if after := fileIds(t, s.Dir, names...); !maps.Equal(after, before) {
		t.Fatalf("the install that could not read the lock file's time changed the set in place: %v, was %v", after, before)
	}
	if err := os.Remove(fstatFlag); err != nil {
		t.Fatal(err)
	}
	if got, ok := waitGroups(list, []string{"e2e.test"}); !ok {
		t.Fatalf("15 s after fstat() of the lock file works again the client gets %q, want A's [e2e.test] (%d installs logged)",
			got, strings.Count(generalLog(s), "Installing access cache"))
	}
}

// TestAccessCacheSameSecondEdit (D-446): the main process builds the access cache again when
// dreader.access changed: its mtime, size or inode. The mtime was compared in whole seconds,
// so an edit in place that kept the size, within the second of the last read, was not built
// until a later change. It is compared with nanoseconds now.
//
// dreader.access A (with a comment that gives it the size of B) is replaced in place by B
// while the main dreaderd is stopped, and B's mtime is set to the second of A's with other
// nanoseconds, as when the edit comes within the same second; then the main process goes on.
// The client must get B's group within 15 s.
func TestAccessCacheSameSecondEdit(t *testing.T) {
	pad := len(accessSetB) - len(accessSetA) - 2
	if pad < 0 {
		t.Fatalf("dreader.access A (%d bytes) is not shorter than B (%d bytes)", len(accessSetA), len(accessSetB))
	}
	a := accessSetA + "#" + strings.Repeat("x", pad) + "\n"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: a, NoStart: true})
	startReader(t, s, "[127.0.0.1]:"+strings.TrimPrefix(s.Addr, "127.0.0.1:"))
	list := func() []string {
		t.Helper()
		c := s.Reader(t)
		defer c.Close()
		c.ExpectCmd(215, "LIST ACTIVE")
		names := activeNames(c.ReadDotLines())
		c.ExpectCmd(205, "QUIT")
		return names
	}
	if got := list(); !slices.Equal(got, []string{"e2e.test"}) {
		t.Fatalf("with dreader.access A: groups %q, want [e2e.test]", got)
	}
	path := filepath.Join(s.Dir, "dreader.access")
	fi1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	m1 := fi1.ModTime()

	pid := readMainPid(t, s)
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Signal(syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP dreaderd %d: %v", pid, err)
	}
	defer proc.Signal(syscall.SIGCONT) // also when the test stops below
	if err := os.WriteFile(path, []byte(accessSetB), 0o644); err != nil {
		t.Fatal(err)
	}
	// another time within the same second that the file system keeps apart from A's: it may
	// cut times to more than 1 ms, so larger steps are tried as well
	var fi2 os.FileInfo
	for _, d := range []time.Duration{time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond, 500 * time.Millisecond} {
		m2 := m1.Add(d)
		if m2.Unix() != m1.Unix() {
			m2 = m1.Add(-d)
		}
		if err := os.Chtimes(path, m2, m2); err != nil {
			t.Fatal(err)
		}
		if fi2, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
		if fi2.ModTime().Unix() == m1.Unix() && !fi2.ModTime().Equal(m1) {
			break
		}
	}
	ino1, ino2 := fi1.Sys().(*syscall.Stat_t).Ino, fi2.Sys().(*syscall.Stat_t).Ino
	if ino2 != ino1 || fi2.Size() != fi1.Size() || fi2.ModTime().Unix() != m1.Unix() {
		t.Fatalf("B is not an edit in place of the same size within the same second: inode %d -> %d, size %d -> %d, mtime %v -> %v",
			ino1, ino2, fi1.Size(), fi2.Size(), m1, fi2.ModTime())
	}
	if fi2.ModTime().Equal(m1) {
		t.Skipf("the file system keeps no time within the second apart from A's (mtime %v, tried 1, 10, 100 and 500 ms): "+
			"the same-second edit is not testable", m1)
	}
	if err := proc.Signal(syscall.SIGCONT); err != nil {
		t.Fatalf("SIGCONT dreaderd %d: %v", pid, err)
	}

	var got []string
	deadline := time.Now().Add(15 * time.Second)
	for {
		got = list()
		if slices.Equal(got, []string{"e2e.other"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("15 s after dreader.access B was written in place (same size, inode and second, mtime %v, was %v) "+
				"the client gets %q, want B's [e2e.other] (%d installs logged)",
				fi2.ModTime(), m1, got, strings.Count(generalLog(s), "Installing access cache"))
		}
		time.Sleep(100 * time.Millisecond)
	}
}
