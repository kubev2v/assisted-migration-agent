package collector

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"github.com/kubev2v/assisted-migration-agent/pkg/vmware"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/provider/container/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/provider/model"
	vspheremodel "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	webprovider "github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/provider/web/base"
	web "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	libcontainer "github.com/kubev2v/forklift/pkg/lib/inventory/container"
	libmodel "github.com/kubev2v/forklift/pkg/lib/inventory/model"
	libweb "github.com/kubev2v/forklift/pkg/lib/inventory/web"
	"go.uber.org/zap"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
)

const (
	parityPollInterval = 10 * time.Second
	// noDataTimeout bounds the wait when the collector produced nothing at all
	// (vCenter unreachable / auth failed — the vendored Start() retries forever).
	noDataTimeout = 5 * time.Minute
	// stallTimeout bounds the wait once data flows. Must exceed the
	// worst-case time to receive+commit a single 10k-update chunk.
	stallTimeout = 20 * time.Minute
)

type Collector interface {
	VerifyCredentials(ctx context.Context, creds *models.Credentials) error
	Collect(ctx context.Context, creds *models.Credentials) error
	DB() libmodel.DB
	DBPath() string
	Close()
}

type VSphereCollector struct {
	collector *vsphere.Collector
	container *libcontainer.Container
	db        libmodel.DB
	dbPath    string
}

func NewVSphereCollector(dbPath string) *VSphereCollector {
	return &VSphereCollector{
		dbPath: dbPath,
	}
}

func (c *VSphereCollector) VerifyCredentials(ctx context.Context, creds *models.Credentials) error {
	return vmware.VerifyCredentialsAndPrivileges(ctx, creds, models.CollectorRequiredPrivileges, "collector")
}

func (c *VSphereCollector) Collect(ctx context.Context, creds *models.Credentials) error {
	provider := createProvider(creds)
	secret := createSecret(creds)

	db, err := createDB(provider, c.dbPath)
	if err != nil {
		return err
	}
	c.db = db
	c.collector = vsphere.New(db, provider, secret)

	zap.S().Info("starting forklift vSphere collector")

	container, err := startWebContainer(ctx, c.collector, db)
	// Keep the container even on error: on a parity timeout it is already
	// running, and Close relies on c.container to shut the collector down.
	c.container = container
	if err != nil {
		return err
	}

	zap.S().Info("forklift vSphere collection completed (parity reached)")
	return nil
}

func (c *VSphereCollector) DB() libmodel.DB {
	return c.db
}

func (c *VSphereCollector) DBPath() string {
	return c.dbPath
}

// Close cleans up collector resources.
func (c *VSphereCollector) Close() {
	if c.container != nil {
		c.container.Delete(c.collector.Owner())
	}
	if c.db != nil {
		_ = c.db.Close(false)
	}
	<-time.After(5 * time.Second)
}

// createProvider creates a forklift Provider object from credentials.
func createProvider(creds *models.Credentials) *api.Provider {
	vsphereType := api.VSphere
	return &api.Provider{
		ObjectMeta: meta.ObjectMeta{
			UID: "1",
		},
		Spec: api.ProviderSpec{
			URL:  creds.URL,
			Type: &vsphereType,
		},
	}
}

// createSecret creates a Kubernetes Secret with vCenter credentials.
func createSecret(creds *models.Credentials) *core.Secret {
	skipVerify := "false"
	if creds.SkipTLS {
		skipVerify = "true"
	}
	data := map[string][]byte{
		"user":               []byte(creds.Username),
		"password":           []byte(creds.Password),
		"insecureSkipVerify": []byte(skipVerify),
	}
	if len(creds.CACert) > 0 {
		data["ca.crt"] = creds.CACert
	}
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Name:      "vsphere-secret",
			Namespace: "default",
		},
		Data: data,
	}
}

// createDB creates the SQLite database for the collector.
func createDB(provider *api.Provider, path string) (libmodel.DB, error) {
	models := model.Models(provider)
	db := libmodel.New(path, models...)
	if err := db.Open(true); err != nil {
		return nil, err
	}
	return db, nil
}

// startWebContainer starts the forklift web container which triggers collection.
// It blocks until the collector reaches parity (fully synchronized with vCenter).
func startWebContainer(ctx context.Context, collector *vsphere.Collector, db libmodel.DB) (*libcontainer.Container, error) {
	container := libcontainer.New()
	if err := container.Add(collector); err != nil {
		return nil, err
	}

	handlers := []libweb.RequestHandler{
		&libweb.SchemaHandler{},
		&webprovider.ProviderHandler{
			Handler: base.Handler{
				Container: container,
			},
		},
	}
	handlers = append(handlers, web.Handlers(container)...)

	// choose an random port to isolate the webserver
	r := rand.New(rand.NewSource(time.Now().UnixNano()))

	webServer := libweb.WebServer{
		Port:      r.Intn(65000-10000+1) + 10000,
		Container: container,
		Handlers:  handlers,
	}
	if err := webServer.Start(); err != nil {
		return nil, fmt.Errorf("starting the collector web server: %w", err)
	}

	// Wait for collector to reach parity (fully synchronized with vCenter)
	// This matches the migration-planner implementation
	if err := waitForParity(ctx, collector, db, parityPollInterval, noDataTimeout, stallTimeout); err != nil {
		return container, err
	}

	return container, nil
}

// parityChecker is the slice of the forklift collector API the parity wait
// depends on. An interface keeps the wait logic unit-testable without a live
// vCenter connection.
type parityChecker interface {
	HasParity() bool
}

// waitForParity polls the collector's parity flag while watching the SQLite
// DB grow, and distinguishes three scenarios on every poll:
//
//   - The count keeps changing (healthy but slow collection): each probe that
//     differs from the previous one — arrivals or removals — resets the stall
//     clock, so the wait is unbounded; a large vCenter can legitimately take
//     hours to reach parity.
//   - No row ever landed (unreachable vCenter / bad credentials — the vendored
//     Start() retries forever): fails after noData counted from the start of
//     the wait.
//   - Rows landed, then stopped (collector stuck mid-collection): fails after
//     stall with no growth. stall must exceed the time vCenter needs to
//     serialize one 10k-update chunk — a static local DB for several minutes
//     is normal mid-collection.
func waitForParity(ctx context.Context, collector parityChecker, db libmodel.DB, pollInterval, noData, stall time.Duration) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	start := time.Now()
	lastCount := int64(-1)
	lastProgress := time.Now()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("vSphere collection canceled: %w", ctx.Err())
		case <-ticker.C:
		}

		if collector.HasParity() {
			zap.S().Infof("collector reached parity in %s", time.Since(start).Round(time.Second))
			return nil
		}

		count, err := inventoryCount(db)
		if err != nil {
			// Transient read failure (e.g. locked) — treat as no signal.
			zap.S().Debugw("inventory progress probe failed", "error", err)
		} else if count != lastCount {
			// Healthy collection: any committed change — arrivals or
			// removals — proves the collector is alive.
			zap.S().Infof("collecting inventory from vCenter: %d objects so far (%s elapsed)",
				count, time.Since(start).Round(time.Second))
			lastCount = count
			lastProgress = time.Now()
		}

		if lastCount <= 0 && time.Since(start) >= noData {
			// Nothing ever landed: dead credentials or unreachable vCenter.
			return fmt.Errorf("timed out waiting for collector parity: no inventory data after %s", noData)
		} else if time.Since(lastProgress) >= stall {
			// Data flowed once, then froze: collector stuck mid-collection.
			return fmt.Errorf("timed out waiting for collector parity: no progress for %s (last seen %d objects, %s elapsed)",
				stall, lastCount, time.Since(start).Round(time.Second))
		}
	}
}

// inventoryCount sums rows across the main inventory tables.
// Safe during collection: WAL mode + the DB's reader pool.
// Devices and disks are JSON columns of the VM rows, not standalone tables,
// so counting VMs already covers them.
func inventoryCount(db libmodel.DB) (int64, error) {
	var total int64
	for _, m := range []libmodel.Model{
		&vspheremodel.VM{},
		&vspheremodel.Host{},
		&vspheremodel.Cluster{},
		&vspheremodel.Datastore{},
		&vspheremodel.Network{},
		&vspheremodel.Folder{},
		&vspheremodel.Datacenter{},
	} {
		n, err := db.Count(m, nil)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
