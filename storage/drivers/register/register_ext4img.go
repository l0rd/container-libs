//go:build darwin

package register

import (
	// register ext4img
	_ "go.podman.io/storage/drivers/ext4img"
)
