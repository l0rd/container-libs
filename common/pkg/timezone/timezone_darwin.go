package timezone

import "golang.org/x/sys/unix"

// O_PATH does not exist on darwin. The directory is only used as the base
// of *at() calls, which a plain read-only open also allows.
const O_PATH = unix.O_RDONLY //nolint:staticcheck // ST1003: should not use ALL_CAPS
