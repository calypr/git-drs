package cache

import "errors"

// ErrCloneUnsupported reports that the operating system or file system cannot
// create copy-on-write clones. Callers should surface it as a capability
// problem rather than a per-file failure.
var ErrCloneUnsupported = errors.New("copy-on-write cloning is not supported")
