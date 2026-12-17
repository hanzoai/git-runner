// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package broker

import "io/fs"

// noFollow is not a flag Windows opens files with.
const noFollow = 0

// ownedByMe is false: a host's broker keeps its runner's handle under a user of its own, which only a
// Unix host has, so none starts here.
func ownedByMe(fs.FileInfo) bool { return false }
