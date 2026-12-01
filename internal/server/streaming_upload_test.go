package server_test

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubev2v/assisted-migration-agent/agent/api/v2"
	handlers "github.com/kubev2v/assisted-migration-agent/agent/handlers/v2"
	"github.com/kubev2v/assisted-migration-agent/internal/config"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/server"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("Streaming image upgrade upload validation", func() {
	newHandler := func() http.Handler {
		dataDir := GinkgoT().TempDir()
		imageUpgrade, err := services.NewImageUpgradeService(dataDir, "v0.31.0", func(context.Context) (models.AgentMode, error) {
			return models.AgentModeDisconnected, nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(imageUpgrade.Stop)
		manager := services.NewServiceManager(dataDir, services.WithImageUpgradeService(imageUpgrade))
		cfg := config.Configuration{}
		handler := handlers.NewHandler(cfg, manager)
		spec, err := api.GetSwagger()
		Expect(err).NotTo(HaveOccurred())
		srv, err := server.NewServer(config.Server{}, map[string]server.APIGroup{
			"/api/v2": {Swagger: spec, StreamingUploadPaths: []string{"/image-upgrades"},
				RegisterFn: func(router *gin.RouterGroup) { api.RegisterHandlers(router, handler) }},
		})
		Expect(err).NotTo(HaveOccurred())
		return server.HandlerForTest(srv)
	}

	// A 202 through the full middleware stack proves the OpenAPI validator did not
	// consume the multipart body: the handler streamed it intact.
	It("streams valid uploads through the real middleware and retains normal JSON validation", func() {
		handler := newHandler()
		archive, _ := test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "image.tar")
		Expect(err).NotTo(HaveOccurred())
		_, err = part.Write(archive)
		Expect(err).NotTo(HaveOccurred())
		Expect(writer.Close()).To(Succeed())
		req := httptest.NewRequest(http.MethodPost, "/api/v2/image-upgrades", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
		req = httptest.NewRequest(http.MethodPost, "/api/v2/agent", strings.NewReader(`{"mode":"invalid"}`))
		req.Header.Set("Content-Type", "application/json")
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})
})
