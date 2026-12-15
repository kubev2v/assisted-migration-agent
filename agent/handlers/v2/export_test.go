package v2_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/xuri/excelize/v2"

	v2api "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("Collection storage export", func() {
	var (
		ctx    context.Context
		router *gin.Engine
		st     *store.Store
	)

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		ctx = context.Background()
		dir := GinkgoT().TempDir()
		if extension := os.Getenv("DUCKDB_TEST_EXTENSION"); extension != "" {
			Expect(os.Symlink(extension, filepath.Join(dir, "sqlite_scanner.duckdb_extension"))).To(Succeed())
		}
		pool := store.NewPool(5 * time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("coll-1", filepath.Join(dir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err = db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, sqlDB *sql.DB) error {
			return migrations.RunCollection(ctx, sqlDB, "collection")
		})).To(Succeed())
		mgr := services.NewServiceManager(dir, services.WithPool(pool))
		handler := handlers.NewHandler(config.Configuration{}, mgr)
		router = gin.New()
		v2api.RegisterHandlersWithOptions(router, handler, v2api.GinServerOptions{BaseURL: "/api/v2"})
	})

	DescribeTable("handles scope selection and formats", func(query string, status int, names []string, xlsx bool) {
		request := httptest.NewRequest(http.MethodGet, "/api/v2/collections/coll-1/export"+query, nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		Expect(response.Code).To(Equal(status))
		if status != http.StatusOK {
			return
		}
		if xlsx {
			workbook, err := excelize.OpenReader(bytes.NewReader(response.Body.Bytes()))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(workbook.Close)
			Expect(workbook.GetSheetList()).To(Equal(names))
		} else {
			archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
			Expect(err).NotTo(HaveOccurred())
			actual := make([]string, 0, len(archive.File))
			for _, f := range archive.File {
				actual = append(actual, f.Name)
			}
			Expect(actual).To(ConsistOf(names))
		}
	},
		Entry("default", "", http.StatusOK, []string{"overview.csv"}, false),
		Entry("mixed and duplicate", "?scope=hbas,luns,hbas", http.StatusOK, []string{"hbas.csv", "luns.csv"}, false),
		Entry("mixed and duplicate with host paths", "?scope=luns,multipath-paths,multipath-paths", http.StatusOK, []string{"luns.csv", "multipath-paths.csv"}, false),
		Entry("invalid", "?scope=hbas,invalid", http.StatusBadRequest, nil, false),
		Entry("all storage ZIP", "?scope=overview,disks,datastores,hbas,luns,hosts", http.StatusOK, []string{"overview.csv", "disks.csv", "datastores.csv", "hbas.csv", "luns.csv", "hosts.csv"}, false),
		Entry("all storage workbook", "?scope=overview,disks,datastores,hbas,luns,hosts&format=xlsx", http.StatusOK, []string{"Overview", "Virtual Disks", "Datastores", "Host Storage Adapters", "Host Storage LUNs", "Hosts"}, true),
		Entry("host storage topology workbook", "?scope=multipath-luns,multipath-paths,nvme-topology&format=xlsx", http.StatusOK, []string{"Multipath LUNs", "Multipath Paths", "NVMe Topology"}, true),
	)

	DescribeTable("exports only matched appliance VM and rule pairs", func(format string, populated bool) {
		expected := [][]string{{"vm_name", "vm_id", "appliance_name", "vendor", "category", "rule_id"}}
		if populated {
			results := []models.DetectionResult{
				{
					VirtualMachineID:   "vm-1",
					VirtualMachineName: "=storage-vm",
					RuleID:             2,
					RuleName:           "Storage Controller",
					RuleVendor:         "Storage vendor",
					RuleCategory:       "Storage",
					Status:             models.MatchedStatus,
				},
				{
					VirtualMachineID:   "vm-1",
					VirtualMachineName: "=storage-vm",
					RuleID:             1,
					RuleName:           "Backup Manager",
					RuleVendor:         "Backup vendor",
					RuleCategory:       "Backup",
					Status:             models.MatchedStatus,
				},
				{VirtualMachineID: "vm-2", RuleID: 1, Status: models.NoMatchStatus},
				{VirtualMachineID: "vm-3", RuleID: 1, Status: models.DataUnavailableStatus},
				{VirtualMachineID: "vm-4", RuleID: 1, Status: models.SkippedStatus},
			}
			err := st.ApplianceResults().InsertResults(ctx, results)
			Expect(err).NotTo(HaveOccurred())

			expected = append(expected,
				[]string{"'=storage-vm", "vm-1", "Backup Manager", "Backup vendor", "Backup", "1"},
				[]string{"'=storage-vm", "vm-1", "Storage Controller", "Storage vendor", "Storage", "2"},
			)
		}

		request := httptest.NewRequest(http.MethodGet, "/api/v2/collections/coll-1/export?scope=appliances&format="+format, nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		Expect(response.Code).To(Equal(http.StatusOK))

		if format == "xlsx" {
			workbook, err := excelize.OpenReader(bytes.NewReader(response.Body.Bytes()))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(workbook.Close)
			Expect(workbook.GetSheetList()).To(Equal([]string{"Appliances"}))

			rows, err := workbook.GetRows("Appliances")
			Expect(err).NotTo(HaveOccurred())
			Expect(rows).To(Equal(expected))
			return
		}

		archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
		Expect(err).NotTo(HaveOccurred())
		Expect(archive.File).To(HaveLen(1))
		file, err := archive.Open("appliances.csv")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)

		rows, err := csv.NewReader(file).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(Equal(expected))
	},
		Entry("CSV ZIP with matches", "zip", true),
		Entry("Excel with matches", "xlsx", true),
		Entry("CSV ZIP with an empty collection", "zip", false),
		Entry("Excel with an empty collection", "xlsx", false),
	)
})
