package vmware

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kubev2v/forklift/pkg/nbd/announce"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/kubev2v/assisted-migration-agent/pkg/certificates"
)

// helperEnv is a vcsim inventory with one source VM whose disk a helper attaches.
type helperEnv struct {
	c      *vim25.Client
	dc     *object.Datacenter
	source *object.VirtualMachine
	disk   HelperDisk
	spec   HelperSpec
}

func newHelperEnv(ctx context.Context, c *vim25.Client) helperEnv {
	finder := find.NewFinder(c)
	dc, err := finder.DefaultDatacenter(ctx)
	Expect(err).NotTo(HaveOccurred())
	finder.SetDatacenter(dc)
	source, err := finder.VirtualMachine(ctx, "DC0_H0_VM0")
	Expect(err).NotTo(HaveOccurred())

	var vm mo.VirtualMachine
	Expect(source.Properties(ctx, source.Reference(), []string{"config.hardware.device", "runtime.host", "resourcePool"}, &vm)).To(Succeed())
	disk := object.VirtualDeviceList(vm.Config.Hardware.Device).SelectByType((*types.VirtualDisk)(nil))[0].(*types.VirtualDisk)
	backing := disk.Backing.(*types.VirtualDiskFlatVer2BackingInfo)

	folders, err := dc.Folders(ctx)
	Expect(err).NotTo(HaveOccurred())
	network, err := finder.Network(ctx, "VM Network")
	Expect(err).NotTo(HaveOccurred())

	hd := HelperDisk{Path: backing.FileName, UUID: backing.Uuid}
	return helperEnv{
		c: c, dc: dc, source: source, disk: hd,
		spec: HelperSpec{
			Name:         HelperName(source.Reference().Value),
			Annotation:   HelperAnnotation("agent-a", source.Reference().Value),
			Host:         object.NewHostSystem(c, *vm.Runtime.Host),
			Pool:         object.NewResourcePool(c, *vm.ResourcePool),
			Folder:       folders.VmFolder,
			VMXDatastore: "LocalDS_0",
			ISOPath:      "[LocalDS_0] oma-inspection-agent-a/inspection-helper.iso",
			Network:      network,
			Disks:        []HelperDisk{hd},
		},
	}
}

func helperConfig(ctx context.Context, vm *object.VirtualMachine) mo.VirtualMachine {
	var m mo.VirtualMachine
	Expect(vm.Properties(ctx, vm.Reference(), []string{"config", "runtime", "resourcePool"}, &m)).To(Succeed())
	return m
}

var _ = Describe("inspection helper", func() {
	It("attaches the disks read-only with their UUIDs exposed, on the source VM's host", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			env := newHelperEnv(ctx, c)

			vm, err := CreateHelper(ctx, c, env.spec)
			Expect(err).NotTo(HaveOccurred())

			m := helperConfig(ctx, vm)
			Expect(m.Runtime.PowerState).To(Equal(types.VirtualMachinePowerStatePoweredOn))
			Expect(*m.Runtime.Host).To(Equal(env.spec.Host.Reference()))
			Expect(*m.ResourcePool).To(Equal(env.spec.Pool.Reference()))
			Expect(m.Config.Annotation).To(Equal(env.spec.Annotation))
			extra := map[string]string{}
			for _, o := range m.Config.ExtraConfig {
				v := o.GetOptionValue()
				extra[v.Key], _ = v.Value.(string)
			}
			Expect(extra).To(HaveKeyWithValue("disk.EnableUUID", "TRUE"))

			devices := object.VirtualDeviceList(m.Config.Hardware.Device)
			disks := devices.SelectByType((*types.VirtualDisk)(nil))
			Expect(disks).To(HaveLen(1))
			backing := disks[0].(*types.VirtualDisk).Backing.(*types.VirtualDiskFlatVer2BackingInfo)
			Expect(backing.FileName).To(Equal(env.disk.Path))
			Expect(backing.DiskMode).To(Equal(string(types.VirtualDiskModeIndependent_nonpersistent)))
			cdroms := devices.SelectByType((*types.VirtualCdrom)(nil))
			Expect(cdroms).To(HaveLen(1))
			Expect(cdroms[0].GetVirtualDevice().Backing.(*types.VirtualCdromIsoBackingInfo).FileName).To(Equal(env.spec.ISOPath))
		})
	})

	It("refuses more disks than one controller holds", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			env := newHelperEnv(ctx, c)
			env.spec.Disks = make([]HelperDisk, MaxHelperDisks+1)

			_, err := CreateHelper(ctx, c, env.spec)

			Expect(err).To(MatchError(ContainSubstring("at most 15 disks")))
		})
	})

	It("detaches every disk before destroying the helper, so the source disk survives", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			env := newHelperEnv(ctx, c)
			vm, err := CreateHelper(ctx, c, env.spec)
			Expect(err).NotTo(HaveOccurred())

			Expect(TeardownHelper(vm)).To(Succeed())

			helpers, err := FindHelpers(ctx, c, "agent-a", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(helpers).To(BeEmpty())
			var src mo.VirtualMachine
			Expect(env.source.Properties(ctx, env.source.Reference(), []string{"config.hardware.device"}, &src)).To(Succeed())
			Expect(object.VirtualDeviceList(src.Config.Hardware.Device).SelectByType((*types.VirtualDisk)(nil))).To(HaveLen(1))
			var p object.DatastorePath
			Expect(p.FromString(env.disk.Path)).To(BeTrue())
			dsObj, err := find.NewFinder(c).SetDatacenter(env.dc).Datastore(ctx, p.Datastore)
			Expect(err).NotTo(HaveOccurred())
			_, err = dsObj.Stat(ctx, p.Path)
			Expect(err).NotTo(HaveOccurred())

			Expect(TeardownHelper(vm)).To(Succeed(), "tearing down a helper that is gone is not an error")
		})
	})

	It("never destroys a helper that still has a disk", func() {
		disk := &types.VirtualDisk{}
		Expect(noDisksLeft(object.VirtualDeviceList{disk})).To(HaveOccurred())
		Expect(noDisksLeft(object.VirtualDeviceList{&types.VirtualCdrom{}})).To(Succeed())
	})

	It("finds only this agent's helpers", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			env := newHelperEnv(ctx, c)
			env.spec.Disks = nil
			mine, err := CreateHelper(ctx, c, env.spec)
			Expect(err).NotTo(HaveOccurred())
			env.spec.Name = HelperName("vm-other")
			env.spec.Annotation = HelperAnnotation("agent-b", env.source.Reference().Value)
			_, err = CreateHelper(ctx, c, env.spec)
			Expect(err).NotTo(HaveOccurred())

			helpers, err := FindHelpers(ctx, c, "agent-a", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(helpers).To(HaveLen(1))
			Expect(helpers[0].Reference()).To(Equal(mine.Reference()))

			helpers, err = FindHelpers(ctx, c, "agent-a", env.source.Reference().Value)
			Expect(err).NotTo(HaveOccurred())
			Expect(helpers).To(HaveLen(1))
			helpers, err = FindHelpers(ctx, c, "agent-a", "vm-elsewhere")
			Expect(err).NotTo(HaveOccurred())
			Expect(helpers).To(BeEmpty())
		})
	})

	It("finds the helper network by name, and says so when it cannot", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			env := newHelperEnv(ctx, c)

			network, err := FindAgentNetwork(ctx, c, env.dc, "VM Network")
			Expect(err).NotTo(HaveOccurred())
			Expect(network.Reference().Type).To(Equal("Network"))

			_, err = FindAgentNetwork(ctx, c, env.dc, "no-such-network")
			Expect(err).To(HaveOccurred())
			_, err = FindAgentNetwork(ctx, c, env.dc, "")
			Expect(err).To(MatchError(ContainSubstring("could not find the agent's VM")))
		})
	})
})

var _ = Describe("helper ISO cache", func() {
	It("uploads once per datastore, reuses it across hosts that mount it, and cleans up", func() {
		model := simulator.VPX()
		model.Datastore = 2
		Expect(model.Run(func(ctx context.Context, c *vim25.Client) error {
			finder := find.NewFinder(c)
			dc, err := finder.DefaultDatacenter(ctx)
			Expect(err).NotTo(HaveOccurred())
			finder.SetDatacenter(dc)
			hosts, err := finder.HostSystemList(ctx, "*")
			Expect(err).NotTo(HaveOccurred())
			Expect(len(hosts)).To(BeNumerically(">=", 2))

			cache := NewISOCache(c, dc, "agent-a")
			var uploads atomic.Int32
			cache.upload = func(_ context.Context, ds *object.Datastore, _ string) error {
				defer GinkgoRecover()
				Expect(ds.DatacenterPath).To(Equal(dc.InventoryPath)) // the upload URL's dcPath
				uploads.Add(1)
				time.Sleep(50 * time.Millisecond) // keep the first upload in flight
				return nil
			}

			paths := make([]string, 5)
			var wg sync.WaitGroup
			for i := range paths {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					var err error
					paths[i], err = cache.Ensure(ctx, hosts[i%2])
					Expect(err).NotTo(HaveOccurred())
				}()
			}
			wg.Wait()
			Expect(uploads.Load()).To(Equal(int32(1)))
			for _, p := range paths {
				Expect(p).To(Equal(paths[0]))
			}

			// A host that mounts none of those datastores, only a private one.
			folders, err := dc.Folders(ctx)
			Expect(err).NotTo(HaveOccurred())
			task, err := folders.HostFolder.AddStandaloneHost(ctx, types.HostConnectSpec{HostName: "private-host"}, true, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(task.Wait(ctx)).To(Succeed())
			private, err := finder.HostSystem(ctx, "private-host")
			Expect(err).NotTo(HaveOccurred())
			dss, err := private.ConfigManager().DatastoreSystem(ctx)
			Expect(err).NotTo(HaveOccurred())
			_, err = dss.CreateLocalDatastore(ctx, "PrivateDS", GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			other, err := cache.Ensure(ctx, private)
			Expect(err).NotTo(HaveOccurred())
			Expect(uploads.Load()).To(Equal(int32(2)))
			Expect(other).To(HavePrefix("[PrivateDS] "))

			Expect(cache.Cleanup()).To(Succeed())
			for _, p := range []string{paths[0], other} {
				var dp object.DatastorePath
				Expect(dp.FromString(p)).To(BeTrue())
				ds, err := finder.Datastore(ctx, dp.Datastore)
				Expect(err).NotTo(HaveOccurred())
				_, err = ds.Stat(ctx, "oma-inspection-agent-a")
				Expect(err).To(HaveOccurred(), "folder on %s should be gone", dp.Datastore)
			}
			return nil
		})).To(Succeed())
	})

	It("uploads the ISO from the assets directory", func() {
		assets := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(assets, helperISOFile), []byte("iso"), 0o600)).To(Succeed())
		GinkgoT().Setenv(assetsDirEnvVar, assets)

		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			finder := find.NewFinder(c)
			dc, err := finder.DefaultDatacenter(ctx)
			Expect(err).NotTo(HaveOccurred())
			finder.SetDatacenter(dc)
			host, err := finder.HostSystem(ctx, "DC0_H0")
			Expect(err).NotTo(HaveOccurred())

			path, err := NewISOCache(c, dc, "agent-a").Ensure(ctx, host)
			Expect(err).NotTo(HaveOccurred())

			var dp object.DatastorePath
			Expect(dp.FromString(path)).To(BeTrue())
			ds, err := finder.Datastore(ctx, dp.Datastore)
			Expect(err).NotTo(HaveOccurred())
			info, err := ds.Stat(ctx, dp.Path)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.GetFileInfo().FileSize).To(Equal(int64(3)))
		})
	})
})

var _ = Describe("helper TLS", func() {
	It("sends a running helper the CA and a server certificate for its IP", func() {
		simulator.Test(func(ctx context.Context, c *vim25.Client) {
			vm, err := CreateHelper(ctx, c, newHelperEnv(ctx, c).spec)
			Expect(err).NotTo(HaveOccurred())
			s, err := certificates.NewSessionTLS()
			Expect(err).NotTo(HaveOccurred())

			Expect(SendHelperTLS(ctx, vm, s, "10.0.0.5")).To(Succeed())

			extra := map[string][]byte{}
			for _, o := range helperConfig(ctx, vm).Config.ExtraConfig {
				v := o.GetOptionValue()
				if str, ok := v.Value.(string); ok && strings.HasPrefix(v.Key, "guestinfo.oma.") {
					extra[v.Key], err = base64.StdEncoding.DecodeString(str)
					Expect(err).NotTo(HaveOccurred())
				}
			}
			Expect(extra).To(HaveLen(3))
			Expect(extra["guestinfo.oma.ca"]).To(Equal(s.CA))
			Expect(extra["guestinfo.oma.key"]).NotTo(BeEmpty())
			block, _ := pem.Decode(extra["guestinfo.oma.cert"])
			Expect(block).NotTo(BeNil())
			cert, err := x509.ParseCertificate(block.Bytes)
			Expect(err).NotTo(HaveOccurred())
			Expect(cert.VerifyHostname("10.0.0.5")).To(Succeed())
			Expect(cert.VerifyHostname(announce.ServerName)).To(Succeed())
		})
	})
})

var _ = Describe("helper exports", func() {
	It("matches exports to disks by UUID however the guest formats it", func() {
		disks := []HelperDisk{
			{Path: "[ds] a.vmdk", UUID: "6000C291-aaaa-bbbb-cccc-000000000001"},
			{Path: "[ds] b.vmdk", UUID: "6000C292-aaaa-bbbb-cccc-000000000002"},
		}
		urls, err := matchExports("10.0.0.5", disks, []announce.Export{
			{WWID: "36000c292aaaabbbbcccc000000000002", Port: 10810},
			{WWID: "6000C291AAAABBBBCCCC000000000001", Port: 10809},
			{WWID: "unrelated", Port: 10811},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(urls).To(Equal([]string{"nbds://10.0.0.5:10809/", "nbds://10.0.0.5:10810/"}))

		_, err = matchExports("10.0.0.5", disks, []announce.Export{{WWID: "36000c292aaaabbbbcccc000000000002", Port: 10810}})
		Expect(err).To(MatchError(ContainSubstring("a.vmdk")))
		_, err = matchExports("10.0.0.5", []HelperDisk{{Path: "[ds] c.vmdk"}}, []announce.Export{{WWID: "", Port: 1}})
		Expect(err).To(HaveOccurred())
	})

	It("waits for a helper that is still starting, then returns its exports", func() {
		s, err := certificates.NewSessionTLS()
		Expect(err).NotTo(HaveOccurred())
		cert, key, err := s.ServerFor("127.0.0.1")
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		for name, data := range map[string][]byte{announce.CACert: s.CA, announce.ServerCert: cert, announce.ServerKey: key} {
			Expect(os.WriteFile(filepath.Join(dir, name), data, 0o600)).To(Succeed())
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		port := l.Addr().(*net.TCPAddr).Port
		Expect(l.Close()).To(Succeed())

		addr := "127.0.0.1:" + strconv.Itoa(port)
		DeferCleanup(func(d time.Duration) { exportPollInterval = d }, exportPollInterval)
		exportPollInterval = 20 * time.Millisecond

		srv, err := announce.New(addr, dir)
		Expect(err).NotTo(HaveOccurred())
		srv.SetReady(announce.Export{WWID: "36000c291aaaabbbbcccc000000000001", Port: 10809, Device: "/dev/sdb"}, true)
		DeferCleanup(func() { _ = srv.Shutdown(context.Background()) })
		time.AfterFunc(200*time.Millisecond, func() { _ = srv.ListenAndServe() })

		urls, err := WaitForExports(context.Background(), addr, s.CA, s.ClientCert, s.ClientKey,
			[]HelperDisk{{Path: "[ds] a.vmdk", UUID: "6000C291-aaaa-bbbb-cccc-000000000001"}})

		Expect(err).NotTo(HaveOccurred())
		Expect(urls).To(Equal([]string{"nbds://127.0.0.1:10809/"}))
	})
})

var _ = Describe("helper waits cut short by cancellation", func() {
	// govmomi returns no error for a wait the caller cancels; each call must
	// still report the cancellation. vcsim answers property waits 300 ms late,
	// so a cancel at 100 ms lands mid-wait.
	withSlowWaits := func(f func(ctx context.Context, c *vim25.Client, env helperEnv)) {
		model := simulator.VPX()
		model.DelayConfig.MethodDelay = map[string]int{"WaitForUpdatesEx": 300}
		Expect(model.Run(func(ctx context.Context, c *vim25.Client) error {
			f(ctx, c, newHelperEnv(ctx, c))
			return nil
		})).To(Succeed())
	}
	cancelSoon := func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(100*time.Millisecond, cancel)
		DeferCleanup(cancel)
		return ctx
	}

	It("CreateHelper returns the cancellation and leaves no helper behind", func() {
		withSlowWaits(func(ctx context.Context, c *vim25.Client, env helperEnv) {
			_, err := CreateHelper(cancelSoon(ctx), c, env.spec)
			Expect(err).To(MatchError(context.Canceled))
			helpers, err := FindHelpers(ctx, c, "agent-a", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(helpers).To(BeEmpty())
		})
	})

	It("WaitForIPv4 and SendHelperTLS return the cancellation", func() {
		withSlowWaits(func(ctx context.Context, c *vim25.Client, env helperEnv) {
			vm, err := CreateHelper(ctx, c, env.spec)
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(TeardownHelper(vm)).To(Succeed()) }()

			ip, err := WaitForIPv4(cancelSoon(ctx), vm)
			Expect(err).To(MatchError(context.Canceled))
			Expect(ip).To(BeEmpty())

			s, err := certificates.NewSessionTLS()
			Expect(err).NotTo(HaveOccurred())
			Expect(SendHelperTLS(cancelSoon(ctx), vm, s, "10.0.0.5")).To(MatchError(context.Canceled))
		})
	})
})

var _ = Describe("datastore mounts", func() {
	host := types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	yes, no := true, false
	ds := func(summaryAccessible bool, m types.HostMountInfo) mo.Datastore {
		return mo.Datastore{
			Summary: types.DatastoreSummary{Accessible: summaryAccessible},
			Host:    []types.DatastoreHostMount{{Key: host, MountInfo: m}},
		}
	}

	It("uses the host's own mount state, with the documented defaults", func() {
		Expect(usableMount(ds(true, types.HostMountInfo{}), host)).NotTo(BeNil())
		Expect(usableMount(ds(false, types.HostMountInfo{Accessible: &yes}), host)).NotTo(BeNil())
		Expect(usableMount(ds(true, types.HostMountInfo{Accessible: &no}), host)).To(BeNil())
		Expect(usableMount(ds(false, types.HostMountInfo{}), host)).To(BeNil())
		Expect(usableMount(ds(true, types.HostMountInfo{Mounted: &no}), host)).To(BeNil())
		Expect(usableMount(ds(true, types.HostMountInfo{}), types.ManagedObjectReference{Type: "HostSystem", Value: "other"})).To(BeNil())
	})
})
