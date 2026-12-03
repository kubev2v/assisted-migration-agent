package converters_test

import (
	"encoding/json"

	"github.com/getkin/kin-openapi/openapi3"
	api "github.com/kubev2v/migration-planner/api/v1alpha1"
	"github.com/kubev2v/migration-planner/pkg/inventory"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agentapi "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	analyzerapi "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	"github.com/kubev2v/assisted-migration-agent/pkg/converters"
)

var _ = Describe("host inventory conversion", func() {
	DescribeTable("preserves optional host source facts", func(host inventory.Host, want map[string]string) {
		data := inventory.InventoryData{Infra: inventory.InfraData{Hosts: []inventory.Host{host}, TotalHosts: 1}}
		parsed := &inventory.Inventory{
			VCenter:  &data,
			Clusters: map[string]inventory.InventoryData{"cluster-id": data},
		}

		result := converters.ToAPI(parsed)
		Expect(result.Vcenter).NotTo(BeNil())
		Expect(result.Vcenter.Infra.Hosts).NotTo(BeNil())
		Expect(result.Clusters["cluster-id"].Infra.Hosts).NotTo(BeNil())

		for _, hosts := range [][]api.Host{*result.Vcenter.Infra.Hosts, *result.Clusters["cluster-id"].Infra.Hosts} {
			Expect(hosts).To(HaveLen(1))
			got := hosts[0]
			fields := map[string]*string{
				"datacenter": got.Datacenter, "cluster": got.Cluster,
				"cpuModel": got.CpuModel, "serialNumber": got.SerialNumber,
			}
			for field, expected := range want {
				Expect(fields[field]).NotTo(BeNil(), field)
				Expect(*fields[field]).To(Equal(expected), field)
			}
			if len(want) == 0 {
				for _, value := range fields {
					Expect(value).To(BeNil())
				}
			}

			encoded, err := json.Marshal(got)
			Expect(err).NotTo(HaveOccurred())
			var wire map[string]any
			Expect(json.Unmarshal(encoded, &wire)).To(Succeed())
			Expect(wire).NotTo(HaveKey("name"))
			if len(want) == 0 {
				Expect(wire).NotTo(HaveKey("serialNumber"))
			} else {
				Expect(wire["serialNumber"]).To(Equal(want["serialNumber"]))
			}
		}
	},
		Entry("known host facts", inventory.Host{
			Datacenter: "dc-1", Cluster: "cluster-1",
			CpuModel: "Xeon Gold 6338", SerialNumber: "SN-1",
		}, map[string]string{
			"datacenter": "dc-1", "cluster": "cluster-1",
			"cpuModel": "Xeon Gold 6338", "serialNumber": "SN-1",
		}),
		Entry("unknown source facts", inventory.Host{}, map[string]string{}),
	)
})

var _ = Describe("datastore storage array conversion", func() {
	arrayID, arrayName, vendorID, modelID := "array-1", "Main", "vendor", "model"
	partialName, containerID := "partial", "container-1"

	DescribeTable("maps datastore storage arrays and container IDs into inventory", func(datastore inventory.Datastore, want api.Datastore) {
		datastore.DiskId = "vvol"
		datastore.Vendor = "LUN vendor"
		datastore.Model = "LUN model"
		datastore.BackingDeviceIDs = []string{"naa.device"}
		data := inventory.InventoryData{Infra: inventory.InfraData{Datastores: []inventory.Datastore{datastore}}}
		result := converters.ToAPI(&inventory.Inventory{VCenter: &data, Clusters: map[string]inventory.InventoryData{"cluster": data}})
		Expect(result.Vcenter).NotTo(BeNil())
		Expect(result.Clusters).To(HaveKey("cluster"))

		for _, datastores := range [][]api.Datastore{result.Vcenter.Infra.Datastores, result.Clusters["cluster"].Infra.Datastores} {
			Expect(datastores).To(HaveLen(1))
			got := datastores[0]
			Expect(got.Vendor).To(Equal("LUN vendor"))
			Expect(got.Model).To(Equal("LUN model"))
			Expect(got.BackingDeviceIds).To(HaveValue(Equal([]string{"naa.device"})))
			Expect(got.StorageArrays).To(Equal(want.StorageArrays))
			Expect(got.StorageContainerId).To(Equal(want.StorageContainerId))
		}
	},
		Entry("known and partial records", inventory.Datastore{
			StorageArrays: []inventory.StorageArray{
				{UUID: arrayID, Name: arrayName, VendorID: vendorID, ModelID: modelID},
				{Name: partialName},
			},
			StorageContainerID: containerID,
		}, api.Datastore{
			StorageArrays: &[]api.StorageArray{
				{Uuid: &arrayID, Name: &arrayName, VendorId: &vendorID, ModelId: &modelID},
				{Name: &partialName},
			},
			StorageContainerId: &containerID,
		}),
		Entry("unavailable records", inventory.Datastore{}, api.Datastore{}),
	)

	It("resolves both generated inventory schemas to optional array records", func() {
		agentSpec, err := agentapi.GetSwagger()
		Expect(err).NotTo(HaveOccurred())
		analyzerSpec, err := analyzerapi.GetSwagger()
		Expect(err).NotTo(HaveOccurred())
		for name, spec := range map[string]*openapi3.T{"agent": agentSpec, "analyzer": analyzerSpec} {
			queue := make([]*openapi3.Schema, 0, len(spec.Components.Schemas))
			for _, ref := range spec.Components.Schemas {
				queue = append(queue, ref.Value)
			}
			seen := make(map[*openapi3.Schema]bool)
			found := false
			for len(queue) > 0 {
				schema := queue[0]
				queue = queue[1:]
				if schema == nil || seen[schema] {
					continue
				}
				seen[schema] = true
				if arrays, ok := schema.Properties["storageArrays"]; ok {
					found = true
					Expect(schema.Required).NotTo(ContainElement("storageArrays"), name)
					Expect(schema.Properties).To(HaveKey("storageContainerId"), name)
					Expect(arrays.Value.Items.Value.Properties).To(HaveKey("uuid"), name)
					Expect(arrays.Value.Items.Value.Properties).To(HaveKey("vendorId"), name)
					Expect(arrays.Value.Items.Value.Required).To(BeEmpty(), name)
				}
				for _, ref := range schema.Properties {
					queue = append(queue, ref.Value)
				}
				if schema.Items != nil {
					queue = append(queue, schema.Items.Value)
				}
			}
			Expect(found).To(BeTrue(), name)
		}
	})
})

var _ = Describe("host multipath inventory", func() {
	It("publishes host-scoped paths and NVMe topology with explicit working status", func() {
		working := false
		host := inventory.Host{
			ID:       "host-42",
			SourceID: "vc-1",
			StorageLuns: []inventory.HostStorageLun{{
				Key: "scsi-1",
				Multipath: &inventory.HostStorageMultipath{
					Policy:     "VMW_PSP_RR",
					PathSource: "vsphereMultipathInfo",
					Paths: []inventory.HostStoragePath{
						{
							Key: "a", AdapterKey: "hba-1", State: "active", IsWorkingPath: &working,
							TargetTransport: &inventory.HostStorageTarget{Protocol: "iSCSI", Addresses: []string{"10.0.0.1"}},
						},
						{Key: "b", AdapterKey: "hba-1", State: "standby"},
					},
				},
			}},
			NvmeTopology: []inventory.HostNvmeInterface{{
				Key: "interface-1",
				ConnectedControllers: []inventory.HostNvmeController{{
					Key: "controller-1", TransportType: "tcp", SubNQN: "nqn.private",
					Namespaces: []inventory.HostNvmeNamespace{{Key: "ns-1", ID: 1}},
				}},
			}},
		}
		data := inventory.InventoryData{Infra: inventory.InfraData{Hosts: []inventory.Host{host}}}
		result := converters.ToAPI(&inventory.Inventory{
			VCenter: &data, Clusters: map[string]inventory.InventoryData{"cluster-1": data},
		})
		Expect(result.Vcenter).NotTo(BeNil())
		Expect(result.Clusters).To(HaveKey("cluster-1"))
		for _, scope := range []api.InventoryData{*result.Vcenter, result.Clusters["cluster-1"]} {
			Expect(scope.Infra.Hosts).To(HaveValue(HaveLen(1)))
			got := (*scope.Infra.Hosts)[0]
			Expect(got.VcenterId).To(HaveValue(Equal("vc-1")))
			Expect(got.StorageLuns).To(HaveValue(HaveLen(1)))
			multipath := (*got.StorageLuns)[0].Multipath
			Expect(multipath).NotTo(BeNil())
			Expect(multipath.ReportedPathCount).To(HaveValue(Equal(2)))
			Expect(multipath.Paths).To(HaveValue(HaveLen(2)))
			paths := *multipath.Paths
			Expect(paths[0].IsWorkingPath).To(HaveValue(BeFalse()))
			Expect(paths[1].IsWorkingPath).To(BeNil())
			Expect(paths[0].TargetTransport).NotTo(BeNil())
			Expect(paths[0].TargetTransport.Protocol).To(HaveValue(Equal("iSCSI")))

			Expect(got.NvmeTopology).To(HaveValue(HaveLen(1)))
			controllers := (*got.NvmeTopology)[0].ConnectedControllers
			Expect(controllers).To(HaveValue(HaveLen(1)))
			Expect((*controllers)[0].TransportType).To(HaveValue(Equal("tcp")))
			Expect((*controllers)[0].Namespaces).To(HaveValue(HaveLen(1)))
			Expect((*(*controllers)[0].Namespaces)[0].Id).To(HaveValue(Equal(int32(1))))

			raw, err := json.Marshal(got)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("10.0.0.1"))
			Expect(string(raw)).NotTo(ContainSubstring("nqn.private"))
		}
	})

	It("distinguishes a reported empty list from an unavailable list", func() {
		host := inventory.Host{StorageLuns: []inventory.HostStorageLun{
			{Key: "empty", Multipath: &inventory.HostStorageMultipath{Paths: []inventory.HostStoragePath{}}},
			{Key: "unknown", Multipath: &inventory.HostStorageMultipath{Policy: "VMW_PSP_RR"}},
		}}
		data := inventory.InventoryData{Infra: inventory.InfraData{Hosts: []inventory.Host{host}}}
		result := converters.ToAPI(&inventory.Inventory{VCenter: &data})
		Expect(result.Vcenter).NotTo(BeNil())
		Expect(result.Vcenter.Infra.Hosts).To(HaveValue(HaveLen(1)))
		luns := (*result.Vcenter.Infra.Hosts)[0].StorageLuns
		Expect(luns).To(HaveValue(HaveLen(2)))
		Expect((*luns)[0].Multipath.ReportedPathCount).To(HaveValue(BeZero()))
		Expect((*luns)[0].Multipath.Paths).To(HaveValue(Equal([]api.HostStoragePath{})))
		Expect((*luns)[1].Multipath.Policy).To(HaveValue(Equal("VMW_PSP_RR")))
		Expect((*luns)[1].Multipath.ReportedPathCount).To(BeNil())
		Expect((*luns)[1].Multipath.Paths).To(BeNil())
	})
})
