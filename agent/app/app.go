package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ecordell/optgen/helpers"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/kubev2v/migration-planner/pkg/opa"
	"go.uber.org/zap"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	v2Handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/bootstrap"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/handlers"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/server"
	service "github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/pkg/console"
	"github.com/kubev2v/assisted-migration-agent/pkg/crypto"
)

const (
	apiV2 string = "/api/v2"
)

func Run(cfg *config.Configuration) error {
	zap.S().Infow("using configuration",
		"agent", helpers.Flatten(cfg.Agent.DebugMap()),
		"server", helpers.Flatten(cfg.Server.DebugMap()),
		"console", helpers.Flatten(cfg.Console.DebugMap()),
		"auth", helpers.Flatten(cfg.Auth.DebugMap()),
	)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT)
	wg := sync.WaitGroup{}
	wg.Add(1)

	srv, cleanup, err := initV2(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	go func() {
		defer func() {
			wg.Done()
			cancel()
		}()
		zap.S().Infof("Starting HTTP server on port %d", cfg.Server.HTTPPort)

		if err := srv.Start(ctx); err != nil {
			if !errors.Is(err, http.ErrServerClosed) {
				zap.S().Fatalw("failed to start http server", "error", err)
			}
		}
	}()

	go func() {
		<-ctx.Done()
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(stopCtx)
	}()

	<-ctx.Done()
	wg.Wait()

	zap.S().Info("server shutdown")

	return nil
}

func initV2(cfg *config.Configuration) (*server.Server, func(), error) {
	opaValidator, err := opa.NewValidatorFromDir(cfg.Agent.OpaPoliciesFolder)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize OPA validator: %w", err)
	}

	pool, err := bootstrap.InitPool(cfg.Agent.DataFolder)
	if err != nil {
		return nil, nil, err
	}

	initialized := false
	defer func() {
		if !initialized {
			pool.Close()
		}
	}()

	if cfg.Agent.AutoMigrate {
		err = pool.Migrate(context.Background())
	} else {
		err = pool.ValidateMigrations(context.Background())
	}
	if err != nil {
		return nil, nil, err
	}
	if err := bootstrap.CleanupStaleCollections(context.Background(), pool, cfg.Agent.DataFolder); err != nil {
		if !cfg.Agent.AutoMigrate {
			return nil, nil, fmt.Errorf("failed to cleanup stale collections: %w", err)
		}
		zap.S().Errorw("failed to cleanup stale collections", "error", err)
	}

	consoleClient, km, err := initShared(cfg)
	if err != nil {
		return nil, nil, err
	}

	v2SvcMgr, err := NewAgentServiceManager(cfg, pool, consoleClient, km, service.WithOpaValidator(opaValidator))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize v2 service: %w", err)
	}

	// import the rules
	if path := cfg.Agent.ApplianceRulesFile; path != "" {
		report, err := importApplianceRules(context.Background(), path, v2SvcMgr)
		if err != nil {
			zap.S().Errorw("Failed to import appliance rules", "path", path, "error", err)
		} else {
			zap.S().Infow("Imported appliance rules", "path", path, "imported", report.Imported, "skipped", report.Skipped)

			for _, importErr := range report.Errors {
				zap.S().Warnw("Skipped appliance rule", "path", path, "name", importErr.Name, "error", importErr.Err)
			}
		}
	}

	if v, ok := binding.Validator.Engine().(*validator.Validate); ok {
		handlers.RegisterValidators(v)
	}

	v2H := v2Handlers.NewHandler(*cfg, v2SvcMgr)

	swagger, err := v2.GetSwagger()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load v2 swagger spec: %w", err)
	}

	srv, err := server.NewServer(cfg.Server, map[string]server.APIGroup{
		apiV2: {
			Swagger:              swagger,
			StreamingUploadPaths: []string{"/image-upgrades"},
			RegisterFn: func(router *gin.RouterGroup) {
				v2.RegisterHandlers(router, v2H)
			},
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create http server: %w", err)
	}

	cleanup := func() {
		if imageUpgrade := v2SvcMgr.ImageUpgradeService(); imageUpgrade != nil {
			imageUpgrade.Stop()
		}
		v2SvcMgr.Stop(context.Background())
		pool.Close()
		zap.S().Info("v2 service and pool closed")
	}

	initialized = true
	return srv, cleanup, nil
}

// NewAgentServiceManager assembles the services required by the Agent.
func NewAgentServiceManager(cfg *config.Configuration, pool *store.Pool, consoleClient *console.Client, keyMgr *crypto.KeyManager, opts ...service.ServiceManagerOption) (*service.ServiceManager, error) {
	if cfg == nil {
		return nil, errors.New("config is required")
	}
	if pool == nil {
		return nil, errors.New("pool is required")
	}
	if keyMgr == nil {
		return nil, errors.New("key manager is required")
	}

	mainDB, err := pool.Get(store.MainDatabaseID)
	if err != nil {
		return nil, err
	}
	mainStore, err := mainDB.Store()
	if err != nil {
		return nil, err
	}

	credentials := service.NewCredentialsService(mainStore)
	credentials.WithKeyManager(keyMgr)
	managerOpts := append([]service.ServiceManagerOption{}, opts...)
	managerOpts = append(managerOpts,
		service.WithPool(pool),
		service.WithCollectionService(service.NewCollectionService(pool)),
		service.WithCredentialsService(credentials),
		service.WithVddkService(service.NewVddkService(cfg.Agent.DataFolder, pool)),
		service.WithForecasterService(service.NewForecasterService(pool, credentials)),
	)
	imageUpgrade, err := service.NewImageUpgradeService(cfg.Agent.DataFolder, cfg.Agent.Version,
		func(ctx context.Context) (models.AgentMode, error) {
			configuration, err := mainStore.Configuration().Get(ctx)
			if err != nil {
				return "", err
			}
			return configuration.AgentMode, nil
		})
	if err != nil {
		return nil, fmt.Errorf("initializing image upgrade service: %w", err)
	}
	imageUpgrade.WithConsole(consoleClient, uuid.MustParse(cfg.Agent.SourceID))
	managerOpts = append(managerOpts, service.WithImageUpgradeService(imageUpgrade))
	manager := service.NewServiceManager(cfg.Agent.DataFolder, managerOpts...)

	// The console needs the manager for status reporting, so it is attached last.
	consoleService, err := service.NewConsoleService(cfg.Agent, consoleClient, manager, mainStore)
	if err != nil {
		if imageUpgrade := manager.ImageUpgradeService(); imageUpgrade != nil {
			imageUpgrade.Stop()
		}
		return nil, err
	}
	manager.SetConsoleService(consoleService)
	return manager, nil
}

func initShared(cfg *config.Configuration) (*console.Client, *crypto.KeyManager, error) {
	jwt := ""
	if cfg.Auth.Enabled {
		data, err := os.ReadFile(cfg.Auth.JWTFilePath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read agent's jwt: %w", err)
		}
		if len(data) == 0 {
			return nil, nil, errors.New("failed to read agent's jwt. the JWT is empty")
		}
		jwt = strings.TrimSpace(string(data))
	}

	consoleClient, err := console.NewConsoleClient(cfg.Console.URL, jwt)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create console client: %w", err)
	}

	keyManager, err := crypto.NewKeyManager(cfg.Agent.DataFolder)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize key manager: %w", err)
	}

	return consoleClient, keyManager, nil
}

// importApplianceRules opens the configured rules file and hands its content to
// the appliance rules service. The service owns parsing and applying the rules.
func importApplianceRules(ctx context.Context, path string, manager *service.ServiceManager) (models.ApplianceRulesImportReport, error) {
	file, err := os.Open(path)
	if err != nil {
		return models.ApplianceRulesImportReport{}, err
	}
	defer func() { _ = file.Close() }()

	rulesSvc, err := manager.ApplianceRulesService()
	if err != nil {
		return models.ApplianceRulesImportReport{}, err
	}

	return rulesSvc.Import(ctx, file)
}
