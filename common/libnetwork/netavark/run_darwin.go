package netavark

// On darwin, each container runs in a virtual machine with its own network
// stack, and the network is a user-space switch outside of Podman. This file
// keeps the configuration and IP allocation of netavark, and does in Go what the
// netavark binary does with them.

import (
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/sirupsen/logrus"
	internalutil "go.podman.io/common/libnetwork/internal/util"
	"go.podman.io/common/libnetwork/types"
	"go.podman.io/common/libnetwork/util"
	"go.podman.io/common/pkg/config"
)

// dnsSearchDomain is the domain of container names, as with aardvark-dns.
const dnsSearchDomain = "dns.podman"

// createNetworkConfig fills the configuration of a new network.
func (n *netavarkNetwork) createNetworkConfig(opts *CreateConfigOptions, needsPlugin bool) (*types.Network, error) {
	network := opts.Network
	if needsPlugin || network.Driver != types.BridgeNetworkDriver {
		return nil, fmt.Errorf("network driver %q on darwin: %w", network.Driver, types.ErrInvalidArg)
	}
	if network.IPv6Enabled || len(network.Routes) > 0 {
		return nil, fmt.Errorf("IPv6 and routes on darwin: %w", types.ErrInvalidArg)
	}
	for key := range network.Options {
		if key != types.MTUOption {
			return nil, fmt.Errorf("network option %q on darwin: %w", key, types.ErrInvalidArg)
		}
	}
	if network.IPAMOptions == nil {
		network.IPAMOptions = map[string]string{}
	}
	switch network.IPAMOptions[types.Driver] {
	case "":
		network.IPAMOptions[types.Driver] = types.HostLocalIPAMDriver
	case types.HostLocalIPAMDriver:
	default:
		return nil, fmt.Errorf("IPAM driver %q on darwin: %w", network.IPAMOptions[types.Driver], types.ErrInvalidArg)
	}
	if _, ok := opts.Used.Names[network.Name]; ok {
		return nil, fmt.Errorf("network name %s already used: %w", network.Name, types.ErrNetworkExists)
	}

	var used []*net.IPNet
	if opts.Options.CheckUsedSubnets {
		for i := range opts.Used.Subnets {
			used = append(used, &opts.Used.Subnets[i].IPNet)
		}
	}
	if len(network.Subnets) == 0 {
		subnet, err := freeSubnet(opts.Options.SubnetPools, used)
		if err != nil {
			return nil, err
		}
		network.Subnets = []types.Subnet{{Subnet: *subnet}}
	}
	for _, s := range network.Subnets {
		if s.Subnet.IP.To4() == nil {
			return nil, fmt.Errorf("IPv6 subnet %s on darwin: %w", &s.Subnet, types.ErrInvalidArg)
		}
	}
	if err := internalutil.ValidateSubnets(&network, !network.Internal || network.DNSEnabled, used); err != nil {
		return nil, err
	}
	return &network, nil
}

// freeSubnet returns the first subnet of the pools that does not overlap one
// that is used.
func freeSubnet(pools []config.SubnetPool, used []*net.IPNet) (*types.IPNet, error) {
	for _, pool := range pools {
		if pool.Base == nil || pool.Base.IP.To4() == nil {
			continue
		}
		subnet := &net.IPNet{IP: pool.Base.IP.Mask(pool.Base.Mask), Mask: net.CIDRMask(pool.Size, 32)}
		for pool.Base.Contains(subnet.IP) {
			if !internalutil.NetworkIntersectsWithNetworks(subnet, used) {
				return &types.IPNet{IPNet: *subnet}, nil
			}
			last, err := util.LastIPInSubnet(subnet)
			if err != nil {
				return nil, err
			}
			subnet = &net.IPNet{IP: util.NextIP(last), Mask: subnet.Mask}
		}
	}
	return nil, errors.New("could not find a free subnet in the subnet pools")
}

func (n *netavarkNetwork) execUpdate(_ string, _ []string) error {
	return nil // nothing outside of the configuration
}

// Setup allocates the addresses of a container. namespacePath is not used, as
// the container has no network namespace on the host.
func (n *netavarkNetwork) Setup(_ string, options types.SetupOptions) (map[string]types.StatusBlock, error) {
	n.lock.Lock()
	defer n.lock.Unlock()
	if err := n.loadNetworks(); err != nil {
		return nil, err
	}
	if len(options.Networks) == 0 {
		return nil, errors.New("must specify at least one network")
	}
	for _, netOpts := range options.Networks {
		network, ok := n.networks[netOpts.Name]
		if !ok {
			return nil, fmt.Errorf("unable to find network with name %s: %w", netOpts.Name, types.ErrNoSuchNetwork)
		}
		if err := validatePerNetworkOpts(network, &netOpts.PerNetworkOptions); err != nil {
			return nil, err
		}
	}
	if err := n.allocIPs(&options.NetworkOptions); err != nil {
		return nil, err
	}

	result := make(map[string]types.StatusBlock, len(options.Networks))
	for _, netOpts := range options.Networks {
		name := netOpts.Name
		network := n.networks[name]
		mac := netOpts.StaticMAC
		var addresses []types.NetAddress
		for _, ip := range netOpts.StaticIPs {
			for _, s := range network.Subnets {
				if s.Subnet.Contains(ip) {
					addresses = append(addresses, types.NetAddress{
						IPNet:   types.IPNet{IPNet: net.IPNet{IP: ip, Mask: s.Subnet.Mask}},
						Gateway: s.Gateway,
					})
				}
			}
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("no address for network %s", name)
		}
		if len(mac) == 0 {
			// A MAC of its own for each address of a network.
			ip := addresses[0].IPNet.IP.To4()
			mac = types.HardwareAddr{0x02, 0x00, ip[0], ip[1], ip[2], ip[3]}
		}
		status := types.StatusBlock{
			Interfaces: map[string]types.NetInterface{
				netOpts.InterfaceName: {Subnets: addresses, MacAddress: mac},
			},
		}
		if network.DNSEnabled {
			for _, a := range addresses {
				if a.Gateway != nil && !slices.ContainsFunc(status.DNSServerIPs, a.Gateway.Equal) {
					status.DNSServerIPs = append(status.DNSServerIPs, a.Gateway)
				}
			}
			status.DNSSearchDomains = []string{dnsSearchDomain}
		}
		result[name] = status
	}
	return result, nil
}

// Teardown frees the addresses of a container.
func (n *netavarkNetwork) Teardown(_ string, options types.TeardownOptions) error {
	n.lock.Lock()
	defer n.lock.Unlock()
	if err := n.loadNetworks(); err != nil {
		return err
	}
	if err := n.getAssignedIPs(&options.NetworkOptions); err != nil {
		logrus.Error(err)
	}
	return n.deallocIPs(&options.NetworkOptions)
}

func (n *netavarkNetwork) RunInRootlessNetns(_ func() error) error {
	return types.ErrNotRootlessNetns
}

func (n *netavarkNetwork) RootlessNetnsInfo() (*types.RootlessNetnsInfo, error) {
	return nil, types.ErrNotRootlessNetns
}

func (n *netavarkNetwork) PestoSocketPath() string {
	return ""
}

// NetworkInfo returns information on the network backend.
func (n *netavarkNetwork) NetworkInfo() types.NetworkInfo {
	return types.NetworkInfo{
		Backend:        Backend,
		DefaultNetwork: n.defaultNetwork,
	}
}

// Backend is the name of the network backend on darwin.
const Backend types.NetworkBackend = "gvproxy"
