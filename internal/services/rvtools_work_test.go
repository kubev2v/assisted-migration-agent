package services

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	api "github.com/kubev2v/migration-planner/api/v1alpha1"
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
		loadRVToolsTestExtensions(dir)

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
			factory, err := newRvtoolWorkFactory(pool, []string{path}, false, dataDir, nil)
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
	var (
		ctx       context.Context
		dir, path string
		pool      *store.Pool
		validator *opa.Validator
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		path = filepath.Join(dir, "rvtools.xlsx")
		loadRVToolsTestExtensions(dir)

		book := excelize.NewFile()
		DeferCleanup(book.Close)
		for _, sheet := range rvtoolsStorageSheets {
			_, err := book.NewSheet(sheet.name)
			Expect(err).NotTo(HaveOccurred())
			Expect(book.SetSheetRow(sheet.name, "A1", &sheet.headers)).To(Succeed())
			Expect(book.SetSheetRow(sheet.name, "A2", &sheet.row)).To(Succeed())
		}
		Expect(book.SaveAs(path)).To(Succeed())

		pool = store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)

		validator, err = opa.NewValidator(map[string]string{"test.rego": "package io.konveyor.forklift.vmware\nconcerns := []"})
		Expect(err).NotTo(HaveOccurred())
	})

	newFactory := func(update bool, paths ...string) *rvtoolsWorkFactory {
		GinkgoHelper()
		if update {
			previous, err := pool.Latest()
			Expect(err).NotTo(HaveOccurred())

			// The production filename uses Unix seconds. Start later than the previous collection.
			nextSecond := previous.CreatedAt.Truncate(time.Second).Add(time.Second)
			Eventually(time.Now, 2*time.Second).Should(BeTemporally(">=", nextSecond))
		}

		factory, err := newRvtoolWorkFactory(pool, paths, update, dir, validator)
		Expect(err).NotTo(HaveOccurred())
		return factory
	}

	collect := func(update bool, paths ...string) models.CollectorResult {
		GinkgoHelper()
		factory := newFactory(update, paths...)
		builder := factory.Build()
		var result models.CollectorResult
		DeferCleanup(func() {
			Expect(builder.Finalize(ctx, result)).To(Succeed())
		})
		for {
			stage, ok := builder.Next()
			if !ok {
				break
			}
			var err error
			result, err = stage.Work(ctx, result)
			Expect(err).NotTo(HaveOccurred())
		}
		return result
	}

	It("stores host storage collected from the RVTools export", func() {
		result := collect(false, path)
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

	It("imports separate RVTools Excel files for two vCenters in one upload", func() {
		secondPath := filepath.Join(dir, "vc-2.xlsx")
		book, err := excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(book.SetCellValue("vInfo", "A2", "vm-2")).To(Succeed())
		Expect(book.SetCellValue("vInfo", "D2", "vc-2")).To(Succeed())
		Expect(book.SetCellValue("vHost", "P2", "vc-2")).To(Succeed())
		Expect(book.SaveAs(secondPath)).To(Succeed())
		Expect(book.Close()).To(Succeed())

		collect(false, path, secondPath)
		latest, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())
		st, err := latest.Store()
		Expect(err).NotTo(HaveOccurred())
		for _, source := range []string{"vc-1", "vc-2"} {
			_, err = st.Inventory().GetByID(ctx, source)
			Expect(err).NotTo(HaveOccurred())
		}
	})

	DescribeTable("rejects an RVTools Excel file with multiple vCenters", func(update bool) {
		var previous *store.Database
		if update {
			collect(false, path)
			var err error
			previous, err = pool.Latest()
			Expect(err).NotTo(HaveOccurred())
		}

		book, err := excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		foreignHost := []string{"dc1", "cluster1", "4", "1", "host-2", "16384", "ESXi", "VMware", "esxi2", "red", "true", "true", "", "", "", "vc-2"}
		Expect(book.SetSheetRow("vHost", "A3", &foreignHost)).To(Succeed())
		Expect(book.Save()).To(Succeed())
		Expect(book.Close()).To(Succeed())

		factory := newFactory(update, path)
		collector := NewCollectorService(factory)
		DeferCleanup(collector.Stop)
		Expect(collector.Start(ctx)).To(Succeed())
		Eventually(collector.done, 30*time.Second).Should(BeClosed())

		const message = "Each RVTools Excel file must contain data from one vCenter. Upload a separate file for each vCenter."
		status := collector.GetStatus()
		Expect(status.State).To(Equal(models.CollectorStateError))
		Expect(v1api.NewCollectorStatus(status).Error).To(HaveValue(Equal(message)))

		mainDB, err := pool.Get(store.MainDatabaseID)
		Expect(err).NotTo(HaveOccurred())
		st, err := mainDB.Store()
		Expect(err).NotTo(HaveOccurred())
		collections, err := st.Collection().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(collections).To(ContainElement(SatisfyAll(
			HaveField("State", Equal(models.CollectionStateFailed)),
			HaveField("Error", Equal(message)),
		)))

		if update {
			latest, err := pool.Latest()
			Expect(err).NotTo(HaveOccurred())
			Expect(latest.ID).To(Equal(previous.ID))
		} else {
			Expect(pool.List()).To(HaveLen(1))
		}
	},
		Entry("on the first import", false),
		Entry("on re-import", true),
	)

	DescribeTable("replaces the re-imported vCenter inventory", func(withMultipath bool) {
		book, err := excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		oldHost := []string{"dc1", "cluster1", "4", "1", "host-removed", "16384", "ESXi", "VMware", "old-esxi", "green", "true", "true", "", "", "", "vc-1"}
		Expect(book.SetSheetRow("vHost", "A3", &oldHost)).To(Succeed())
		oldVM := []string{"vm-removed", "old-vm", "cluster1", "vc-1", "old-esxi"}
		Expect(book.SetSheetRow("vInfo", "A3", &oldVM)).To(Succeed())
		Expect(book.SetCellValue("vMultiPath", "F2", "old-policy")).To(Succeed())
		Expect(book.Save()).To(Succeed())
		Expect(book.Close()).To(Succeed())
		collect(false, path)

		book, err = excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(book.RemoveRow("vHost", 3)).To(Succeed())
		Expect(book.RemoveRow("vInfo", 3)).To(Succeed())
		Expect(book.SetCellValue("vInfo", "A2", "vm-b")).To(Succeed())
		Expect(book.SetCellValue("vInfo", "B2", "vm-b")).To(Succeed())
		Expect(book.SetCellValue("vInfo", "D2", "vc-2")).To(Succeed())
		Expect(book.SetCellValue("vInfo", "E2", "esxi-b")).To(Succeed())
		Expect(book.SetCellValue("vHost", "E2", "host-b")).To(Succeed())
		Expect(book.SetCellValue("vHost", "I2", "esxi-b")).To(Succeed())
		Expect(book.SetCellValue("vHost", "P2", "vc-2")).To(Succeed())
		Expect(book.SetCellValue("vMultiPath", "A2", "esxi-b")).To(Succeed())
		Expect(book.SetCellValue("vMultiPath", "F2", "other-policy")).To(Succeed())
		Expect(book.SetCellValue("vHBA", "A2", "esxi-b")).To(Succeed())
		Expect(book.Save()).To(Succeed())
		Expect(book.Close()).To(Succeed())
		collect(true, path)

		previous, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())
		previousStore, err := previous.Store()
		Expect(err).NotTo(HaveOccurred())
		otherBefore, err := previousStore.Inventory().GetByID(ctx, "vc-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(previousStore.VM().UpdateLabels(ctx, "vm-1", []string{"local-label"})).To(Succeed())
		Expect(previousStore.VM().UpdateMigrationExcluded(ctx, "vm-1", true)).To(Succeed())
		_, err = previousStore.Querier().ExecContext(ctx, `
			INSERT INTO vhostnvme ("VI SDK UUID", "Host ID", "Interface Key") VALUES
				('vc-1', 'host-1', 'old-nvme'), ('vc-2', 'host-b', 'other-nvme');
			INSERT INTO vm_vapp_products (vm_id, name) VALUES
				('vm-removed', 'old-appliance'), ('vm-b', 'other-appliance');
		`)
		Expect(err).NotTo(HaveOccurred())
		group, err := NewGroupService(previousStore, duckdb_parser.New(previousStore.Querier(), nil)).Create(ctx, models.Group{Name: "host storage", Filter: "name = 'vm1'"})
		Expect(err).NotTo(HaveOccurred())

		book, err = excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		for _, sheet := range rvtoolsStorageSheets {
			Expect(book.SetSheetRow(sheet.name, "A2", &sheet.row)).To(Succeed())
		}
		Expect(book.SetCellValue("vInfo", "D2", "VC-1")).To(Succeed())
		if withMultipath {
			Expect(book.SetCellValue("vMultiPath", "B2", "naa.replacement")).To(Succeed())
			Expect(book.SetCellValue("vMultiPath", "E2", "replacement-lun")).To(Succeed())
			Expect(book.SetCellValue("vMultiPath", "K1", "VI SDK UUID")).To(Succeed())
			Expect(book.SetCellValue("vMultiPath", "K2", "vc-1")).To(Succeed())
		} else {
			Expect(book.DeleteSheet("vMultiPath")).To(Succeed())
		}
		Expect(book.Save()).To(Succeed())
		Expect(book.Close()).To(Succeed())

		result := collect(true, path)
		Expect(string(result.Inventory)).To(ContainSubstring("other-policy"))
		Expect(string(result.Inventory)).NotTo(ContainSubstring("host-removed"))
		Expect(string(result.Inventory)).NotTo(ContainSubstring("old-policy"))

		latest, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())
		updated, err := latest.Store()
		Expect(err).NotTo(HaveOccurred())
		var hostCount int
		err = updated.Querier().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM vhost WHERE "VI SDK UUID" = 'vc-2' AND "Object ID" = 'host-b'
		`).Scan(&hostCount)
		Expect(err).NotTo(HaveOccurred())
		Expect(hostCount).To(Equal(1))
		current, err := updated.Inventory().GetByID(ctx, "vc-1")
		Expect(err).NotTo(HaveOccurred())
		var snapshot api.Inventory
		Expect(json.Unmarshal(current.Data, &snapshot)).To(Succeed())
		Expect(snapshot.VcenterId).To(Equal("vc-1"))
		sameCenter, err := NewInventoryService(updated).GetVCenterInventory(ctx, " VC-1 ")
		Expect(err).NotTo(HaveOccurred())
		Expect(sameCenter.Data).To(MatchJSON(current.Data))
		otherAfter, err := updated.Inventory().GetByID(ctx, "vc-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(otherAfter.Data).To(MatchJSON(otherBefore.Data))
		Expect(string(current.Data)).To(ContainSubstring("host-1"))
		Expect(string(current.Data)).NotTo(ContainSubstring("host-removed"))
		Expect(string(current.Data)).NotTo(ContainSubstring("old-policy"))
		var oldVMExists, excluded bool
		var labels, storedSource string
		err = updated.Querier().QueryRowContext(ctx, `
			SELECT migration_excluded, labels, "VI SDK UUID",
			       EXISTS (SELECT 1 FROM vinfo WHERE "VM ID" = 'vm-removed')
			FROM vinfo WHERE "VM ID" = 'vm-1'
		`).Scan(&excluded, &labels, &storedSource, &oldVMExists)
		Expect(err).NotTo(HaveOccurred())
		Expect(excluded).To(BeTrue())
		Expect(labels).To(Equal("[local-label]"))
		Expect(storedSource).To(Equal("vc-1"))
		Expect(oldVMExists).To(BeFalse())
		appliances, err := updated.Appliance().List(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(appliances).To(ConsistOf(HaveField("Name", "other-appliance")))

		refreshed, err := NewGroupService(updated, duckdb_parser.New(updated.Querier(), nil)).Get(ctx, group.ID)
		Expect(err).NotTo(HaveOccurred())
		groupJSON, err := json.Marshal(refreshed.Inventory)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(groupJSON)).NotTo(ContainSubstring("host-removed"))
		Expect(string(groupJSON)).NotTo(ContainSubstring("old-policy"))

		var output bytes.Buffer
		err = NewExportService(updated).WriteZip(ctx, []string{"hosts", "multipath-luns", "multipath-paths", "nvme-topology"}, &output)
		Expect(err).NotTo(HaveOccurred())
		archive, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
		Expect(err).NotTo(HaveOccurred())
		for _, filename := range []string{"hosts.csv", "multipath-luns.csv", "multipath-paths.csv", "nvme-topology.csv"} {
			data, err := fs.ReadFile(archive, filename)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring("host-removed"))
			Expect(string(data)).NotTo(ContainSubstring("old-policy"))
			if filename != "hosts.csv" {
				Expect(string(data)).To(ContainSubstring("vc-2"))
			}
			if filename == "nvme-topology.csv" {
				Expect(string(data)).To(ContainSubstring("other-nvme"))
				Expect(string(data)).NotTo(ContainSubstring("old-nvme"))
			}
		}
		for _, data := range []string{string(current.Data), string(groupJSON), string(result.Inventory)} {
			Expect(strings.Contains(data, "replacement-lun")).To(Equal(withMultipath))
		}
	},
		Entry("loads new multipath rows when the sheet is present", true),
		Entry("clears old multipath rows when the sheet is missing", false),
	)

	It("keeps the previous collection available when a new vCenter shares a VM ID", func() {
		collect(false, path)
		previous, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())

		book, err := excelize.OpenFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(book.SetCellValue("vInfo", "D2", "vc-2")).To(Succeed())
		Expect(book.SetCellValue("vHost", "P2", "vc-2")).To(Succeed())
		Expect(book.Save()).To(Succeed())
		Expect(book.Close()).To(Succeed())

		factory := newFactory(true, path)
		builder := factory.Build()
		var result models.CollectorResult
		for {
			stage, ok := builder.Next()
			Expect(ok).To(BeTrue())
			result, err = stage.Work(ctx, result)
			if err != nil {
				break
			}
		}

		Expect(err).To(MatchError(ContainSubstring("VM IDs overlap")))
		Expect(builder.Finalize(ctx, result)).To(Succeed())
		latest, err := pool.Latest()
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.ID).To(Equal(previous.ID))
	})
})

func loadRVToolsTestExtensions(dir string) {
	GinkgoHelper()

	extension := os.Getenv("DUCKDB_TEST_EXTENSION")
	if extension != "" {
		Expect(os.Symlink(extension, filepath.Join(dir, "sqlite_scanner.duckdb_extension"))).To(Succeed())
	}

	excelExtension := os.Getenv("DUCKDB_TEST_EXCEL_EXTENSION")
	if excelExtension != "" {
		const filename = "excel.duckdb_extension"
		Expect(os.Symlink(excelExtension, filepath.Join(dir, filename))).To(Succeed())
		loader := store.NewExtensionLoader(store.Extension{Name: "excel", File: filename})
		db, err := store.NewConnection(loader, filepath.Join(dir, "extensions.duckdb"))
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
	}
}
