package services_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"path/filepath"
	"time"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/xuri/excelize/v2"

	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("Guest disks export", func() {
	var (
		ctx      context.Context
		st       *store.Store
		svc      *services.ExportService
		expected [][]string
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
		_, err = st.Querier().ExecContext(ctx, `INSERT INTO vinfo ("VM ID","VM") VALUES ('vm-1','guest'),('vm-2','no-guest');`)
		Expect(err).NotTo(HaveOccurred())
		svc = services.NewExportService(st)
		expected = [][]string{{"vm_name", "vm_id", "datacenter", "cluster", "host", "disk_path", "filesystem_type", "capacity_mib", "free_mib", "used_mib"}}
	})

	readZip := func() [][]string {
		var buf bytes.Buffer
		Expect(svc.WriteZip(ctx, []string{"guest_disks"}, &buf)).To(Succeed())
		archive, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		Expect(err).NotTo(HaveOccurred())
		file, err := archive.Open("guest_disks.csv")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)
		rows, err := csv.NewReader(file).ReadAll()
		Expect(err).NotTo(HaveOccurred())
		return rows
	}

	readExcel := func() [][]string {
		var buf bytes.Buffer
		Expect(svc.WriteExcel(ctx, []string{"guest_disks"}, &buf)).To(Succeed())
		workbook, err := excelize.OpenReader(bytes.NewReader(buf.Bytes()))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(workbook.Close)
		Expect(workbook.GetSheetList()).To(Equal([]string{"Guest Disks"}))
		rows, err := workbook.GetRows("Guest Disks")
		Expect(err).NotTo(HaveOccurred())
		for i := range rows {
			for len(rows[i]) < len(expected[0]) {
				rows[i] = append(rows[i], "")
			}
		}
		return rows
	}

	Context("with guest disks", func() {
		BeforeEach(func() {
			_, err := st.Querier().ExecContext(ctx, `INSERT INTO vpartition VALUES ('vm-1','/data,"quoted"','ext4',100,40),('vm-1','=mount',NULL,0,0),('vm-1','unknown',NULL,NULL,NULL);`)
			Expect(err).NotTo(HaveOccurred())
			expected = append(expected,
				[]string{"guest", "vm-1", "", "", "", `/data,"quoted"`, "ext4", "100", "40", "60"},
				[]string{"guest", "vm-1", "", "", "", "'=mount", "", "0", "0", "0"},
				[]string{"guest", "vm-1", "", "", "", "unknown", "", "", "", ""},
			)
		})

		It("preserves guest disk usage and quoting in CSV ZIP", func() {
			Expect(readZip()).To(Equal(expected))
		})

		It("preserves guest disk usage and quoting in Excel", func() {
			Expect(readExcel()).To(Equal(expected))
		})
	})

	Context("without guest disks", func() {
		It("writes only the CSV header in the ZIP", func() {
			Expect(readZip()).To(Equal(expected))
		})

		It("writes only the header in the Excel sheet", func() {
			Expect(readExcel()).To(Equal(expected))
		})
	})
})
