package services

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	api "github.com/kubev2v/migration-planner/api/v1alpha1"
	"github.com/kubev2v/migration-planner/pkg/opa"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/crypto"
)

var _ = Describe("Collector work collection time", func() {
	var (
		ctx             context.Context
		dataDir         string
		sqlitePath      string
		pool            *store.Pool
		result          models.CollectorResult
		files           []string
		beforeProvision time.Time
		afterProvision  time.Time
	)

	BeforeEach(func() {
		By("preparing the main database and vCenter credentials")
		ctx = context.Background()
		dataDir = GinkgoT().TempDir()
		pool = store.NewPool(time.Minute)
		DeferCleanup(pool.Close)

		var factory *vCenterCollectorWorkFactory
		factory, sqlitePath = setupCollectorWork(ctx, pool, dataDir)

		By("provisioning the collection database and capturing its start time")
		builder := factory.Build()
		DeferCleanup(builder.Finalize, ctx, models.CollectorResult{})

		provision, ok := builder.Next()
		Expect(ok).To(BeTrue())

		beforeProvision = time.Now().UTC().Truncate(time.Microsecond)
		var err error
		result, err = provision.Work(ctx, models.CollectorResult{})
		Expect(err).NotTo(HaveOccurred())
		afterProvision = time.Now().UTC()

		By("ingesting the prepared export and removing its SQLite file")
		// The prepared export replaces the live vCenter stages.
		liveStages := []string{"verify credentials", "collect inventory", "look up tag categories"}
		for _, stage := range liveStages {
			_, ok = builder.Next()
			Expect(ok).To(BeTrue(), "expected pipeline stage: %s", stage)
		}

		ingest, ok := builder.Next()
		Expect(ok).To(BeTrue())

		result.SQLitePath = sqlitePath
		_, err = ingest.Work(ctx, result)
		Expect(err).NotTo(HaveOccurred())

		files, err = filepath.Glob(filepath.Join(dataDir, "collection_*.duckdb"))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(HaveLen(1))

		By("building inventory without running unrelated collection stages")
		unrelatedStages := []string{
			"detect applications",
			"create rightsizing report",
			"query and persist metrics",
			"save metrics warnings",
			"appliance detection",
			"compute utilization",
			"sync previous collection",
		}
		for _, stage := range unrelatedStages {
			_, ok = builder.Next()
			Expect(ok).To(BeTrue(), "expected pipeline stage: %s", stage)
		}

		inventoryStage, ok := builder.Next()
		Expect(ok).To(BeTrue())

		result, err = inventoryStage.Work(ctx, result)
		Expect(err).NotTo(HaveOccurred())
	})

	It("records the collection start time", func() {
		var inv struct {
			CollectionTime *time.Time `json:"collection_time"`
		}
		Expect(json.Unmarshal(result.Inventory, &inv)).To(Succeed())
		Expect(inv.CollectionTime).NotTo(BeNil())

		collectedAt := *inv.CollectionTime
		Expect(collectedAt).To(BeTemporally(">=", beforeProvision))
		Expect(collectedAt).To(BeTemporally("<=", afterProvision))
	})

	It("removes the ingested SQLite export", func() {
		_, err := os.Stat(sqlitePath)
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("stores nested virtualization from the Forklift VM record", func() {
		db, err := store.NewConnection(nil, files[0])
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		var enabled bool
		err = db.QueryRowContext(ctx, `SELECT nested_hv FROM vinfo WHERE "VM ID" = 'vm-1'`).Scan(&enabled)
		Expect(err).NotTo(HaveOccurred())
		Expect(enabled).To(BeTrue())
	})

	It("persists the returned inventory with host storage", func() {
		db, err := store.NewConnection(nil, files[0])
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		var stored []byte
		Expect(db.QueryRowContext(ctx, "SELECT data FROM inventory LIMIT 1").Scan(&stored)).To(Succeed())
		Expect(stored).To(Equal(result.Inventory))

		const adapters = `[{"device":"vmhba1","key":"hba-1","protocol":"FibreChannel","nodeWwn":"000123","portWwn":"000456"}]`
		const luns = `[{"canonicalName":"naa.001","key":"lun-1","vendor":"NETAPP","model":"LUN","adapterDevices":["vmhba1"]}]`

		var inventory struct {
			VCenter struct {
				Infra struct {
					Hosts []map[string]json.RawMessage `json:"hosts"`
				} `json:"infra"`
			} `json:"vcenter"`
		}
		Expect(json.Unmarshal(stored, &inventory)).To(Succeed())
		Expect(inventory.VCenter.Infra.Hosts).To(HaveLen(1))

		host := inventory.VCenter.Infra.Hosts[0]
		Expect(host).To(HaveKey("storageAdapters"))
		Expect(host).To(HaveKey("storageLuns"))
		Expect(string(host["storageAdapters"])).To(MatchJSON(adapters))
		Expect(string(host["storageLuns"])).To(MatchJSON(luns))
		Expect(string(host["cpuModel"])).To(Equal(`"Xeon Gold 6338"`))
		Expect(string(host["serialNumber"])).To(Equal(`"SN-1"`))
	})

	It("includes datastore array identity in vCenter and cluster inventory", func() {
		var collected api.Inventory
		Expect(json.Unmarshal(result.Inventory, &collected)).To(Succeed())
		Expect(collected.Vcenter).NotTo(BeNil())
		Expect(collected.Clusters).To(HaveLen(1))

		scopes := []api.InventoryData{*collected.Vcenter}
		for _, cluster := range collected.Clusters {
			scopes = append(scopes, cluster)
		}
		for _, scope := range scopes {
			datastores := scope.Infra.Datastores
			Expect(datastores).To(HaveLen(1))
			encoded, err := json.Marshal(datastores[0].StorageArrays)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).To(MatchJSON(`[{"uuid":"array-1","vendorId":"vendor","modelId":"model"},{"name":"partial"}]`))
			Expect(datastores[0].StorageContainerId).To(HaveValue(Equal("container")))
		}
	})
})

func setupCollectorWork(ctx context.Context, pool *store.Pool, dataDir string) (*vCenterCollectorWorkFactory, string) {
	mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dataDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
	Expect(err).NotTo(HaveOccurred())
	pool.Add(mainDB)
	Expect(mainDB.Migrate(ctx, migrations.RunMain)).NotTo(HaveOccurred())

	mainStore, err := mainDB.Store()
	Expect(err).NotTo(HaveOccurred())

	key, err := crypto.NewKeyManager("")
	Expect(err).NotTo(HaveOccurred())

	credentials := NewCredentialsService(mainStore).WithKeyManager(key)
	Expect(credentials.Save(ctx, key.Key(), credentialsRecordID, models.Credentials{
		URL:      "https://vcenter.local/sdk",
		Username: "user",
		Password: "password",
	})).To(Succeed())

	By("preparing a SQLite export with one virtual machine")
	sqlitePath := filepath.Join(dataDir, "source.db")
	_, err = mainStore.Querier().ExecContext(ctx, "ATTACH '"+sqlitePath+"' AS fixture (TYPE sqlite)")
	Expect(err).NotTo(HaveOccurred())

	statements := []string{
		`CREATE TABLE fixture.About (APIVersion VARCHAR, Product VARCHAR, InstanceUuid VARCHAR)`,
		`INSERT INTO fixture.About (APIVersion, Product, InstanceUuid)
			VALUES ('8.0', 'vCenter', 'vc-1')`,
		`CREATE TABLE fixture.Datacenter (ID VARCHAR, Name VARCHAR)`,
		`CREATE TABLE fixture.Folder (ID VARCHAR, Datacenter VARCHAR)`,
		`CREATE TABLE fixture.Cluster (
			ID VARCHAR, Name VARCHAR, Parent VARCHAR, Variant VARCHAR,
			DasEnabled BOOLEAN, DrsEnabled BOOLEAN, DrsBehavior VARCHAR
		)`,
		`INSERT INTO fixture.Cluster (ID, Name, Parent, Variant, DasEnabled, DrsEnabled, DrsBehavior)
			VALUES ('cluster-1', 'cluster1', '{}', 'ClusterComputeResource', false, false, '')`,
		`CREATE TABLE fixture.Host (
			ID VARCHAR, Cluster VARCHAR, CpuCores INTEGER, CpuSockets INTEGER,
			MemoryBytes BIGINT, Model VARCHAR, Vendor VARCHAR, Datastores VARCHAR,
			VMotionSupported BOOLEAN, StorageVMotionSupported BOOLEAN,
			CpuModel VARCHAR, SerialNumber VARCHAR, ServiceTag VARCHAR,
			HbaDiskInfo VARCHAR, HostScsiDisks VARCHAR, HostScsiTopology VARCHAR
		)`,
		`INSERT INTO fixture.Host (
			ID, Cluster, CpuCores, CpuSockets, MemoryBytes, Model, Vendor,
			Datastores, VMotionSupported, StorageVMotionSupported,
			CpuModel, SerialNumber, ServiceTag,
			HbaDiskInfo, HostScsiDisks, HostScsiTopology
		) VALUES (
			'host-1', 'cluster-1', 8, 2, 34359738368, 'ESXi', 'VMware', '[{"id":"ds-1"}]', true, true,
			' Xeon Gold 6338 ', ' SN-1 ', ' TAG-1 ',
			'[{"key":"hba-1","hbaDevice":"vmhba1","protocol":"FibreChannel","nodeWorldWideName":"000123","portWorldWideName":"000456"}]',
			'[{"key":"lun-1","canonicalName":"naa.001","vendor":"NETAPP","model":"LUN"}]',
			'[{"key":"hba-1","scsiDiskKeys":["lun-1"]}]'
		)`,
		`CREATE TABLE fixture.Datastore (
			ID VARCHAR, Name VARCHAR, Free BIGINT, Capacity BIGINT, MaintenanceMode VARCHAR,
			Type VARCHAR, BackingDevicesNames VARCHAR, IORMEnabled BOOLEAN, IORMCongestionThreshold INTEGER,
			IORMCongestionThresholdMode VARCHAR, IORMPercentOfPeakThroughput INTEGER,
			StorageArrays VARCHAR, StorageContainerID VARCHAR
		)`,
		`INSERT INTO fixture.Datastore VALUES (
			'ds-1', 'vvol', 1073741824, 2147483648, '', 'VVOL', '["naa.001"]', false, 30, 'automatic', 90,
			'[{"uuid":" array-1 ","vendorId":" vendor ","modelId":"model"},{"name":"partial"}]', ' container '
		)`,
		`CREATE TABLE fixture.VM (
			ID VARCHAR, Name VARCHAR, Folder VARCHAR, Host VARCHAR, UUID VARCHAR, Firmware VARCHAR,
			PowerState VARCHAR, ConnectionState VARCHAR, FaultToleranceEnabled INTEGER,
			CpuCount INTEGER, MemoryMB INTEGER, GuestName VARCHAR, GuestNameFromVmwareTools VARCHAR,
			HostName VARCHAR, IpAddress VARCHAR, StorageUsed BIGINT, IsTemplate INTEGER,
			ChangeTrackingEnabled INTEGER, DiskEnableUuid INTEGER, Disks VARCHAR, NICs VARCHAR,
			CpuHotAddEnabled INTEGER, CpuHotRemoveEnabled INTEGER, CoresPerSocket INTEGER,
			MemoryHotAddEnabled INTEGER, BalloonedMemory INTEGER, GuestApps VARCHAR, GuestNetworks VARCHAR,
			GuestDisks VARCHAR, NestedHVEnabled BOOLEAN
		)`,
		`INSERT INTO fixture.VM (
			ID, Name, Folder, Host, UUID, Firmware,
			PowerState, ConnectionState, FaultToleranceEnabled,
			CpuCount, MemoryMB, GuestName, GuestNameFromVmwareTools,
			HostName, IpAddress, StorageUsed, IsTemplate,
			ChangeTrackingEnabled, DiskEnableUuid, Disks, NICs,
			CpuHotAddEnabled, CpuHotRemoveEnabled, CoresPerSocket,
			MemoryHotAddEnabled, BalloonedMemory, GuestApps, GuestNetworks, NestedHVEnabled
		) VALUES (
			'vm-1', 'vm1', '/', 'host-1', 'uuid-1', 'efi',
			'poweredOn', 'connected', 0,
			2, 4096, 'Linux', 'Linux',
			'', '', 0, 0,
			0, 0, '[]', '[]',
			0, 0, 2,
			0, 0, '[]', '[]', true
		)`,
	}

	for _, statement := range statements {
		_, err := mainStore.Querier().ExecContext(ctx, statement)
		Expect(err).NotTo(HaveOccurred())
	}

	_, err = mainStore.Querier().ExecContext(ctx, `DETACH fixture`)
	Expect(err).NotTo(HaveOccurred())

	validator, err := opa.NewValidator(map[string]string{"test.rego": "package io.konveyor.forklift.vmware\nconcerns := []"})
	Expect(err).NotTo(HaveOccurred())

	factory, err := newVCenterCollectorWorkFactory(credentials, pool, dataDir, validator)
	Expect(err).NotTo(HaveOccurred())
	return factory, sqlitePath
}
