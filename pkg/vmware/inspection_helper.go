package vmware

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/kubev2v/assisted-migration-agent/pkg/certificates"
)

// MaxHelperDisks is what one SCSI controller holds: 16 units, 7 is the controller's own.
const MaxHelperDisks = 15

const (
	helperMarker      = "oma-inspection-helper"
	helperIPTimeout   = 3 * time.Minute
	helperTeardownTTL = 2 * time.Minute
)

var ErrHelperNoIPv4 = errors.New("helper got no IPv4 address; deep inspection needs DHCP on the appliance's network")

// HelperDisk is a source disk to attach to a helper: a snapshot's base VMDK
// path and its backing UUID, which the helper reports as the disk's WWID.
type HelperDisk struct {
	Path string
	UUID string
}

// HelperSpec places one inspection helper. Host must mount every disk's
// datastore: ESXi refuses to attach a disk across hosts.
type HelperSpec struct {
	Name         string
	Annotation   string
	Host         *object.HostSystem
	Pool         *object.ResourcePool
	Folder       *object.Folder
	VMXDatastore string
	ISOPath      string
	Network      object.NetworkReference
	Disks        []HelperDisk
}

// HelperName names a helper for the inspected VM, unique across runs.
func HelperName(vmMoref string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("oma-inspect-%s-%s", vmMoref, hex.EncodeToString(b))
}

// HelperAnnotation marks a helper as this agent's, so one appliance never
// touches another's helpers.
func HelperAnnotation(agentID, vmMoref string) string {
	return fmt.Sprintf("%s agent=%s vm=%s", helperMarker, agentID, vmMoref)
}

// CreateHelper creates the helper VM booting from the helper ISO, with every
// disk attached independent-nonpersistent so the source is never written,
// and powers it on. A helper that fails to power on is torn down.
func CreateHelper(ctx context.Context, c *vim25.Client, spec HelperSpec) (*object.VirtualMachine, error) {
	if len(spec.Disks) > MaxHelperDisks {
		return nil, fmt.Errorf("a helper holds at most %d disks, got %d", MaxHelperDisks, len(spec.Disks))
	}
	devices, err := helperDevices(ctx, spec)
	if err != nil {
		return nil, err
	}
	deviceChange, err := devices.ConfigSpec(types.VirtualDeviceConfigSpecOperationAdd)
	if err != nil {
		return nil, err
	}
	// disk.EnableUUID makes the guest report each disk's VMDK UUID as its WWID.
	config := types.VirtualMachineConfigSpec{
		Name:         spec.Name,
		Annotation:   spec.Annotation,
		GuestId:      string(types.VirtualMachineGuestOsIdentifierOtherLinux64Guest),
		Firmware:     string(types.GuestOsDescriptorFirmwareTypeBios),
		NumCPUs:      1,
		MemoryMB:     512,
		Files:        &types.VirtualMachineFileInfo{VmPathName: fmt.Sprintf("[%s]", spec.VMXDatastore)},
		DeviceChange: deviceChange,
		ExtraConfig:  []types.BaseOptionValue{&types.OptionValue{Key: "disk.EnableUUID", Value: "TRUE"}},
	}

	task, err := spec.Folder.CreateVM(ctx, config, spec.Pool, spec.Host)
	if err != nil {
		return nil, fmt.Errorf("creating helper %s: %w", spec.Name, err)
	}
	result, err := task.WaitForResult(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating helper %s: %w", spec.Name, err)
	}
	vm := object.NewVirtualMachine(c, result.Result.(types.ManagedObjectReference))

	if task, err = vm.PowerOn(ctx); err == nil {
		err = task.Wait(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("powering on helper %s: %w", spec.Name, errors.Join(err, TeardownHelper(vm)))
	}
	return vm, nil
}

func helperDevices(ctx context.Context, spec HelperSpec) (object.VirtualDeviceList, error) {
	var devices object.VirtualDeviceList
	scsi, err := devices.CreateSCSIController("lsilogic")
	if err != nil {
		return nil, err
	}
	devices = append(devices, scsi)
	ide, err := devices.CreateIDEController()
	if err != nil {
		return nil, err
	}
	devices = append(devices, ide)
	cdrom, err := devices.CreateCdrom(ide.(*types.VirtualIDEController))
	if err != nil {
		return nil, err
	}
	cdrom = devices.InsertIso(cdrom, spec.ISOPath)
	cdrom.Connectable = &types.VirtualDeviceConnectInfo{StartConnected: true, Connected: true}
	devices = append(devices, cdrom)

	// Works for standard and distributed port groups alike.
	backing, err := spec.Network.EthernetCardBackingInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("helper network: %w", err)
	}
	nic, err := devices.CreateEthernetCard("vmxnet3", backing)
	if err != nil {
		return nil, err
	}
	devices = append(devices, nic)

	controller := scsi.(types.BaseVirtualController)
	for _, d := range spec.Disks {
		// derived from forklift @e3e36a24 buildAttachDiskChanges: zero capacity
		// attaches the existing file, and no datastore goes on the backing.
		disk := devices.CreateDisk(controller, types.ManagedObjectReference{}, d.Path)
		disk.Backing.(*types.VirtualDiskFlatVer2BackingInfo).DiskMode = string(types.VirtualDiskModeIndependent_nonpersistent)
		devices = append(devices, disk)
	}
	return devices, nil
}

// WaitForIPv4 waits for VMware Tools in the helper to report an IPv4 address.
func WaitForIPv4(ctx context.Context, vm *object.VirtualMachine) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, helperIPTimeout)
	defer cancel()
	ip, err := vm.WaitForIP(waitCtx, true)
	if err != nil && ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		return "", ErrHelperNoIPv4
	}
	return ip, err
}

// TeardownHelper powers the helper off, detaches every disk, and destroys it.
// Destroying a VM deletes its disks' files, so a helper that still has a disk
// after the detach is left in place and reported. It runs on its own context
// so a cancelled run still cleans up.
func TeardownHelper(vm *object.VirtualMachine) error {
	ctx, cancel := context.WithTimeout(context.Background(), helperTeardownTTL)
	defer cancel()

	state, err := vm.PowerState(ctx)
	if fault.Is(err, &types.ManagedObjectNotFound{}) {
		return nil
	}
	if err != nil {
		return err
	}
	if state != types.VirtualMachinePowerStatePoweredOff {
		task, err := vm.PowerOff(ctx)
		if err == nil {
			err = task.Wait(ctx)
		}
		if err != nil {
			return fmt.Errorf("powering off helper: %w", err)
		}
	}

	devices, err := vm.Device(ctx)
	if err != nil {
		return err
	}
	if disks := devices.SelectByType((*types.VirtualDisk)(nil)); len(disks) > 0 {
		if err := vm.RemoveDevice(ctx, true, disks...); err != nil {
			return fmt.Errorf("detaching helper disks: %w", err)
		}
	}
	if devices, err = vm.Device(ctx); err != nil {
		return err
	}
	if err := noDisksLeft(devices); err != nil {
		return err
	}

	task, err := vm.Destroy(ctx)
	if err == nil {
		err = task.Wait(ctx)
	}
	if err != nil {
		return fmt.Errorf("destroying helper: %w", err)
	}
	return nil
}

func noDisksLeft(devices object.VirtualDeviceList) error {
	if left := devices.SelectByType((*types.VirtualDisk)(nil)); len(left) > 0 {
		return fmt.Errorf("helper still has %d disk(s) attached; not destroying it, which would delete them", len(left))
	}
	return nil
}

// FindHelpers returns this agent's helpers, only those for vmMoref when it is set.
func FindHelpers(ctx context.Context, c *vim25.Client, agentID, vmMoref string) ([]*object.VirtualMachine, error) {
	v, err := view.NewManager(c).CreateContainerView(ctx, c.ServiceContent.RootFolder, []string{"VirtualMachine"}, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = v.Destroy(context.Background()) }()

	if vmMoref == "" {
		vmMoref = "*"
	}
	// property.Match globs, so "*" matches any VM.
	refs, err := v.Find(ctx, []string{"VirtualMachine"}, property.Match{"config.annotation": HelperAnnotation(agentID, vmMoref)})
	if err != nil {
		return nil, err
	}
	helpers := make([]*object.VirtualMachine, 0, len(refs))
	for _, ref := range refs {
		helpers = append(helpers, object.NewVirtualMachine(c, ref))
	}
	return helpers, nil
}

// SendHelperTLS gives a running helper the CA and a server leaf for its ip, as
// the guestinfo variables the helper ISO waits for
// (scripts/build-inspection-helper-iso.sh). The helper clears the key once read.
func SendHelperTLS(ctx context.Context, vm *object.VirtualMachine, s *certificates.SessionTLS, ip string) error {
	cert, key, err := s.ServerFor(ip)
	if err != nil {
		return err
	}
	b64 := base64.StdEncoding.EncodeToString
	task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{ExtraConfig: []types.BaseOptionValue{
		&types.OptionValue{Key: "guestinfo.oma.ca", Value: b64(s.CA)},
		&types.OptionValue{Key: "guestinfo.oma.cert", Value: b64(cert)},
		&types.OptionValue{Key: "guestinfo.oma.key", Value: b64(key)},
	}})
	if err == nil {
		err = task.Wait(ctx)
	}
	if err != nil {
		return fmt.Errorf("sending TLS to the helper: %w", err)
	}
	return nil
}
