// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// publishIfAbsent atomically moves tmp to path only if path does not already exist.
// Uses renameat2(RENAME_NOREPLACE) first because Android's untrusted_app SELinux policy
// allows rename on app_data_file while denying hard links (link(2)), falling back to
// os.Link on filesystems that do not support RENAME_NOREPLACE.
func publishIfAbsent(tmp, path string) error {
	err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EEXIST) {
		os.Remove(tmp)
		return nil
	}
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		linkErr := os.Link(tmp, path)
		os.Remove(tmp)
		if linkErr == nil || os.IsExist(linkErr) {
			return nil
		}
		return linkErr
	}
	os.Remove(tmp)
	return err
}
