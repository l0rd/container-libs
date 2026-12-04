//go:build !linux

package pasta

import (
	"errors"

	"go.podman.io/common/libnetwork/types"
)

var errPestoNotSupported = errors.New("pesto is only supported on Linux")

func (p *PestoClient) AddPorts(_ []types.PortMapping, _, _ string) error {
	return errPestoNotSupported
}

func (p *PestoClient) DeletePorts(_ []types.PortMapping, _, _ string) error {
	return errPestoNotSupported
}
