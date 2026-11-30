package v2_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/console"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("Connected image download endpoint", func() {
	var (
		router    *gin.Engine
		provider  *imageUpgradeProvider
		plannerMu sync.Mutex
		planner   func(w http.ResponseWriter, r *http.Request)
	)
	// The console cycle serves requests from its own goroutine, so entries swap the
	// planner response under the same lock the server handler reads it with.
	setPlanner := func(f func(w http.ResponseWriter, r *http.Request)) {
		plannerMu.Lock()
		defer plannerMu.Unlock()
		planner = f
	}

	// A bodyless POST /image-upgrades is the connected download.
	request := func() *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v2/image-upgrades", nil))
		return recorder
	}
	serveStatus := func(body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}
	// Connect and wait until the cycle's first check populated imageUpgradeStatus.latest.
	connect := func() {
		Expect(provider.console.SetMode(context.Background(), models.AgentModeConnected)).To(Succeed())
		Eventually(func() *api.ImageUpgradeLatest {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v2/agent", nil))
			var status api.AgentStatus
			Expect(json.Unmarshal(recorder.Body.Bytes(), &status)).To(Succeed())
			return status.ImageUpgradeStatus.Latest
		}, "5s").ShouldNot(BeNil())
	}

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		setPlanner(nil)
		dir := GinkgoT().TempDir()

		pool := store.NewPool(time.Minute)
		DeferCleanup(pool.Close)
		db, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(dir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Migrate(context.Background(), func(ctx context.Context, db *sql.DB) error {
			return migrations.RunMain(ctx, db)
		})).To(Succeed())
		pool.Add(db)
		st, err := db.Store()
		Expect(err).NotTo(HaveOccurred())

		archive, _ := test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		var serverURL string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/image" {
				_, _ = w.Write(archive)
				return
			}
			plannerMu.Lock()
			f := planner
			plannerMu.Unlock()
			if f != nil {
				f(w, r)
				return
			}
			// Default: the console offers an update served by this server.
			serveStatus(`{"updateAvailable":true,"latestVersion":"v0.32.0","applianceImage":{"supported":true,"imageUrl":"`+serverURL+`/image"}}`)(w, r)
		}))
		DeferCleanup(server.Close)
		serverURL = server.URL

		client, err := console.NewConsoleClient(server.URL, "")
		Expect(err).NotTo(HaveOccurred())
		cfg := config.Agent{
			ID: uuid.NewString(), SourceID: uuid.NewString(), Version: "v0.31.0",
			Mode: "disconnected", UpdateInterval: time.Hour,
		}
		imageUpgrade, err := services.NewImageUpgradeService(dir, cfg.Version, func(ctx context.Context) (models.AgentMode, error) {
			configuration, err := st.Configuration().Get(ctx)
			if err != nil {
				return "", err
			}
			return configuration.AgentMode, nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(imageUpgrade.Stop)
		imageUpgrade.WithConsole(client, uuid.MustParse(cfg.SourceID))
		manager := services.NewServiceManager(dir, services.WithPool(pool), services.WithImageUpgradeService(imageUpgrade))
		// Disconnected at first: no cycle runs until a case connects, so the cache
		// is populated only by the planner response that case installed.
		consoleService, err := services.NewConsoleService(cfg, client, manager, st)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = consoleService.SetMode(context.Background(), models.AgentModeDisconnected) })
		DeferCleanup(consoleService.Stop)
		provider = &imageUpgradeProvider{imageUpgrade: imageUpgrade, console: consoleService}

		router = gin.New()
		var handler api.ServerInterface = handlers.NewHandler(config.Configuration{}, provider)
		api.RegisterHandlersWithOptions(router, handler, api.GinServerOptions{BaseURL: "/api/v2"})
	})

	It("starts a download", func() {
		connect()
		Expect(request().Code).To(Equal(http.StatusAccepted))
	})

	It("refuses the download while disconnected", func() {
		Expect(request().Code).To(Equal(http.StatusConflict))
	})

	DescribeTable("maps the cached answer to status codes", func(setup func(), code int) {
		setup()
		connect()
		Expect(request().Code).To(Equal(code))
	},
		Entry("no update", func() {
			setPlanner(serveStatus(`{"updateAvailable":false}`))
		}, http.StatusConflict),
		Entry("new OVA required", func() {
			setPlanner(serveStatus(`{"updateAvailable":true,"applianceImage":{"supported":false,"reason":"new-ova-required"}}`))
		}, http.StatusConflict),
		Entry("console has not staged the image", func() {
			setPlanner(serveStatus(`{"updateAvailable":true,"applianceImage":{"supported":true}}`))
		}, http.StatusServiceUnavailable),
	)
})
