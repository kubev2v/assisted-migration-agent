package analyzer_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	v1 "github.com/kubev2v/assisted-migration-agent/analyzer/api/v1"
	analyzer "github.com/kubev2v/assisted-migration-agent/analyzer/handlers/v1"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

func TestAnalyzerHandlers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Analyzer Handlers V1 Suite")
}

type testServices struct {
	analyzer.ServiceProvider
	files    map[string]string
	updateOp bool
	startErr error
	status   models.CollectorStatus
}

func (s *testServices) StartRVToolsCollecting(files map[string]string, isUpdateOp bool) (models.CollectorStatus, error) {
	s.files = files
	s.updateOp = isUpdateOp
	return models.CollectorStatus{State: models.CollectorStateConnecting}, s.startErr
}

func (s *testServices) GetCollectorStatus() models.CollectorStatus {
	return s.status
}

func (s *testServices) StopCollecting() error {
	return s.startErr
}

type vmServices struct {
	analyzer.ServiceProvider
	vm *services.VMService
}

func (s vmServices) LatestVirtualMachineService() (*services.VMService, error) {
	return s.vm, nil
}

func (s vmServices) VirtualMachineService(_ string) (*services.VMService, error) {
	return s.vm, nil
}

var _ = Describe("Analyzer VM metadata", func() {
	DescribeTable("returns VM details and tag filter options", func(collectionPath string) {
		ctx := context.Background()
		dbPath := filepath.Join(GinkgoT().TempDir(), "collection.duckdb")
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)

		db, err := pool.NewDatabase("collection", dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)

		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())

		_, err = st.Querier().ExecContext(ctx, `
			INSERT INTO vinfo ("VM ID", "VM", "Annotation")
			VALUES ('vm-001', 'db-server', 'Database maintenance notes');
			INSERT INTO vm_metadata (vm_id, key, value) VALUES
				('vm-001', 'Environment', 'Production'),
				('vm-001', 'Environment', 'QA'),
				('vm-001', 'Owner', 'Finance');
		`)
		Expect(err).NotTo(HaveOccurred())

		gin.SetMode(gin.TestMode)
		router := gin.New()
		svc := vmServices{vm: services.NewVMService(st)}
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(config.Configuration{}, svc))
		vmPath := "/api/v1" + collectionPath + "/virtualmachines"
		wantMetadata := `{"Environment": ["Production", "QA"], "Owner": ["Finance"]}`

		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, vmPath+"/vm-001", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var detail map[string]json.RawMessage
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(string(detail["metadata"])).To(MatchJSON(wantMetadata))
		Expect(string(detail["annotation"])).To(MatchJSON(`"Database maintenance notes"`))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, vmPath+"/filter-options", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var options map[string]json.RawMessage
		Expect(json.Unmarshal(response.Body.Bytes(), &options)).To(Succeed())
		Expect(string(options["metadata"])).To(MatchJSON(wantMetadata))
	},
		Entry("from the latest collection", ""),
		Entry("from a named collection", "/collections/collection"),
	)
})

var _ = Describe("Analyzer VM details", func() {
	var router *gin.Engine

	BeforeEach(func() {
		ctx := context.Background()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("collection", filepath.Join(GinkgoT().TempDir(), "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())
		_, err = st.Querier().ExecContext(ctx, test.VMWithDatastoreArrayIdentitySQL)
		Expect(err).NotTo(HaveOccurred())

		gin.SetMode(gin.TestMode)
		router = gin.New()
		svc := vmServices{vm: services.NewVMService(st)}
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(config.Configuration{}, svc))
	})

	It("returns datastore array identity when available", func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/virtualmachines/vm-1", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		test.ExpectVMDetailDatastoreArrayIdentity(response.Body.Bytes())
	})
})

type inventoryDeleteServices struct {
	analyzer.ServiceProvider
	err error
}

func (s *inventoryDeleteServices) LatestInventoryService() (*services.InventoryService, error) {
	return nil, s.err
}

type storageInventoryServices struct {
	analyzer.ServiceProvider
	st *store.Store
}

func (s *storageInventoryServices) LatestInventoryService() (*services.InventoryService, error) {
	return services.NewInventoryService(s.st), nil
}

func (s *storageInventoryServices) InventoryService(string) (*services.InventoryService, error) {
	return services.NewInventoryService(s.st), nil
}

func (s *storageInventoryServices) LatestGroupService() (*services.GroupService, error) {
	return services.NewGroupService(s.st, duckdb_parser.New(s.st.Querier(), nil)), nil
}

var _ = Describe("Analyzer API", func() {
	var (
		router  *gin.Engine
		svc     *testServices
		dataDir string
	)

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		dataDir = GinkgoT().TempDir()
		svc = &testServices{}
		router = gin.New()
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(
			config.Configuration{Agent: config.Agent{DataFolder: dataDir}}, svc))
	})

	It("exposes the analyzer status", func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))

		Expect(response.Code).To(Equal(http.StatusOK))
		Expect(response.Body.String()).To(Equal(`{"status":"ready"}`))
	})

	It("saves the uploaded RVTools file and starts the collection", func() {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)

		file, err := form.CreateFormFile("files", "sample.xlsx")
		Expect(err).NotTo(HaveOccurred())

		_, err = file.Write([]byte("PK\x03\x04fixture data"))
		Expect(err).NotTo(HaveOccurred())
		Expect(form.Close()).To(Succeed())

		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/v1/collector/rvtools", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusAccepted))
		Expect(svc.files).To(HaveLen(1))
		for path, filename := range svc.files {
			Expect(filepath.Dir(path)).To(Equal(dataDir))
			Expect(filename).To(Equal("sample.xlsx"))

			content, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(content)).To(Equal("PK\x03\x04fixture data"))
		}
	})

	DescribeTable("does not expose agent-only routes",
		func(method, path string) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(method, path, nil))

			Expect(response.Code).To(Equal(http.StatusNotFound))
		},
		Entry(
			"agent status",
			http.MethodGet,
			"/api/v1/agent",
		),

		Entry(
			"credentials",
			http.MethodGet,
			"/api/v1/credentials",
		),

		Entry(
			"inspector",
			http.MethodGet,
			"/api/v1/inspector",
		),

		Entry(
			"collector",
			http.MethodPost,
			"/api/v1/collector",
		),

		Entry(
			"vm inspection",
			http.MethodDelete,
			"/api/v1/virtualmachines/vm-1/inspection",
		),

		Entry(
			"group applications",
			http.MethodGet,
			"/api/v1/groups/11111111-1111-1111-1111-111111111111/applications",
		),

		Entry(
			"v2 agent",
			http.MethodGet,
			"/api/v2/agent",
		),
	)
})

var _ = DescribeTable("Deleting a vCenter inventory",
	func(id string, svcErr error, expectedStatus int) {
		gin.SetMode(gin.TestMode)
		router := gin.New()
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(
			config.Configuration{}, &inventoryDeleteServices{err: svcErr}))

		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodDelete, "/api/v1/inventory/vcenters/"+id, nil)
		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(expectedStatus))
	},
	Entry(
		"rejects a malformed vCenter ID",
		"not-a-uuid",
		srvErrors.NewResourceNotFoundError("collection", ""),
		http.StatusBadRequest,
	),

	Entry(
		"returns not found when no collection exists",
		"11111111-1111-1111-1111-111111111111",
		srvErrors.NewResourceNotFoundError("collection", ""),
		http.StatusNotFound,
	),

	Entry(
		"returns internal error when the service fails",
		"11111111-1111-1111-1111-111111111111",
		errors.New("database unavailable"),
		http.StatusInternalServerError,
	),
)

var _ = Describe("Analyzer storage array inventory", func() {
	var router *gin.Engine

	BeforeEach(func() {
		ctx := context.Background()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase("collection", filepath.Join(GinkgoT().TempDir(), "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)
		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())
		raw := `{"vcenter_id":"46f19dd0-a83a-4b13-a310-30ce5d4c1a92","vcenter":{"infra":{"datastores":[{"diskId":"vvol","storageArrays":[{"uuid":"array-1","vendorId":"vendor"},{"name":"partial"}],"storageContainerId":"container"}]}},"clusters":{}}`
		Expect(st.Inventory().Save(ctx, []byte(raw))).To(Succeed())
		gin.SetMode(gin.TestMode)
		router = gin.New()
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(config.Configuration{}, &storageInventoryServices{st: st}))
	})

	DescribeTable("preserves stored array identity in existing inventory responses", func(path string) {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		body := response.Body.Bytes()
		if path == "/api/v1/inventory?scope=all" {
			archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
			Expect(err).NotTo(HaveOccurred())
			Expect(archive.File).To(HaveLen(1))
			reader, err := archive.File[0].Open()
			Expect(err).NotTo(HaveOccurred())
			body, err = io.ReadAll(reader)
			Expect(err).NotTo(HaveOccurred())
			Expect(reader.Close()).To(Succeed())
		}
		var root map[string]json.RawMessage
		Expect(json.Unmarshal(body, &root)).To(Succeed())
		inventoryJSON := body
		if data, ok := root["data"]; ok {
			inventoryJSON = data
		}
		if data, ok := root["inventory"]; ok {
			inventoryJSON = data
		}
		var inv struct {
			VCenter struct {
				Infra struct {
					Datastores []map[string]json.RawMessage `json:"datastores"`
				} `json:"infra"`
			} `json:"vcenter"`
		}
		Expect(json.Unmarshal(inventoryJSON, &inv)).To(Succeed())
		Expect(inv.VCenter.Infra.Datastores).To(HaveLen(1))
		datastore := inv.VCenter.Infra.Datastores[0]
		Expect(string(datastore["storageContainerId"])).To(Equal(`"container"`))
		Expect(string(datastore["storageArrays"])).To(MatchJSON(`[{"uuid":"array-1","vendorId":"vendor"},{"name":"partial"}]`))
	}, Entry("latest", "/api/v1/inventory"), Entry("collection", "/api/v1/collections/collection/inventory"),
		Entry("vCenter", "/api/v1/inventory/vcenters/46f19dd0-a83a-4b13-a310-30ce5d4c1a92"),
		Entry("JSON bundle", "/api/v1/inventory?scope=all"))
})

var _ = Describe("Analyzer host storage export", func() {
	var router *gin.Engine

	BeforeEach(func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		extension := os.Getenv("DUCKDB_TEST_EXTENSION")
		if extension != "" {
			Expect(os.Symlink(extension, filepath.Join(dir, "sqlite_scanner.duckdb_extension"))).To(Succeed())
		}

		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		for index, id := range []string{"older", "newer"} {
			collected := time.Now().Add(time.Duration(index) * time.Minute)
			db, err := pool.NewDatabase(id, filepath.Join(dir, id+".duckdb"), collected, store.EagerConnectionInitilization, store.ReadWriteDatabase)
			Expect(err).NotTo(HaveOccurred())
			pool.Add(db)

			st, err := db.Store()
			Expect(err).NotTo(HaveOccurred())
			Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
			Expect(db.Migrate(ctx, func(ctx context.Context, sqlDB *sql.DB) error {
				return migrations.RunCollection(ctx, sqlDB, id)
			})).To(Succeed())

			if id == "newer" {
				_, err = st.Querier().ExecContext(ctx, `
						INSERT INTO vhostmultipath ("VI SDK UUID", "Host ID", "LUN ID", "Policy", "Paths Reported")
						VALUES ('vc-1', 'host-1', 'lun-1', 'fixed', TRUE);
						INSERT INTO vhostpath ("VI SDK UUID", "Host ID", "LUN ID", "Path ID", "Path Source", "Path Key")
						VALUES ('vc-1', 'host-1', 'lun-1', 'path-1', 'vsphereMultipathInfo', 'newer-path');
						INSERT INTO vhostnvme ("VI SDK UUID", "Host ID", "Interface Key")
						VALUES ('vc-1', 'host-1', 'newer-interface');
					`)
				Expect(err).NotTo(HaveOccurred())
			}
		}

		gin.SetMode(gin.TestMode)
		router = gin.New()
		manager := services.NewServiceManager(dir, services.WithPool(pool))
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(config.Configuration{}, manager))
	})

	DescribeTable("exports host topology from the requested collection", func(id string, hasTopology bool) {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/collections/"+id+"/export?scope=multipath-luns,multipath-paths,nvme-topology", nil)
		router.ServeHTTP(response, request)
		Expect(response.Code).To(Equal(http.StatusOK))
		Expect(response.Header().Get("Content-Type")).To(Equal("application/zip"))

		archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
		Expect(err).NotTo(HaveOccurred())
		Expect(archive.File).To(HaveLen(3))
		for _, expected := range []struct{ filename, value string }{
			{"multipath-luns.csv", "lun-1"},
			{"multipath-paths.csv", "newer-path"},
			{"nvme-topology.csv", "newer-interface"},
		} {
			file, err := archive.Open(expected.filename)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(file.Close)
			rows, err := csv.NewReader(file).ReadAll()
			Expect(err).NotTo(HaveOccurred())
			if hasTopology {
				Expect(rows).To(HaveLen(2), expected.filename)
				Expect(rows[1]).To(ContainElement(expected.value), expected.filename)
				continue
			}
			Expect(rows).To(HaveLen(1), expected.filename)
		}
	},
		Entry("older collection has only headers", "older", false),
		Entry("newer collection has topology rows", "newer", true),
	)
})

type rvtoolsUpload struct {
	name    string
	content string
	size    int64
}

var _ = Describe("RVTools uploads", func() {
	var (
		router  *gin.Engine
		svc     *testServices
		dataDir string
	)

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		dataDir = GinkgoT().TempDir()
		svc = &testServices{}
		router = gin.New()
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(
			config.Configuration{Agent: config.Agent{DataFolder: dataDir}}, svc))
	})

	DescribeTable("validates the complete batch before saving or collecting",
		func(uploads []rvtoolsUpload, want string) {
			request := newRVToolsUploadRequest(uploads...)
			response := httptest.NewRecorder()

			router.ServeHTTP(response, request)

			files, err := os.ReadDir(dataDir)
			Expect(err).NotTo(HaveOccurred())

			if want == "" {
				Expect(response.Code).To(Equal(http.StatusAccepted))
				Expect(svc.files).To(HaveLen(len(uploads)))
				Expect(files).To(HaveLen(len(uploads)))
				return
			}

			Expect(response.Code).To(Equal(http.StatusBadRequest))
			var fields map[string]string
			Expect(json.Unmarshal(response.Body.Bytes(), &fields)).To(Succeed())
			Expect(fields["error"]).To(Equal(want))
			Expect(svc.files).To(BeEmpty())
			Expect(files).To(BeEmpty())
		},
		Entry(
			"rejects an empty file after a valid file",
			[]rvtoolsUpload{
				{name: "first.xlsx", content: "PK\x03\x04first"},
				{name: "empty.xlsx"},
			},
			"empty.xlsx: rvtools file is empty",
		),

		Entry(
			"rejects an oversized file",
			[]rvtoolsUpload{
				{name: "large.xlsx", content: "PK\x03\x04data", size: (50 << 20) + 1},
			},
			"large.xlsx: file exceeds maximum upload size of 50 MiB",
		),

		Entry(
			"rejects an invalid signature",
			[]rvtoolsUpload{
				{name: "invalid.xlsx", content: "not excel"},
			},
			"invalid.xlsx: file is not a valid Excel file",
		),

		Entry(
			"rejects a short signature",
			[]rvtoolsUpload{
				{name: "short.xlsx", content: "PK"},
			},
			"short.xlsx: file is not a valid Excel file",
		),

		Entry(
			"reports every invalid file in filename order",
			[]rvtoolsUpload{
				{name: "z-empty.xlsx"},
				{name: "valid.xlsx", content: "PK\x03\x04data"},
				{name: "a-invalid.xlsx", content: "{}"},
				{name: "m-large.xlsx", content: "PK\x03\x04data", size: (50 << 20) + 1},
			},
			"a-invalid.xlsx: file is not a valid Excel file\n"+
				"m-large.xlsx: file exceeds maximum upload size of 50 MiB\n"+
				"z-empty.xlsx: rvtools file is empty",
		),

		Entry(
			"combines errors for repeated filenames",
			[]rvtoolsUpload{
				{name: "same.xlsx"},
				{name: "same.xlsx", content: "{}"},
			},
			"same.xlsx: rvtools file is empty; file is not a valid Excel file",
		),

		Entry(
			"accepts the exact size limit",
			[]rvtoolsUpload{
				{name: "limit.xlsx", content: "PK\x03\x04data", size: 50 << 20},
			},
			"",
		),

		Entry(
			"accepts valid signatures",
			[]rvtoolsUpload{
				{name: "first.xlsx", content: "PK\x03\x04first"},
				{name: "second.xlsx", content: "PK\x03\x04second"},
			},
			"",
		),

		Entry(
			"requires at least one file",
			[]rvtoolsUpload{},
			"at least one file is required",
		),
	)

	It("validates update uploads before starting collection", func() {
		request := newRVToolsUploadRequest(rvtoolsUpload{name: "empty.xlsx"})
		request.Method = http.MethodPut
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(svc.files).To(BeEmpty())
		files, err := os.ReadDir(dataDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(BeEmpty())
	})

	It("starts valid uploads through the update collection path", func() {
		request := newRVToolsUploadRequest(rvtoolsUpload{name: "valid.xlsx", content: "PK\x03\x04data"})
		request.Method = http.MethodPut
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusAccepted))
		Expect(svc.files).To(HaveLen(1))
		Expect(svc.updateOp).To(BeTrue())
	})

	It("rejects malformed multipart data", func() {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/collector/rvtools", bytes.NewBufferString("broken"))
		request.Header.Set("Content-Type", "multipart/form-data; boundary=missing")
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Body.String()).To(MatchJSON(`{"error":"invalid multipart form"}`))
		Expect(svc.files).To(BeEmpty())
	})

	DescribeTable("returns safe errors",
		func(method, path string, cause error, wantStatus int, wantMessage string) {
			svc.startErr = cause
			svc.status = models.CollectorStatus{State: models.CollectorStateError, Error: cause}
			request := newRVToolsUploadRequest(rvtoolsUpload{name: "private.xlsx", content: "PK\x03\x04fixture"})
			if method != http.MethodPost {
				request = httptest.NewRequest(method, path, nil)
			}
			response := httptest.NewRecorder()

			router.ServeHTTP(response, request)

			Expect(response.Code).To(Equal(wantStatus))
			var fields map[string]any
			Expect(json.Unmarshal(response.Body.Bytes(), &fields)).To(Succeed())
			Expect(fields["error"]).To(Equal(wantMessage))
			Expect(response.Body.String()).NotTo(ContainSubstring("/private/"))

			files, err := os.ReadDir(dataDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(BeEmpty())
		},
		Entry(
			"starting collection",
			http.MethodPost,
			"/api/v1/collector/rvtools",
			errors.New("SELECT secret FROM /private/agent.duckdb"),
			http.StatusInternalServerError,
			duckdb_parser.RVToolsFailureMessage,
		),

		Entry(
			"polling collection",
			http.MethodGet,
			"/api/v1/collector",
			errors.New("SELECT secret FROM /private/agent.duckdb"),
			http.StatusOK,
			duckdb_parser.RVToolsFailureMessage,
		),

		Entry(
			"stopping collection",
			http.MethodDelete,
			"/api/v1/collector",
			errors.New("SELECT secret FROM /private/agent.duckdb"),
			http.StatusInternalServerError,
			duckdb_parser.RVToolsFailureMessage,
		),

		Entry(
			"collection already running",
			http.MethodPost,
			"/api/v1/collector/rvtools",
			fmt.Errorf("internal /private/context: %w", srvErrors.NewCollectionInProgressError()),
			http.StatusConflict,
			"collection already in progress",
		),
	)

	It("does not start collection when saving fails", func() {
		blockedDir := filepath.Join(dataDir, "not-a-directory")
		Expect(os.WriteFile(blockedDir, []byte("blocked"), 0600)).To(Succeed())
		handler := analyzer.NewHandler(config.Configuration{Agent: config.Agent{DataFolder: blockedDir}}, svc)
		router = gin.New()
		router.POST("/api/v1/collector/rvtools", handler.StartRvtoolsCollector)
		request := newRVToolsUploadRequest(rvtoolsUpload{name: "private.xlsx", content: "PK\x03\x04fixture"})
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusInternalServerError))
		Expect(response.Body.String()).To(MatchJSON(`{"error":"failed to save file"}`))
		Expect(svc.files).To(BeEmpty())
	})

	It("logs signature read failures and returns a safe server error", func() {
		core, logs := observer.New(zap.ErrorLevel)
		DeferCleanup(zap.ReplaceGlobals(zap.New(core)))
		spillDir := GinkgoT().TempDir()
		GinkgoT().Setenv("TMPDIR", spillDir)
		request := newRVToolsUploadRequest(rvtoolsUpload{name: "valid.xlsx", content: "PK\x03\x04workbook"})
		Expect(request.ParseMultipartForm(0)).To(Succeed())
		DeferCleanup(request.MultipartForm.RemoveAll)

		files, err := os.ReadDir(spillDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(HaveLen(1))

		// Replace our temporary upload with a directory to force a signature read failure.
		path := filepath.Join(spillDir, files[0].Name())
		Expect(os.Remove(path)).To(Succeed())
		Expect(os.Mkdir(path, 0700)).To(Succeed())
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		Expect(response.Code).To(Equal(http.StatusInternalServerError))
		Expect(response.Body.String()).To(MatchJSON(`{"error":"failed to read file"}`))
		entries := logs.FilterMessage("failed to read RVTools upload").All()
		Expect(entries).To(HaveLen(1))
		Expect(fmt.Sprint(entries[0].ContextMap()["error"])).To(ContainSubstring(path))
		Expect(svc.files).To(BeEmpty())
	})
})

func newRVToolsUploadRequest(uploads ...rvtoolsUpload) *http.Request {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, upload := range uploads {
		part, err := writer.CreateFormFile("files", upload.name)
		Expect(err).NotTo(HaveOccurred())

		_, err = part.Write([]byte(upload.content))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(writer.Close()).To(Succeed())

	request := httptest.NewRequest(http.MethodPost, "/api/v1/collector/rvtools", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	for i, upload := range uploads {
		if upload.size == 0 {
			continue
		}

		// Exercise size boundaries without allocating a 50 MiB fixture.
		Expect(request.ParseMultipartForm(32 << 20)).To(Succeed())
		request.MultipartForm.File["files"][i].Size = upload.size
	}

	return request
}

var _ = Describe("Analyzer shared disks", func() {
	It("lists confirmed shared disk members within their vCenter", func() {
		ctx := context.Background()
		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		dbPath := filepath.Join(GinkgoT().TempDir(), "collection.duckdb")
		db, err := pool.NewDatabase("collection", dbPath, time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		pool.Add(db)

		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())
		Expect(duckdb_parser.New(st.Querier(), nil).Init()).To(Succeed())
		Expect(db.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())

		_, err = st.Querier().ExecContext(ctx, `
INSERT INTO vinfo ("VM ID", "VM", "Template", "VI SDK UUID", "Memory", "Powerstate") VALUES
    ('vm-1', 'one', false, 'vc-1', 1024, 'poweredOn'), ('vm-2', 'two', false, 'vc-1', 1024, 'poweredOn'),
    ('vm-3', 'three', false, 'vc-2', 1024, 'poweredOn'), ('vm-4', 'four', false, 'vc-2', 1024, 'poweredOn'),
    ('vm-5', 'five', false, 'vc-2', 1024, 'poweredOn');
INSERT INTO vdatastore ("Object ID", "Name", "VI SDK UUID") VALUES
    ('datastore-1', 'shared', 'vc-1'), ('datastore-1', 'shared', 'vc-2');
INSERT INTO vdisk ("VM ID", "Disk Key", "Path", "Sharing mode", "Raw", "Capacity MiB", "VI SDK UUID") VALUES
    ('vm-1', '2000', '[shared] disk.vmdk', true, false, 100, 'vc-1'),
    ('vm-2', '2000', '[shared] disk.vmdk', true, false, 100, 'vc-1'),
    ('vm-3', '2000', '[shared] disk.vmdk', true, false, 100, 'vc-2'),
    ('vm-4', '2000', '[shared] disk.vmdk', true, false, 100, 'vc-2'),
    ('vm-3', '2001', '[shared] rdm.vmdk', true, true, 100, 'vc-2'),
    ('vm-4', '2001', '[shared] peer.vmdk', true, true, 100, 'vc-2'),
    ('vm-5', '2001', '[shared] private-rdm.vmdk', false, true, 100, 'vc-2'),
    ('vm-1', '2002', '[shared] legacy.vmdk', true, false, 100, NULL);
UPDATE vdisk SET "RDM LUN UUID" = 'raw-lun', "RDM LUN UUID Source" = 'rvtools-raw-lun-id'
WHERE "Raw" IS TRUE;`)
		Expect(err).NotTo(HaveOccurred())

		gin.SetMode(gin.TestMode)
		router := gin.New()
		svc := vmServices{vm: services.NewVMService(st)}
		v1.RegisterHandlers(router.Group("/api/v1"), analyzer.NewHandler(config.Configuration{}, svc))

		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks?vcenterId=vc-2&pageSize=1", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

		var page v1.DiskInventoryResponse
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Total).To(Equal(2))
		Expect(page.PageCount).To(Equal(2))
		Expect(page.Disks).To(ConsistOf(And(
			HaveField("File", "[shared] disk.vmdk"),
			HaveField("Members", ConsistOf(HaveField("VmId", "vm-3"), HaveField("VmId", "vm-4"))),
		)))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks?vcenterId=vc-2&pageSize=1&page=2", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Disks).To(ConsistOf(And(
			HaveField("Rdm", true),
			HaveField("Members", ConsistOf(HaveField("VmId", "vm-3"), HaveField("VmId", "vm-4"))),
		)))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/virtualmachines", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

		var list v1.VirtualMachineListResponse
		Expect(json.Unmarshal(response.Body.Bytes(), &list)).To(Succeed())
		Expect(list.VirtualMachines).To(ContainElement(And(
			HaveField("Id", "vm-1"),
			HaveField("SharedDisks", HaveValue(ConsistOf("[shared] disk.vmdk"))),
		)))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Total).To(Equal(3))
		Expect(page.Disks).To(ConsistOf(
			And(HaveField("VCenterID", "vc-1"), HaveField("Members", ConsistOf(HaveField("VmId", "vm-1"), HaveField("VmId", "vm-2")))),
			And(HaveField("VCenterID", "vc-2"), HaveField("Members", ConsistOf(HaveField("VmId", "vm-3"), HaveField("VmId", "vm-4")))),
			And(HaveField("VCenterID", "vc-2"), HaveField("Members", ConsistOf(HaveField("VmId", "vm-3"), HaveField("VmId", "vm-4")))),
		))

		for _, id := range []string{"vm-3", "vm-4"} {
			response = httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/virtualmachines/"+id, nil))
			Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

			var detail v1.VirtualMachineDetail
			Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
			Expect(detail.Disks).To(ContainElement(And(
				HaveField("Rdm", HaveValue(BeTrue())),
				HaveField("Shared", HaveValue(BeTrue())),
				HaveField("Members", HaveValue(ConsistOf(HaveField("VmId", "vm-3"), HaveField("VmId", "vm-4")))),
			)))
		}

		// Older RVTools workbooks have no disk sharing mode.
		_, err = st.Querier().ExecContext(ctx, `
INSERT INTO vdisk ("VM ID", "Disk Path", "Sharing mode", "Raw", "VI SDK UUID") VALUES
    ('vm-1', '[shared] legacy-vmdk.vmdk', true, false, 'vc-1'),
    ('vm-2', '[shared] legacy-vmdk.vmdk', true, false, 'vc-1'),
    ('vm-1', '[shared] private.vmdk', false, false, 'vc-1'),
    ('vm-2', '[shared] private.vmdk', false, false, 'vc-1');`)
		Expect(err).NotTo(HaveOccurred())

		expression := "disk.sharing = 'true' and disk.path = '[shared] legacy-vmdk.vmdk'"
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/virtualmachines?byExpression="+url.QueryEscape(expression), nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &list)).To(Succeed())
		Expect(list.VirtualMachines).To(ConsistOf(HaveField("Id", "vm-1"), HaveField("Id", "vm-2")))
		for _, vm := range list.VirtualMachines {
			Expect(vm.SharedDisks).To(HaveValue(ConsistOf("[shared] disk.vmdk", "[shared] legacy-vmdk.vmdk")))
		}

		for _, vmID := range []string{"vm-1", "vm-2"} {
			response = httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/virtualmachines/"+vmID, nil))
			Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

			var detail v1.VirtualMachineDetail
			Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
			Expect(detail.Disks).To(ContainElement(And(
				HaveField("Name", HaveValue(Equal("disk.vmdk"))),
				HaveField("Datastore", HaveValue(HaveField("Id", HaveValue(Equal("datastore-1"))))),
				HaveField("Shared", HaveValue(BeTrue())),
				HaveField("Members", HaveValue(ConsistOf(HaveField("VmId", "vm-1"), HaveField("VmId", "vm-2")))),
			)))
			Expect(detail.Disks).To(ContainElement(And(
				HaveField("Name", HaveValue(Equal("legacy-vmdk.vmdk"))),
				HaveField("Shared", HaveValue(BeTrue())),
				HaveField("Members", HaveValue(ConsistOf(HaveField("VmId", "vm-1"), HaveField("VmId", "vm-2")))),
			)))
			Expect(detail.Disks).To(ContainElement(And(
				HaveField("Name", HaveValue(Equal("private.vmdk"))),
				HaveField("Shared", HaveValue(BeFalse())),
				HaveField("Members", BeNil()),
			)))
		}

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks?vcenterId=vc-1", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Total).To(Equal(2))
		Expect(page.Disks).To(ConsistOf(
			HaveField("File", "[shared] disk.vmdk"),
			And(
				HaveField("File", "[shared] legacy-vmdk.vmdk"),
				HaveField("Members", ConsistOf(HaveField("VmId", "vm-1"), HaveField("VmId", "vm-2"))),
			),
		))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks", nil))
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Total).To(Equal(4))

		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/storage/shared-disks?page=4611686018427387905&pageSize=20", nil))
		Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
	})
})
