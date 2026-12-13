package gitops

import (
	"os"
)

// fsOps is the single seam through which the re-clone mutates the content
// volume: renames, removals, temp directories, the swap record's write, rename
// and unlink, and the directory fsync that makes a record change durable.
//
// Nothing in swapCheckout, reclone, reclaimScaffolding,
// completeInterruptedSwap, restoreParkedCheckout, removeScaffolding or
// writeSwapRecord calls os.Rename, os.Remove, os.RemoveAll or os.MkdirTemp
// directly, so a test can replace one operation and enumerate a crash or an
// error at every single mutation (see swap_harness_test.go).
type fsOps struct {
	rename    func(oldpath, newpath string) error
	remove    func(path string) error
	removeAll func(path string) error
	mkdirTemp func(dir, pattern string) (string, error)
	writeFile func(path string, data []byte, perm os.FileMode) error
	syncDir   func(dir string) error
}

// vfs is the process-wide seam. Tests replace individual fields and must restore
// them (they are package state, so such tests never run in parallel).
var vfs = fsOps{
	rename:    os.Rename,
	remove:    os.Remove,
	removeAll: os.RemoveAll,
	mkdirTemp: os.MkdirTemp,
	writeFile: writeFileSync,
	syncDir:   syncDir,
}

// writeFileSync writes data to path and fsyncs the file before closing it, so a
// record the engine relies on after a crash is on disk.
func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm) //nolint:gosec // G304: the path is inside the engine's own scaffolding
	if err != nil {
		return err
	}
	if _, writeErr := f.Write(data); writeErr != nil {
		_ = f.Close()

		return writeErr
	}
	if syncErr := f.Sync(); syncErr != nil {
		_ = f.Close()

		return syncErr
	}

	return f.Close()
}

// syncDir fsyncs a directory so a rename or an unlink inside it survives a power
// loss. It is what lets recovery claim a state it removed cannot reappear.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the path is inside the engine's own scaffolding
	if err != nil {
		return err
	}
	if syncErr := d.Sync(); syncErr != nil {
		_ = d.Close()

		return syncErr
	}

	return d.Close()
}
