package e2e

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// On Linux a default ACL, without a program for it: the package acl may not be installed. Entries: owner, the
// user, group, mask, others.
func init() {
	setACL = func(dir string, uid int) error {
		acl := binary.LittleEndian.AppendUint32(nil, 2)
		for _, e := range [][3]uint32{{1, 7, ^uint32(0)}, {2, 7, uint32(uid)}, {4, 5, ^uint32(0)}, {16, 7, ^uint32(0)}, {32, 5, ^uint32(0)}} {
			acl = binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16(acl, uint16(e[0])), uint16(e[1]))
			acl = binary.LittleEndian.AppendUint32(acl, e[2])
		}
		return syscall.Setxattr(dir, "system.posix_acl_default", acl, 0)
	}
}

// TestInstallHiddenACL: the home directory and dbin have a default ACL, and ls does not show it, as that of
// busybox. New files are only for root until they are complete, and have the right mode then. Needs root.
func TestInstallHiddenACL(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to root and to news")
	}
	s := newOwnedSite(t, true)
	if err := errors.Join(setACL(s.home, s.uid), setACL(filepath.Join(s.home, "dbin"), s.uid)); err != nil {
		t.Skip(err)
	}
	withProgram(t, "ls", "$real \"$@\" | sed 's/^\\([-dlrwxsStT]\\{10\\}\\)+/\\1/'\n")
	s.want("set-owners", 0, "Done: ")
	program := filepath.Join(s.home, "dbin", "diablo")
	open := "for f in " + program + "* " + filepath.Join(s.home, "dbin", ".owners.new", "diablo") + "; do (: >> $f) 2>/dev/null && echo $f; done | grep . && exit 1; exit 0"
	out, state := s.start("install", "chmod", "755\\ *dbin/*diablo*", func(*exec.Cmd) {
		if err := s.news("/bin/sh", "-c", open); err != nil {
			t.Errorf("news can write to a new program: %v", err)
		}
	})
	if state.ExitCode() != 0 {
		t.Errorf("install: %v\n%s", state, out)
	}
	if err := s.news("/bin/sh", "-c", open); err != nil {
		t.Errorf("news can write to the program: %v", err)
	}
	b, err := os.ReadFile(program)
	want, e2 := os.ReadFile(filepath.Join(sourceRoot(t), "dbin", "diablo"))
	if err != nil || e2 != nil || !bytes.Equal(b, want) {
		t.Errorf("dbin/diablo: %d octets, %v, want %d, %v", len(b), err, len(want), e2)
	}
}
