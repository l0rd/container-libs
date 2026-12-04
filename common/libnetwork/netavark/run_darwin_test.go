package netavark

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/common/libnetwork/types"
	"go.podman.io/common/pkg/config"
)

func newDarwinNetwork(t *testing.T) types.ContainerNetwork {
	t.Helper()
	n, err := NewNetworkInterface(&InitConfig{
		Config:           &config.Config{},
		NetworkConfigDir: t.TempDir(),
		NetworkRunDir:    t.TempDir(),
	})
	require.NoError(t, err)
	return n
}

func TestDarwinNetworkCreate(t *testing.T) {
	n := newDarwinNetwork(t)

	list, err := n.NetworkList()
	require.NoError(t, err)
	require.Len(t, list, 1, "the default network")
	assert.Equal(t, "10.88.0.0/16", list[0].Subnets[0].Subnet.String())
	assert.Equal(t, Backend, n.NetworkInfo().Backend)

	net1, err := n.NetworkCreate(types.Network{Name: "net1", DNSEnabled: true}, nil)
	require.NoError(t, err)
	assert.Len(t, net1.ID, 64)
	require.Len(t, net1.Subnets, 1)
	assert.Equal(t, "10.89.0.0/24", net1.Subnets[0].Subnet.String())
	assert.Equal(t, "10.89.0.1", net1.Subnets[0].Gateway.String())
	assert.Equal(t, types.HostLocalIPAMDriver, net1.IPAMOptions[types.Driver])

	net2, err := n.NetworkCreate(types.Network{Name: "net2"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "10.89.1.0/24", net2.Subnets[0].Subnet.String(), "the next free subnet")

	subnet, err := types.ParseCIDR("192.168.77.0/24")
	require.NoError(t, err)
	net3, err := n.NetworkCreate(types.Network{Name: "net3", Subnets: []types.Subnet{{Subnet: subnet}}}, nil)
	require.NoError(t, err)
	assert.Equal(t, "192.168.77.1", net3.Subnets[0].Gateway.String())

	_, err = n.NetworkCreate(types.Network{Name: "net1"}, nil)
	assert.ErrorIs(t, err, types.ErrNetworkExists)
	_, err = n.NetworkCreate(types.Network{Name: "mac", Driver: types.MacVLANNetworkDriver}, nil)
	assert.ErrorIs(t, err, types.ErrInvalidArg)
	_, err = n.NetworkCreate(types.Network{Name: "v6", IPv6Enabled: true}, nil)
	assert.ErrorIs(t, err, types.ErrInvalidArg)
	_, err = n.NetworkCreate(types.Network{Name: "opt", Options: map[string]string{"isolate": "true"}}, nil)
	assert.ErrorIs(t, err, types.ErrInvalidArg)
	_, err = n.NetworkCreate(types.Network{Name: "mtu", Options: map[string]string{types.MTUOption: "1400"}}, nil)
	assert.NoError(t, err)

	require.NoError(t, n.NetworkRemove("net2"))
	net4, err := n.NetworkCreate(types.Network{Name: "net4"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "10.89.1.0/24", net4.Subnets[0].Subnet.String(), "the subnet of a removed network")
}

func TestDarwinSetup(t *testing.T) {
	n := newDarwinNetwork(t)
	_, err := n.NetworkCreate(types.Network{Name: "net1", DNSEnabled: true}, nil)
	require.NoError(t, err)

	opts := func(id string, nets ...string) types.NetworkOptions {
		o := types.NetworkOptions{ContainerID: id, ContainerName: "c" + id}
		for _, name := range nets {
			o.Networks = append(o.Networks, types.NamedPerNetworkOptions{
				Name:              name,
				PerNetworkOptions: types.PerNetworkOptions{InterfaceName: "eth" + string(rune('0'+len(o.Networks)))},
			})
		}
		return o
	}
	setup := func(o types.NetworkOptions) map[string]types.StatusBlock {
		t.Helper()
		status, err := n.Setup(o.ContainerID, types.SetupOptions{NetworkOptions: o})
		require.NoError(t, err)
		return status
	}

	status := setup(opts("a", "podman", "net1"))
	require.Len(t, status, 2)
	eth0 := status["podman"].Interfaces["eth0"]
	require.Len(t, eth0.Subnets, 1)
	assert.Equal(t, "10.88.0.2/16", eth0.Subnets[0].IPNet.String())
	assert.Equal(t, "10.88.0.1", eth0.Subnets[0].Gateway.String())
	assert.Equal(t, "02:00:0a:58:00:02", eth0.MacAddress.String())
	assert.Empty(t, status["podman"].DNSServerIPs, "the default network has no DNS")
	eth1 := status["net1"].Interfaces["eth1"]
	assert.Equal(t, "10.89.0.2/24", eth1.Subnets[0].IPNet.String())
	assert.Equal(t, []net.IP{net.ParseIP("10.89.0.1").To4()}, status["net1"].DNSServerIPs)
	assert.Equal(t, []string{dnsSearchDomain}, status["net1"].DNSSearchDomains)

	b := setup(opts("b", "net1"))
	assert.Equal(t, "10.89.0.3/24", b["net1"].Interfaces["eth0"].Subnets[0].IPNet.String(), "the next address")

	reuse := opts("c", "net1")
	reuse.Networks[0].StaticIPs = []net.IP{net.ParseIP("10.89.0.2")}
	_, err = n.Setup("c", types.SetupOptions{NetworkOptions: reuse})
	require.Error(t, err, "an address in use")
	require.NoError(t, n.Teardown("a", types.TeardownOptions{NetworkOptions: opts("a", "podman", "net1")}))
	c := setup(reuse)
	assert.Equal(t, "10.89.0.2/24", c["net1"].Interfaces["eth0"].Subnets[0].IPNet.String(), "a freed address")

	static := opts("d", "net1")
	static.Networks[0].StaticIPs = []net.IP{net.ParseIP("10.89.0.100")}
	static.Networks[0].StaticMAC = types.HardwareAddr{0x02, 1, 2, 3, 4, 5}
	d := setup(static)
	assert.Equal(t, "10.89.0.100/24", d["net1"].Interfaces["eth0"].Subnets[0].IPNet.String())
	assert.Equal(t, "02:01:02:03:04:05", d["net1"].Interfaces["eth0"].MacAddress.String())

	_, err = n.Setup("e", types.SetupOptions{NetworkOptions: opts("e", "missing")})
	assert.ErrorIs(t, err, types.ErrNoSuchNetwork)
	_, err = n.Setup("e", types.SetupOptions{NetworkOptions: opts("e")})
	assert.Error(t, err)
}
