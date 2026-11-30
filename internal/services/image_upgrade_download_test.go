package services_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/google/uuid"
	agentAPI "github.com/kubev2v/migration-planner/api/v1alpha1/agent"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/pkg/console"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("ImageUpgradeService connected downloads", func() {
	var (
		dir       string
		s         *services.ImageUpgradeService
		connected bool
		archive   []byte
		sourceID  uuid.UUID
		server    *httptest.Server

		stalled      chan struct{}
		status       agentAPI.ImageUpgradeStatus
		statusCode   int
		image        func(w http.ResponseWriter)
		imageTokens  []string
		statusTokens []string
	)
	ptr := func(v string) *string { return &v }
	boolPtr := func(v bool) *bool { return &v }
	available := func() agentAPI.ImageUpgradeStatus {
		return agentAPI.ImageUpgradeStatus{
			UpdateAvailable: boolPtr(true),
			LatestVersion:   ptr("v0.32.0"),
			ApplianceImage:  &agentAPI.ApplianceImage{Supported: boolPtr(true), ImageUrl: ptr(server.URL + "/image")},
		}
	}
	serveImage := func(data []byte) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _, _ = w.Write(data) }
	}
	published := func() []string {
		tars, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		return tars
	}
	uploadStatus := func() models.ImageUploadStatus {
		result, err := s.Status(context.Background())
		Expect(err).NotTo(HaveOccurred())
		return result.Upload
	}
	waitIdle := func() models.ImageUploadStatus {
		Eventually(func() string { return uploadStatus().State }).Should(Equal("idle"))
		return uploadStatus()
	}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		connected = true
		sourceID = uuid.New()
		archive, _ = test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		statusCode = http.StatusOK
		image = serveImage(archive)
		imageTokens, statusTokens = nil, nil
		stalled = nil
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/sources/" + sourceID.String() + "/image-upgrade-status":
				statusTokens = append(statusTokens, r.Header.Get("X-Agent-Token"))
				if stalled != nil {
					stalled <- struct{}{}
					<-r.Context().Done()
					return
				}
				if statusCode != http.StatusOK {
					w.WriteHeader(statusCode)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(status)
			case "/image":
				imageTokens = append(imageTokens, r.Header.Get("X-Agent-Token"))
				image(w)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(server.Close)
		status = available()

		var err error
		s, err = services.NewImageUpgradeService(dir, "v0.31.0", func(context.Context) (models.AgentMode, error) {
			if connected {
				return models.AgentModeConnected, nil
			}
			return models.AgentModeDisconnected, nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(s.Stop)
		client, err := console.NewConsoleClient(server.URL, "agent-jwt")
		Expect(err).NotTo(HaveOccurred())
		s.WithConsole(client, sourceID)
	})

	refreshed := func() *models.ImageUpgradeLatest {
		s.Refresh(context.Background())
		result, err := s.Status(context.Background())
		Expect(err).NotTo(HaveOccurred())
		return result.Latest
	}

	It("reports what the console serves", func() {
		Expect(refreshed()).To(Equal(&models.ImageUpgradeLatest{UpdateAvailable: true, LatestVersion: ptr("v0.32.0"), MeetsMinimumVersion: boolPtr(true)}))
		Expect(statusTokens).To(Equal([]string{"agent-jwt"}))
	})

	It("retries a failed check on the next cycle and waits after a successful one", func() {
		statusCode = http.StatusInternalServerError
		Expect(refreshed()).To(BeNil())
		statusCode = http.StatusOK
		Expect(refreshed()).NotTo(BeNil())
		Expect(refreshed()).NotTo(BeNil())
		Expect(statusTokens).To(HaveLen(2))
	})

	It("reports a new OVA requirement", func() {
		status.ApplianceImage = &agentAPI.ApplianceImage{Supported: boolPtr(false), Reason: ptr("new-ova-required")}
		latest := refreshed()
		Expect(latest.MeetsMinimumVersion).To(Equal(boolPtr(false)))
		Expect(latest.Reason).To(Equal(ptr("new-ova-required")))
	})

	It("leaves meetsMinimumVersion unset when there is no update", func() {
		status = agentAPI.ImageUpgradeStatus{UpdateAvailable: boolPtr(false), LatestVersion: ptr("v0.31.0")}
		Expect(refreshed()).To(Equal(&models.ImageUpgradeLatest{LatestVersion: ptr("v0.31.0")}))
	})

	It("hides the answer when disconnected", func() {
		Expect(refreshed()).NotTo(BeNil())
		connected = false
		result, err := s.Status(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Latest).To(BeNil())
	})

	It("downloads, validates and publishes the image without sending the agent token", func() {
		Expect(refreshed()).NotTo(BeNil())
		Expect(s.StartDownload(context.Background())).To(Succeed())
		Expect(waitIdle().LastError).To(BeNil())
		tars := published()
		Expect(tars).To(HaveLen(1))
		data, err := os.ReadFile(tars[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal(archive))
		Expect(imageTokens).To(Equal([]string{""}))
	})

	DescribeTable("refuses to download when there is nothing to apply in place",
		func(update func(*agentAPI.ImageUpgradeStatus), check func(error) bool) {
			update(&status)
			Expect(refreshed()).NotTo(BeNil())
			Expect(check(s.StartDownload(context.Background()))).To(BeTrue())
			Expect(uploadStatus().State).To(Equal("idle"))
			Expect(imageTokens).To(BeEmpty())
		},
		Entry("no update", func(st *agentAPI.ImageUpgradeStatus) {
			st.UpdateAvailable, st.ApplianceImage = boolPtr(false), nil
		}, srvErrors.IsNoImageUpgradeError),
		Entry("new OVA required", func(st *agentAPI.ImageUpgradeStatus) {
			st.ApplianceImage = &agentAPI.ApplianceImage{Supported: boolPtr(false), Reason: ptr("new-ova-required")}
		}, srvErrors.IsNoImageUpgradeError),
		Entry("image not staged on the console yet", func(st *agentAPI.ImageUpgradeStatus) {
			st.ApplianceImage = &agentAPI.ApplianceImage{Supported: boolPtr(true)}
		}, srvErrors.IsImageUpgradeConsoleError),
	)

	It("returns a console error when the image request fails", func() {
		Expect(refreshed()).NotTo(BeNil())
		image = func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
		err := s.StartDownload(context.Background())
		Expect(srvErrors.IsImageUpgradeConsoleError(err)).To(BeTrue())
		Expect(err.Error()).NotTo(ContainSubstring(server.URL))
		Expect(uploadStatus().State).To(Equal("idle"))
		Expect(srvErrors.IsImageUpgradeConsoleError(s.StartDownload(context.Background()))).To(BeTrue(), "the lock is released after a failed start")
	})

	It("does not leak a token from a malformed redirect into the error", func() {
		Expect(refreshed()).NotTo(BeNil())
		image = func(w http.ResponseWriter) {
			w.Header().Set("Location", "/image/bytoken/secret-token/appliance#%zz")
			w.WriteHeader(http.StatusFound)
		}
		err := s.StartDownload(context.Background())
		Expect(srvErrors.IsImageUpgradeConsoleError(err)).To(BeTrue())
		Expect(err.Error()).NotTo(ContainSubstring("secret-token"))
	})

	It("rejects a second download while one is running", func() {
		Expect(refreshed()).NotTo(BeNil())
		release := make(chan struct{})
		// Unblock the handler even if an assertion fails, or server.Close hangs.
		releaseOnce := sync.OnceFunc(func() { close(release) })
		DeferCleanup(releaseOnce)
		image = func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
			_, _ = w.Write(archive[:1024])
			w.(http.Flusher).Flush()
			<-release
			_, _ = w.Write(archive[1024:])
		}
		Expect(s.StartDownload(context.Background())).To(Succeed())
		Expect(uploadStatus().State).To(Equal("downloading"))
		Expect(srvErrors.IsImageUpgradeInProgressError(s.StartDownload(context.Background()))).To(BeTrue())
		releaseOnce()
		Expect(waitIdle().LastError).To(BeNil())
		Expect(published()).To(HaveLen(1))
	})

	It("lets Stop cancel a stalled refresh", func() {
		stalled = make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Refresh(context.Background())
		}()
		Eventually(stalled).Should(Receive())
		s.Stop()
		Eventually(done).Should(BeClosed())
	})

	It("refuses to download before the first check", func() {
		Expect(srvErrors.IsImageUpgradeConsoleError(s.StartDownload(context.Background()))).To(BeTrue())
	})

	It("rejects a download while a published archive is pending", func() {
		Expect(refreshed()).NotTo(BeNil())
		Expect(s.StartDownload(context.Background())).To(Succeed())
		waitIdle()
		Expect(srvErrors.IsImageUpgradeInProgressError(s.StartDownload(context.Background()))).To(BeTrue())
		Expect(imageTokens).To(HaveLen(1))
	})

	DescribeTable("keeps failed downloads out of the watched directory and allows a retry",
		func(bad func([]byte) func(http.ResponseWriter)) {
			Expect(refreshed()).NotTo(BeNil())
			image = bad(archive)
			Expect(s.StartDownload(context.Background())).To(Succeed())
			Expect(waitIdle().LastError).NotTo(BeNil())
			Expect(published()).To(BeEmpty())
			staging, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
			Expect(err).NotTo(HaveOccurred())
			Expect(staging).To(BeEmpty())

			image = serveImage(archive)
			// Idle is reported before the worker releases the lock, so retry until admitted.
			var retryErr error
			Eventually(func() bool {
				retryErr = s.StartDownload(context.Background())
				return srvErrors.IsImageUpgradeInProgressError(retryErr)
			}).Should(BeFalse())
			Expect(retryErr).NotTo(HaveOccurred())
			Expect(waitIdle().LastError).To(BeNil())
			Expect(published()).To(HaveLen(1))
		},
		Entry("connection dropped mid-download", func(data []byte) func(http.ResponseWriter) {
			return func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				_, _ = w.Write(data[:len(data)/2])
			}
		}),
	)
})
