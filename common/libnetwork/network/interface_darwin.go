package network

import (
	"path/filepath"

	"go.podman.io/common/libnetwork/netavark"
	"go.podman.io/common/libnetwork/types"
	"go.podman.io/common/pkg/config"
	"go.podman.io/storage"
)

// NetworkBackend returns the network backend of darwin, where each container
// runs in a virtual machine of its own and networks are user-space switches
// (gvisor-tap-vsock). It keeps the configuration files and IP allocation of
// netavark, without its binaries.
func NetworkBackend(store storage.Store, conf *config.Config, _ bool) (types.NetworkBackend, types.ContainerNetwork, error) {
	confDir := conf.Network.NetworkConfigDir
	if confDir == "" {
		confDir = filepath.Join(store.GraphRoot(), "networks")
	}
	netInt, err := netavark.NewNetworkInterface(&netavark.InitConfig{
		Config:           conf,
		NetworkConfigDir: confDir,
		NetworkRunDir:    filepath.Join(store.RunRoot(), "networks"),
	})
	if err != nil {
		return "", nil, err
	}
	return netavark.Backend, netInt, nil
}
