// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package custody opens the files a host's broker keeps for itself: the owner's runner credential it
// reads and the handle of its runner it writes. A step runs as the runner's user, never the broker's, so
// a file the broker trusts is its own user's and no one else's.
package custody

import (
	"fmt"
	"os"
)

// Open opens the file at path for reading when it is the calling user's alone: a plain file, not a link
// and not reached through one, owned by this user, with no permission for group or other. What is checked
// is the file that was opened, so nothing can be put at the name between the check and the read.
func Open(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|NoFollow, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	switch {
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a plain file", path)
	case !Owned(info):
		err = fmt.Errorf("%s is not owned by this user", path)
	case info.Mode().Perm()&0o077 != 0:
		err = fmt.Errorf("%s may be read or written by another user (mode %o)", path, info.Mode().Perm())
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
