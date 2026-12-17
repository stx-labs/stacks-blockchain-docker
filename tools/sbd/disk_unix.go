//go:build unix

package main

import (
	"fmt"
	"syscall"
)

// diskSpace returns the bytes available to this user and the filesystem's size, and an id for it.
func diskSpace(path string) (free, total uint64, id string, err error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, "", err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, 0, "", err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), uint64(fs.Blocks) * uint64(fs.Bsize), fmt.Sprint(st.Dev), nil
}

// hasSubdirs tells from the link count, which needs no read permission: a dir has 2 links plus one per
// subdirectory. Unknown counts as yes.
func hasSubdirs(dir string) bool {
	var st syscall.Stat_t
	if syscall.Stat(dir, &st) != nil {
		return true
	}
	return st.Nlink > 2
}
