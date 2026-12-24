package collector

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	vspheremodel "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	libmodel "github.com/kubev2v/forklift/pkg/lib/inventory/model"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
)

func TestCreateSecret_DefaultsToVerifiedTLS(t *testing.T) {
	creds := &models.Credentials{
		Username: "admin",
		Password: "secret",
	}
	s := createSecret(creds)

	got := string(s.Data["insecureSkipVerify"])
	if got != "false" {
		t.Errorf("insecureSkipVerify: want %q, got %q", "false", got)
	}
	if _, ok := s.Data["ca.crt"]; ok {
		t.Error("ca.crt must not be present when CACert is empty")
	}
}

func TestCreateSecret_SkipTLS(t *testing.T) {
	creds := &models.Credentials{
		Username: "admin",
		Password: "secret",
		SkipTLS:  true,
	}
	s := createSecret(creds)

	got := string(s.Data["insecureSkipVerify"])
	if got != "true" {
		t.Errorf("insecureSkipVerify: want %q, got %q", "true", got)
	}
}

func TestCreateSecret_WithCACert(t *testing.T) {
	caPEM := []byte("-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----\n")
	creds := &models.Credentials{
		Username: "admin",
		Password: "secret",
		CACert:   caPEM,
	}
	s := createSecret(creds)

	got := string(s.Data["insecureSkipVerify"])
	if got != "false" {
		t.Errorf("insecureSkipVerify: want %q, got %q", "false", got)
	}

	gotCACert := s.Data["ca.crt"]
	if string(gotCACert) != string(caPEM) {
		t.Errorf("ca.crt: want %q, got %q", caPEM, gotCACert)
	}
}

func TestCreateSecret_CACertNotInInsecureKey(t *testing.T) {
	caPEM := []byte("-----BEGIN CERTIFICATE-----\nMIIBxxx\n-----END CERTIFICATE-----\n")
	creds := &models.Credentials{CACert: caPEM}
	s := createSecret(creds)

	// The cert must only be in "ca.crt", not leaked into other fields.
	for k, v := range s.Data {
		if k == "ca.crt" {
			continue
		}
		if string(v) == string(caPEM) {
			t.Errorf("cert content leaked into secret key %q", k)
		}
	}
}

func TestCreateProvider_MapsCredentials(t *testing.T) {
	creds := &models.Credentials{
		URL:      "https://vcenter.test/sdk",
		Username: "admin",
		Password: "secret",
	}
	p := createProvider(creds)

	if p.Spec.URL != creds.URL {
		t.Errorf("URL: want %q, got %q", creds.URL, p.Spec.URL)
	}
	if p.Spec.Type == nil || *p.Spec.Type != api.VSphere {
		t.Errorf("type: want %q, got %v", api.VSphere, p.Spec.Type)
	}
}

// --- waitForParity / inventoryCount ---

// fakeChecker is a stand-in for the forklift collector's parity flag, which
// cannot be flipped without a live vCenter.
type fakeChecker struct {
	mu     sync.Mutex
	parity bool
}

func (f *fakeChecker) HasParity() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.parity
}

func (f *fakeChecker) setParity(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parity = v
}

// newTestDB provisions a forklift SQLite DB with the vSphere schema, the same
// way Collect does.
func newTestDB(t *testing.T) libmodel.DB {
	t.Helper()
	provider := createProvider(&models.Credentials{
		URL:      "https://vcenter.test/sdk",
		Username: "user",
		Password: "pass",
	})
	db, err := createDB(provider, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("createDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(false) })
	return db
}

func insertObjects(db libmodel.DB, objects ...libmodel.Model) error {
	for _, m := range objects {
		if err := db.Insert(m); err != nil {
			return fmt.Errorf("insert %T: %w", m, err)
		}
	}
	return nil
}

func TestInventoryCount_EmptyDB(t *testing.T) {
	db := newTestDB(t)

	count, err := inventoryCount(db)
	if err != nil {
		t.Fatalf("inventoryCount: %v", err)
	}
	if count != 0 {
		t.Errorf("empty DB: want 0 objects, got %d", count)
	}
}

func TestInventoryCount_SumsInventoryTables(t *testing.T) {
	db := newTestDB(t)
	err := insertObjects(db,
		&vspheremodel.VM{Base: vspheremodel.Base{ID: "vm-1"}},
		&vspheremodel.VM{Base: vspheremodel.Base{ID: "vm-2"}},
		&vspheremodel.Host{Base: vspheremodel.Base{ID: "host-1"}},
		&vspheremodel.Cluster{Base: vspheremodel.Base{ID: "cluster-1"}},
		&vspheremodel.Datastore{Base: vspheremodel.Base{ID: "ds-1"}},
		&vspheremodel.Network{Base: vspheremodel.Base{ID: "net-1"}},
		&vspheremodel.Folder{Base: vspheremodel.Base{ID: "folder-1"}},
		&vspheremodel.Datacenter{Base: vspheremodel.Base{ID: "dc-1"}},
	)
	if err != nil {
		t.Fatal(err)
	}

	count, err := inventoryCount(db)
	if err != nil {
		t.Fatalf("inventoryCount: %v", err)
	}
	if count != 8 {
		t.Errorf("want 8 objects, got %d", count)
	}
}

func TestWaitForParity_ReturnsOnParity(t *testing.T) {
	db := newTestDB(t)
	checker := &fakeChecker{}
	checker.setParity(true)

	err := waitForParity(context.Background(), checker, db,
		2*time.Millisecond, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("want nil on immediate parity, got %v", err)
	}
}

func TestWaitForParity_ContextCanceled(t *testing.T) {
	db := newTestDB(t)
	checker := &fakeChecker{}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	err := waitForParity(ctx, checker, db, 2*time.Millisecond, time.Minute, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestWaitForParity_NoDataTimeout(t *testing.T) {
	// Empty DB: the collector never wrote a single object.
	db := newTestDB(t)
	checker := &fakeChecker{}

	err := waitForParity(context.Background(), checker, db,
		2*time.Millisecond, 30*time.Millisecond, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "no inventory data") {
		t.Fatalf("want no-data timeout error, got %v", err)
	}
}

func TestWaitForParity_StallAfterProgress(t *testing.T) {
	// Data arrived once, then the collector froze before reaching parity.
	db := newTestDB(t)
	err := insertObjects(db,
		&vspheremodel.VM{Base: vspheremodel.Base{ID: "vm-1"}},
		&vspheremodel.Host{Base: vspheremodel.Base{ID: "host-1"}},
		&vspheremodel.Network{Base: vspheremodel.Base{ID: "net-1"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{}

	err = waitForParity(context.Background(), checker, db,
		2*time.Millisecond, time.Minute, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no progress for") {
		t.Fatalf("want stall timeout error, got %v", err)
	}
	if !strings.Contains(err.Error(), "3 objects") {
		t.Errorf("error should report the last seen count, got: %v", err)
	}
}

// failingDB simulates transient inventory probe failures, e.g. a locked
// SQLite DB while the collector commits a chunk. Like the other fakes, it is
// driven only by waitForParity's goroutine, so no locking is needed.
type failingDB struct {
	libmodel.DB
}

func (f *failingDB) Count(_ libmodel.Model, _ libmodel.Predicate) (int64, error) {
	return 0, errors.New("database is locked")
}

// TestWaitForParity_ToleratesProbeFailures pins the "no signal" contract: a
// failed inventory probe must not abort the wait — the collector is likely
// alive, and parity is still reached on schedule.
func TestWaitForParity_ToleratesProbeFailures(t *testing.T) {
	db := &failingDB{DB: newTestDB(t)}
	checker := &parityAfterChecks{pollsBeforeParity: 3}

	err := waitForParity(context.Background(), checker, db,
		2*time.Millisecond, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("probe failures must not abort the wait: %v", err)
	}
}

// growingDB simulates a collector that keeps making progress: every probe
// observes a larger object count than the previous one. Probes happen
// synchronously in waitForParity's own goroutine, so no locking is needed.
type growingDB struct {
	libmodel.DB
	probes int
}

func (g *growingDB) Count(_ libmodel.Model, _ libmodel.Predicate) (int64, error) {
	g.probes++
	return int64(g.probes), nil
}

// parityAfterChecks simulates a collector that keeps collecting for a fixed
// number of polls before reaching parity. Like growingDB, it is driven only
// by waitForParity's goroutine, so no locking is needed.
type parityAfterChecks struct {
	polls             int
	pollsBeforeParity int
}

func (p *parityAfterChecks) HasParity() bool {
	p.polls++
	return p.polls > p.pollsBeforeParity
}

// TestWaitForParity_ProgressResetsStallWindow guards the slow-vCenter fix
// (OMA-903): as long as the inventory keeps growing, the wait must survive
// even when the total runtime far exceeds the stall window. A fixed
// deadline gives up ~stall into the run; only a stall clock that progress
// keeps resetting survives to parity.
//
// The fakes are synchronous on purpose: progress is counted per probe
// rather than produced by a sleep-driven goroutine, which a loaded CI
// runner can starve long enough to look like a stalled collector — that is
// what made an earlier version of this test flaky.
func TestWaitForParity_ProgressResetsStallWindow(t *testing.T) {
	const (
		// How long the wait tolerates no growth before giving up.
		stall = 100 * time.Millisecond
		// How often waitForParity probes.
		pollInterval = 5 * time.Millisecond
		// How long the fake collection grows before reaching parity: 3x the
		// stall window, so a fixed deadline would already have fired.
		collectFor = 3 * stall
	)

	// A collector that is slow but healthy: every probe sees more objects,
	// and parity arrives only after collectFor worth of polls.
	db := &growingDB{DB: newTestDB(t)}
	checker := &parityAfterChecks{pollsBeforeParity: int(collectFor / pollInterval)}

	err := waitForParity(context.Background(), checker, db, pollInterval, time.Minute, stall)
	if err != nil {
		t.Fatalf("steady progress must not time out: %v", err)
	}
}
