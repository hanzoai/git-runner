// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package custody

import (
	"io/fs"
	"os"
	"syscall"
)

// NoFollow makes opening a path that is a link fail instead of reaching what it points at.
const NoFollow = syscall.O_NOFOLLOW

// Owned reports whether info names a file this process's user owns.
func Owned(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
