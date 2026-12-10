package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/xuri/excelize/v2"

	vsphere "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	libmodel "github.com/kubev2v/forklift/pkg/lib/inventory/model"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	v1 "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("VM host physical NICs", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		dir    string
		db     *store.Database
		st     *store.Store
		parser *duckdb_parser.Parser
	)
	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		pool = store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		var err error
		db, err = pool.NewDatabase("coll", filepath.Join(dir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())
		parser = duckdb_parser.New(st.Querier(), nil)
		// Both collection pipelines initialize parser tables before agent tables.
		Expect(db.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error {
			if err := parser.Init(); err != nil {
				return err
			}
			return migrations.RunCollection(ctx, raw, "collection")
		})).To(Succeed())
	})
	It("preserves host ownership, hardware identity, and adapter settings in APIs and exports", func() {
		_, err := st.Querier().ExecContext(ctx, `INSERT INTO vinfo ("VM ID", "VM", "Host", "Host ID") VALUES
     ('vm-1','first','esxi-1','host-1'), ('vm-2','second','esxi-1','host-1'), ('vm-3','third','esxi-2','host-2'),
     ('vm-4','unknown','',NULL), ('vm-5','missing',NULL,NULL),
     ('vm-6','no-nics','esxi-3','host-3');
     INSERT INTO vhost ("Host", "Object ID", "VI SDK UUID") VALUES
     ('esxi-1','host-1','vc'), ('esxi-2','host-2',NULL), ('esxi-3','host-3','vc');
     INSERT INTO vnetwork ("VM ID", "NIC label", "Network", "Mac Address", "Connected", "Starts Connected") VALUES
     ('vm-1','Network adapter 1','network','00:11:22:33:44:55',false,true),
     ('vm-2',NULL,'network','00:11:22:33:44:66',NULL,NULL)`)
		Expect(err).NotTo(HaveOccurred())
		vm, err := st.VM().Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.HostPhysicalNICs).To(BeEmpty())
		Expect(st.Export().CopyScope(ctx, "vms", filepath.Join(dir, "empty.csv"))).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error { return migrations.RunCollection(ctx, raw, "collection") })).To(Succeed())
		_, err = st.Querier().ExecContext(ctx, `INSERT INTO vnic ("Host", "Host ID", "Network Device", "Speed", "Make", "Model") VALUES
     ('esxi-1','host-1','vmnic1',NULL,NULL,NULL), ('esxi-1','host-1','vmnic0',10000,'Intel','X710'),
     ('esxi-2','host-2','vmnic0',25000,NULL,NULL), ('',NULL,'unowned',1000,NULL,NULL), (NULL,NULL,'unowned-null',1000,NULL,NULL)`)
		Expect(err).NotTo(HaveOccurred())
		want := map[string]string{
			"vm-1": `[{"id":"vmnic0","linkSpeedMbps":10000,"make":"Intel","model":"X710"},{"id":"vmnic1","linkSpeedMbps":null,"make":null,"model":null}]`,
			"vm-2": `[{"id":"vmnic0","linkSpeedMbps":10000,"make":"Intel","model":"X710"},{"id":"vmnic1","linkSpeedMbps":null,"make":null,"model":null}]`,
			"vm-3": `[{"id":"vmnic0","linkSpeedMbps":25000,"make":null,"model":null}]`,
			"vm-4": `[]`, "vm-5": `[]`, "vm-6": `[]`,
		}
		for id, expected := range want {
			vm, err := st.VM().Get(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.ID).To(Equal(id))
			detail := v2.NewVirtualMachineDetailFromModel(*vm)
			encoded, err := json.Marshal(detail)
			Expect(err).NotTo(HaveOccurred())
			var response map[string]json.RawMessage
			Expect(json.Unmarshal(encoded, &response)).To(Succeed())
			Expect(string(response["hostPhysicalNics"])).To(MatchJSON(expected))
			analyzerDetail := v1.NewVirtualMachineDetailFromModel(*vm)
			analyzerJSON, err := json.Marshal(analyzerDetail)
			Expect(err).NotTo(HaveOccurred())
			var analyzerResponse map[string]json.RawMessage
			Expect(json.Unmarshal(analyzerJSON, &analyzerResponse)).To(Succeed())
			Expect(string(analyzerResponse["hostPhysicalNics"])).To(MatchJSON(expected))
			if id == "vm-1" {
				Expect(vm.NICs).To(HaveLen(1))
				Expect(vm.NICs[0].MAC).To(Equal("00:11:22:33:44:55"))
				Expect(detail.Nics[0].Label).To(HaveValue(Equal("Network adapter 1")))
				Expect(detail.Nics[0].Connected).To(HaveValue(BeFalse()))
				Expect(detail.Nics[0].StartsConnected).To(HaveValue(BeTrue()))
				Expect(analyzerDetail.Nics[0].Label).To(HaveValue(Equal("Network adapter 1")))
				Expect(analyzerDetail.Nics[0].Connected).To(HaveValue(BeFalse()))
				Expect(analyzerDetail.Nics[0].StartsConnected).To(HaveValue(BeTrue()))
				Expect(vm.HostPhysicalNICs[1].LinkSpeedMbps).To(BeNil())
			}
			if id == "vm-2" {
				Expect(detail.Nics[0].Label).To(BeNil())
				Expect(detail.Nics[0].Connected).To(BeNil())
				Expect(detail.Nics[0].StartsConnected).To(BeNil())
				Expect(analyzerDetail.Nics[0].Connected).To(BeNil())
				Expect(analyzerDetail.Nics[0].StartsConnected).To(BeNil())
			}
		}
		checkRows := func(rows [][]string) {
			Expect(rows).To(HaveLen(len(want) + 1))
			idCol := slices.Index(rows[0], "id")
			nicCol := slices.Index(rows[0], "host_physical_nics")
			Expect(idCol).To(BeNumerically(">=", 0))
			Expect(nicCol).To(Equal(len(rows[0]) - 2))
			Expect(rows[0][nicCol+1]).To(Equal("host_vmkernel_interfaces"))
			Expect(rows[0]).To(ContainElement("network_1"))
			seen := map[string]bool{}
			for _, row := range rows[1:] {
				Expect(seen[row[idCol]]).To(BeFalse())
				seen[row[idCol]] = true
				Expect(row[nicCol]).To(MatchJSON(want[row[idCol]]))
			}
		}
		path := filepath.Join(dir, "vms.csv")
		Expect(st.Export().CopyScope(ctx, "vms", path)).To(Succeed())
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		checkRows(rows)
		var output bytes.Buffer
		Expect(services.NewExportService(st).WriteExcel(ctx, []string{"vms"}, &output)).To(Succeed())
		workbook, err := excelize.OpenReader(bytes.NewReader(output.Bytes()))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(workbook.Close)
		rows, err = workbook.GetRows("VMs")
		Expect(err).NotTo(HaveOccurred())
		checkRows(rows)

		checkNetworkRows := func(rows [][]string) {
			Expect(rows).To(HaveLen(3))
			header := rows[0]
			Expect(header).To(ContainElements("vm_id", "nic_label", "connected", "starts_connected"))
			idCol := slices.Index(header, "vm_id")
			labelCol := slices.Index(header, "nic_label")
			connectedCol := slices.Index(header, "connected")
			startsCol := slices.Index(header, "starts_connected")

			Expect(rows[1][idCol]).To(Equal("vm-1"))
			Expect(rows[1][labelCol]).To(Equal("Network adapter 1"))
			Expect(rows[1][connectedCol]).To(Equal("false"))
			Expect(rows[1][startsCol]).To(Equal("true"))
			Expect(rows[2][idCol]).To(Equal("vm-2"))
			// Excelize omits trailing blank cells.
			unknown := make([]string, len(header))
			copy(unknown, rows[2])
			Expect(unknown[connectedCol]).To(BeEmpty())
			Expect(unknown[startsCol]).To(BeEmpty())
		}

		path = filepath.Join(dir, "networks.csv")
		Expect(st.Export().CopyScope(ctx, "network", path)).To(Succeed())
		data, err = os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		rows, err = csv.NewReader(bytes.NewReader(data)).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		checkNetworkRows(rows)

		output.Reset()
		Expect(services.NewExportService(st).WriteExcel(ctx, []string{"network"}, &output)).To(Succeed())
		networkWorkbook, err := excelize.OpenReader(bytes.NewReader(output.Bytes()))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(networkWorkbook.Close)
		rows, err = networkWorkbook.GetRows("Networks")
		Expect(err).NotTo(HaveOccurred())
		checkNetworkRows(rows)
	})
	DescribeTable("keeps RVTools host networking only for unambiguous ownership after merging files", func(sources []string, wantNICs, wantInterfaces string) {
		for i, source := range sources {
			id := fmt.Sprintf("source_%d", i)
			sourceDB, err := pool.NewDatabase(id, filepath.Join(dir, id+".duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(sourceDB.Close)
			Expect(sourceDB.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error {
				if err := duckdb_parser.New(raw, nil).Init(); err != nil {
					return err
				}
				return migrations.RunCollection(ctx, raw, id)
			})).To(Succeed())
			sourceStore, err := sourceDB.Store()
			Expect(err).NotTo(HaveOccurred())

			speed := 10000
			mtu := 1500
			if source == "vc-2" {
				speed = 25000
				mtu = 9000
			}
			workbook := excelize.NewFile()
			DeferCleanup(workbook.Close)
			sheets := map[string][][]interface{}{
				"vInfo": {
					{"VM ID", "VM", "Host", "Cluster", "VI SDK UUID", "CPUs", "Memory", "Template"},
					{fmt.Sprintf("vm-%d", i), fmt.Sprintf("vm%d", i), "esxi-1", "cluster", source, 2, 4096, "false"},
				},
				"vHost": {
					{"Host", "Object ID", "VI SDK UUID", "Datacenter", "Cluster", "# Cores", "# CPU", "# Memory", "Model", "Vendor", "Config status"},
					{"esxi-1", "host-1", source, "dc", "cluster", 8, 1, 32768, "model", "vendor", "green"},
				},
				"vNIC": {
					{"Host", "Network Device", "Speed"},
					{"esxi-1", "vmnic0", speed},
				},
				"vSC_VMK": {
					{"Host", "Device", "Port Group", "MTU"},
					{"esxi-1", "vmk0", "", mtu},
				},
			}
			for sheet, rows := range sheets {
				_, err := workbook.NewSheet(sheet)
				Expect(err).NotTo(HaveOccurred())
				for rowIndex, row := range rows {
					cell, err := excelize.CoordinatesToCellName(1, rowIndex+1)
					Expect(err).NotTo(HaveOccurred())
					Expect(workbook.SetSheetRow(sheet, cell, &row)).To(Succeed())
				}
			}
			path := filepath.Join(dir, id+".xlsx")
			Expect(workbook.SaveAs(path)).To(Succeed())
			result, err := duckdb_parser.New(sourceStore.Querier(), nil).IngestRvTools(ctx, path)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsValid()).To(BeTrue(), "%v", result.Errors)
			Expect(sourceStore.Checkpoint(ctx)).To(Succeed())
			Expect(sourceDB.Close()).To(Succeed())
			Expect(db.Append(ctx, sourceDB)).To(Succeed())
		}

		for i := range sources {
			id := fmt.Sprintf("vm-%d", i)
			vm, err := st.VM().Get(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.ID).To(Equal(id))
			for _, detail := range []interface{}{v2.NewVirtualMachineDetailFromModel(*vm), v1.NewVirtualMachineDetailFromModel(*vm)} {
				encoded, err := json.Marshal(detail)
				Expect(err).NotTo(HaveOccurred())
				var response map[string]json.RawMessage
				Expect(json.Unmarshal(encoded, &response)).To(Succeed())
				Expect(response["hostPhysicalNics"]).To(MatchJSON(wantNICs))
				Expect(response["hostVmkernelInterfaces"]).To(MatchJSON(wantInterfaces))
			}
		}
		checkRows := func(rows [][]string) {
			Expect(rows).To(HaveLen(len(sources) + 1))
			nicColumn := slices.Index(rows[0], "host_physical_nics")
			interfaceColumn := slices.Index(rows[0], "host_vmkernel_interfaces")
			Expect(nicColumn).To(BeNumerically(">=", 0))
			Expect(interfaceColumn).To(BeNumerically(">=", 0))
			for _, row := range rows[1:] {
				Expect(row[nicColumn]).To(MatchJSON(wantNICs))
				Expect(row[interfaceColumn]).To(MatchJSON(wantInterfaces))
			}
		}
		path := filepath.Join(dir, "merged.csv")
		Expect(st.Export().CopyScope(ctx, "vms", path)).To(Succeed())
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		checkRows(rows)
		var output bytes.Buffer
		Expect(services.NewExportService(st).WriteExcel(ctx, []string{"vms"}, &output)).To(Succeed())
		workbook, err := excelize.OpenReader(bytes.NewReader(output.Bytes()))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(workbook.Close)
		rows, err = workbook.GetRows("VMs")
		Expect(err).NotTo(HaveOccurred())
		checkRows(rows)
	},
		Entry("same vCenter repeated host", []string{"vc-1", "vc-1"},
			`[{"id":"vmnic0","linkSpeedMbps":10000,"make":null,"model":null}]`, `[{"device":"vmk0","mtu":1500}]`),
		Entry("different vCenters with the same host ID", []string{"vc-1", "vc-2"}, `[]`, `[]`),
	)

	DescribeTable("imports fresh source data through both APIs and VM exports", func(source string) {
		var count int
		Expect(st.Querier().QueryRowContext(ctx, `SELECT COUNT(*) FROM vnic`).Scan(&count)).To(Succeed())
		Expect(count).To(BeZero())
		var result duckdb_parser.ValidationResult
		var err error
		if source == "rvtools" {
			path := filepath.Join(dir, "source.xlsx")
			workbook := excelize.NewFile()
			DeferCleanup(workbook.Close)
			for sheet, rows := range map[string][][]interface{}{
				"vInfo": {
					{"VM ID", "VM", "Host", "Cluster", "VI SDK UUID", "CPUs", "Memory", "Template"},
					{"vm-1", "first", "esxi-1", "cluster", "vc", 2, 4096, "false"},
					{"vm-2", "second", "esxi-1", "cluster", "vc", 2, 4096, "false"},
					{"vm-3", "third", "esxi-2", "cluster", "vc", 2, 4096, "false"},
					{"vm-4", "ambiguous", "shared-name", "cluster", "vc", 2, 4096, "false"},
				},
				"vHost": {
					{"Host", "Object ID", "Datacenter", "Cluster", "# Cores", "# CPU", "# Memory", "Model", "Vendor", "Config status"},
					{"esxi-1", "host-1"}, {"esxi-2", "host-2"},
					{"shared-name", "host-10"}, {"shared-name", "host-20"},
				},
				"vNIC": {
					{"Host", "Network Device", "Speed"},
					{"esxi-1", "vmnic1", 0}, {"esxi-1", "vmnic0", 10000}, {"esxi-2", "vmnic0", 25000},
					{"shared-name", "vmnic9", 1000},
				},
			} {
				_, err := workbook.NewSheet(sheet)
				Expect(err).NotTo(HaveOccurred())
				for i, row := range rows {
					cell, err := excelize.CoordinatesToCellName(1, i+1)
					Expect(err).NotTo(HaveOccurred())
					Expect(workbook.SetSheetRow(sheet, cell, &row)).To(Succeed())
				}
			}
			Expect(workbook.SaveAs(path)).To(Succeed())
			result, err = parser.IngestRvTools(ctx, path)
		} else {
			path := filepath.Join(dir, "source.db")
			createHostPhysicalNICForkliftSource(path)
			result, err = parser.IngestSqlite(ctx, path)
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsValid()).To(BeTrue(), "%v", result.Errors)
		Expect(st.Querier().QueryRowContext(ctx, `SELECT COUNT(*) FROM vnic`).Scan(&count)).To(Succeed())
		firstHostNICs := `[{"id":"vmnic0","linkSpeedMbps":10000,"make":null,"model":null},{"id":"vmnic1","linkSpeedMbps":null,"make":null,"model":null}]`
		if source == "rvtools" {
			Expect(count).To(Equal(4))
		} else {
			Expect(count).To(Equal(3))
			firstHostNICs = `[{"id":"vmnic0","linkSpeedMbps":10000,"make":"Intel","model":"X710"},{"id":"vmnic1","linkSpeedMbps":null,"make":null,"model":null}]`
		}
		want := map[string]string{
			"vm-1": firstHostNICs,
			"vm-2": firstHostNICs,
			"vm-3": `[{"id":"vmnic0","linkSpeedMbps":25000,"make":null,"model":null}]`,
			"vm-4": `[]`,
		}
		for id, expected := range want {
			vm, err := st.VM().Get(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			if source == "forklift" && id == "vm-1" {
				Expect(vm.NICs).To(HaveLen(1))
				Expect(vm.NICs[0].Label).To(HaveValue(Equal("Network adapter 1")))
				Expect(vm.NICs[0].Connected).To(HaveValue(BeFalse()))
				Expect(vm.NICs[0].StartsConnected).To(HaveValue(BeTrue()))
			}
			for _, detail := range []interface{}{v2.NewVirtualMachineDetailFromModel(*vm), v1.NewVirtualMachineDetailFromModel(*vm)} {
				encoded, err := json.Marshal(detail)
				Expect(err).NotTo(HaveOccurred())
				var response map[string]json.RawMessage
				Expect(json.Unmarshal(encoded, &response)).To(Succeed())
				Expect(string(response["hostPhysicalNics"])).To(MatchJSON(expected))

				if source == "forklift" && id == "vm-2" {
					var nics []map[string]json.RawMessage
					Expect(json.Unmarshal(response["nics"], &nics)).To(Succeed())
					Expect(nics).To(HaveLen(1))
					Expect(nics[0]).NotTo(HaveKey("connected"))
					Expect(nics[0]["startsConnected"]).To(MatchJSON("true"))
				}
			}
		}
		csvPath := filepath.Join(dir, "vms.csv")
		Expect(st.Export().CopyScope(ctx, "vms", csvPath)).To(Succeed())
		output, err := os.Open(csvPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(output.Close)
		rows, err := csv.NewReader(output).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(len(want) + 1))
		idColumn := slices.Index(rows[0], "id")
		nicColumn := slices.Index(rows[0], "host_physical_nics")
		Expect(idColumn).To(BeNumerically(">=", 0))
		Expect(nicColumn).To(BeNumerically(">=", 0))
		for _, row := range rows[1:] {
			Expect(row[nicColumn]).To(MatchJSON(want[row[idColumn]]))
		}
	}, Entry("RVTools", "rvtools"), Entry("Forklift", "forklift"))
})

func createHostPhysicalNICForkliftSource(path string) {
	GinkgoHelper()
	db := libmodel.New(path, &vsphere.About{}, &vsphere.Cluster{}, &vsphere.Host{}, &vsphere.VM{}, &vsphere.Folder{}, &vsphere.Datacenter{}, &vsphere.Network{}, &vsphere.Datastore{})
	Expect(db.Open(true)).To(Succeed())
	defer func() { Expect(db.Close(false)).To(Succeed()) }()

	connected := false
	for _, model := range []libmodel.Model{
		&vsphere.About{Base: vsphere.Base{ID: "about"}, APIVersion: "8.0", InstanceUuid: "vc"},
		&vsphere.Cluster{Base: vsphere.Base{ID: "cluster", Name: "cluster"}},
		&vsphere.Host{
			Base:    vsphere.Base{ID: "host-1"},
			Cluster: "cluster",
			Network: vsphere.HostNetwork{PNICs: []vsphere.PNIC{
				{Key: "vmnic1"},
				{Key: "vmnic0", LinkSpeed: 10000, Make: "Intel", Model: "X710"},
			}},
		},
		&vsphere.Host{Base: vsphere.Base{ID: "host-2"}, Cluster: "cluster", Network: vsphere.HostNetwork{PNICs: []vsphere.PNIC{{Key: "vmnic0", LinkSpeed: 25000}}}},
		&vsphere.Host{Base: vsphere.Base{ID: "host-3"}, Cluster: "cluster"},
		&vsphere.VM{Base: vsphere.Base{ID: "vm-4", Name: "no-nics"}, Host: "host-3", CpuCount: 2, MemoryMB: 4096},
		&vsphere.VM{
			Base:       vsphere.Base{ID: "vm-1", Name: "first"},
			Host:       "host-1",
			PowerState: "poweredOn",
			CpuCount:   2,
			MemoryMB:   4096,
			NICs: []vsphere.NIC{{
				MAC:            "00:11:22:33:44:55",
				DeviceKey:      4000,
				Label:          "Network adapter 1",
				Connected:      &connected,
				StartConnected: true,
			}},
		},
		&vsphere.VM{
			Base:       vsphere.Base{ID: "vm-2", Name: "second"},
			Host:       "host-1",
			PowerState: "poweredOff",
			CpuCount:   2,
			MemoryMB:   4096,
			NICs: []vsphere.NIC{{
				MAC:            "00:11:22:33:44:56",
				DeviceKey:      4000,
				Connected:      &connected,
				StartConnected: true,
			}},
		},
		&vsphere.VM{Base: vsphere.Base{ID: "vm-3", Name: "third"}, Host: "host-2", CpuCount: 2, MemoryMB: 4096},
	} {
		Expect(db.Insert(model)).To(Succeed())
	}
}
