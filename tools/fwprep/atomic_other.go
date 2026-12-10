// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package main

import "os"

// publishIfAbsent atomically publishes tmp at path only if path does not already exist.
func publishIfAbsent(tmp, path string) error {
	err := os.Link(tmp, path)
	os.Remove(tmp)
	if err == nil || os.IsExist(err) {
		return nil
	}
	return err
}
