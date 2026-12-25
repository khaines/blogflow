package overlayfs

import (
	"errors"
	"io/fs"
)

// This file holds the two helpers that keep the tests which pin the layer's
// rules readable after the rules moved into the walk. Both call the production
// walk; neither is used by production code.

// checkSymlinkSafe reports whether the name is refused by the layer rooted at
// root. newDiskLayer resolves the directory, so a temporary directory behind a
// link, as on macOS, is resolved too and the layer-root check does not refuse
// every name.
func checkSymlinkSafe(root, name string) error {
	layer, err := newDiskLayer(root)
	if err != nil {
		panic("overlayfs test helper: newDiskLayer(" + root + "): " + err.Error())
	}
	_, err = layer.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// checkLayer applies the rules of the layer at index i to name, as the overlay's
// Open does after its check of the requested name: the policy decides the path the
// layer resolves to, and a refused name does not fall through to a lower layer.
func (o *OverlayFS) checkLayer(i int, name string, allow func(rel string) bool, _ bool) error {
	o.mu.RLock()
	layers := append([]fs.FS(nil), o.layers...)
	o.mu.RUnlock()
	if i < 0 || i >= len(layers) {
		return &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	dl, ok := layers[i].(*diskLayer)
	if !ok {
		if allow != nil && !allow(name) {
			return &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
		}
		return nil
	}
	f, err := dl.open(name, allow)
	if err != nil {
		return err
	}
	return f.Close()
}
