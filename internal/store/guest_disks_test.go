package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"

	vsphere "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	libmodel "github.com/kubev2v/forklift/pkg/lib/inventory/model"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("Forklift guest disk import", func() {
	It("imports guest disks from a Forklift inventory", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "source.db")
		By("writing a Forklift SQLite inventory", func() {
			source := libmodel.New(path, vsphere.All()...)
			Expect(source.Open(true)).To(Succeed())
			defer func() { Expect(source.Close(false)).To(Succeed()) }()

			capacity, free, zero := int64(100*1024*1024), int64(40*1024*1024), int64(0)
			for _, record := range []libmodel.Model{
				&vsphere.About{Base: vsphere.Base{ID: "about"}, APIVersion: "8.0", InstanceUuid: "vc-1"},
				&vsphere.Cluster{Base: vsphere.Base{ID: "cluster-1", Name: "cluster"}},
				&vsphere.Host{Base: vsphere.Base{ID: "host-1"}, Cluster: "cluster-1"},
				&vsphere.VM{
					Base:     vsphere.Base{ID: "vm-1", Name: "guest"},
					Host:     "host-1",
					CpuCount: 2,
					MemoryMB: 4096,
					GuestDisks: []vsphere.DiskMountPoint{
						{DiskPath: "/", Capacity: &capacity, FreeSpace: &free, FilesystemType: "ext4"},
						{DiskPath: "/full", Capacity: &capacity, FreeSpace: &zero, FilesystemType: "ext4"},
					},
				},
			} {
				Expect(source.Insert(record)).To(Succeed())
			}
		})

		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("guest", filepath.Join(dir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())

		parser := duckdb_parser.New(st.Querier(), nil)
		Expect(db.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error {
			err := parser.Init()
			if err != nil {
				return err
			}
			return migrations.RunCollection(ctx, raw, "collection")
		})).To(Succeed())
		result, err := parser.IngestSqlite(ctx, path)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsValid()).To(BeTrue(), "%v", result.Errors)

		vm, err := st.VM().Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.GuestDisks).To(HaveLen(2))
		Expect(vm.GuestDisks[0].DiskPath).To(Equal("/"))
		Expect(vm.GuestDisks[0].FilesystemType).To(Equal("ext4"))
		Expect(vm.GuestDisks[0].Capacity).To(HaveValue(Equal(int64(100))))
		Expect(vm.GuestDisks[0].FreeSpace).To(HaveValue(Equal(int64(40))))
		Expect(vm.GuestDisks[0].UsedSpace).To(HaveValue(Equal(int64(60))))
		Expect(vm.GuestDisks[1].DiskPath).To(Equal("/full"))
		Expect(vm.GuestDisks[1].FreeSpace).To(HaveValue(BeZero()))
		Expect(vm.GuestDisks[1].UsedSpace).To(HaveValue(Equal(int64(100))))
	})
})

var _ = Describe("Guest disk storage", func() {
	var (
		ctx context.Context
		st  *store.Store
	)

	BeforeEach(func() {
		ctx = context.Background()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("guest", filepath.Join(GinkgoT().TempDir(), "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		Expect(db.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error {
			err := duckdb_parser.New(raw, nil).Init()
			if err != nil {
				return err
			}
			return migrations.RunCollection(ctx, raw, "collection")
		})).To(Succeed())
		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())
		_, err = st.Querier().ExecContext(ctx, `INSERT INTO vinfo ("VM ID","VM","Template") VALUES ('vm-1','guest',false),('vm-2','empty',false);
INSERT INTO vdisk ("VM ID","Disk Key","Capacity MiB") VALUES ('vm-1','1000',100);
INSERT INTO vpartition VALUES ('vm-1','/','ext4',100,40),('vm-1','/zero',NULL,0,0),('vm-1','/unknown',NULL,NULL,NULL),('vm-1','/clamp',NULL,10,20);`)
		Expect(err).NotTo(HaveOccurred())
	})

	It("preserves optional guest disk values in the VM model", func() {
		vm, err := st.VM().Get(ctx, "vm-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.Disks).To(HaveLen(1))
		Expect(vm.GuestDisks).To(HaveLen(4))
		Expect(vm.GuestDisks[0].DiskPath).To(Equal("/"))
		Expect(vm.GuestDisks[0].FilesystemType).To(Equal("ext4"))
		Expect(vm.GuestDisks[0].Capacity).To(HaveValue(Equal(int64(100))))
		Expect(vm.GuestDisks[0].FreeSpace).To(HaveValue(Equal(int64(40))))
		Expect(vm.GuestDisks[0].UsedSpace).To(HaveValue(Equal(int64(60))))
		Expect(vm.GuestDisks[1].DiskPath).To(Equal("/clamp"))
		Expect(vm.GuestDisks[1].UsedSpace).To(HaveValue(Equal(int64(0))))
		Expect(vm.GuestDisks[2].DiskPath).To(Equal("/unknown"))
		Expect(vm.GuestDisks[2].FilesystemType).To(BeEmpty())
		Expect(vm.GuestDisks[2].Capacity).To(BeNil())
		Expect(vm.GuestDisks[2].FreeSpace).To(BeNil())
		Expect(vm.GuestDisks[2].UsedSpace).To(BeNil())
		Expect(vm.GuestDisks[3].DiskPath).To(Equal("/zero"))
		Expect(vm.GuestDisks[3].Capacity).To(HaveValue(Equal(int64(0))))
		Expect(vm.GuestDisks[3].FreeSpace).To(HaveValue(Equal(int64(0))))
		Expect(vm.GuestDisks[3].UsedSpace).To(HaveValue(Equal(int64(0))))
	})

	It("returns no guest disks for a VM without partition rows", func() {
		vm, err := st.VM().Get(ctx, "vm-2")
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.GuestDisks).To(BeEmpty())
	})
})
