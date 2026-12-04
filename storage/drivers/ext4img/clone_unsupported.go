//go:build !darwin

package ext4img

import (
	"fmt"
	"os"

	graphdriver "go.podman.io/storage/drivers"
)

func cloneFile(_, _ string) error {
	return fmt.Errorf("cloning a file: %w", graphdriver.ErrNotSupported)
}

func allocatedSize(st os.FileInfo) int64 {
	return st.Size()
}
