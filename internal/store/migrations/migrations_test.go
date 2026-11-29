package migrations_test

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"

	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

func TestMigrations(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Migrations Suite")
}

// collectionMigrationVersion resolves a collection migration's version from its
// numbered up file, so adding or renumbering migrations does not break specs
// that target a specific one.
func collectionMigrationVersion(name string) int {
	GinkgoHelper()

	matches, err := filepath.Glob(filepath.Join("collection", "up", "*_"+name+".sql"))
	Expect(err).NotTo(HaveOccurred())
	Expect(matches).To(HaveLen(1), "expected exactly one %q collection up migration", name)

	version, err := strconv.Atoi(strings.SplitN(filepath.Base(matches[0]), "_", 2)[0])
	Expect(err).NotTo(HaveOccurred())
	return version
}

func collectionMigrationDownPath(name string) string {
	return filepath.Join("collection", "down", fmt.Sprintf("%03d_%s.sql", collectionMigrationVersion(name), name))
}

var _ = Describe("Application catalog migration", func() {
	It("preserves existing applications on upgrade", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		_, err = db.ExecContext(ctx, `
			CREATE TABLE collection_schema_migrations (version INTEGER PRIMARY KEY);
			CREATE TABLE vm_applications (
				app_name VARCHAR NOT NULL, app_desc VARCHAR NOT NULL,
				vm_id VARCHAR NOT NULL, vm_name VARCHAR NOT NULL,
				PRIMARY KEY (app_name, vm_id)
			);
			INSERT INTO vm_applications VALUES ('Existing App', 'Existing', 'vm-1', 'old-vm');
			CREATE TABLE vinfo ("VM ID" VARCHAR PRIMARY KEY);
			CREATE TABLE vnetwork ("VM ID" VARCHAR);
			CREATE TABLE vnic ("Host" VARCHAR, "Host ID" VARCHAR, "Network Device" VARCHAR, "Speed" INTEGER);
			CREATE TABLE dvport ("Port" VARCHAR);
			CREATE TABLE vport ("Host" VARCHAR);
			CREATE TABLE dvswitch ("Name" VARCHAR);
			INSERT INTO collection_schema_migrations SELECT version FROM range(?, ?) AS r(version);
		`, collectionMigrationVersion("initial"), collectionMigrationVersion("application_catalog"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		var confidence, count int
		Expect(db.QueryRowContext(ctx, `SELECT confidence FROM vm_applications WHERE app_name = 'Existing App'`).Scan(&confidence)).To(Succeed())
		Expect(confidence).To(BeZero())

		Expect(db.QueryRowContext(ctx, `SELECT COUNT(*) FROM application_definitions`).Scan(&count)).To(Succeed())
		Expect(count).To(Equal(299))

		Expect(db.QueryRowContext(ctx, `SELECT COUNT(*) FROM vm_vapp_products`).Scan(&count)).To(Succeed())
		Expect(count).To(BeZero())
	})
})

var _ = Describe("Migrations", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		mainSt *store.Store
		collSt *store.Store
		tmpDir string
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "migrations-test-*")
		Expect(err).NotTo(HaveOccurred())
		extension := os.Getenv("DUCKDB_TEST_EXTENSION")
		if extension != "" {
			Expect(os.Symlink(extension, filepath.Join(tmpDir, "sqlite_scanner.duckdb_extension"))).To(Succeed())
		}

		pool = store.NewPool(5 * time.Minute)

		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		pool.Add(mainDB)
		mainSt, err = mainDB.Store()
		Expect(err).NotTo(HaveOccurred())

		collDB, err := pool.NewDatabase("coll", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			st, stErr := collDB.Store()
			if stErr != nil {
				return stErr
			}
			if pErr := duckdb_parser.New(st.Querier(), nil).Init(); pErr != nil {
				return pErr
			}
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())
		pool.Add(collDB)
		collSt, err = collDB.Store()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Context("Main migrations", func() {
		It("should create configuration table", func() {
			_, err := mainSt.Querier().ExecContext(ctx, `
				INSERT INTO configuration (id, agent_mode)
				VALUES (1, 'disconnected')
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should add skip_tls and ca_cert columns to credentials table", func() {
			_, err := mainSt.Querier().ExecContext(ctx, `
				INSERT INTO credentials (id, url, username, password, skip_tls, ca_cert)
				VALUES ('test-tls', 'https://vc.local', 'u', 'p', true, 'cert')
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should create collections table", func() {
			_, err := mainSt.Querier().ExecContext(ctx, `
				INSERT INTO collections ("database", state)
				VALUES ('collection_default', 'running')
			`)
			Expect(err).NotTo(HaveOccurred())

			var ns string
			err = mainSt.Querier().QueryRowContext(ctx, `SELECT "database" FROM collections WHERE "database" = 'collection_default'`).Scan(&ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(ns).To(Equal("collection_default"))
		})

		It("should track applied main migrations", func() {
			rows, err := mainSt.Querier().QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = rows.Close() }()

			var versions []int
			for rows.Next() {
				var v int
				Expect(rows.Scan(&v)).To(Succeed())
				versions = append(versions, v)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(versions).NotTo(BeEmpty())

			for i, v := range versions {
				Expect(v).To(Equal(i + 1))
			}
		})
	})

	Context("Collection migrations", func() {
		It("preserves tag categories when the collection is cloned", func() {
			_, err := collSt.Querier().ExecContext(ctx, `INSERT INTO tag_categories VALUES ('cat1', 'Owner')`)
			Expect(err).NotTo(HaveOccurred())
			db, err := pool.Get("coll")
			Expect(err).NotTo(HaveOccurred())
			clone, err := db.Clone(ctx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(clone.Close)
			st, err := clone.Store()
			Expect(err).NotTo(HaveOccurred())
			var name string
			Expect(st.Querier().QueryRowContext(ctx, `SELECT name FROM tag_categories WHERE id = 'cat1'`).Scan(&name)).To(Succeed())
			Expect(name).To(Equal("Owner"))
		})

		It("should create inventory table", func() {
			_, err := collSt.Querier().ExecContext(ctx, `
				INSERT INTO inventory (id, data)
				VALUES (1, 'test data')
			`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should track applied collection migrations", func() {
			rows, err := collSt.Querier().QueryContext(ctx, `SELECT version FROM collection_schema_migrations ORDER BY version`)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = rows.Close() }()

			var versions []int
			for rows.Next() {
				var v int
				Expect(rows.Scan(&v)).To(Succeed())
				versions = append(versions, v)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(versions).NotTo(BeEmpty())
			for i, version := range versions {
				Expect(version).To(Equal(i + 1))
			}
		})
	})

	Context("Idempotency", func() {
		It("should be safe to run main migrations twice", func() {
			mainDB, err := pool.Get(store.MainDatabaseID)
			Expect(err).NotTo(HaveOccurred())
			Expect(mainDB.Migrate(ctx, migrations.RunMain)).To(Succeed())
		})

		It("should be safe to run collection migrations twice", func() {
			collDB, err := pool.Get("coll")
			Expect(err).NotTo(HaveOccurred())
			Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
				return migrations.RunCollection(ctx, db, "collection")
			})).To(Succeed())
		})
	})
})

var _ = Describe("RDM backing collection migration", func() {
	It("restores the OMA-2505 columns on legacy collections and preserves disk data", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		downSQL, err := os.ReadFile(collectionMigrationDownPath("application_catalog"))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		By("migrating a legacy disk with no RDM backing columns")
		_, err = db.ExecContext(ctx, `
			ALTER TABLE vdisk DROP COLUMN "RDM Device Name";
			ALTER TABLE vdisk DROP COLUMN "RDM Backing UUID";
			ALTER TABLE vdisk DROP COLUMN "RDM Compatibility Mode";
			ALTER TABLE vdisk DROP COLUMN "RDM LUN UUID Source";
			ALTER TABLE vdisk DROP COLUMN "Thin Provisioned";
			ALTER TABLE vdisk DROP COLUMN "Eagerly Scrubbed";
			INSERT INTO vinfo ("VM ID", "VM") VALUES ('vm-1', 'legacy-vm');
			INSERT INTO vdisk ("VM ID", "Raw", "Capacity MiB", "Disk UUID", "RDM LUN UUID")
			VALUES ('vm-1', true, 100, 'not-a-lun-uuid', 'lun-uuid-A');
			DELETE FROM collection_schema_migrations WHERE version > ?;
		`, collectionMigrationVersion("initial"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		var capacity int64
		var uuid, deviceName, mode sql.NullString
		var thin sql.NullBool
		Expect(db.QueryRowContext(ctx, `SELECT "Capacity MiB", "RDM LUN UUID", "RDM Device Name", "RDM Compatibility Mode", "Thin Provisioned" FROM vdisk`).Scan(&capacity, &uuid, &deviceName, &mode, &thin)).To(Succeed())
		Expect(capacity).To(Equal(int64(100)))
		Expect(uuid.String).To(Equal("lun-uuid-A"))
		Expect(deviceName.Valid).To(BeFalse())
		Expect(mode.Valid).To(BeFalse())
		Expect(thin.Valid).To(BeFalse())

		By("preserving collected backing values when the migration runs again")
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		_, err = db.ExecContext(ctx, `
			UPDATE vdisk SET "RDM Device Name" = 'collected-device-name';
			DELETE FROM collection_schema_migrations WHERE version > ?;
		`, collectionMigrationVersion("initial"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		Expect(db.QueryRowContext(ctx, `SELECT "RDM Device Name" FROM vdisk`).Scan(&deviceName)).To(Succeed())
		Expect(deviceName.String).To(Equal("collected-device-name"))
	})
})

var _ = DescribeTableSubtree("Network topology collection migration",
	func(legacy bool) {
		networkTopologyVersion := collectionMigrationVersion("network_topology")

		var ctx context.Context
		var db *sql.DB
		var downSQL []byte
		var folder string

		resetNetworkTopologyHistory := func() {
			files, err := filepath.Glob("collection/down/*.sql")
			Expect(err).NotTo(HaveOccurred())

			// Recovery requires a contiguous history, and later migrations must
			// be undone before their history entries are removed.
			for _, file := range slices.Backward(files) {
				prefix, _, _ := strings.Cut(filepath.Base(file), "_")
				version, err := strconv.Atoi(prefix)
				Expect(err).NotTo(HaveOccurred())
				if version <= networkTopologyVersion {
					break
				}

				downMigration, err := os.ReadFile(file)
				Expect(err).NotTo(HaveOccurred())
				_, err = db.ExecContext(ctx, string(downMigration))
				Expect(err).NotTo(HaveOccurred())
			}

			_, err = db.ExecContext(ctx, `DELETE FROM collection_schema_migrations WHERE version >= ?`, networkTopologyVersion)
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			ctx = context.Background()
			var err error
			folder = GinkgoT().TempDir()
			db, err = sql.Open("duckdb", filepath.Join(folder, "collection_100.duckdb"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(db.Close)
			Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			resetNetworkTopologyHistory()

			if legacy {
				_, err = db.Exec(`
					DROP TABLE vsc_vmk;
					DROP TABLE vswitch;
					DROP TABLE vnetwork;
					DROP TABLE dvport;
					DROP TABLE vport;
					DROP TABLE dvswitch;

					CREATE TABLE vnetwork (
					    "VM ID" VARCHAR,
					    "Network" VARCHAR,
					    "Mac Address" VARCHAR,
					    "NIC label" VARCHAR,
					    "Adapter" VARCHAR,
					    "Switch" VARCHAR,
					    "Connected" BOOLEAN DEFAULT false,
					    "Starts Connected" BOOLEAN DEFAULT false,
					    "Type" VARCHAR,
					    "IPv4 Addresses" VARCHAR[] DEFAULT [],
					    "IPv6 Addresses" VARCHAR[] DEFAULT [],
					    "VLAN" VARCHAR,
					    "Cluster" VARCHAR,
					    FOREIGN KEY ("VM ID") REFERENCES vinfo("VM ID")
					);

					CREATE TABLE dvport (
					    "Port" VARCHAR,
					    "VLAN" VARCHAR,
					    "Switch" VARCHAR
					);

					CREATE TABLE vport (
					    "Host" VARCHAR,
					    "Port Group" VARCHAR,
					    "Switch" VARCHAR,
					    "VLAN" VARCHAR
					);

					CREATE TABLE dvswitch ("Name" VARCHAR);
				`)
				Expect(err).NotTo(HaveOccurred())
			}

			_, err = db.Exec(`
				INSERT INTO vinfo ("VM ID", "VM", "Host")
				VALUES ('vm-1', 'saved-vm', 'host-1');

				INSERT INTO vnetwork ("VM ID", "Network", "Mac Address", "Type")
				VALUES ('vm-1', 'management', '01', 'assigned');

				INSERT INTO vport ("Host", "Port Group", "Switch", "VLAN")
				VALUES ('host-1', 'management', 'vSwitch0', '0');

				INSERT INTO dvport ("Port", "VLAN", "Switch")
				VALUES ('storage', '10', 'distributed');

				INSERT INTO dvswitch ("Name")
				VALUES ('distributed');
			`)
			Expect(err).NotTo(HaveOccurred())

			downSQL, err = os.ReadFile(collectionMigrationDownPath("network_topology"))
			Expect(err).NotTo(HaveOccurred())
		})

		It("keeps existing VM details readable after upgrading", func() {
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			vm, err := store.NewVMStore(db).Get(ctx, "vm-1")

			Expect(err).NotTo(HaveOccurred())
			Expect(vm.Name).To(Equal("saved-vm"))
			Expect(vm.HostVMkernelInterfaces).To(BeEmpty())
			Expect(vm.NICs).To(HaveLen(1))
			Expect(vm.NICs[0].MAC).To(Equal("01"))
			Expect(vm.NICs[0].Network).To(Equal("management"))
		})

		DescribeTable("keeps exports readable after upgrading", func(scope string) {
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			path := filepath.Join(GinkgoT().TempDir(), scope+".csv")
			Expect(store.NewExportStore(db).CopyScope(ctx, scope, path)).To(Succeed())

			file, err := os.Open(path)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(file.Close)
			rows, err := csv.NewReader(file).ReadAll()
			Expect(err).NotTo(HaveOccurred())
			Expect(rows).To(HaveLen(2))
		},
			Entry("VM CSV", "vms"),
			Entry("network CSV", "network"),
		)

		DescribeTable("restores the old table shape and records on downgrade", func(table, expected string) {
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			resetNetworkTopologyHistory()
			_, err := db.Exec(string(downSQL))
			Expect(err).NotTo(HaveOccurred())

			var record string
			Expect(db.QueryRow(`SELECT CAST(to_json(t) AS VARCHAR) FROM ` + table + ` t`).Scan(&record)).To(Succeed())
			Expect(record).To(MatchJSON(expected))
		},
			Entry("standard port group", "vport", `{"Host":"host-1","Port Group":"management","Switch":"vSwitch0","VLAN":"0"}`),
			Entry("distributed port group", "dvport", `{"Port":"storage","VLAN":"10","Switch":"distributed"}`),
			Entry("distributed switch", "dvswitch", `{"Name":"distributed"}`),
			Entry("VM adapter", "vnetwork", `{
    "VM ID":"vm-1", "Network":"management", "Mac Address":"01",
    "NIC label":null, "Adapter":null, "Switch":null,
    "Connected":false, "Starts Connected":false, "Type":"assigned",
    "IPv4 Addresses":[], "IPv6 Addresses":[], "VLAN":null, "Cluster":null
}`),
		)

		It("removes only the new tables on downgrade", func() {
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			resetNetworkTopologyHistory()
			_, err := db.Exec(string(downSQL))
			Expect(err).NotTo(HaveOccurred())

			var count int
			Expect(db.QueryRow(`
				SELECT count(*)
				FROM information_schema.tables
				WHERE table_name IN ('vswitch', 'vsc_vmk')
			`).Scan(&count)).To(Succeed())
			Expect(count).To(BeZero())
			var name string
			Expect(db.QueryRow(`SELECT "VM" FROM vinfo WHERE "VM ID" = 'vm-1'`).Scan(&name)).To(Succeed())
			Expect(name).To(Equal("saved-vm"))
		})

		It("can upgrade again after a downgrade", func() {
			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			resetNetworkTopologyHistory()
			_, err := db.Exec(string(downSQL))
			Expect(err).NotTo(HaveOccurred())

			Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
			vm, err := store.NewVMStore(db).Get(ctx, "vm-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(vm.NICs).To(HaveLen(1))
		})

		It("rolls back through offline recovery and restores migration history", func() {
			mainDB, err := sql.Open("duckdb", filepath.Join(folder, "agent.duckdb"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(mainDB.Close)
			Expect(migrations.RunMain(ctx, mainDB)).To(Succeed())
			Expect(mainDB.Close()).To(Succeed())
			Expect(db.Close()).To(Succeed())

			recovery, err := migrations.NewRecovery(folder)
			Expect(err).NotTo(HaveOccurred())
			request := migrations.Request{
				Operation: "prepare", AttemptID: "network-upgrade",
				PreviousImage:  "sha256:" + strings.Repeat("a", 64),
				CandidateImage: "sha256:" + strings.Repeat("b", 64),
			}
			_, err = recovery.Run(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			request.Operation = "apply"
			_, err = recovery.Run(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			request.Operation = "rollback"
			_, err = recovery.Run(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			request.Operation = "verify"
			_, err = recovery.Run(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			db, err = sql.Open("duckdb", filepath.Join(folder, "collection_100.duckdb"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(db.Close)
			var version int
			Expect(db.QueryRow(`SELECT max(version) FROM collection_schema_migrations`).Scan(&version)).To(Succeed())
			Expect(version).To(Equal(networkTopologyVersion - 1))
		})
	},
	Entry("existing collection", true),
	Entry("fresh collection", false),
)

var _ = Describe("Physical NIC hardware migration", func() {
	It("preserves NIC identity and speed when adding and rolling back hardware columns", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		_, err = db.ExecContext(ctx, `
			CREATE TABLE collection_schema_migrations (version INTEGER PRIMARY KEY);
			CREATE TABLE vnic ("Host" VARCHAR, "Host ID" VARCHAR, "Network Device" VARCHAR, "Speed" INTEGER);
			INSERT INTO vnic VALUES ('esxi-1', 'host-1', 'vmnic0', 10000);
			INSERT INTO collection_schema_migrations SELECT version FROM range(?, ?) AS r(version);
		`, collectionMigrationVersion("initial"), collectionMigrationVersion("physical_nic_hardware"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		var speed int
		var manufacturer, model sql.NullString
		err = db.QueryRowContext(ctx, `SELECT "Speed", "Make", "Model" FROM vnic WHERE "Network Device" = 'vmnic0'`).
			Scan(&speed, &manufacturer, &model)
		Expect(err).NotTo(HaveOccurred())
		Expect(speed).To(Equal(10000))
		Expect(manufacturer.Valid).To(BeFalse())
		Expect(model.Valid).To(BeFalse())

		rollback, err := os.ReadFile(collectionMigrationDownPath("physical_nic_hardware"))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, string(rollback))
		Expect(err).NotTo(HaveOccurred())

		err = db.QueryRowContext(ctx, `SELECT "Speed" FROM vnic WHERE "Network Device" = 'vmnic0'`).Scan(&speed)
		Expect(err).NotTo(HaveOccurred())
		Expect(speed).To(Equal(10000))

		var columns int
		err = db.QueryRowContext(ctx, `
			SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'vnic' AND column_name IN ('Make', 'Model')
		`).Scan(&columns)
		Expect(err).NotTo(HaveOccurred())
		Expect(columns).To(BeZero())
	})
})

var _ = Describe("Nested virtualization collection migration", func() {
	It("leaves the setting unknown for VMs already in a collection", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		_, err = db.ExecContext(ctx, `
			CREATE TABLE collection_schema_migrations (version INTEGER PRIMARY KEY);
			CREATE TABLE vinfo ("VM ID" VARCHAR PRIMARY KEY);
			INSERT INTO vinfo VALUES ('vm-1');
			INSERT INTO collection_schema_migrations SELECT version FROM range(1, ?) AS r(version);
		`, collectionMigrationVersion("nested_hv"))
		Expect(err).NotTo(HaveOccurred())

		err = migrations.RunCollection(ctx, db, "memory")
		Expect(err).NotTo(HaveOccurred())

		var enabled sql.NullBool
		err = db.QueryRowContext(ctx, `SELECT nested_hv FROM vinfo WHERE "VM ID" = 'vm-1'`).Scan(&enabled)
		Expect(err).NotTo(HaveOccurred())
		Expect(enabled.Valid).To(BeFalse())
	})

	It("preserves collected nested virtualization during downgrade", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		_, err = db.ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", nested_hv) VALUES ('vm-1', 'test-vm', true);
			INSERT INTO vm_inspection_concerns ("VM ID", inspection_id) VALUES ('vm-1', 1);
		`)
		Expect(err).NotTo(HaveOccurred())

		downSQL, err := os.ReadFile(collectionMigrationDownPath("nested_hv"))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		var enabled bool
		err = db.QueryRowContext(ctx, `SELECT nested_hv FROM vinfo WHERE "VM ID" = 'vm-1'`).Scan(&enabled)
		Expect(err).NotTo(HaveOccurred())
		Expect(enabled).To(BeTrue())
	})
})

var _ = Describe("Network topology upgrade before vport existed", func() {
	It("creates an empty standard port group table in a saved collection", func() {
		ctx := context.Background()
		path := filepath.Join(GinkgoT().TempDir(), "collection_100.duckdb")
		db, err := sql.Open("duckdb", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		_, err = db.ExecContext(ctx, `
			CREATE TABLE collection_schema_migrations (version INTEGER PRIMARY KEY);
			CREATE TABLE vnetwork ("VM ID" VARCHAR);
			CREATE TABLE vnic ("Host" VARCHAR, "Host ID" VARCHAR, "Network Device" VARCHAR, "Speed" INTEGER);
			CREATE TABLE dvport ("Port" VARCHAR);
			CREATE TABLE dvswitch ("Name" VARCHAR);
			CREATE TABLE vhost ("Object ID" VARCHAR);
			INSERT INTO vhost VALUES ('host-1');
			INSERT INTO collection_schema_migrations SELECT version FROM range(?, ?) AS r(version);
		`, collectionMigrationVersion("initial"), collectionMigrationVersion("network_topology"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())

		rows, err := db.QueryContext(ctx, `SELECT "Host", "Port Group", "Switch", "VLAN", "Key" FROM vport`)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(rows.Close)
		Expect(rows.Next()).To(BeFalse())
		Expect(rows.Err()).NotTo(HaveOccurred())
		var source sql.NullString
		Expect(db.QueryRowContext(ctx, `SELECT "VI SDK UUID" FROM vhost WHERE "Object ID" = 'host-1'`).Scan(&source)).To(Succeed())
		Expect(source.Valid).To(BeFalse())

		downSQL, err := os.ReadFile(collectionMigrationDownPath("network_topology"))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		var keyColumns int
		Expect(db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.columns
			WHERE table_name = 'vport' AND column_name = 'Key'
		`).Scan(&keyColumns)).To(Succeed())
		Expect(keyColumns).To(BeZero())
	})
})

var _ = Describe("Network configuration collection migration", func() {
	const networkConfigurationVersion = 14

	It("adds empty configuration tables to a saved collection and preserves its NICs through rollback", func() {
		ctx := context.Background()
		path := filepath.Join(GinkgoT().TempDir(), "collection_100.duckdb")
		db, err := sql.Open("duckdb", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		_, err = db.ExecContext(ctx, `
			CREATE TABLE collection_schema_migrations (version INTEGER PRIMARY KEY);
			CREATE TABLE vnic ("Host ID" VARCHAR, "Network Device" VARCHAR, "Speed" INTEGER);
			INSERT INTO vnic VALUES ('host-1', 'vmnic0', 10000);
			INSERT INTO collection_schema_migrations SELECT version FROM range(1, ?) AS r(version);
		`, networkConfigurationVersion)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.ValidateCollection(ctx, db, "collection_100")).To(MatchError(ContainSubstring("schema requires migrations")))
		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
		Expect(migrations.ValidateCollection(ctx, db, "collection_100")).To(Succeed())

		var connections, policies int
		row := db.QueryRowContext(ctx, `
			SELECT (SELECT COUNT(*) FROM physical_nic_connections),
			       (SELECT COUNT(*) FROM host_network_policies)
		`)
		Expect(row.Scan(&connections, &policies)).To(Succeed())
		Expect(connections).To(BeZero())
		Expect(policies).To(BeZero())

		downSQL, err := os.ReadFile("collection/down/014_network_configuration.sql")
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, `DELETE FROM collection_schema_migrations WHERE version >= ?`, networkConfigurationVersion)
		Expect(err).NotTo(HaveOccurred())

		var tables, speed int
		row = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.tables
			WHERE table_name IN ('physical_nic_connections', 'host_network_policies')
		`)
		Expect(row.Scan(&tables)).To(Succeed())
		Expect(tables).To(BeZero())
		row = db.QueryRowContext(ctx, `SELECT "Speed" FROM vnic WHERE "Host ID" = 'host-1' AND "Network Device" = 'vmnic0'`)
		Expect(row.Scan(&speed)).To(Succeed())
		Expect(speed).To(Equal(10000))
		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
	})

	It("preserves configuration present before migrations run", func() {
		ctx := context.Background()
		path := filepath.Join(GinkgoT().TempDir(), "collection_100.duckdb")
		db, err := sql.Open("duckdb", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		_, err = db.ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Host", "Host ID")
			VALUES ('vm-1', 'saved-vm', 'esxi-1', 'host-1');
			INSERT INTO vhost ("Host", "Object ID", "VI SDK UUID")
			VALUES ('esxi-1', 'host-1', 'vc');
			INSERT INTO vnic ("Host", "Host ID", "Network Device", "Speed")
			VALUES ('esxi-1', 'host-1', 'vmnic0', 10000);
			INSERT INTO physical_nic_connections
			VALUES ('host-1', 'vmnic0', 'distributed', 'dvs-1', 'distributed', NULL, '42', 'uplink-group');
			INSERT INTO host_network_policies
			VALUES ('host-1', 'distributed', 'dvs-1', 'distributed', 'storage', 'dpg-1',
			    '{"inherited":false,"activeUplinks":["Uplink 2","Uplink 1"],"standbyUplinks":[]}',
			    '[{"name":"lag1","mode":"active","loadBalanceAlgorithm":"srcDestIp"}]');
		`)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())

		vm, err := store.NewVMStore(db).Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.HostPhysicalNICs).To(HaveLen(1))
		Expect(vm.HostPhysicalNICs[0].Connections).To(HaveLen(1))
		Expect(vm.HostPhysicalNICs[0].Connections[0].UplinkPortKey).To(HaveValue(Equal("42")))
		Expect(vm.HostPhysicalNICs[0].Connections[0].UplinkPortGroupKey).To(HaveValue(Equal("uplink-group")))
		Expect(vm.HostNetworkPolicies).To(HaveLen(1))

		policy := vm.HostNetworkPolicies[0]
		Expect(policy.PortGroupID).To(HaveValue(Equal("dpg-1")))
		Expect(policy.Teaming).NotTo(BeNil())
		Expect(policy.Teaming.Inherited).To(HaveValue(BeFalse()))
		Expect(policy.Teaming.ActiveUplinks).To(HaveValue(Equal([]string{"Uplink 2", "Uplink 1"})))
		Expect(policy.Teaming.StandbyUplinks).To(HaveValue(BeEmpty()))
		Expect(policy.LACPGroups).To(HaveValue(HaveLen(1)))
		Expect((*policy.LACPGroups)[0].Name).To(Equal("lag1"))
	})
})

var _ = Describe("RDM LUN UUID collection migration", func() {
	It("preserves disk data when the migration is applied again", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		downSQL, err := os.ReadFile(collectionMigrationDownPath("application_catalog"))
		Expect(err).NotTo(HaveOccurred())

		By("migrating a legacy disk with no LUN UUID column")
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		_, err = db.ExecContext(ctx, `
			ALTER TABLE vdisk DROP COLUMN "RDM LUN UUID";
			INSERT INTO vinfo ("VM ID", "VM") VALUES ('vm-1', 'legacy-vm');
			INSERT INTO vdisk ("VM ID", "Raw", "Capacity MiB", "Disk UUID")
			VALUES ('vm-1', true, 100, 'not-a-lun-uuid');
			DELETE FROM collection_schema_migrations WHERE version > ?;
		`, collectionMigrationVersion("initial"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		var capacity int64
		var uuid sql.NullString
		Expect(db.QueryRowContext(ctx, `SELECT "Capacity MiB", "RDM LUN UUID" FROM vdisk`).Scan(&capacity, &uuid)).To(Succeed())
		Expect(capacity).To(Equal(int64(100)))
		Expect(uuid.Valid).To(BeFalse())

		By("preserving a collected LUN UUID when the migration runs again")
		_, err = db.ExecContext(ctx, string(downSQL))
		Expect(err).NotTo(HaveOccurred())

		_, err = db.ExecContext(ctx, `
			UPDATE vdisk SET "RDM LUN UUID" = 'collected-lun-uuid';
			DELETE FROM collection_schema_migrations WHERE version > ?;
		`, collectionMigrationVersion("initial"))
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		Expect(db.QueryRowContext(ctx, `SELECT "RDM LUN UUID" FROM vdisk`).Scan(&uuid)).To(Succeed())
		Expect(uuid.String).To(Equal("collected-lun-uuid"))
	})
})

var _ = Describe("Storage array identity collection migration", func() {
	It("adds array and container columns without changing an existing datastore", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)

		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		_, err = db.ExecContext(ctx, `
			ALTER TABLE vdatastore DROP COLUMN IF EXISTS "Storage Arrays";
			ALTER TABLE vdatastore DROP COLUMN IF EXISTS "Storage Container ID";
			INSERT INTO vdatastore ("Object ID", "Name", "Type", "Capacity MiB")
				VALUES ('ds-legacy', 'legacy-data', 'VVOL', 2048);
		`)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		var name string
		var capacity int64
		var arrays, containerID sql.NullString
		row := db.QueryRowContext(ctx, `
			SELECT "Name", "Capacity MiB", "Storage Arrays", "Storage Container ID"
			FROM vdatastore WHERE "Object ID" = 'ds-legacy'
		`)
		Expect(row.Scan(&name, &capacity, &arrays, &containerID)).To(Succeed())
		Expect(name).To(Equal("legacy-data"))
		Expect(capacity).To(Equal(int64(2048)))
		Expect(arrays.Valid).To(BeFalse())
		Expect(containerID.Valid).To(BeFalse())
	})
})

var _ = Describe("Host multipath collection migration", func() {
	It("creates empty storage tables for older collections", func() {
		ctx := context.Background()
		db, err := sql.Open("duckdb", "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)
		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())

		version := collectionMigrationVersion("host_storage_multipath")
		_, err = db.ExecContext(ctx, `
			DROP TABLE vhostpath;
			DROP TABLE vhostnvme;
			DROP TABLE vhostmultipath;
			DELETE FROM collection_schema_migrations WHERE version >= ?;
		`, version)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrations.RunCollection(ctx, db, "memory")).To(Succeed())
		for _, table := range []string{"vhostmultipath", "vhostpath", "vhostnvme"} {
			var count int
			Expect(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count)).To(Succeed())
			Expect(count).To(BeZero(), table)
		}
	})

	It("preserves collected storage rows through offline rollback", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		main, err := sql.Open("duckdb", filepath.Join(dir, "agent.duckdb"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(main.Close)
		Expect(migrations.RunMain(ctx, main)).To(Succeed())
		Expect(main.Close()).To(Succeed())

		path := filepath.Join(dir, "collection_100.duckdb")
		db, err := sql.Open("duckdb", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)
		Expect(duckdb_parser.New(db, nil).Init()).To(Succeed())
		Expect(migrations.RunCollection(ctx, db, "collection_100")).To(Succeed())
		version := collectionMigrationVersion("host_storage_multipath")
		_, err = db.ExecContext(ctx, `
			INSERT INTO vhostmultipath ("VI SDK UUID", "Host ID", "LUN ID", "Paths Reported")
			VALUES ('vc-1', 'host-1', 'lun-1', true);
			INSERT INTO vhostpath ("VI SDK UUID", "Host ID", "LUN ID", "Path ID", "Path Source")
			VALUES ('vc-1', 'host-1', 'lun-1', 'path-1', 'vsphereMultipathInfo');
			INSERT INTO vhostnvme ("VI SDK UUID", "Host ID", "Interface Key")
			VALUES ('vc-1', 'host-1', 'nvme-1');
			DELETE FROM collection_schema_migrations WHERE version >= ?;
		`, version)
		Expect(err).NotTo(HaveOccurred())
		var startingVersion int
		Expect(db.QueryRowContext(ctx, "SELECT MAX(version) FROM collection_schema_migrations").Scan(&startingVersion)).To(Succeed())
		Expect(db.Close()).To(Succeed())

		recovery, err := migrations.NewRecovery(dir)
		Expect(err).NotTo(HaveOccurred())
		request := migrations.Request{
			Operation: "prepare", AttemptID: "multipath-upgrade",
			PreviousImage:  "sha256:" + strings.Repeat("a", 64),
			CandidateImage: "sha256:" + strings.Repeat("b", 64),
		}
		for _, operation := range []string{"prepare", "apply", "rollback", "verify"} {
			request.Operation = operation
			_, err = recovery.Run(ctx, request)
			Expect(err).NotTo(HaveOccurred(), operation)
		}

		restored, err := sql.Open("duckdb", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(restored.Close)
		var latestVersion int
		Expect(restored.QueryRowContext(ctx, "SELECT MAX(version) FROM collection_schema_migrations").Scan(&latestVersion)).To(Succeed())
		Expect(latestVersion).To(Equal(startingVersion))
		for _, observation := range []struct{ query, expected string }{
			{`SELECT "LUN ID" FROM vhostmultipath`, "lun-1"},
			{`SELECT "Path ID" FROM vhostpath`, "path-1"},
			{`SELECT "Interface Key" FROM vhostnvme`, "nvme-1"},
		} {
			var value string
			Expect(restored.QueryRowContext(ctx, observation.query).Scan(&value)).To(Succeed())
			Expect(value).To(Equal(observation.expected))
		}
	})
})
