// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package custody

import "io/fs"

// NoFollow is not a flag Windows opens files with.
const NoFollow = 0

// Owned is false: a host's broker keeps its credential and its runner's handle under a user of its own,
// which only a Unix host has, so none starts here.
func Owned(fs.FileInfo) bool { return false }
