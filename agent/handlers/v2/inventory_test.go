package v2_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/migration-planner/pkg/duckdb_parser"
	"github.com/kubev2v/migration-planner/pkg/inventory"

	v1 "github.com/kubev2v/migration-planner/api/v1alpha1"
	agentAPI "github.com/kubev2v/migration-planner/api/v1alpha1/agent"

	v2api "github.com/kubev2v/assisted-migration-agent/agent/api/v2"

	agentapp "github.com/kubev2v/assisted-migration-agent/agent/app"
	handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
	"github.com/kubev2v/assisted-migration-agent/pkg/crypto"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("Inventory handler", func() {
	var (
		tmpDir  string
		agentID string
		pool    *store.Pool
		router  *gin.Engine
		stop    func()
	)

	// buildEnv creates a main + collection store, lets the caller seed data via
	// seed (called before the service manager starts), then wires up a router
	// that mirrors the generated scope query-parameter binding.
	buildEnv := func(ctx context.Context, seed func(collSt *store.Store)) {
		pool = store.NewPool(5 * time.Minute)

		mainDB, err := pool.NewDatabase(store.MainDatabaseID, filepath.Join(tmpDir, "agent.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(mainDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			return migrations.RunMain(ctx, db)
		})).To(Succeed())
		pool.Add(mainDB)

		collDB, err := pool.NewDatabase("coll-1", filepath.Join(tmpDir, "collection.duckdb"), time.Now(), store.EagerConnectionInitilization, store.ReadWriteDatabase)
		Expect(err).NotTo(HaveOccurred())
		Expect(collDB.Migrate(ctx, func(ctx context.Context, db *sql.DB) error {
			s, err := collDB.Store()
			if err != nil {
				return err
			}
			parser := duckdb_parser.New(s.Querier(), nil)
			if err := parser.Init(); err != nil {
				return err
			}
			return migrations.RunCollection(ctx, db, "collection")
		})).To(Succeed())
		pool.Add(collDB)

		collSt, err := collDB.Store()
		Expect(err).NotTo(HaveOccurred())

		if seed != nil {
			seed(collSt)
		}

		keyMgr, err := crypto.NewKeyManager("")
		Expect(err).NotTo(HaveOccurred())

		cfg := config.NewConfigurationWithOptionsAndDefaults(
			config.WithAgent(config.Agent{
				ID:       agentID,
				SourceID: uuid.New().String(),
				Mode:     "disconnected",
			}),
		)

		mgr, err := agentapp.NewAgentServiceManager(cfg, pool, nil, keyMgr)
		Expect(err).NotTo(HaveOccurred())
		stop = func() { mgr.Stop(ctx) }

		handler := handlers.NewHandler(*cfg, mgr)

		router = gin.New()
		router.GET("/api/v2/inventory", func(c *gin.Context) {
			var params v2api.GetLatestInventoryParams
			if v := c.Query("scope"); v != "" {
				scope := v2api.GetLatestInventoryParamsScope(v)
				params.Scope = &scope
			}
			handler.GetLatestInventory(c, params)
		})
	}

	seedInventoryData := func(collSt *store.Store) {
		Expect(test.SeedInventory(context.Background(), collSt.Querier(),
			sq.Insert("about").
				Columns(`"InstanceUuid"`).
				Values("vc-test"),
			sq.Insert("vcluster").
				Columns(`"Name"`, `"Object ID"`).
				Values("cluster1", "cluster-1"),
			sq.Insert("vinfo").
				Columns(`"VM ID"`, `"VM"`, `"Cluster"`, `"Template"`, `"Powerstate"`).
				Values("inventory-vm", "first", "cluster1", false, "poweredOn"),
			sq.Insert("vhost").
				Columns(`"Object ID"`, `"Vendor"`, `"Model"`, `"Datacenter"`, `"Cluster"`, `"Host"`, `"CPU Model"`, `"Serial Number"`).
				Values("host-1", "Dell", "PowerEdge", "dc1", "cluster1", "esxi1", "Xeon Gold 6338", "SN-1"),
		)).To(Succeed())
	}

	// doRequest issues GET /api/v2/inventory with an optional scope query param.
	doRequest := func(scope string) *httptest.ResponseRecorder {
		url := "/api/v2/inventory"
		if scope != "" {
			url += "?scope=" + scope
		}
		req := httptest.NewRequest(http.MethodGet, url, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	readZip := func(body []byte) map[string][]byte {
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		Expect(err).NotTo(HaveOccurred())
		files := make(map[string][]byte)
		for _, f := range zr.File {
			rc, err := f.Open()
			Expect(err).NotTo(HaveOccurred())
			data, err := io.ReadAll(rc)
			Expect(err).NotTo(HaveOccurred())
			Expect(rc.Close()).To(Succeed())
			files[f.Name] = data
		}
		return files
	}

	BeforeEach(func() {
		gin.SetMode(gin.TestMode)
		var err error
		tmpDir, err = os.MkdirTemp("", "handler-inventory-test-*")
		Expect(err).NotTo(HaveOccurred())
		agentID = uuid.New().String()
	})

	AfterEach(func() {
		if stop != nil {
			stop()
			stop = nil
		}
		if pool != nil {
			pool.Close()
			pool = nil
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	})

	Context("datastore array identity", func() {
		BeforeEach(func() {
			ctx := context.Background()
			buildEnv(ctx, func(collSt *store.Store) {
				Expect(test.SeedInventory(ctx, collSt.Querier(),
					sq.Insert("about").Columns(`"InstanceUuid"`).Values("vc-test"),
					sq.Insert("vdatastore").
						Columns(`"Name"`, `"Storage Arrays"`, `"Storage Container ID"`).
						Values("vvol", `[{"uuid":"array-1","name":"Main","vendorId":"vendor","modelId":"model"},{"name":"partial"}]`, "container"),
				)).To(Succeed())
			})
		})

		expectDatastoreIdentity := func(inv v1.Inventory) {
			Expect(inv.Vcenter).NotTo(BeNil())
			datastores := inv.Vcenter.Infra.Datastores
			Expect(datastores).To(HaveLen(1))
			datastore := datastores[0]
			Expect(datastore.DiskId).To(Equal("vvol"))
			Expect(datastore.StorageArrays).To(HaveValue(HaveLen(2)))
			arrays := *datastore.StorageArrays
			Expect(arrays[0].Uuid).To(HaveValue(Equal("array-1")))
			Expect(arrays[1].Name).To(HaveValue(Equal("partial")))
			Expect(datastore.StorageContainerId).To(HaveValue(Equal("container")))
		}

		It("returns datastore array identity in the latest inventory response", func() {
			w := doRequest("")
			Expect(w.Code).To(Equal(http.StatusOK), w.Body.String())

			var response v2api.Inventory
			Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
			expectDatastoreIdentity(response.Inventory.Inventory)
		})

		It("returns datastore array identity in the inventory bundle", func() {
			w := doRequest("all")
			Expect(w.Code).To(Equal(http.StatusOK))

			files := readZip(w.Body.Bytes())
			Expect(files).To(HaveKey("inventory.json"))
			var response v1.Inventory
			Expect(json.Unmarshal(files["inventory.json"], &response)).To(Succeed())
			expectDatastoreIdentity(response)
		})
	})

	Context("scope main (default)", func() {
		It("wraps the response in the v2 Inventory envelope when no scope is set", func() {
			ctx := context.Background()
			buildEnv(ctx, seedInventoryData)

			w := doRequest("")
			Expect(w.Code).To(Equal(http.StatusOK))

			var resp v2api.Inventory
			Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
			Expect(resp.Inventory.AgentId.String()).To(Equal(agentID))
			Expect(resp.Inventory.Inventory.VcenterId).To(Equal("vc-test"))
			Expect(resp.Inventory.Inventory.Clusters).To(HaveKey("cluster-1"))
			Expect(resp.Inventory.Inventory.Vcenter).NotTo(BeNil())
			Expect(resp.Inventory.Inventory.Vcenter.Infra.Hosts).NotTo(BeNil())
			Expect(*resp.Inventory.Inventory.Vcenter.Infra.Hosts).To(HaveLen(1))
			host := (*resp.Inventory.Inventory.Vcenter.Infra.Hosts)[0]
			Expect(host.Datacenter).NotTo(BeNil())
			Expect(*host.Datacenter).To(Equal("dc1"))
			Expect(host.Cluster).NotTo(BeNil())
			Expect(*host.Cluster).To(Equal("cluster1"))
			Expect(host.CpuModel).NotTo(BeNil())
			Expect(*host.CpuModel).To(Equal("Xeon Gold 6338"))
			Expect(host.SerialNumber).NotTo(BeNil())
			Expect(*host.SerialNumber).To(Equal("SN-1"))
		})

		It("returns JSON when scope is explicitly main", func() {
			ctx := context.Background()
			buildEnv(ctx, seedInventoryData)

			w := doRequest("main")
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/json"))
		})
	})

	Context("scope all (bundle)", func() {
		It("returns a zip with only inventory.json when there are no groups", func() {
			ctx := context.Background()
			buildEnv(ctx, seedInventoryData)

			w := doRequest("all")
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(Equal("application/zip"))

			files := readZip(w.Body.Bytes())
			Expect(files).To(HaveKey("inventory.json"))
			Expect(files).To(HaveLen(1))

			var mainInv v1.Inventory
			Expect(json.Unmarshal(files["inventory.json"], &mainInv)).To(Succeed())
			Expect(mainInv.VcenterId).To(Equal("vc-test"))
		})

		It("returns a zip with inventory.json plus a subset file per group", func() {
			ctx := context.Background()
			var groupA, groupB string
			buildEnv(ctx, func(collSt *store.Store) {
				seedInventoryData(collSt)

				createdA, err := collSt.Group().Create(ctx, models.Group{
					Name:   "group-a",
					Filter: "name = 'vm1'",
					Inventory: &inventory.Inventory{
						VCenterID: "vc-a",
						VCenter: &inventory.InventoryData{VMs: inventory.VMsData{Total: 4}, Infra: inventory.InfraData{Datastores: []inventory.Datastore{{
							DiskId: "vvol", StorageArrays: []inventory.StorageArray{{UUID: "subset-array"}},
						}}}},
						Clusters: map[string]inventory.InventoryData{
							"cluster-a": {VMs: inventory.VMsData{Total: 3}},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())
				groupA = createdA.ID.String()

				createdB, err := collSt.Group().Create(ctx, models.Group{
					Name:   "group-b",
					Filter: "name = 'vm2'",
					Inventory: &inventory.Inventory{
						VCenterID: "vc-b",
						VCenter:   &inventory.InventoryData{VMs: inventory.VMsData{Total: 7}},
						Clusters: map[string]inventory.InventoryData{
							"cluster-b": {VMs: inventory.VMsData{Total: 7}},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())
				groupB = createdB.ID.String()
			})

			w := doRequest("all")
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(Equal("application/zip"))

			files := readZip(w.Body.Bytes())
			Expect(files).To(HaveKey("inventory.json"))
			Expect(files).To(HaveKey("subsets/" + groupA + ".json"))
			Expect(files).To(HaveKey("subsets/" + groupB + ".json"))
			Expect(files).To(HaveLen(3))

			var subsetA agentAPI.SourceSubsetUpdate
			Expect(json.Unmarshal(files["subsets/"+groupA+".json"], &subsetA)).To(Succeed())
			Expect(subsetA.Name).To(Equal("group-a"))
			Expect(subsetA.Inventory.VcenterId).To(Equal("vc-a"))
			Expect(subsetA.VcenterId).NotTo(BeNil())
			Expect(*subsetA.VcenterId).To(Equal("vc-a"))
			Expect(subsetA.VmsCount).NotTo(BeNil())
			Expect(*subsetA.VmsCount).To(Equal(4))
			Expect(subsetA.Inventory.Vcenter.Infra.Datastores).To(HaveLen(1))
			arrays := subsetA.Inventory.Vcenter.Infra.Datastores[0].StorageArrays
			Expect(arrays).NotTo(BeNil())
			encoded, err := json.Marshal(arrays)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).To(MatchJSON(`[{"uuid":"subset-array"}]`))

		})

		It("returns an error when a subset has no vcenter totals", func() {
			ctx := context.Background()
			buildEnv(ctx, func(collSt *store.Store) {
				seedInventoryData(collSt)
				_, err := collSt.Group().Create(ctx, models.Group{
					Name:      "invalid-group",
					Inventory: &inventory.Inventory{VCenterID: "vc-test"},
				})
				Expect(err).NotTo(HaveOccurred())
			})

			w := doRequest("all")
			Expect(w.Code).To(Equal(http.StatusInternalServerError))
			Expect(w.Body.String()).To(ContainSubstring("failed to build inventory bundle"))
		})
	})
})
