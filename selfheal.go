package main

// Helpers that let the process recover from a failure without a human.

import (
	"os"
	"path/filepath"
	"syscall"
)

// writeFileAtomic replaces path with data so that a full disk or a power loss
// leaves the old content, never an empty or half-written file. The mode and
// owner of an existing file are kept. A file that cannot be replaced by a
// rename, such as a single-file bind mount, is written in place.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	uid, gid := -1, -1
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		if os.IsPermission(err) {
			return os.WriteFile(path, data, perm)
		}
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // gone already after a rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil && uid >= 0 && (uid != os.Geteuid() || gid != os.Getegid()) {
		if cerr := f.Chown(uid, gid); cerr != nil {
			// a rename would change who can read the file
			f.Close()
			return os.WriteFile(path, data, perm)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return os.WriteFile(path, data, perm)
	}
	return nil
}
