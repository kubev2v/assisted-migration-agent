package services

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/pkg/console"
	srvErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
)

const MaxImageUpgradeImageSize int64 = 3 << 30

// imageUpgradeDownloadTimeout bounds a stalled download so it cannot hold the upgrade lock forever.
const imageUpgradeDownloadTimeout = 2 * time.Hour

// imageUpgradeCheckTimeout bounds one image upgrade status request to the console.
const imageUpgradeCheckTimeout = 30 * time.Second

// imageUpgradeRefreshInterval spaces successful console checks from the report cycle; the
// served image only changes when the planner is redeployed.
const imageUpgradeRefreshInterval = 3 * time.Hour

type ImageUpgradeService struct {
	dataFolder string
	version    string
	mode       func(context.Context) (models.AgentMode, error)
	console    *console.Client
	sourceID   uuid.UUID
	sem        chan struct{}
	// mu protects the status fields below as one snapshot; it is never held across calls.
	mu        sync.Mutex
	state     string
	lastError *string
	// latestAnswer, imageURL and checkedAt are the console's last successful answer,
	// its download URL, and when they arrived.
	latestAnswer *models.ImageUpgradeLatest
	imageURL     *string
	checkedAt    time.Time
	freeSpace    func(string) (uint64, error)
	ctx          context.Context
	cancel       context.CancelFunc
}

func NewImageUpgradeService(dataFolder, version string, mode func(context.Context) (models.AgentMode, error)) (*ImageUpgradeService, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &ImageUpgradeService{dataFolder: dataFolder, version: version, mode: mode,
		sem: make(chan struct{}, 1), state: "idle", ctx: ctx, cancel: cancel,
		freeSpace: func(path string) (uint64, error) {
			var stat unix.Statfs_t
			err := unix.Statfs(path, &stat)
			if err != nil {
				return 0, err
			}
			return stat.Bavail * uint64(stat.Bsize), nil
		},
	}
	staging := filepath.Join(dataFolder, "updates", ".staging")
	entries, err := os.ReadDir(staging)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		cancel()
		return nil, err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".part") {
			continue
		}
		err = os.Remove(filepath.Join(staging, entry.Name()))
		if err != nil {
			cancel()
			return nil, fmt.Errorf("cleaning partial upload: %w", err)
		}
	}
	return s, nil
}

// WithConsole enables connected-mode upgrades through the planner's agent API.
func (s *ImageUpgradeService) WithConsole(client *console.Client, sourceID uuid.UUID) {
	s.console, s.sourceID = client, sourceID
}

func (s *ImageUpgradeService) Upload(ctx context.Context, r io.Reader) (image models.ImageUpgradeImage, err error) {
	err = s.ctx.Err()
	if err != nil {
		return image, err
	}
	// Serialize uploads only; host upgrade execution is independent of this service.
	select {
	case s.sem <- struct{}{}:
	default:
		return image, srvErrors.NewImageUpgradeInProgressError()
	}
	defer func() { <-s.sem }()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	defer func() { stop(); cancel() }()
	mode, err := s.mode(ctx)
	if err != nil {
		return image, err
	}
	if mode != models.AgentModeDisconnected {
		return image, srvErrors.NewModeConflictError("image upload requires disconnected mode")
	}
	err = ctx.Err()
	if err != nil {
		return image, err
	}
	err = s.checkPending()
	if err != nil {
		return image, err
	}
	s.setState("uploading")
	return s.stage(ctx, r)
}

// Refresh asks the planner whether a newer appliance image is available and keeps the
// answer for Status. The console report cycle calls it on every tick; a successful check
// starts the imageUpgradeRefreshInterval wait, a failed one retries on the next tick.
// It never fails the cycle: a console 4xx there stops reporting altogether.
func (s *ImageUpgradeService) Refresh(ctx context.Context) {
	s.mu.Lock()
	due := time.Since(s.checkedAt) >= imageUpgradeRefreshInterval
	s.mu.Unlock()

	if !due {
		return
	}

	// Stop() must be able to cancel an in-flight check; Refresh holds no semaphore.
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	defer func() { stop(); cancel() }()

	answer, imageURL, err := s.plannerStatus(ctx)
	if err != nil {
		zap.S().Named("image_upgrade").Warnw("checking for image upgrade", "error", err)
		return
	}

	s.mu.Lock()
	s.latestAnswer, s.imageURL, s.checkedAt = &answer, imageURL, time.Now()
	s.mu.Unlock()
}

// StartDownload downloads the image the last check offered and stages it in the
// background. Progress is reported by Status.
func (s *ImageUpgradeService) StartDownload(ctx context.Context) error {
	err := s.ctx.Err()
	if err != nil {
		return err
	}

	// Serialize with uploads and other downloads; only the transfer runs in the background.
	select {
	case s.sem <- struct{}{}:
	default:
		return srvErrors.NewImageUpgradeInProgressError()
	}
	started := false
	defer func() {
		if !started {
			<-s.sem
		}
	}()

	if err := s.checkPending(); err != nil {
		return err
	}

	// The report cycle cached the answer and URL at most imageUpgradeRefreshInterval ago,
	// inside the URL's validity. A long planner outage can outlive the URL; the download
	// then fails and the user retries once the cycle has a fresh one.
	s.mu.Lock()
	answer, imageURL := s.latestAnswer, s.imageURL
	s.mu.Unlock()

	if answer == nil {
		return srvErrors.NewImageUpgradeConsoleError(errors.New("image upgrade status is not available yet"))
	}
	if !answer.UpdateAvailable {
		return srvErrors.NewNoImageUpgradeError("no image upgrade available")
	}
	if answer.MeetsMinimumVersion != nil && !*answer.MeetsMinimumVersion {
		reason := "in-place image upgrade not supported"
		if answer.Reason != nil {
			reason += ": " + *answer.Reason
		}
		return srvErrors.NewNoImageUpgradeError(reason)
	}
	if imageURL == nil {
		return srvErrors.NewImageUpgradeConsoleError(errors.New("image is not yet available"))
	}

	// The transfer outlives the request, so it is bound to the service lifetime instead.
	downloadCtx, cancel := context.WithTimeout(s.ctx, imageUpgradeDownloadTimeout)
	body, err := s.console.DownloadImage(downloadCtx, *imageURL)
	if err != nil {
		cancel()
		return srvErrors.NewImageUpgradeConsoleError(err)
	}

	s.setState("downloading")
	started = true
	go func() {
		defer func() { <-s.sem }()
		defer cancel()
		defer func() { _ = body.Close() }()

		_, err := s.stage(downloadCtx, body)
		if err != nil {
			zap.S().Named("image_upgrade").Errorw("staging downloaded image", "error", err)
		}
	}()
	return nil
}

// plannerStatus asks the planner what it serves. Mode gating belongs to the callers: the
// report cycle only runs connected, and the handler checks the mode for user downloads.
func (s *ImageUpgradeService) plannerStatus(ctx context.Context) (models.ImageUpgradeLatest, *string, error) {
	// The planner client has no timeout, so bound every check.
	ctx, cancel := context.WithTimeout(ctx, imageUpgradeCheckTimeout)
	defer cancel()

	status, err := s.console.GetImageUpgradeStatus(ctx, s.sourceID)
	if err != nil {
		return models.ImageUpgradeLatest{}, nil, srvErrors.NewImageUpgradeConsoleError(err)
	}
	latest := models.ImageUpgradeLatest{
		UpdateAvailable: status.UpdateAvailable != nil && *status.UpdateAvailable,
		LatestVersion:   status.LatestVersion,
	}
	// The console only says whether the appliance meets the served image's minimum
	// version when it offers an update; otherwise the field stays unset.
	var imageURL *string
	if image := status.ApplianceImage; image != nil {
		latest.MeetsMinimumVersion = image.Supported
		latest.Reason = image.Reason
		imageURL = image.ImageUrl
	}
	return latest, imageURL, nil
}

// checkPending rejects new images while the host still holds a published archive.
func (s *ImageUpgradeService) checkPending() error {
	entries, err := os.ReadDir(filepath.Join(s.dataFolder, "updates"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("checking pending image upgrade: %w", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tar") {
			return srvErrors.NewImageUpgradeInProgressError()
		}
	}
	return nil
}

func (s *ImageUpgradeService) setState(state string) {
	s.mu.Lock()
	s.state, s.lastError = state, nil
	s.mu.Unlock()
}

// stage writes r to staging, validates it and publishes it for the host.
// The caller holds sem and has set the activity state.
func (s *ImageUpgradeService) stage(ctx context.Context, r io.Reader) (image models.ImageUpgradeImage, err error) {
	updates := filepath.Join(s.dataFolder, "updates")
	defer func() {
		if errors.Is(err, syscall.ENOSPC) {
			err = srvErrors.NewImageUpgradeInsufficientStorageError()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.state = "idle"
		if err != nil {
			message := err.Error()
			s.lastError = &message
		}
	}()

	staging := filepath.Join(updates, ".staging")
	err = os.MkdirAll(staging, 0o750)
	if err != nil {
		return image, err
	}

	available, err := s.freeSpace(s.dataFolder)
	if err != nil {
		return image, err
	}

	id := uuid.NewString()
	part := filepath.Join(staging, id+".part")
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return image, err
	}
	defer func() { _ = f.Close(); _ = os.Remove(part) }()
	w := &imageUpgradeStorageWriter{file: f, service: s, available: available}
	_, err = io.Copy(w, imageUpgradeContextReader{ctx: ctx, r: io.LimitReader(r, MaxImageUpgradeImageSize+1)})
	if err != nil {
		return image, err
	}
	err = f.Sync()
	if err != nil {
		return image, err
	}
	err = f.Close()
	if err != nil {
		return image, err
	}
	s.mu.Lock()
	s.state = "validating"
	s.mu.Unlock()
	image, err = inspectImageUpgradeArchive(ctx, part, s.version)
	if err != nil {
		return image, err
	}
	err = ctx.Err()
	if err != nil {
		return image, err
	}
	target := filepath.Join(updates, id+".tar")
	_, err = os.Lstat(target)
	if err == nil {
		return image, srvErrors.NewImageUpgradeInProgressError()
	}
	if !os.IsNotExist(err) {
		return image, err
	}
	err = os.Rename(part, target)
	if err != nil {
		return image, fmt.Errorf("publishing upgrade image: %w", err)
	}
	// Publication cannot be undone: the host may consume the archive immediately.
	for _, dir := range []string{updates, staging} {
		err = syncImageUpgradeDirectory(dir)
		if err != nil {
			zap.S().Errorw("syncing uploaded image", "directory", dir, "error", err)
		}
	}
	return image, nil
}

func (s *ImageUpgradeService) Status(ctx context.Context) (models.ImageUpgradeStatus, error) {
	err := ctx.Err()
	if err != nil {
		return models.ImageUpgradeStatus{}, err
	}
	s.mu.Lock()
	status := models.ImageUpgradeStatus{CurrentVersion: s.version, Upload: models.ImageUploadStatus{State: s.state}}
	if s.lastError != nil {
		message := *s.lastError
		status.Upload.LastError = &message
	}
	latest := s.latestAnswer
	s.mu.Unlock()
	// The cached answer is stale once disconnected; a mode read error just hides it.
	if mode, err := s.mode(ctx); err == nil && mode == models.AgentModeConnected && latest != nil {
		answer := *latest
		status.Latest = &answer
	}
	f, err := os.Open(filepath.Join(s.dataFolder, "updates", "status.json"))
	if os.IsNotExist(err) {
		return status, nil
	}
	if err != nil {
		return status, fmt.Errorf("reading host image upgrade result: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxImageUpgradeMetadata+1))
	if err != nil {
		return status, err
	}
	if len(data) > maxImageUpgradeMetadata {
		return status, fmt.Errorf("host image upgrade result exceeds size limit")
	}
	var result models.ImageUpgradeResult
	err = json.Unmarshal(data, &result)
	if err != nil {
		return status, fmt.Errorf("reading host image upgrade result: %w", err)
	}
	if result.File == "" || result.Time.IsZero() {
		return status, fmt.Errorf("invalid host image upgrade result: missing file or time")
	}
	switch result.Result {
	case "applied", "rolled-back", "failed", "unchanged":
	default:
		return status, fmt.Errorf("invalid host image upgrade result: unknown result")
	}
	status.Upgrade = &result
	return status, nil
}

func (s *ImageUpgradeService) Stop() {
	s.cancel()
	s.sem <- struct{}{}
	<-s.sem
}

type imageUpgradeStorageWriter struct {
	file      io.Writer
	service   *ImageUpgradeService
	available uint64
	written   int64
}

func (w *imageUpgradeStorageWriter) Write(p []byte) (int, error) {
	next := w.written + int64(len(p))
	if next > MaxImageUpgradeImageSize {
		return 0, srvErrors.NewImageUpgradePayloadTooLargeError()
	}
	if uint64(next) > w.available/3 {
		return 0, srvErrors.NewImageUpgradeInsufficientStorageError()
	}
	free, err := w.service.freeSpace(w.service.dataFolder)
	if err != nil {
		return 0, err
	}
	if free < uint64(len(p))+2*uint64(next) {
		return 0, srvErrors.NewImageUpgradeInsufficientStorageError()
	}
	n, err := w.file.Write(p)
	w.written += int64(n)
	return n, err
}

func syncImageUpgradeDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

const (
	maxImageUpgradeMetadata  = 1 << 20
	maxImageUpgradeEntries   = 10000
	minimumImageUpgradeLabel = "io.kubev2v.oma.min-upgrade-version"
)

var (
	imageUpgradeDigestPattern           = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	unsafeImageUpgradeVersionCharacters = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

type imageUpgradeArchiveEntry struct {
	offset int64
	size   int64
	digest string
}

type imageUpgradeCountingReader struct {
	r io.Reader
	n int64
}

func (r *imageUpgradeCountingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

type imageUpgradeContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r imageUpgradeContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func inspectImageUpgradeArchive(ctx context.Context, filename, currentVersion string) (models.ImageUpgradeImage, error) {
	return inspectImageUpgradeArchiveForPlatform(ctx, filename, currentVersion, runtime.GOARCH)
}

func inspectImageUpgradeArchiveForPlatform(ctx context.Context, filename, currentVersion, architecture string) (models.ImageUpgradeImage, error) {
	invalid := func(message string) (models.ImageUpgradeImage, error) {
		return models.ImageUpgradeImage{}, srvErrors.NewInvalidImageUpgradeImageError(message)
	}

	f, err := os.Open(filename)
	if err != nil {
		return models.ImageUpgradeImage{}, err
	}
	defer func() { _ = f.Close() }()

	counter := &imageUpgradeCountingReader{r: imageUpgradeContextReader{ctx: ctx, r: f}}
	tr := tar.NewReader(counter)
	entries := make(map[string]imageUpgradeArchiveEntry)

	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return models.ImageUpgradeImage{}, ctx.Err()
			}
			return invalid("invalid OCI archive: " + err.Error())
		}

		if count >= maxImageUpgradeEntries {
			return invalid("too many archive entries")
		}

		// Sparse entries cannot be read back using physical file offsets.
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return invalid("sparse archive entries are not supported")
			}
		}

		name := strings.TrimSuffix(h.Name, "/")
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if name == "" || path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
			return invalid("unsafe archive path")
		}
		if _, exists := entries[name]; exists {
			return invalid("duplicate archive entry: " + name)
		}
		if h.Typeflag == tar.TypeDir {
			entries[name] = imageUpgradeArchiveEntry{size: -1}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return invalid("unsupported archive entry type")
		}

		entry := imageUpgradeArchiveEntry{offset: counter.n, size: h.Size}
		hash := sha256.New()
		if _, err := io.Copy(hash, imageUpgradeContextReader{ctx: ctx, r: tr}); err != nil {
			if ctx.Err() != nil {
				return models.ImageUpgradeImage{}, ctx.Err()
			}
			return invalid("cannot read archive entry: " + err.Error())
		}
		entry.digest = "sha256:" + hex.EncodeToString(hash.Sum(nil))
		if strings.HasPrefix(name, "blobs/") && name != "blobs/sha256/"+strings.TrimPrefix(entry.digest, "sha256:") {
			return invalid("blob content digest mismatch")
		}
		entries[name] = entry
	}

	readJSON := func(name string, target any) error {
		entry, exists := entries[name]
		if !exists || entry.size < 0 || entry.size > maxImageUpgradeMetadata {
			return fmt.Errorf("missing or oversized OCI metadata: %s", name)
		}
		decoder := json.NewDecoder(io.NewSectionReader(f, entry.offset, entry.size))
		if err := decoder.Decode(target); err != nil {
			return err
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return fmt.Errorf("trailing OCI metadata: %s", name)
		}
		return nil
	}

	var layout v1.ImageLayout
	if err := readJSON("oci-layout", &layout); err != nil || layout.Version != "1.0.0" {
		return invalid("missing or invalid OCI layout")
	}

	var index v1.Index
	if err := readJSON("index.json", &index); err != nil || index.SchemaVersion != 2 || len(index.Manifests) != 1 {
		return invalid("OCI archive must contain exactly one image manifest")
	}
	manifestDescriptor := index.Manifests[0]
	if manifestDescriptor.MediaType != v1.MediaTypeImageManifest {
		return invalid("unsupported image manifest type")
	}

	checkDescriptor := func(d v1.Descriptor) (string, error) {
		digest := d.Digest.String()
		if !imageUpgradeDigestPattern.MatchString(digest) {
			return "", fmt.Errorf("unsupported OCI digest")
		}
		name := "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
		entry, exists := entries[name]
		if !exists || entry.size < 0 || entry.size != d.Size || entry.digest != digest {
			return "", fmt.Errorf("missing or invalid referenced blob: %s", digest)
		}
		return name, nil
	}

	manifestName, err := checkDescriptor(manifestDescriptor)
	if err != nil {
		return invalid(err.Error())
	}

	var manifest v1.Manifest
	if err := readJSON(manifestName, &manifest); err != nil || manifest.SchemaVersion != 2 || manifest.Config.MediaType != v1.MediaTypeImageConfig {
		return invalid("invalid OCI manifest")
	}

	configName, err := checkDescriptor(manifest.Config)
	if err != nil {
		return invalid(err.Error())
	}

	for _, layer := range manifest.Layers {
		switch layer.MediaType {
		case v1.MediaTypeImageLayer, v1.MediaTypeImageLayerGzip, v1.MediaTypeImageLayerZstd:
		default:
			return invalid("unsupported OCI layer media type")
		}
		if _, err := checkDescriptor(layer); err != nil {
			return invalid(err.Error())
		}
	}

	var image v1.Image
	if err := readJSON(configName, &image); err != nil {
		return invalid("invalid OCI image configuration")
	}
	if image.RootFS.Type != "layers" {
		return invalid("unsupported image rootfs type")
	}
	if image.RootFS.DiffIDs == nil {
		return invalid("missing image rootfs diff IDs")
	}
	if len(image.RootFS.DiffIDs) != len(manifest.Layers) {
		return invalid("image rootfs diff ID count does not match layer count")
	}
	for _, diffID := range image.RootFS.DiffIDs {
		err = diffID.Validate()
		if err != nil {
			return invalid("invalid image rootfs diff ID: " + err.Error())
		}
	}

	if image.OS != "linux" || image.Architecture != architecture {
		return invalid("image platform does not match the appliance")
	}
	if p := manifestDescriptor.Platform; p != nil && (p.OS != image.OS || p.Architecture != image.Architecture) {
		return invalid("inconsistent image platform")
	}

	version := image.Config.Labels[v1.AnnotationVersion]
	safeVersion := unsafeImageUpgradeVersionCharacters.ReplaceAllString(version, "")
	if safeVersion == "" || safeVersion == "." || safeVersion == ".." || len(safeVersion) > 200 {
		return invalid("missing or invalid image version label")
	}
	if err := checkMinimumImageUpgradeVersion(currentVersion, image.Config.Labels[minimumImageUpgradeLabel]); err != nil {
		return invalid(err.Error())
	}

	budget := imageUpgradeLayerBudget{bytes: maxImageUpgradeLayerBytes, entries: maxImageUpgradeLayerEntries}
	for _, layer := range manifest.Layers {
		name := "blobs/sha256/" + strings.TrimPrefix(layer.Digest.String(), "sha256:")
		entry := entries[name]
		err = validateImageUpgradeLayer(ctx, io.NewSectionReader(f, entry.offset, entry.size), layer.MediaType, &budget)
		if err != nil {
			if ctx.Err() != nil {
				return models.ImageUpgradeImage{}, ctx.Err()
			}
			return invalid(err.Error())
		}
	}

	return models.ImageUpgradeImage{Version: version, Digest: manifestDescriptor.Digest.String()}, nil
}

const (
	maxImageUpgradeLayerBytes   int64 = 16 << 30
	maxImageUpgradeLayerEntries       = 1000000
	maxImageUpgradeZstdWindow         = 64 << 20
)

type imageUpgradeLayerBudget struct {
	bytes   int64
	entries int
}

func validateImageUpgradeLayer(ctx context.Context, source io.Reader, mediaType string, budget *imageUpgradeLayerBudget) error {
	var reader io.Reader = imageUpgradeContextReader{ctx: ctx, r: source}
	switch mediaType {
	case v1.MediaTypeImageLayer:
	case v1.MediaTypeImageLayerGzip:
		decoder, err := gzip.NewReader(reader)
		if err != nil {
			return fmt.Errorf("invalid gzip layer: %w", err)
		}
		defer func() { _ = decoder.Close() }()
		reader = decoder
	case v1.MediaTypeImageLayerZstd:
		decoder, err := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(maxImageUpgradeZstdWindow))
		if err != nil {
			return fmt.Errorf("invalid zstd layer: %w", err)
		}
		defer decoder.Close()
		reader = decoder
	default:
		return fmt.Errorf("unsupported OCI layer media type")
	}

	limited := &io.LimitedReader{R: imageUpgradeContextReader{ctx: ctx, r: reader}, N: budget.bytes + 1}
	counter := &imageUpgradeCountingReader{r: limited}
	tr := tar.NewReader(counter)
	for {
		before := counter.n
		header, err := tr.Next()
		if limited.N == 0 {
			return fmt.Errorf("expanded layer data exceeds size limit")
		}
		if err == io.EOF {
			if counter.n-before < 1024 {
				return fmt.Errorf("layer tar is missing end-of-archive blocks")
			}
			break
		}
		if err != nil {
			return fmt.Errorf("invalid layer tar: %w", err)
		}
		if budget.entries == 0 {
			return fmt.Errorf("too many layer entries")
		}
		budget.entries--
		if header.Typeflag == tar.TypeGNUSparse {
			return fmt.Errorf("sparse layer entries are not supported")
		}
		for key := range header.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return fmt.Errorf("sparse layer entries are not supported")
			}
		}
		if header.Size > limited.N-1 {
			return fmt.Errorf("expanded layer data exceeds size limit")
		}
		_, err = io.Copy(io.Discard, imageUpgradeContextReader{ctx: ctx, r: tr})
		if limited.N == 0 {
			return fmt.Errorf("expanded layer data exceeds size limit")
		}
		if err != nil {
			return fmt.Errorf("invalid layer contents: %w", err)
		}
	}

	// Read through compression trailers so truncated streams and bad checksums fail.
	var buffer [32 << 10]byte
	for {
		n, err := limited.Read(buffer[:])
		if limited.N == 0 {
			return fmt.Errorf("expanded layer data exceeds size limit")
		}
		for _, b := range buffer[:n] {
			if b != 0 {
				return fmt.Errorf("unexpected data after layer tar")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid layer compression stream: %w", err)
		}
	}
	budget.bytes = limited.N - 1
	return nil
}

var (
	productionImageUpgradeVersion = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	branchImageUpgradeVersion     = regexp.MustCompile(`^(main|stable)-release-([0-9]+)\.([0-9]+)-([0-9a-f]{7})$`)
)

// Unlike the planner's availability check, upload validation must establish
// compatibility before handing the image to the host updater.
func checkMinimumImageUpgradeVersion(current, minimum string) error {
	if minimum == "" {
		return fmt.Errorf("missing %s label", minimumImageUpgradeLabel)
	}

	minimumChannel, minimumVersion, valid := parseImageUpgradeVersion(minimum)
	if !valid {
		return fmt.Errorf("invalid %s label: %q", minimumImageUpgradeLabel, minimum)
	}

	currentChannel, currentVersion, valid := parseImageUpgradeVersion(current)
	if !valid {
		return fmt.Errorf("invalid running appliance version: %q", current)
	}

	if currentChannel != "production" || minimumChannel != "production" {
		currentVersion = semver.MajorMinor(currentVersion)
		minimumVersion = semver.MajorMinor(minimumVersion)
	}

	if semver.Compare(currentVersion, minimumVersion) < 0 {
		return fmt.Errorf("image requires at least %s; running version is %s", minimum, current)
	}

	return nil
}

func parseImageUpgradeVersion(value string) (channel, version string, valid bool) {
	if value == "v0.0.0" {
		return "", "", false
	}

	parts := productionImageUpgradeVersion.FindStringSubmatch(value)
	if parts != nil {
		channel = "production"
		parts = parts[1:]
	} else {
		parts = branchImageUpgradeVersion.FindStringSubmatch(value)
		if parts == nil {
			return "", "", false
		}

		channel = parts[1]
		parts = []string{parts[2], parts[3], "0"}
	}

	// Match the planner's numeric parsing, including leading zeros, while
	// passing canonical components to semver. Branch SHAs do not affect order.
	for i, part := range parts {
		parts[i] = strings.TrimLeft(part, "0")
		if parts[i] == "" {
			parts[i] = "0"
		}
	}

	return channel, "v" + strings.Join(parts, "."), true
}
