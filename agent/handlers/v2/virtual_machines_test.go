package v2_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v2api "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("Agent VM details", func() {
	var (
		router *gin.Engine
		st     *store.Store
	)

	BeforeEach(func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("collection", filepath.Join(dir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())
		_, err = st.Querier().ExecContext(ctx, test.VMWithDatastoreArrayIdentitySQL)
		Expect(err).NotTo(HaveOccurred())

		gin.SetMode(gin.TestMode)
		router = gin.New()
		mgr := services.NewServiceManager(dir, services.WithPool(pool))
		handler := handlers.NewHandler(config.Configuration{}, mgr)
		v2api.RegisterHandlersWithOptions(router, handler, v2api.GinServerOptions{BaseURL: "/api/v2"})
	})

	It("returns datastore array identity when available", func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v2/virtualmachines/vm-1", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		test.ExpectVMDetailDatastoreArrayIdentity(response.Body.Bytes())
	})

	DescribeTable("reports nested virtualization as a boolean", func(saved any, expected bool) {
		_, err := st.Querier().ExecContext(context.Background(), `UPDATE vinfo SET nested_hv = ? WHERE "VM ID" = 'vm-1'`, saved)
		Expect(err).NotTo(HaveOccurred())

		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v2/virtualmachines/vm-1", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

		var detail map[string]any
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail).To(HaveKeyWithValue("nestedHVEnabled", expected))
	},
		Entry("enabled", true, true),
		Entry("disabled", false, false),
		Entry("defaults to false in a saved collection", nil, false),
	)

	It("lists only shared disks and includes attachments with an alternate disk path", func() {
		ctx := context.Background()
		_, err := st.Querier().ExecContext(ctx, `
INSERT INTO inventory (id, data) VALUES ('vc-1', '{"vcenter_id":"vc-1"}');
UPDATE vinfo SET "VI SDK UUID" = 'vc-1' WHERE "VM ID" = 'vm-1';
INSERT INTO vinfo ("VM ID", "VM", "Template", "VI SDK UUID") VALUES ('vm-2', 'peer-vm', false, 'vc-1');
INSERT INTO vdisk ("VM ID", "Disk Key", "Path", "Sharing mode", "Raw", "Capacity MiB", "VI SDK UUID") VALUES
    ('vm-1', '2002', '[vmfs] shared/disk.vmdk', true, false, 174080, 'vc-1'),
    ('vm-2', '2000', '[vmfs] shared/disk.vmdk', false, false, 174080, 'vc-1'),
    ('vm-2', '2000', '[vmfs] shared/disk.vmdk', false, false, NULL, 'vc-1'),
    ('vm-2', '2001', '[unresolved] another/disk.vmdk', true, true, 100, 'vc-1');
UPDATE vdisk SET "Disk Path" = "Path", "Path" = '' WHERE "VM ID" = 'vm-2' AND "Disk Key" = '2000';
-- A disk from before migration 019 keeps its reported flag but has no recorded owner.
UPDATE vdisk SET "Path" = '[vmfs] system.vmdk', "Sharing mode" = true WHERE "VM ID" = 'vm-1' AND "Disk Key" = '2001';`)
		Expect(err).NotTo(HaveOccurred())

		latest := httptest.NewRecorder()
		router.ServeHTTP(latest, httptest.NewRequest(http.MethodGet, "/api/v2/storage/shared-disks", nil))
		Expect(latest.Code).To(Equal(http.StatusOK), latest.Body.String())

		var response v2api.DiskInventoryResponse
		Expect(json.Unmarshal(latest.Body.Bytes(), &response)).To(Succeed())
		Expect(response.Total).To(Equal(2))
		Expect(response.Disks).To(HaveLen(2))
		Expect(response.Disks).To(HaveEach(HaveField("VCenterID", "vc-1")))
		Expect(response.Disks[0].File).To(Equal("[unresolved] another/disk.vmdk"))
		Expect(response.Disks[0].DatastoreId).To(BeNil())
		Expect(response.Disks[0].Rdm).To(BeTrue())
		Expect(response.Disks[0].Capacity).To(Equal(int64(100 * 1024 * 1024)))
		Expect(response.Disks[0].Members).To(ConsistOf(HaveField("VmId", "vm-2")))
		Expect(response.Disks[1].File).To(Equal("[vmfs] shared/disk.vmdk"))
		Expect(response.Disks[1].Name).To(HaveValue(Equal("disk.vmdk")))
		Expect(response.Disks[1].DatastoreId).To(HaveValue(Equal("ds-vmfs")))
		Expect(response.Disks[1].Rdm).To(BeFalse())
		Expect(response.Disks[1].Capacity).To(Equal(int64(182536110080)))
		Expect(response.Disks[1].Members).To(ConsistOf(
			And(HaveField("VmId", "vm-1"), HaveField("Name", "storage-vm")),
			And(HaveField("VmId", "vm-2"), HaveField("Name", "peer-vm")),
		))

		detail := httptest.NewRecorder()
		router.ServeHTTP(detail, httptest.NewRequest(http.MethodGet, "/api/v2/virtualmachines/vm-1", nil))
		Expect(detail.Code).To(Equal(http.StatusOK), detail.Body.String())

		var vm v2api.VirtualMachineDetail
		Expect(json.Unmarshal(detail.Body.Bytes(), &vm)).To(Succeed())
		Expect(vm.Disks).To(ContainElements(
			And(
				HaveField("File", HaveValue(Equal("[vmfs] shared/disk.vmdk"))),
				HaveField("Name", HaveValue(Equal("disk.vmdk"))),
				HaveField("Members", HaveValue(ConsistOf(HaveField("VmId", "vm-1"), HaveField("VmId", "vm-2")))),
			),
			And(
				HaveField("File", HaveValue(Equal("[vmfs] system.vmdk"))),
				HaveField("Name", HaveValue(Equal("system.vmdk"))),
				HaveField("Shared", HaveValue(BeTrue())),
				HaveField("Members", BeNil()),
			),
		))

		filtered := httptest.NewRecorder()
		router.ServeHTTP(filtered, httptest.NewRequest(http.MethodGet, "/api/v2/storage/shared-disks?page=2&pageSize=1", nil))
		Expect(filtered.Code).To(Equal(http.StatusOK), filtered.Body.String())

		var page v2api.DiskInventoryResponse
		Expect(json.Unmarshal(filtered.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Total).To(Equal(2))
		Expect(page.Page).To(Equal(2))
		Expect(page.PageCount).To(Equal(2))
		Expect(page.Disks).To(Equal(response.Disks[1:2]))

		pastEnd := httptest.NewRecorder()
		router.ServeHTTP(pastEnd, httptest.NewRequest(http.MethodGet, "/api/v2/storage/shared-disks?page=3&pageSize=1", nil))
		Expect(pastEnd.Code).To(Equal(http.StatusOK), pastEnd.Body.String())
		Expect(pastEnd.Body.String()).To(MatchJSON(`{"disks":[],"page":3,"pageCount":2,"total":2}`))
	})

	It("returns an empty page when the collection has no shared disks", func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v2/storage/shared-disks", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(response.Body.String()).To(MatchJSON(`{"disks":[],"page":1,"pageCount":1,"total":0}`))
	})

	DescribeTable("rejects invalid shared disk pagination", func(path, message string) {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
		Expect(response.Body.String()).To(MatchJSON(message))
	},
		Entry("page on the latest collection", "/api/v2/storage/shared-disks?page=0", `{"error":"invalid page: must be greater than 0"}`),
		Entry("page size on the latest collection", "/api/v2/storage/shared-disks?pageSize=0", `{"error":"invalid pageSize: must be greater than 0"}`),
	)
})
