// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package internal

import "errors"

// ErrPartialDirectoryRename indicates that a failed rename may have changed the source or destination subtree.
var ErrPartialDirectoryRename = errors.New("directory rename may have partially completed")
