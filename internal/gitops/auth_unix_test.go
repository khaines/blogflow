//go:build unix

package gitops

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// statInfo is a FileInfo with a chosen mode and Sys value.
type statInfo struct {
	fs.FileInfo
	mode fs.FileMode
	sys  any
}

func (i statInfo) Mode() fs.FileMode { return i.mode }
func (i statInfo) Sys() any          { return i.sys }

func ownedBy(uid uint32) any { return &syscall.Stat_t{Uid: uid, Gid: 65532} }

func TestCheckKeyMode(t *testing.T) {
	modes := []fs.FileMode{0o400, 0o440, 0o600, 0o640, 0o644, 0o660, 0o404, 0o401, 0o402, 0o410, 0o420}
	own := []fs.FileMode{0o400, 0o600}
	anothers := []fs.FileMode{0o400, 0o440, 0o600, 0o640}

	for _, tc := range []struct {
		name     string
		euid     int
		sys      any
		accepted []fs.FileMode
	}{
		{"process 65532, owner 65532", 65532, ownedBy(65532), own},
		{"process 65532, owner root", 65532, ownedBy(0), anothers},
		{"process 65532, owner 1001", 65532, ownedBy(1001), anothers},
		{"process root, owner root", 0, ownedBy(0), own},
		{"process root, owner 1001", 0, ownedBy(1001), anothers},
		{"process 65532, owner unknown", 65532, nil, own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range modes {
				err := checkKeyMode("key", statInfo{mode: mode, sys: tc.sys}, tc.euid)
				if want := slices.Contains(tc.accepted, mode); (err == nil) != want {
					t.Errorf("mode %04o: accepted=%t, want %t (error: %v)", mode, err == nil, want, err)
				}
			}
		})
	}
}

// The files belong to the user that runs the test, so this is the "own key" case.
func TestValidate_SSHKeyOwnedByProcess(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("fake-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(key, 0o440); err != nil { //nolint:gosec // G302: the mode under test
		t.Fatal(err)
	}
	err := (&AuthConfig{Method: AuthSSH, SSHKeyPath: key}).Validate()
	if err == nil || !strings.Contains(err.Error(), "unsafe permissions 440; must be 0600 or 0400 (group read is allowed only if another user owns the file)") {
		t.Fatalf("own 0440 key: got %v", err)
	}

	// A mounted Secret volume gives the key as a symlink.
	if err := os.Chmod(key, 0o400); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	if err := (&AuthConfig{Method: AuthSSH, SSHKeyPath: link}).Validate(); err != nil {
		t.Fatalf("own 0400 key behind a symlink: %v", err)
	}

	info, err := os.Stat(key)
	if err != nil {
		t.Fatal(err)
	}
	if uid, ok := fileOwner(info); !ok || uid != os.Geteuid() {
		t.Fatalf("fileOwner = %d, %t; want %d, true", uid, ok, os.Geteuid())
	}
}

// Only the system has files of another user for a test without root. Validate
// only stats the file, so its content is never read.
func TestValidate_SSHKeyOwnedByAnotherUser(t *testing.T) {
	for _, path := range []string{"/etc/sudoers", "/etc/shadow"} {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) == os.Geteuid() || info.Mode().Perm()&0o077 != 0o040 {
			continue
		}
		if err := (&AuthConfig{Method: AuthSSH, SSHKeyPath: path}).Validate(); err != nil {
			t.Fatalf("%s (owner %d, mode %04o): %v", path, st.Uid, info.Mode().Perm(), err)
		}
		return
	}
	t.Skip("no file of another user that only its group may also read")
}
