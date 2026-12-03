package services

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	agentAPI "github.com/kubev2v/migration-planner/api/v1alpha1/agent"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/pkg/console"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	"github.com/kubev2v/assisted-migration-agent/test"
)

var _ = Describe("ImageUpgradeService", func() {
	var (
		dir         string
		s           *ImageUpgradeService
		connected   bool
		archive     []byte
		imageDigest string
	)
	newService := func() *ImageUpgradeService {
		service, err := NewImageUpgradeService(dir, "v0.31.0", func(context.Context) (models.AgentMode, error) {
			if connected {
				return models.AgentModeConnected, nil
			}
			return models.AgentModeDisconnected, nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(service.Stop)
		return service
	}
	status := func() models.ImageUpgradeStatus {
		result, err := s.Status(context.Background())
		Expect(err).NotTo(HaveOccurred())
		return result
	}
	upload := func(data []byte) error {
		_, err := s.Upload(context.Background(), bytes.NewReader(data))
		return err
	}
	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		connected = false
		s = newService()
		archive, imageDigest = test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
	})

	It("publishes validated images without managing the host upgrade", func() {
		image, err := s.Upload(context.Background(), bytes.NewReader(archive))
		Expect(err).NotTo(HaveOccurred())
		Expect(image).To(Equal(models.ImageUpgradeImage{Version: "v0.32.0", Digest: imageDigest}))
		triggers, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(triggers).To(HaveLen(1))
		data, err := os.ReadFile(triggers[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal(archive))
		Expect(status().Upload.State).To(Equal("idle"))
		staged, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
		Expect(err).NotTo(HaveOccurred())
		Expect(staged).To(BeEmpty())
	})

	DescribeTable("rejects uploads until the host resolves the published archive", func(restart, quarantine bool) {
		Expect(upload(archive)).To(Succeed())
		published, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(HaveLen(1))
		if restart {
			s = newService()
		}
		before := status()
		body := bytes.NewBuffer(archive)
		_, err = s.Upload(context.Background(), body)
		Expect(srvErrors.IsImageUpgradeInProgressError(err)).To(BeTrue())
		Expect(body.Len()).To(Equal(len(archive)))
		Expect(status()).To(Equal(before))
		pending, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal(published))
		data, err := os.ReadFile(published[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal(archive))
		staging, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
		Expect(err).NotTo(HaveOccurred())
		Expect(staging).To(BeEmpty())

		if quarantine {
			rejected := filepath.Join(dir, "updates", "rejected")
			Expect(os.Mkdir(rejected, 0o750)).To(Succeed())
			Expect(os.Rename(published[0], filepath.Join(rejected, filepath.Base(published[0])))).To(Succeed())
		} else {
			Expect(os.Remove(published[0])).To(Succeed())
		}
		Expect(upload(archive)).To(Succeed())
		pending, err = filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))
	},
		Entry("same service, host removes archive", false, false),
		Entry("same service, host quarantines archive", false, true),
		Entry("recreated service, host removes archive", true, false),
		Entry("recreated service, host quarantines archive", true, true),
	)

	It("ignores staged archives and partial files when checking for pending upgrades", func() {
		staging := filepath.Join(dir, "updates", ".staging")
		Expect(os.MkdirAll(staging, 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(staging, "unfinished.tar"), []byte("partial"), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "updates", "unfinished.part"), []byte("partial"), 0o600)).To(Succeed())
		Expect(upload(archive)).To(Succeed())
	})

	It("does not read the upload body if checking the pending archive directory fails", func() {
		Expect(os.WriteFile(filepath.Join(dir, "updates"), []byte("not a directory"), 0o600)).To(Succeed())
		body := bytes.NewBuffer(archive)
		_, err := s.Upload(context.Background(), body)
		Expect(err).To(MatchError(ContainSubstring("checking pending image upgrade")))
		Expect(body.Len()).To(Equal(len(archive)))
		snapshot, err := s.Status(context.Background())
		Expect(err).To(HaveOccurred())
		Expect(snapshot.Upload.State).To(Equal("idle"))
	})

	It("does not let an unreadable host result prevent uploads or agent startup", func() {
		Expect(os.MkdirAll(filepath.Join(dir, "updates"), 0o750)).To(Succeed())
		path := filepath.Join(dir, "updates", "status.json")
		Expect(os.WriteFile(path, []byte("invalid JSON"), 0o600)).To(Succeed())
		s = newService()
		Expect(upload(archive)).To(Succeed())
		_, err := s.Status(context.Background())
		Expect(err).To(HaveOccurred())
	})

	It("returns nullable status fields explicitly", func() {
		data, err := json.Marshal(status())
		Expect(err).NotTo(HaveOccurred())
		var result map[string]any
		Expect(json.Unmarshal(data, &result)).To(Succeed())
		for _, field := range []string{"upgrade", "upgradeError"} {
			Expect(result).To(HaveKeyWithValue(field, BeNil()))
		}
		Expect(result).To(HaveKeyWithValue("upload", HaveKeyWithValue("lastError", BeNil())))
		Expect(status().CurrentVersion).To(Equal("v0.31.0"))
	})

	It("removes failed preparation files and reports the error", func() {
		Expect(srvErrors.IsInvalidImageUpgradeImageError(upload([]byte("invalid OCI")))).To(BeTrue())
		Expect(status().Upload.State).To(Equal("idle"))
		Expect(status().Upload.LastError).NotTo(BeNil())
		files, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(BeEmpty())
	})

	It("releases the upload slot and removes staged files after rejecting a sparse archive", func() {
		data, err := os.ReadFile(filepath.Join("testdata", "image_upgrade", "sparse-pax-1.0.tar"))
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err = s.Upload(ctx, bytes.NewReader(data))
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("sparse archive entries are not supported"))
		staged, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
		Expect(err).NotTo(HaveOccurred())
		Expect(staged).To(BeEmpty())
		published, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(BeEmpty())
		Expect(upload(archive)).To(Succeed())
	})

	It("does not publish a malformed layer even when its blob digest matches", func() {
		layer := []byte("test layer")
		rootFS := v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer)}}
		data, _ := test.ImageUpgradeArchiveWithLayers("v0.32.0", "v0.30.0", "", rootFS, []test.ImageUpgradeLayer{{Data: layer, MediaType: v1.MediaTypeImageLayer}})
		err := upload(data)
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("layer"))
		staged, err := os.ReadDir(filepath.Join(dir, "updates", ".staging"))
		Expect(err).NotTo(HaveOccurred())
		Expect(staged).To(BeEmpty())
		published, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(BeEmpty())
		Expect(upload(archive)).To(Succeed())
	})

	It("rejects connected mode", func() {
		connected = true
		Expect(srvErrors.IsModeConflictError(upload(archive))).To(BeTrue())
	})

	DescribeTable("enforces the three-times-space budget while streaming", func(extra int, fits bool) {
		s.freeSpace = func(string) (uint64, error) { return uint64(len(archive)*3 + extra), nil }
		err := upload(archive)
		if fits {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(srvErrors.IsImageUpgradeInsufficientStorageError(err)).To(BeTrue())
		}
	},
		Entry("insufficient space", -1, false),
		Entry("exactly enough space", 0, true),
		Entry("additional free space", 1, true),
	)

	It("maps out-of-space failures and removes partial files", func() {
		s.freeSpace = func(string) (uint64, error) { return 0, syscall.ENOSPC }
		Expect(srvErrors.IsImageUpgradeInsufficientStorageError(upload(archive))).To(BeTrue())
	})

	It("publishes only the complete upload by renaming and rejects concurrent uploads", func() {
		reader, writer := io.Pipe()
		defer func() { _ = reader.Close(); _ = writer.Close() }()
		done := make(chan error, 1)
		go func() { _, err := s.Upload(context.Background(), reader); done <- err }()
		Eventually(func() string { return status().Upload.State }).Should(Equal("uploading"))
		Expect(srvErrors.IsImageUpgradeInProgressError(upload(archive))).To(BeTrue())
		_, err := writer.Write(archive[:len(archive)/2])
		Expect(err).NotTo(HaveOccurred())
		triggers, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(triggers).To(BeEmpty())
		parts, err := filepath.Glob(filepath.Join(dir, "updates", ".staging", "*.part"))
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(HaveLen(1))
		before, err := os.Stat(parts[0])
		Expect(err).NotTo(HaveOccurred())
		_, err = writer.Write(archive[len(archive)/2:])
		Expect(err).NotTo(HaveOccurred())
		Expect(writer.Close()).To(Succeed())
		Eventually(done).Should(Receive(BeNil()))
		triggers, err = filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		Expect(triggers).To(HaveLen(1))
		after, err := os.Stat(triggers[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(os.SameFile(before, after)).To(BeTrue())
		Expect(status().Upload.State).To(Equal("idle"))
	})

	It("cleans up a cancelled upload", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := s.Upload(ctx, bytes.NewReader(archive))
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(status().Upload.State).To(Equal("idle"))
	})

	It("removes abandoned partial uploads on startup without touching published images", func() {
		Expect(upload(archive)).To(Succeed())
		staging := filepath.Join(dir, "updates", ".staging")
		Expect(os.WriteFile(filepath.Join(staging, "orphan.part"), []byte("partial"), 0o600)).To(Succeed())
		published, err := filepath.Glob(filepath.Join(dir, "updates", "*.tar"))
		Expect(err).NotTo(HaveOccurred())
		s = newService()
		Expect(status().Upload.State).To(Equal("idle"))
		entries, err := os.ReadDir(staging)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty())
		data, err := os.ReadFile(published[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal(archive))
	})

	It("reads old and extended host results afresh, without changing current version", func() {
		Expect(os.MkdirAll(filepath.Join(dir, "updates"), 0o750)).To(Succeed())
		path := filepath.Join(dir, "updates", "status.json")
		Expect(os.WriteFile(path, []byte(`{"file":"v0.30.0.tar","result":"applied","time":"2026-11-02T00:00:00Z"}`), 0o600)).To(Succeed())
		Expect(status().Upgrade.Result).To(Equal("applied"))
		Expect(status().CurrentVersion).To(Equal("v0.31.0"))
		Expect(os.WriteFile(path, []byte(`{"file":"v0.32.0.tar","result":"rolled-back","time":"2026-11-03T00:00:00Z","error":"failed","error_stage":"restart","running_image":{"version":"v0.31.0","digest":"sha256:old"},"last_successful_update":{"version":"v0.31.0","digest":"sha256:old","time":"2026-11-02T00:00:00Z"},"future":true}`), 0o600)).To(Succeed())
		Expect(status().Upgrade.Result).To(Equal("rolled-back"))
		Expect(status().Upgrade.RunningImage.Version).To(Equal("v0.31.0"))
		Expect(status().Upgrade.LastSuccessfulUpdate).NotTo(BeNil())
		Expect(os.WriteFile(path, []byte(`{"result":"failed"}`), 0o600)).To(Succeed())
		_, err := s.Status(context.Background())
		Expect(err).To(HaveOccurred())
		Expect(os.WriteFile(path, []byte(`bad JSON`), 0o600)).To(Succeed())
		_, err = s.Status(context.Background())
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("Image upgrade archive validation", func() {
	inspect := func(data []byte, currentVersion string) (models.ImageUpgradeImage, error) {
		filename := filepath.Join(GinkgoT().TempDir(), "image.tar")
		Expect(os.WriteFile(filename, data, 0o600)).To(Succeed())
		return inspectImageUpgradeArchive(context.Background(), filename, currentVersion)
	}

	It("validates all referenced content and returns the manifest digest and version", func() {
		data, digest := test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		image, err := inspect(data, "v0.31.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(image).To(Equal(models.ImageUpgradeImage{Version: "v0.32.0", Digest: digest}))
	})

	It("validates a skopeo OCI export with published Konflux appliance metadata", func() {
		filename := filepath.Join("testdata", "image_upgrade", "konflux-oci.tar")
		image, err := inspectImageUpgradeArchiveForPlatform(context.Background(), filename, "main-release-0.31-212e974", "amd64")
		Expect(err).NotTo(HaveOccurred())
		Expect(image.Version).To(Equal("main-release-0.32-1e77135"))
		Expect(image.Digest).To(MatchRegexp(`^sha256:[a-f0-9]{64}$`))

		_, err = inspectImageUpgradeArchiveForPlatform(context.Background(), filename, "main-release-0.30-fffffff", "amd64")
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("requires at least main-release-0.31-212e974"))
	})

	DescribeTable("rejects invalid image rootfs configurations", func(rootFS v1.RootFS, message string) {
		data, _ := test.ImageUpgradeArchiveWithRootFS("v0.32.0", "v0.30.0", "", rootFS)
		_, err := inspect(data, "v0.31.0")
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring(message))
	},
		Entry("missing rootfs type", v1.RootFS{DiffIDs: []digest.Digest{digest.FromString("test layer")}}, "unsupported image rootfs type"),
		Entry("unsupported rootfs type", v1.RootFS{Type: "unknown", DiffIDs: []digest.Digest{digest.FromString("test layer")}}, "unsupported image rootfs type"),
		Entry("missing diff IDs", v1.RootFS{Type: "layers"}, "missing image rootfs diff IDs"),
		Entry("too few diff IDs", v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{}}, "diff ID count does not match layer count"),
		Entry("too many diff IDs", v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromString("first"), digest.FromString("second")}}, "diff ID count does not match layer count"),
		Entry("invalid digest format", v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{"not-a-digest"}}, "invalid image rootfs diff ID"),
		Entry("invalid digest length", v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{"sha256:abcd"}}, "invalid image rootfs diff ID"),
		Entry("invalid digest encoding", v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.Digest("sha256:" + strings.Repeat("z", 64))}}, "invalid image rootfs diff ID"),
	)

	It("does not compare rootfs diff IDs against stored layer digests", func() {
		data, expectedDigest := test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		image, err := inspect(data, "v0.31.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(image).To(Equal(models.ImageUpgradeImage{Version: "v0.32.0", Digest: expectedDigest}))
	})

	DescribeTable("rejects sparse PAX entries before expanding their logical content", func(version string) {
		filename := filepath.Join("testdata", "image_upgrade", "sparse-pax-"+version+".tar")
		f, err := os.Open(filename)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(f.Close)
		reader := tar.NewReader(f)
		header, err := reader.Next()
		Expect(err).NotTo(HaveOccurred())
		Expect(header.Typeflag).To(Equal(byte(tar.TypeReg)))
		Expect(header.Size).To(Equal(int64(1 << 50)))

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err = inspectImageUpgradeArchive(ctx, filename, "v0.31.0")
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("sparse archive entries are not supported"))
	},
		Entry("GNU PAX 0.1", "0.1"),
		Entry("GNU PAX 1.0", "1.0"),
	)

	DescribeTable("rejects invalid archives", func(kind string) {
		data, _ := test.ImageUpgradeArchive("v0.32.0", "v0.30.0", "")
		switch kind {
		case "not tar":
			data = []byte("not an OCI archive")
		case "missing version":
			data, _ = test.ImageUpgradeArchive("", "", "")
		case "reserved version":
			data, _ = test.ImageUpgradeArchive("..", "", "")
		case "minimum version":
			data, _ = test.ImageUpgradeArchive("v0.32.0", "v0.32.0", "")
		case "architecture":
			data, _ = test.ImageUpgradeArchive("v0.32.0", "", "unsupported")
		case "unsafe path":
			data, _ = test.ImageUpgradeArchive("v0.32.0", "", "", test.TarEntry{Path: "../outside", Content: "bad"})
		case "duplicate":
			data, _ = test.ImageUpgradeArchive("v0.32.0", "", "", test.TarEntry{Path: "index.json", Content: "{}"})
		case "corrupt layer":
			offset := bytes.Index(data, []byte{0x1f, 0x8b, 0x08})
			Expect(offset).To(BeNumerically(">=", 0))
			data[offset+10] ^= 1
		case "missing blob":
			var buffer bytes.Buffer
			reader := tar.NewReader(bytes.NewReader(data))
			writer := tar.NewWriter(&buffer)
			removed := false
			for {
				header, err := reader.Next()
				if err == io.EOF {
					break
				}
				Expect(err).NotTo(HaveOccurred())
				if !removed && strings.HasPrefix(header.Name, "blobs/") {
					removed = true
					continue
				}
				Expect(writer.WriteHeader(header)).To(Succeed())
				_, err = io.Copy(writer, reader)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(writer.Close()).To(Succeed())
			data = buffer.Bytes()
		case "truncated":
			data = data[:100]
		case "oversized metadata":
			data, _ = test.ImageUpgradeArchive(strings.Repeat("v", 1<<20), "", "")
		}
		_, err := inspect(data, "v0.31.0")
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
	}, Entry("not tar", "not tar"), Entry("missing version", "missing version"),
		Entry("reserved version", "reserved version"), Entry("unsupported minimum", "minimum version"),
		Entry("wrong architecture", "architecture"), Entry("unsafe path", "unsafe path"),
		Entry("duplicate metadata", "duplicate"), Entry("corrupt layer", "corrupt layer"),
		Entry("missing blob", "missing blob"), Entry("truncated archive", "truncated"),
		Entry("oversized metadata", "oversized metadata"))

	DescribeTable("enforces the build's minimum upgrade version", func(current, minimum, errorText string) {
		data, _ := test.ImageUpgradeArchive("candidate", minimum, "")
		_, err := inspect(data, current)
		if errorText == "" {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring(errorText))
		}
	},
		Entry("minimum absent", "v0.31.0", "", "missing io.kubev2v.oma.min-upgrade-version"),
		Entry("both versions absent", "", "", "missing io.kubev2v.oma.min-upgrade-version"),
		Entry("production at minimum", "v0.31.0", "v0.31.0", ""),
		Entry("production at minimum patch", "v0.31.5", "v0.31.5", ""),
		Entry("production newer", "v0.31.1", "v0.31.0", ""),
		Entry("production older patch", "v0.31.4", "v0.31.5", "requires at least"),
		Entry("production older", "v0.30.9", "v0.31.0", "requires at least"),
		Entry("production newer minor resets patch", "v0.32.0", "v0.31.99", ""),
		Entry("production newer major resets minor", "v1.0.0", "v0.99.99", ""),
		Entry("production older major with newer minor", "v0.99.99", "v1.0.0", "requires at least"),
		Entry("production numeric ordering", "v0.10.0", "v0.9.0", ""),
		Entry("dev next release", "main-release-0.32-1e77135", "main-release-0.31-212e974", ""),
		Entry("stable next release", "stable-release-0.31-a29d6d3", "stable-release-0.30-722023a", ""),
		Entry("dev older", "main-release-0.30-fffffff", "main-release-0.31-212e974", "requires at least"),
		Entry("stable older", "stable-release-0.29-fffffff", "stable-release-0.30-722023a", "requires at least"),
		Entry("dev at boundary", "main-release-0.31-212e974", "main-release-0.31-212e974", ""),
		Entry("stable at boundary", "stable-release-0.30-722023a", "stable-release-0.30-722023a", ""),
		Entry("long running SHA", "main-release-0.31-212e974abcdef01", "main-release-0.31-212e974", "invalid running appliance version"),
		Entry("long minimum SHA", "main-release-0.31-212e974", "main-release-0.31-212e974abcdef01", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("dev same release different SHA", "main-release-0.31-fffffff", "main-release-0.31-212e974", ""),
		Entry("stable same release different SHA", "stable-release-0.30-0000000", "stable-release-0.30-722023a", ""),
		Entry("dev numeric ordering", "main-release-0.10-aaaaaaa", "main-release-0.9-bbbbbbb", ""),
		Entry("stable major ordering", "stable-release-1.0-aaaaaaa", "stable-release-0.99-bbbbbbb", ""),
		Entry("cross channel", "main-release-0.32-1e77135", "stable-release-0.30-722023a", ""),
		Entry("cross channel reversed", "stable-release-0.32-1e77135", "main-release-0.30-722023a", ""),
		Entry("cross channel equality", "main-release-0.31-1e77135", "stable-release-0.31-722023a", ""),
		Entry("cross channel older minor", "main-release-0.30-1e77135", "stable-release-0.31-722023a", "requires at least"),
		Entry("cross channel newer major resets minor", "main-release-1.0-1e77135", "stable-release-0.99-722023a", ""),
		Entry("dev against production", "main-release-0.32-1e77135", "v0.30.0", ""),
		Entry("dev against production ignores minimum patch", "main-release-0.31-1e77135", "v0.31.5", ""),
		Entry("stable against production ignores minimum patch", "stable-release-0.31-722023a", "v0.31.5", ""),
		Entry("dev against production older minor", "main-release-0.30-1e77135", "v0.31.5", "requires at least"),
		Entry("stable against production older minor", "stable-release-0.30-722023a", "v0.31.5", "requires at least"),
		Entry("dev against production newer major resets minor", "main-release-1.0-1e77135", "v0.99.5", ""),
		Entry("stable against production older major with newer minor", "stable-release-0.99-722023a", "v1.0.0", "requires at least"),
		Entry("production against stable", "v1.0.0", "stable-release-0.30-722023a", ""),
		Entry("production against dev equality", "v0.31.0", "main-release-0.31-1e77135", ""),
		Entry("production against stable equality", "v0.31.0", "stable-release-0.31-722023a", ""),
		Entry("production against dev older minor", "v0.30.99", "main-release-0.31-1e77135", "requires at least"),
		Entry("mixed channel numeric ordering", "main-release-0.10-1e77135", "v0.9.99", ""),
		Entry("mixed channel leading zeros", "main-release-01.00-1e77135", "v0.099.5", ""),
		Entry("local build", "DEV", "main-release-0.31-212e974", "invalid running appliance version"),
		Entry("PR build", "on-pr-212e974", "main-release-0.31-212e974", "invalid running appliance version"),
		Entry("unknown running version", "DEV", "v0.30.0", "invalid running appliance version"),
		Entry("malformed minimum", "v0.31.0", "garbage", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("production leading zero", "v0.31.0", "v0.031.0", ""),
		Entry("production leading zero older", "v0.030.9", "v0.31.0", "requires at least"),
		Entry("branch leading zero", "main-release-0.32-1e77135", "main-release-0.031-212e974", ""),
		Entry("short SHA", "main-release-0.32-1e77135", "main-release-0.31-212e97", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("uppercase SHA", "main-release-0.32-1e77135", "main-release-0.31-212E974", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("empty running version", "", "v0.30.0", "invalid running appliance version"),
		Entry("unknown literal", "unknown", "v0.30.0", "invalid running appliance version"),
		Entry("legacy running version", "v0.0.0", "v0.30.0", "invalid running appliance version"),
		Entry("legacy minimum", "v0.31.0", "v0.0.0", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("PR minimum", "v0.31.0", "on-pr-212e974", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("PR pair", "on-pr-212e974", "on-pr-212e974", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("dev minimum", "v0.31.0", "DEV", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("unknown minimum", "v0.31.0", "unknown", "invalid io.kubev2v.oma.min-upgrade-version"),
		Entry("malformed running version", "garbage", "v0.30.0", "invalid running appliance version"),
		Entry("short running SHA", "main-release-0.31-212e97", "main-release-0.31-212e974", "invalid running appliance version"),
		Entry("uppercase running SHA", "main-release-0.31-212E974", "main-release-0.31-212e974", "invalid running appliance version"),
		Entry("prerelease minimum", "v0.31.0", "v0.30.0-rc.1", "invalid io.kubev2v.oma.min-upgrade-version"),
	)
})

var _ = Describe("Image upgrade layer validation", func() {
	var layer, compressed, zstandard []byte
	BeforeEach(func() {
		compressed = test.BuildTarGz(test.TarEntry{Path: "fixture.txt", Content: "layer payload"})
		reader, err := gzip.NewReader(bytes.NewReader(compressed))
		Expect(err).NotTo(HaveOccurred())
		layer, err = io.ReadAll(reader)
		Expect(err).NotTo(HaveOccurred())
		Expect(reader.Close()).To(Succeed())
		encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		Expect(err).NotTo(HaveOccurred())
		zstandard = encoder.EncodeAll(layer, nil)
		Expect(encoder.Close()).To(Succeed())
	})

	DescribeTable("accepts valid layers with their declared compression", func(mediaType string) {
		data := layer
		switch mediaType {
		case v1.MediaTypeImageLayerGzip:
			data = compressed
		case v1.MediaTypeImageLayerZstd:
			data = zstandard
		}
		rootFS := v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer)}}
		archive, expectedDigest := test.ImageUpgradeArchiveWithLayers("v0.32.0", "v0.30.0", "", rootFS, []test.ImageUpgradeLayer{{Data: data, MediaType: mediaType}})
		filename := filepath.Join(GinkgoT().TempDir(), "image.tar")
		Expect(os.WriteFile(filename, archive, 0o600)).To(Succeed())
		image, err := inspectImageUpgradeArchive(context.Background(), filename, "v0.31.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(image.Digest).To(Equal(expectedDigest))
	},
		Entry("tar", v1.MediaTypeImageLayer),
		Entry("gzip", v1.MediaTypeImageLayerGzip),
		Entry("zstd", v1.MediaTypeImageLayerZstd),
	)

	DescribeTable("rejects malformed layers even when their blob digest matches", func(kind, mediaType string) {
		data := layer
		switch kind {
		case "garbage":
			data = []byte("test layer")
		case "compressed garbage":
			var buffer bytes.Buffer
			writer := gzip.NewWriter(&buffer)
			_, err := writer.Write([]byte("test layer"))
			Expect(err).NotTo(HaveOccurred())
			Expect(writer.Close()).To(Succeed())
			data = buffer.Bytes()
		case "gzip instead of tar", "gzip instead of zstd":
			data = compressed
		case "zstd instead of gzip":
			data = zstandard
		case "truncated tar":
			data = layer[:700]
		case "missing tar terminator":
			data = layer[:len(layer)-1024]
		case "partial tar terminator":
			data = layer[:len(layer)-512]
		case "truncated gzip":
			data = compressed[:len(compressed)-4]
		case "bad gzip checksum":
			data = bytes.Clone(compressed)
			data[len(data)-8] ^= 1
		case "truncated zstd":
			data = zstandard[:len(zstandard)-2]
		case "bad zstd checksum":
			data = bytes.Clone(zstandard)
			data[len(data)-1] ^= 1
		case "trailing garbage":
			data = append(bytes.Clone(layer), []byte("garbage")...)
		case "sparse PAX 0.1", "sparse PAX 1.0":
			version := "0.1"
			if kind == "sparse PAX 1.0" {
				version = "1.0"
			}
			var err error
			data, err = os.ReadFile(filepath.Join("testdata", "image_upgrade", "sparse-pax-"+version+".tar"))
			Expect(err).NotTo(HaveOccurred())
		}
		rootFS := v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer)}}
		archive, _ := test.ImageUpgradeArchiveWithLayers("v0.32.0", "v0.30.0", "", rootFS, []test.ImageUpgradeLayer{{Data: data, MediaType: mediaType}})
		filename := filepath.Join(GinkgoT().TempDir(), "image.tar")
		Expect(os.WriteFile(filename, archive, 0o600)).To(Succeed())
		_, err := inspectImageUpgradeArchive(context.Background(), filename, "v0.31.0")
		Expect(srvErrors.IsInvalidImageUpgradeImageError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("layer"))
	},
		Entry("non-tar bytes", "garbage", v1.MediaTypeImageLayer),
		Entry("non-gzip bytes", "garbage", v1.MediaTypeImageLayerGzip),
		Entry("non-zstd bytes", "garbage", v1.MediaTypeImageLayerZstd),
		Entry("gzip containing non-tar bytes", "compressed garbage", v1.MediaTypeImageLayerGzip),
		Entry("tar declared as gzip", "tar instead of gzip", v1.MediaTypeImageLayerGzip),
		Entry("gzip declared as tar", "gzip instead of tar", v1.MediaTypeImageLayer),
		Entry("gzip declared as zstd", "gzip instead of zstd", v1.MediaTypeImageLayerZstd),
		Entry("zstd declared as gzip", "zstd instead of gzip", v1.MediaTypeImageLayerGzip),
		Entry("truncated tar", "truncated tar", v1.MediaTypeImageLayer),
		Entry("missing tar terminator", "missing tar terminator", v1.MediaTypeImageLayer),
		Entry("partial tar terminator", "partial tar terminator", v1.MediaTypeImageLayer),
		Entry("truncated gzip trailer", "truncated gzip", v1.MediaTypeImageLayerGzip),
		Entry("bad gzip checksum", "bad gzip checksum", v1.MediaTypeImageLayerGzip),
		Entry("truncated zstd trailer", "truncated zstd", v1.MediaTypeImageLayerZstd),
		Entry("bad zstd checksum", "bad zstd checksum", v1.MediaTypeImageLayerZstd),
		Entry("trailing garbage", "trailing garbage", v1.MediaTypeImageLayer),
		Entry("sparse PAX 0.1", "sparse PAX 0.1", v1.MediaTypeImageLayer),
		Entry("sparse PAX 1.0", "sparse PAX 1.0", v1.MediaTypeImageLayer),
	)

	DescribeTable("bounds expanded bytes across layers", func(mediaType string) {
		data := layer
		switch mediaType {
		case v1.MediaTypeImageLayerGzip:
			data = compressed
		case v1.MediaTypeImageLayerZstd:
			data = zstandard
		}
		readers := []io.Reader{bytes.NewReader(data), bytes.NewReader(data)}
		err := validateImageUpgradeLayers(context.Background(), readers, mediaType, int64(2*len(layer)-1), 2)
		Expect(err).To(MatchError(ContainSubstring("exceeds size limit")))
		readers = []io.Reader{bytes.NewReader(data), bytes.NewReader(data)}
		Expect(validateImageUpgradeLayers(context.Background(), readers, mediaType, int64(2*len(layer)), 2)).To(Succeed())
	},
		Entry("tar", v1.MediaTypeImageLayer),
		Entry("gzip", v1.MediaTypeImageLayerGzip),
		Entry("zstd", v1.MediaTypeImageLayerZstd),
	)

	It("bounds entries across layers", func() {
		readers := []io.Reader{bytes.NewReader(layer), bytes.NewReader(layer)}
		err := validateImageUpgradeLayers(context.Background(), readers, v1.MediaTypeImageLayer, int64(2*len(layer)), 1)
		Expect(err).To(MatchError(ContainSubstring("too many layer entries")))
	})

	It("rejects oversized zstd windows before decoding their contents", func() {
		encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithSingleSegment(false))
		Expect(err).NotTo(HaveOccurred())
		data := encoder.EncodeAll(layer, nil)
		Expect(encoder.Close()).To(Succeed())
		// Advertise a 128 MiB window without allocating a large fixture.
		data[5] = (27 - 10) << 3
		var header zstd.Header
		Expect(header.Decode(data)).To(Succeed())
		Expect(header.SingleSegment).To(BeFalse())
		Expect(header.WindowSize).To(Equal(uint64(128 << 20)))
		err = validateImageUpgradeLayers(context.Background(), []io.Reader{bytes.NewReader(data)}, v1.MediaTypeImageLayerZstd, int64(len(layer)), 1)
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("stops reading a layer when cancelled", func(mediaType string) {
		data := layer
		switch mediaType {
		case v1.MediaTypeImageLayerGzip:
			data = compressed
		case v1.MediaTypeImageLayerZstd:
			data = zstandard
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reader := &cancellingImageUpgradeLayerReader{reader: bytes.NewReader(data), cancel: cancel}
		err := validateImageUpgradeLayers(ctx, []io.Reader{reader}, mediaType, int64(len(layer)), 1)
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
	},
		Entry("tar", v1.MediaTypeImageLayer),
		Entry("gzip", v1.MediaTypeImageLayerGzip),
		Entry("zstd", v1.MediaTypeImageLayerZstd),
	)

	It("accepts filesystem links and device entries", func() {
		var buffer bytes.Buffer
		writer := tar.NewWriter(&buffer)
		for _, header := range []*tar.Header{
			{Name: "directory/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "file", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "symlink", Typeflag: tar.TypeSymlink, Linkname: "/file"},
			{Name: "hardlink", Typeflag: tar.TypeLink, Linkname: "file"},
			{Name: "character", Typeflag: tar.TypeChar},
			{Name: "block", Typeflag: tar.TypeBlock},
			{Name: "fifo", Typeflag: tar.TypeFifo},
		} {
			Expect(writer.WriteHeader(header)).To(Succeed())
		}
		Expect(writer.Close()).To(Succeed())
		err := validateImageUpgradeLayers(context.Background(), []io.Reader{bytes.NewReader(buffer.Bytes())}, v1.MediaTypeImageLayer, int64(buffer.Len()), 7)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("ImageUpgradeService connected downloads", func() {
	var (
		dir       string
		s         *ImageUpgradeService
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
		s, err = NewImageUpgradeService(dir, "v0.31.0", func(context.Context) (models.AgentMode, error) {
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

func validateImageUpgradeLayers(ctx context.Context, layers []io.Reader, mediaType string, maxBytes int64, maxEntries int) error {
	budget := imageUpgradeLayerBudget{bytes: maxBytes, entries: maxEntries}
	for _, layer := range layers {
		if err := validateImageUpgradeLayer(ctx, layer, mediaType, &budget); err != nil {
			return err
		}
	}
	return nil
}

type cancellingImageUpgradeLayerReader struct {
	reader io.Reader
	cancel context.CancelFunc
}

func (r *cancellingImageUpgradeLayerReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.cancel()
	return n, err
}
