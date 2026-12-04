package ext4img

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// cloneFile makes dst share the blocks of src until either is written to. It
// takes constant time and no space, and needs both to be on the same APFS
// volume.
func cloneFile(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return &os.LinkError{Op: "clonefile", Old: src, New: dst, Err: fmt.Errorf("%w (both must be on the same APFS volume)", err)}
	}
	// The clone also has the mode of src, which may be read-only.
	return os.Chmod(dst, 0o600)
}

// allocatedSize returns the space that a file takes. Blocks shared with
// another file count too.
func allocatedSize(st os.FileInfo) int64 {
	return st.Sys().(*syscall.Stat_t).Blocks * 512
}
