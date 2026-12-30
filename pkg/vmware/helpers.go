package vmware

import (
	"context"
	"fmt"
	"net"
	"slices"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// vmFromMoid creates a VirtualMachine object reference from a managed object ID.
// This is a helper function that constructs a VM reference without validating
// that the VM actually exists in vSphere.
//
// Parameters:
//   - id: the managed object ID of the virtual machine.
//
// Returns:
//   - a VirtualMachine object that can be used for subsequent operations.
func (m *VMManager) vmFromMoid(id string) *object.VirtualMachine {
	return object.NewVirtualMachine(m.gc.Client, refFromMoid(id))
}

func refFromMoid(id string) types.ManagedObjectReference {
	return types.ManagedObjectReference{
		Type:  "VirtualMachine",
		Value: id,
	}
}

// FindAgentNetwork returns the network inspection helpers join so the agent
// can reach them: the port group named override when set, else the network
// the agent's own VM is on. The agent runs with host networking, so its local
// addresses are its VM's, and VMware Tools reports which port group each is on.
func FindAgentNetwork(ctx context.Context, c *vim25.Client, dc *object.Datacenter, override string) (object.NetworkReference, error) {
	finder := find.NewFinder(c).SetDatacenter(dc)
	if override != "" {
		network, err := finder.Network(ctx, override)
		if err != nil {
			return nil, fmt.Errorf("finding helper network %q: %w", override, err)
		}
		return network, nil
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	index := object.NewSearchIndex(c)
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.To4() == nil {
			continue
		}
		ip := ipnet.IP.String()
		ref, err := index.FindByIp(ctx, dc, ip, true)
		if err != nil {
			return nil, err
		}
		if ref == nil {
			continue
		}
		var vm mo.VirtualMachine
		if err := property.DefaultCollector(c).RetrieveOne(ctx, ref.Reference(), []string{"guest.net"}, &vm); err != nil {
			return nil, err
		}
		if vm.Guest == nil {
			continue
		}
		for _, nic := range vm.Guest.Net {
			if nic.Network != "" && slices.Contains(nic.IpAddress, ip) {
				return finder.Network(ctx, nic.Network)
			}
		}
	}
	return nil, fmt.Errorf("could not find the agent's VM in vCenter by its addresses, so the helper network is unknown")
}
