package services

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/opa"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/xuri/excelize/v2"

	v1api "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

type rvtoolsValidationCase struct {
	content               []byte
	sheet                 string
	truncate              bool
	initializationFailure bool
	headers               []string
	row                   []string
}

var _ = Describe("RVTools validation errors", func() {
	var (
		ctx    context.Context
		dir    string
		pool   *store.Pool
		mainDB *store.Database
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		pool = store.NewPool(5 * time.Minute)
		DeferCleanup(pool.Close)

		var err error
		mainDB, err = pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)
	})

	DescribeTable("reports safe errors and cleans up the failed collection",
		func(tc rvtoolsValidationCase, want string) {
			path := filepath.Join(dir, "rvtools.xlsx")
			book := excelize.NewFile()
			DeferCleanup(book.Close)

			sheet := tc.sheet
			if sheet == "" {
				sheet = "vInfo"
			}

			Expect(book.SetSheetName("Sheet1", sheet)).To(Succeed())
			headers := tc.headers
			if headers == nil {
				headers = []string{"VM ID", "VM", "Cluster", "VI SDK UUID"}
			}

			Expect(book.SetSheetRow(sheet, "A1", &headers)).To(Succeed())
			if tc.row != nil {
				Expect(book.SetSheetRow(sheet, "A2", &tc.row)).To(Succeed())
			}

			Expect(book.SaveAs(path)).To(Succeed())

			if tc.content != nil {
				Expect(os.WriteFile(path, tc.content, 0600)).To(Succeed())
			}

			if tc.truncate {
				data, err := os.ReadFile(path)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.Truncate(path, int64(len(data)/2))).To(Succeed())
			}

			dataDir := dir
			if tc.initializationFailure {
				dataDir = path // An existing file cannot be used as the database directory.
			}
			factory, err := newRvtoolWorkFactory(pool, map[string]string{path: "rvtools.xlsx"}, false, dataDir, nil)
			Expect(err).NotTo(HaveOccurred())

			collector := NewCollectorService(factory)
			DeferCleanup(collector.Stop)

			Expect(collector.Start(ctx)).To(Succeed())
			Eventually(collector.done, 30*time.Second).Should(BeClosed())

			status := collector.GetStatus()
			Expect(status.State).To(Equal(models.CollectorStateError))
			Expect(status.Error).To(HaveOccurred())

			var processing *duckdb_parser.RVToolsProcessingError
			Expect(errors.As(status.Error, &processing)).To(BeTrue())

			if tc.initializationFailure {
				Expect(processing.Stage).To(Equal(duckdb_parser.RVToolsStageInitialization))
			} else {
				Expect(processing.Stage).To(Equal(duckdb_parser.RVToolsStageParsing))
				Expect(processing.Filename).To(Equal(path))
			}

			analyzerStatus := v1api.NewCollectorStatus(status)
			raw, marshalErr := json.Marshal(analyzerStatus)
			Expect(marshalErr).NotTo(HaveOccurred())
			var fields map[string]any
			Expect(json.Unmarshal(raw, &fields)).To(Succeed())
			Expect(fields["error"]).To(Equal(want))
			Expect(string(raw)).NotTo(ContainSubstring(dir))

			st, err := mainDB.Store()
			Expect(err).NotTo(HaveOccurred())

			collections, err := st.Collection().List(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(collections).To(HaveLen(1))
			Expect(collections[0].State).To(Equal(models.CollectionStateFailed))
			Expect(collections[0].Error).To(Equal(want))
			Expect(pool.List()).To(HaveLen(1))

			_, err = os.Stat(path)
			Expect(os.IsNotExist(err)).To(BeTrue(), "uploaded workbook should be removed")
		},
		Entry(
			"database initialization fails",
			rvtoolsValidationCase{
				initializationFailure: true,
			},
			"Could not start processing the RVTools file",
		),

		Entry(
			"no VMs",
			rvtoolsValidationCase{},
			"No VMs found in vInfo sheet - cannot build inventory without VM data",
		),

		Entry(
			"empty VM ID",
			rvtoolsValidationCase{
				row: []string{"", "vm-1", "cluster-1", "550e8400-e29b-41d4-a716-446655440000"},
			},
			"'VM ID' column is missing or empty in the vInfo sheet - VMs cannot be identified",
		),

		Entry(
			"empty VM name",
			rvtoolsValidationCase{
				row: []string{"vm-1", "", "cluster-1", "550e8400-e29b-41d4-a716-446655440000"},
			},
			"'VM' column is missing or empty in the vInfo sheet - VMs cannot be identified",
		),

		Entry(
			"empty cluster",
			rvtoolsValidationCase{
				row: []string{"vm-1", "vm-1", "", "550e8400-e29b-41d4-a716-446655440000"},
			},
			"'Cluster' column is missing or empty in the vInfo sheet - cannot determine cluster membership",
		),

		Entry(
			"empty vCenter UUID",
			rvtoolsValidationCase{
				row: []string{"vm-1", "vm-1", "cluster-1", ""},
			},
			"The RVTools export is missing the 'VI SDK UUID' column on the vInfo sheet, or all values are empty. "+
				"That column is required to identify your vCenter. "+
				"Re-export the file using RVTools so the vInfo sheet includes a non-empty VI SDK UUID for at least one VM.",
		),

		Entry(
			"column validation query fails",
			rvtoolsValidationCase{
				headers: []string{"VM", "Cluster", "VI SDK UUID"},
				row:     []string{"vm-1", "cluster-1", "550e8400-e29b-41d4-a716-446655440000"},
			},
			duckdb_parser.RVToolsFailureMessage,
		),

		Entry(
			"query failure alongside a readable issue",
			rvtoolsValidationCase{
				headers: []string{"VM", "Cluster", "VI SDK UUID"},
				row:     []string{"", "cluster-1", "550e8400-e29b-41d4-a716-446655440000"},
			},
			duckdb_parser.RVToolsFailureMessage,
		),

		Entry(
			"JSON",
			rvtoolsValidationCase{content: []byte("{}")},
			"The file is corrupted or not a valid Excel file",
		),

		Entry(
			"empty file",
			rvtoolsValidationCase{content: []byte{}},
			"The file is corrupted or not a valid Excel file",
		),

		Entry(
			"truncated",
			rvtoolsValidationCase{truncate: true},
			"The file is corrupted or not a valid Excel file",
		),

		Entry(
			"missing vInfo",
			rvtoolsValidationCase{sheet: "vHost"},
			"File is not a valid RVTools export (missing required 'vInfo' sheet)",
		),

		Entry(
			"multiple issues",
			rvtoolsValidationCase{row: []string{"", "", "cluster-1", "uuid"}},
			"'VM ID' column is missing or empty in the vInfo sheet - VMs cannot be identified\n"+
				"'VM' column is missing or empty in the vInfo sheet - VMs cannot be identified",
		),
	)
})

var _ = DescribeTable("RVTools safe status errors",
	func(cause error, want string) {
		status := models.CollectorStatus{State: models.CollectorStateError, Error: cause}
		Expect(v1api.NewCollectorStatus(status).Error).To(HaveValue(Equal(want)))
		Expect(status.Error).To(BeIdenticalTo(cause))

		ctx := context.Background()
		dir := GinkgoT().TempDir()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)

		factory, err := newRvtoolWorkFactory(pool, nil, false, dir, nil)
		Expect(err).NotTo(HaveOccurred())

		builder := factory.Build()
		provision, ok := builder.Next()
		Expect(ok).To(BeTrue())
		result, err := provision.Work(ctx, models.CollectorResult{})
		Expect(err).NotTo(HaveOccurred())

		result.Err = cause
		Expect(builder.Finalize(ctx, result)).To(Succeed())

		st, err := mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		collections, err := st.Collection().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(collections).To(HaveLen(1))
		Expect(collections[0].State).To(Equal(models.CollectionStateFailed))
		Expect(collections[0].Error).To(Equal(want))
	},
	Entry(
		"unknown cause",
		fmt.Errorf("database query SELECT * FROM /private/agent.duckdb"),
		duckdb_parser.RVToolsFailureMessage,
	),

	Entry(
		"parsing a corrupt workbook",
		&duckdb_parser.RVToolsProcessingError{
			Stage:    duckdb_parser.RVToolsStageParsing,
			Filename: "/private/upload.xlsx",
			Cause:    &duckdb_parser.XLSXError{Cause: fmt.Errorf("query /private/upload.xlsx: No xl/workbook.xml found")},
		},
		"The file is corrupted or not a valid Excel file",
	),

	Entry(
		"initializing collection",
		&duckdb_parser.RVToolsProcessingError{
			Stage: duckdb_parser.RVToolsStageInitialization,
			Cause: &duckdb_parser.XLSXError{Cause: fmt.Errorf("query /private/upload.xlsx: No xl/workbook.xml found")},
		},
		"Could not start processing the RVTools file",
	),

	Entry(
		"cleaning up collection",
		&duckdb_parser.RVToolsProcessingError{
			Stage: duckdb_parser.RVToolsStageCleanup,
			Cause: &duckdb_parser.XLSXError{Cause: fmt.Errorf("query /private/upload.xlsx: No xl/workbook.xml found")},
		},
		duckdb_parser.RVToolsFailureMessage,
	),
)

type rvtoolsSheet struct {
	name         string
	headers, row []string
}

var rvtoolsStorageSheets = []rvtoolsSheet{
	{
		name:    "vInfo",
		headers: []string{"VM ID", "VM", "Cluster", "VI SDK UUID", "Host"},
		row:     []string{"vm-1", "vm1", "cluster1", "vc-1", "esxi1"},
	},
	{
		name:    "vHost",
		headers: []string{"Datacenter", "Cluster", "# Cores", "# CPU", "Object ID", "# Memory", "Model", "Vendor", "Host", "Config status", "VMotion support", "Storage VMotion support", "CPU Model", "Serial number", "Service tag", "VI SDK UUID"},
		row:     []string{"dc1", "cluster1", "8", "2", "host-1", "32768", "ESXi", "VMware", "esxi1", "green", "true", "true", " Xeon Gold 6338 ", " SN-1 ", "TAG-1", "vc-1"},
	},
	{
		name:    "vHBA",
		headers: []string{"Host", "Device", "Type", "Driver", "Model", "WWN"},
		row:     []string{"esxi1", "vmhba1", "Fibre Channel", "driver", "adapter", "0000000000000123 0000000000000456"},
	},
	{
		name:    "vMultiPath",
		headers: []string{"Host", "Disk", "Vendor", "Model", "UUID", "Policy", "Path 1", "Path 1 state", "Path 2", "Path 2 state"},
		row:     []string{"esxi1", "naa.001", "NETAPP", "LUN", "000lun-uuid", "VMW_PSP_RR", "vmhba1", "active", "vmhba1", "dead"},
	},
}

var _ = Describe("RVTools work", func() {
	It("stores host storage collected from the RVTools export", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "rvtools.xlsx")

		book := excelize.NewFile()
		defer func() { _ = book.Close() }()
		for _, sheet := range rvtoolsStorageSheets {
			_, err := book.NewSheet(sheet.name)
			Expect(err).NotTo(HaveOccurred())
			Expect(book.SetSheetRow(sheet.name, "A1", &sheet.headers)).To(Succeed())
			Expect(book.SetSheetRow(sheet.name, "A2", &sheet.row)).To(Succeed())
		}
		Expect(book.SaveAs(path)).To(Succeed())

		pool := store.NewPool(time.Minute)
		defer pool.Close()
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)

		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())

		pool.Add(mainDB)

		validator, err := opa.NewValidator(map[string]string{"test.rego": "package io.konveyor.forklift.vmware\nconcerns := []"})
		Expect(err).NotTo(HaveOccurred())

		factory, err := newRvtoolWorkFactory(pool, map[string]string{path: "original_export.xlsx"}, false, dir, validator)
		Expect(err).NotTo(HaveOccurred())

		builder := factory.Build()
		var result models.CollectorResult
		defer func() { _ = builder.Finalize(ctx, result) }()
		for {
			stage, ok := builder.Next()
			if !ok {
				break
			}
			result, err = stage.Work(ctx, result)
			Expect(err).NotTo(HaveOccurred())
		}

		files, err := filepath.Glob(filepath.Join(dir, "collection_*.duckdb"))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(HaveLen(1))

		db, err := store.NewConnection(nil, files[0])
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = db.Close() }()

		inventoryStore := store.NewInventoryStore(db)
		stored, err := inventoryStore.Get(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Data).To(Equal(result.Inventory))

		const adapters = `[{"device":"vmhba1","type":"Fibre Channel","protocol":"FibreChannel","model":"adapter","driver":"driver","nodeWwn":"0000000000000123","portWwn":"0000000000000456"}]`
		const luns = `[{"canonicalName":"naa.001","lunUuid":"000lun-uuid","vendor":"NETAPP","model":"LUN","adapterDevices":["vmhba1"],
		"multipath":{"policy":"VMW_PSP_RR","pathSource":"rvtoolsSlots","reportedPathCount":2,"paths":[
			{"adapterDevice":"vmhba1","slot":1,"state":"active","systemState":"active"},
			{"adapterDevice":"vmhba1","slot":2,"state":"dead","systemState":"dead"}
		]}}]`
		var inventory struct {
			VCenter struct {
				Infra struct {
					Hosts []map[string]json.RawMessage `json:"hosts"`
				} `json:"infra"`
			} `json:"vcenter"`
		}
		Expect(json.Unmarshal(stored.Data, &inventory)).To(Succeed())
		Expect(inventory.VCenter.Infra.Hosts).To(HaveLen(1))

		host := inventory.VCenter.Infra.Hosts[0]
		Expect(host).To(HaveKey("storageAdapters"))
		Expect(host).To(HaveKey("storageLuns"))
		Expect(string(host["storageAdapters"])).To(MatchJSON(adapters))
		Expect(string(host["storageLuns"])).To(MatchJSON(luns))
		Expect(string(host["cpuModel"])).To(Equal(`"Xeon Gold 6338"`))
		Expect(string(host["serialNumber"])).To(Equal(`"SN-1"`))

		// Per-source inventory survives the temporary-DB append as well as aggregation.
		subset, err := inventoryStore.GetByID(ctx, "vc-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(subset.Filename).To(HaveValue(Equal("original_export.xlsx")))
		var sourceInventory struct {
			VCenter struct {
				Infra struct {
					Hosts []map[string]json.RawMessage `json:"hosts"`
				} `json:"infra"`
			} `json:"vcenter"`
		}
		Expect(json.Unmarshal(subset.Data, &sourceInventory)).To(Succeed())
		Expect(sourceInventory.VCenter.Infra.Hosts).To(HaveLen(1))

		sourceHost := sourceInventory.VCenter.Infra.Hosts[0]
		Expect(sourceHost).To(HaveKey("storageAdapters"))
		Expect(sourceHost).To(HaveKey("storageLuns"))
		Expect(string(sourceHost["storageAdapters"])).To(MatchJSON(adapters))
		Expect(string(sourceHost["storageLuns"])).To(MatchJSON(luns))
		Expect(string(sourceHost["cpuModel"])).To(Equal(`"Xeon Gold 6338"`))
		Expect(string(sourceHost["serialNumber"])).To(Equal(`"SN-1"`))
	})
})

var _ = Describe("RVTools guest disks", func() {
	var (
		ctx   context.Context
		dir   string
		pool  *store.Pool
		files map[string]string
		st    *store.Store
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		pool = store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)

		files = make(map[string]string)
		for _, source := range []struct {
			vcenter string
			vm      []string
			disk    []string
		}{
			{"vc-1", []string{"vm-1", "first", "cluster1"}, []string{"vm-1", "/first", "100", "40"}},
			{"vc-2", []string{"vm-2", "second", "cluster2"}, []string{"vm-2", "/second", "200", "0"}},
		} {
			book := excelize.NewFile()
			DeferCleanup(book.Close)
			Expect(book.SetSheetName("Sheet1", "vInfo")).To(Succeed())
			Expect(book.SetSheetRow("vInfo", "A1", &[]string{"VM ID", "VM", "Cluster", "VI SDK UUID"})).To(Succeed())
			vm := append(source.vm, source.vcenter)
			Expect(book.SetSheetRow("vInfo", "A2", &vm)).To(Succeed())
			_, err := book.NewSheet("vPartition")
			Expect(err).NotTo(HaveOccurred())
			Expect(book.SetSheetRow("vPartition", "A1", &[]string{"VM ID", "Disk", "Capacity MiB", "Free MiB"})).To(Succeed())
			Expect(book.SetSheetRow("vPartition", "A2", &source.disk)).To(Succeed())

			_, err = book.NewSheet("vDisk")
			Expect(err).NotTo(HaveOccurred())
			Expect(book.SetSheetRow("vDisk", "A1", &[]string{"VM ID", "Disk Key", "Unit #", "Path", "Disk Path", "Capacity MiB", "Sharing mode", "Raw", "Shared Bus", "Disk Mode", "Thin", "Controller", "Label", "SCSI Unit #"})).To(Succeed())
			Expect(book.SetSheetRow("vDisk", "A2", &[]string{source.vm[0], "2000", "0", "[shared] disk.vmdk", "", "100", "true", "false", "scsi", "persistent", "false", "0", "Hard disk 1", "0"})).To(Succeed())
			if source.vcenter == "vc-2" {
				Expect(book.SetSheetRow("vInfo", "A3", &[]string{"vm-1", "duplicate", "cluster2", "vc-2"})).To(Succeed())
				Expect(book.SetSheetRow("vDisk", "A3", &[]string{"vm-1", "2001", "1", "[shared] other.vmdk", "[shared] other.vmdk", "100", "true", "false", "scsi", "persistent", "false", "0", "Hard disk 2", "1"})).To(Succeed())
			}
			path := filepath.Join(dir, source.vcenter+".xlsx")
			Expect(book.SaveAs(path)).To(Succeed())
			files[path] = filepath.Base(path)
		}
	})

	JustBeforeEach(func() {
		validator, err := opa.NewValidator(map[string]string{"test.rego": "package io.konveyor.forklift.vmware\nconcerns := []"})
		Expect(err).NotTo(HaveOccurred())
		factory, err := newRvtoolWorkFactory(pool, files, false, dir, validator)
		Expect(err).NotTo(HaveOccurred())
		collector := NewCollectorService(factory)
		DeferCleanup(collector.Stop)
		Expect(collector.Start(ctx)).To(Succeed())
		Eventually(collector.done, 30*time.Second).Should(BeClosed())
		Expect(collector.GetStatus().Error).NotTo(HaveOccurred())

		db, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())
		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())
	})

	It("imports guest disks from both RVTools Excel files", func() {
		first, err := st.VM().Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(first.GuestDisks).To(HaveLen(1))
		Expect(first.GuestDisks[0].DiskPath).To(Equal("/first"))
		Expect(first.GuestDisks[0].Capacity).To(HaveValue(Equal(int64(100))))
		Expect(first.GuestDisks[0].FreeSpace).To(HaveValue(Equal(int64(40))))
		Expect(first.GuestDisks[0].UsedSpace).To(HaveValue(Equal(int64(60))))

		second, err := st.VM().Get(ctx, "vm-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(second.GuestDisks).To(HaveLen(1))
		Expect(second.GuestDisks[0].DiskPath).To(Equal("/second"))
		Expect(second.GuestDisks[0].FreeSpace).To(HaveValue(BeZero()))
	})

	It("keeps imported disks but only shows disks owned by the retained VM", func() {
		var count int
		err := st.Querier().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM vdisk
			WHERE "VM ID" = 'vm-1' AND "VI SDK UUID" = 'vc-2' AND "Path" = '[shared] other.vmdk'
		`).Scan(&count)
		Expect(err).NotTo(HaveOccurred())
		Expect(count).To(Equal(1))

		disks, total, err := st.VM().ListSharedDisks(ctx, "vc-1", 20, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(total).To(Equal(1))
		Expect(disks).To(ConsistOf(HaveField("File", "[shared] disk.vmdk")))

		disks, total, err = st.VM().ListSharedDisks(ctx, "vc-2", 20, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(total).To(Equal(1))
		Expect(disks).To(ConsistOf(HaveField("Members", ConsistOf(HaveField("VMID", "vm-2")))))

		vm, err := st.VM().Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.Disks).To(ConsistOf(HaveField("File", "[shared] disk.vmdk")))

		for _, expression := range []string{"disk.path ~ /other/", "total_disk_capacity > 100"} {
			matches, err := st.VM().Count(ctx, store.ByFilter(expression))
			Expect(err).NotTo(HaveOccurred())
			Expect(matches).To(BeZero(), expression)
		}
	})

	It("exports guest disks from both RVTools Excel files", func() {
		path := filepath.Join(dir, "guest_disks.csv")
		Expect(st.Export().CopyScope(ctx, "guest_disks", path)).To(Succeed())
		file, err := os.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)
		rows, err := csv.NewReader(file).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(3))
		Expect(rows[1][0:2]).To(Equal([]string{"first", "vm-1"}))
		Expect(rows[1][5]).To(Equal("/first"))
		Expect(rows[2][0:2]).To(Equal([]string{"second", "vm-2"}))
		Expect(rows[2][5]).To(Equal("/second"))
	})
})
