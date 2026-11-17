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
	v2handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	v1api "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	v1handlers "github.com/kubev2v/assisted-migration-agent/analyzer/handlers/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

var _ = Describe("Guest disks in VM detail responses", func() {
	var router *gin.Engine

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)

		db, err := pool.NewDatabase("collection", filepath.Join(dir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		Expect(db.Migrate(ctx, func(ctx context.Context, raw *sql.DB) error {
			err := duckdb_parser.New(raw, nil).Init()
			if err != nil {
				return err
			}
			return migrations.RunCollection(ctx, raw, "collection")
		})).To(Succeed())
		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())
		_, err = st.Querier().ExecContext(ctx, `
INSERT INTO vinfo ("VM ID", "VM") VALUES ('vm-1', 'guest'), ('vm-2', 'empty');
INSERT INTO vpartition VALUES ('vm-1', '/', 'ext4', 100, 40), ('vm-1', '/data', NULL, NULL, 0);`)
		Expect(err).NotTo(HaveOccurred())

		mgr := services.NewServiceManager(dir, services.WithPool(pool))
		router = gin.New()
		v1api.RegisterHandlers(router.Group("/api/v1"), v1handlers.NewHandler(config.Configuration{}, mgr))
		v2api.RegisterHandlers(router.Group("/api/v2"), v2handlers.NewHandler(config.Configuration{}, mgr))
	})

	getVM := func(path string) map[string]json.RawMessage {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var detail map[string]json.RawMessage
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		return detail
	}

	DescribeTable("returns available guest disk values in bytes", func(path string) {
		detail := getVM(path)
		Expect(string(detail["guestDisks"])).To(MatchJSON(`[
			{"diskPath":"/","filesystemType":"ext4","capacity":104857600,"freeSpace":41943040,"usedSpace":62914560},
			{"diskPath":"/data","freeSpace":0}
		]`))
	},
		Entry("Agent v2", "/api/v2/virtualmachines/vm-1"),
		Entry("Analyzer v1", "/api/v1/virtualmachines/vm-1"),
	)

	DescribeTable("omits guestDisks for a VM without partition rows", func(path string) {
		Expect(getVM(path)).NotTo(HaveKey("guestDisks"))
	},
		Entry("Agent v2", "/api/v2/virtualmachines/vm-2"),
		Entry("Analyzer v1", "/api/v1/virtualmachines/vm-2"),
	)
})
