package services

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/kubev2v/migration-planner-common/estimations/complexity"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/inventory"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("EstimationService", func() {
	var (
		ctx    context.Context
		pool   *store.Pool
		tmpDir string
		st     *store.Store
		srv    *EstimationService
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		tmpDir, err = os.MkdirTemp("", "estimation-test-*")
		Expect(err).NotTo(HaveOccurred())

		pool = store.NewPool(5 * time.Minute)
		database, err := pool.NewDatabase("test", filepath.Join(tmpDir, "test.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(database)

		st, err = database.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(database.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "test")
		})).To(Succeed())

		vms := []estimationVM{
			{id: "vm-1", name: "web-server", cluster: "production", memory: 4096, cpus: 2,
				osName: "Red Hat Enterprise Linux 8 (64-bit)", diskSizeTB: 1.5},
			{id: "vm-2", name: "db-server", cluster: "development", memory: 8192, cpus: 4,
				osName: "Windows Server 2019", diskSizeTB: 12.25},
			{id: "vm-3", name: "app-server", cluster: "production", memory: 4096, cpus: 2,
				osName: "CentOS 7 (64-bit)", diskSizeTB: 3},
			{id: "vm-4", name: "test-server", cluster: "development", memory: 2048, cpus: 2,
				osName: "Red Hat Enterprise Linux 8 (64-bit)", diskSizeTB: 2},
			{id: "vm-5", name: "legacy-server", cluster: "development", memory: 2048, cpus: 2,
				osName: "Ubuntu Linux 22.04", diskSizeTB: 60.5},
		}

		inserts := []sq.InsertBuilder{
			sq.Insert("about").Columns(`"InstanceUuid"`).Values("vc-test"),
			sq.Insert("vcluster").Columns(`"Name"`, `"Object ID"`).
				Values("production", "cluster-1").Values("development", "cluster-2"),
		}

		for _, vm := range vms {
			// The parser derives the disk tier from the stored capacity.
			inserts = append(inserts,
				sq.Insert("vinfo").
					Columns(`"VM ID"`, `"VM"`, `"Cluster"`, `"Powerstate"`, `"Template"`, `"Memory"`, `"CPUs"`, `"OS according to the configuration file"`).
					Values(vm.id, vm.name, vm.cluster, "poweredOn", false, vm.memory, vm.cpus, vm.osName),
				sq.Insert("vdisk").Columns(`"VM ID"`, `"Capacity MiB"`).Values(vm.id, int64(vm.diskSizeTB*1048576)),
			)
		}
		Expect(test.SeedInventory(ctx, st.Querier(), inserts...)).To(Succeed())

		srv = NewEstimationService(st, NewInventoryService(st))
	})

	AfterEach(func() {
		if pool != nil {
			pool.Close()
		}

		if tmpDir != "" {
			Expect(os.RemoveAll(tmpDir)).To(Succeed())
		}
	})

	Describe("CalculateMigrationComplexity", func() {
		It("should return OS and disk breakdowns with counts, sizes, and ratings", func() {
			result, err := srv.CalculateMigrationComplexity(ctx, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.ComplexityByDisk).To(ConsistOf(
				complexity.DiskComplexityEntry{Score: 1, VMCount: 3, TotalSizeTB: 6.5},
				complexity.DiskComplexityEntry{Score: 2, VMCount: 1, TotalSizeTB: 12.25},
				complexity.DiskComplexityEntry{Score: 3},
				complexity.DiskComplexityEntry{Score: 4, VMCount: 1, TotalSizeTB: 60.5},
			))
			Expect(result.ComplexityByOS).To(ConsistOf(
				complexity.OSDifficultyEntry{Score: 0},
				complexity.OSDifficultyEntry{Score: 1, VMCount: 3},
				complexity.OSDifficultyEntry{Score: 2, VMCount: 1},
				complexity.OSDifficultyEntry{Score: 3, VMCount: 1},
				complexity.OSDifficultyEntry{Score: 4},
			))
			Expect(result.ComplexityByOSName).To(ConsistOf(
				complexity.OSNameEntry{Name: "Red Hat Enterprise Linux 8 (64-bit)", Score: 1, VMCount: 2},
				complexity.OSNameEntry{Name: "CentOS 7 (64-bit)", Score: 1, VMCount: 1},
				complexity.OSNameEntry{Name: "Windows Server 2019", Score: 2, VMCount: 1},
				complexity.OSNameEntry{Name: "Ubuntu Linux 22.04", Score: 3, VMCount: 1},
			))
			Expect(result.DiskSizeRatings).To(Equal(map[string]complexity.Score{
				"0-10TiB": 1, "10-20TiB": 2, "20-50TiB": 3, "50+TiB": 4,
			}))
			Expect(result.OSRatings).To(Equal(map[string]complexity.Score{
				"Red Hat Enterprise Linux 8 (64-bit)": 1,
				"CentOS 7 (64-bit)":                   1,
				"Windows Server 2019":                 2,
				"Ubuntu Linux 22.04":                  3,
			}))
		})

		DescribeTable("should build inventory only for matching VM IDs",
			func(expression string, expectedIDs []string, expectedDiskTB float64, expectedOSRatings map[string]complexity.Score) {
				result, err := srv.CalculateMigrationComplexity(ctx, expression)

				Expect(err).NotTo(HaveOccurred())
				Expect(result.OSRatings).To(Equal(expectedOSRatings))

				var osVMCount, diskVMCount int
				var totalDiskTB float64
				for _, entry := range result.ComplexityByOS {
					osVMCount += entry.VMCount
				}

				for _, entry := range result.ComplexityByDisk {
					diskVMCount += entry.VMCount
					totalDiskTB += entry.TotalSizeTB
				}

				Expect(osVMCount).To(Equal(len(expectedIDs)))
				Expect(diskVMCount).To(Equal(len(expectedIDs)))
				Expect(totalDiskTB).To(BeNumerically("~", expectedDiskTB))
			},
			Entry("all VMs when the expression is empty", "", []string{"vm-1", "vm-2", "vm-3", "vm-4", "vm-5"}, 79.25,
				map[string]complexity.Score{
					"Red Hat Enterprise Linux 8 (64-bit)": 1, "CentOS 7 (64-bit)": 1,
					"Windows Server 2019": 2, "Ubuntu Linux 22.04": 3,
				}),
			Entry("VMs in the selected cluster", "cluster = 'production'", []string{"vm-1", "vm-3"}, 4.5,
				map[string]complexity.Score{"Red Hat Enterprise Linux 8 (64-bit)": 1, "CentOS 7 (64-bit)": 1}),
			Entry("a VM selected by name", "name = 'db-server'", []string{"vm-2"}, 12.25,
				map[string]complexity.Score{"Windows Server 2019": 2}),
		)

		Context("when no VMs match", func() {
			It("should return a validation error", func() {
				result, err := srv.CalculateMigrationComplexity(ctx, "name = 'missing'")

				Expect(err).To(HaveOccurred())
				Expect(srvErrors.IsValidationError(err)).To(BeTrue())
				Expect(result).To(BeNil())
			})
		})

		Context("when inventory data is missing", func() {
			DescribeTable("should reject missing OS information or a nonpositive VM total",
				func(total int, osInfo map[string]inventory.OSInfo) {
					result, err := srv.buildComplexityResult(&inventory.VMsData{Total: total, OSInfo: osInfo})

					Expect(err).To(MatchError("inventory has missing data"))
					Expect(result).To(BeNil())
				},
				Entry("nil OS information", 1, nil),
				Entry("zero VM total", 0, map[string]inventory.OSInfo{"CentOS 7": {Count: 1}}),
				Entry("negative VM total", -1, map[string]inventory.OSInfo{"CentOS 7": {Count: 1}}),
			)

			DescribeTable("should return a validation error when neither disk tier source has data",
				func(complexityTiers, sizeTiers map[string]inventory.DiskSizeTierSummary) {
					result, err := srv.buildComplexityResult(&inventory.VMsData{
						Total:               1,
						OSInfo:              map[string]inventory.OSInfo{"CentOS 7": {Count: 1}},
						DiskComplexityTiers: complexityTiers,
						DiskSizeTiers:       sizeTiers,
					})

					Expect(err).To(HaveOccurred())
					Expect(srvErrors.IsValidationError(err)).To(BeTrue())
					Expect(result).To(BeNil())
				},
				Entry("nil disk tiers", nil, nil),
				Entry("empty disk tiers", map[string]inventory.DiskSizeTierSummary{}, map[string]inventory.DiskSizeTierSummary{}),
			)
		})

		Context("when a dependency fails", func() {
			It("should return a VM listing error when the database is closed", func() {
				pool.Close()

				result, err := srv.CalculateMigrationComplexity(ctx, "")

				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("listing VMs for estimation"))
				Expect(result).To(BeNil())
			})
		})
	})
})

type estimationVM struct {
	id, name, cluster, osName string
	memory, cpus              int
	diskSizeTB                float64
}
