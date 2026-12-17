// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package broker

import (
	"io/fs"
	"os"
	"syscall"
)

// noFollow makes opening a path that is a link fail instead of reaching what it points at.
const noFollow = syscall.O_NOFOLLOW

// ownedByMe reports whether info names a file this process's user owns.
func ownedByMe(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
