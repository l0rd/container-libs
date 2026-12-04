//go:build linux || freebsd || darwin

package netavark

const defaultBridgeName = "podman"

const defaultRootLockPath = "/run/lock/netavark.lock"
