package tuf

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/foundriesio/fioconfig/sotatoml"
	"github.com/foundriesio/fioconfig/transport"
	"github.com/go-logr/logr"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"
	"github.com/theupdateframework/go-tuf/v2/metadata/trustedmetadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/updater"
)

const (
	defaultStorageDir = "/var/sota"
	defaultServer     = "https://ota-lite.foundries.io:8443"
	rootMaxLength     = 512000 // go-tuf's default
)

// provisionedRootDir is where an image may ship its initial root metadata, as <device type>/<N>.root.json
var provisionedRootDir = "/usr/lib/sota/tuf"

func init() {
	// go-tuf logs every step at info level: keep it at debug, where it does not crowd the caller's output
	metadata.SetLogger(logr.FromSlogHandler(debugHandler{}))
}

type FioFetcher struct {
	client  *http.Client
	tag     string
	repoUrl string
}

type FioTuf struct {
	config     *sotatoml.AppConfig
	client     *http.Client
	fioUpdater *updater.Updater
}

// NewFioTuf creates a TUF client for the repository of the device gateway in config. Without local or
// provisioned root metadata, it fetches the initial root from the repository and trusts it on first use: the
// device gateway is reached over mutual TLS, with the CA the device got when it registered.
func NewFioTuf(config *sotatoml.AppConfig, client *http.Client) (*FioTuf, error) {
	up, err := newFioUpdater(config, client, "", false)
	if err != nil {
		return nil, err
	}

	ret := FioTuf{
		config:     config,
		client:     client,
		fioUpdater: up,
	}

	return &ret, nil
}

func (fiotuf *FioTuf) RefreshTuf(localRepoPath string) error {
	up, err := newFioUpdater(fiotuf.config, fiotuf.client, localRepoPath, false)
	if err != nil {
		return err
	}
	fiotuf.fioUpdater = up

	// try to build the top-level metadata
	if err = up.Refresh(); err != nil {
		return fmt.Errorf("failed to refresh trusted metadata: %w", err)
	}
	slog.Debug("TUF refresh successful")
	return nil
}

// LoadLocal loads the metadata saved by the last refresh, without contacting the repository. It fails with an
// error wrapping os.ErrNotExist if no refresh saved any, and with another error if the metadata is invalid or
// expired.
func (fiotuf *FioTuf) LoadLocal() error {
	up, err := newFioUpdater(fiotuf.config, fiotuf.client, "", true)
	if err != nil {
		return err
	}
	if err = up.Refresh(); err != nil {
		return fmt.Errorf("failed to load local trusted metadata: %w", err)
	}
	fiotuf.fioUpdater = up
	return nil
}

// GetTargets returns the targets of the trusted metadata, or nil if neither RefreshTuf nor LoadLocal loaded any.
func (fiotuf *FioTuf) GetTargets() map[string]*metadata.TargetFiles {
	if targets := fiotuf.fioUpdater.GetTrustedMetadataSet().Targets[metadata.TARGETS]; targets != nil {
		return targets.Signed.Targets
	}
	return nil
}

func (fiotuf *FioTuf) GetRoot() *metadata.Metadata[metadata.RootType] {
	return fiotuf.fioUpdater.GetTrustedMetadataSet().Root
}

// DownloadFile downloads a file from urlPath, errors out if it failed,
// its length is larger than maxLength or the timeout is reached.
func (d *FioFetcher) DownloadFile(urlPath string, maxLength int64, timeout time.Duration) ([]byte, error) {
	if strings.HasPrefix(urlPath, "file://") {
		return readLocalFile(urlPath[len("file://"):])
	} else {
		return readRemoteFile(d, urlPath, maxLength)
	}
}

func readLocalFile(filePath string) ([]byte, error) {
	slog.Debug("Reading local file", "path", filePath)
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, &metadata.ErrDownloadHTTP{StatusCode: 404, URL: "file://" + filePath}
	}
	return data, nil
}

func readRemoteFile(d *FioFetcher, urlPath string, maxLength int64) ([]byte, error) {
	slog.Debug("Fetching remote file", "url", urlPath)
	headers := make(map[string]string)
	headers["x-ats-tags"] = d.tag
	res, err := transport.HttpGet(d.client, urlPath, headers)

	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, &metadata.ErrDownloadHTTP{StatusCode: res.StatusCode, URL: urlPath}
	}

	var length int64
	// Get content length from header (might not be accurate, -1 or not set).
	if header := res.Header.Get("Content-Length"); header != "" {
		length, err = strconv.ParseInt(header, 10, 0)
		if err != nil {
			return nil, err
		}
		// Error if the reported size is greater than what is expected.
		if length > maxLength {
			return nil, &metadata.ErrDownloadLengthMismatch{Msg: fmt.Sprintf("download failed for %s, length %d is larger than expected %d", urlPath, length, maxLength)}
		}
	}
	// Error if the reported size is greater than what is expected.
	length = int64(len(res.Body))
	if length > maxLength {
		return nil, &metadata.ErrDownloadLengthMismatch{Msg: fmt.Sprintf("download failed for %s, length %d is larger than expected %d", urlPath, length, maxLength)}
	}

	return res.Body, nil
}

// readProvisionedRoot returns the newest initial root metadata the image ships, or an error wrapping
// os.ErrNotExist if it ships none.
func readProvisionedRoot() ([]byte, error) {
	deviceType := "ci" // or "prod"
	existingRootPath := ""
	for i := 1; i < 100; i++ {
		importRootPath := filepath.Join(provisionedRootDir, deviceType, strconv.Itoa(i)+".root.json")
		if _, err := os.Stat(importRootPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		existingRootPath = importRootPath
	}
	if existingRootPath == "" {
		return nil, fmt.Errorf("no initial root metadata in %s: %w", provisionedRootDir, os.ErrNotExist)
	}
	slog.Debug("Importing initial root metadata", "path", existingRootPath)
	return os.ReadFile(existingRootPath)
}

// fetchInitialRoot downloads the repository's first root metadata, checks that it is signed by its own keys,
// and saves it as the trusted root, so that later runs do not trust a root from the repository again.
func fetchInitialRoot(fetcher *FioFetcher, repoUrl, localMetadataDir string) ([]byte, error) {
	url := repoUrl + "/1.root.json"
	data, err := fetcher.DownloadFile(url, rootMaxLength, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch initial root metadata: %w", err)
	}
	if _, err = trustedmetadata.New(data); err != nil {
		return nil, fmt.Errorf("invalid initial root metadata from %s: %w", url, err)
	}
	if err = os.MkdirAll(localMetadataDir, 0o755); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(localMetadataDir, metadata.ROOT+".json"), data, 0o644); err != nil {
		return nil, fmt.Errorf("failed to save initial root metadata: %w", err)
	}
	slog.Info("Trusting the initial root metadata of the TUF repository on first use", "url", url)
	return data, nil
}

func getTufCfg(client *http.Client, repoUrl, tag, localMetadataDir string, fetchRoot bool) (*config.UpdaterConfig, error) {
	fetcher := &FioFetcher{
		client:  client,
		tag:     tag,
		repoUrl: repoUrl,
	}

	rootBytes, err := os.ReadFile(filepath.Join(localMetadataDir, metadata.ROOT+".json"))
	if errors.Is(err, os.ErrNotExist) {
		rootBytes, err = readProvisionedRoot()
		if errors.Is(err, os.ErrNotExist) && fetchRoot {
			rootBytes, err = fetchInitialRoot(fetcher, repoUrl, localMetadataDir)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("unable to load initial root metadata: %w", err)
	}

	// create updater configuration
	cfg, err := config.New(repoUrl, rootBytes) // default config
	if err != nil {
		return nil, err
	}
	cfg.LocalMetadataDir = localMetadataDir
	cfg.LocalTargetsDir = filepath.Join(localMetadataDir, "download")
	cfg.RemoteTargetsURL = repoUrl
	cfg.PrefixTargetsWithHash = true
	cfg.Fetcher = fetcher
	return cfg, nil
}

// newFioUpdater creates an updater for the device gateway's repository, or for the one at localRepoPath if set.
// A localOnly updater only loads the metadata saved by earlier refreshes.
func newFioUpdater(config *sotatoml.AppConfig, client *http.Client, localRepoPath string, localOnly bool) (*updater.Updater, error) {
	repoUrl := ""
	if localRepoPath == "" {
		repoUrl = config.GetDefault("tls.server", defaultServer) + "/repo"
	} else {
		if strings.HasPrefix(localRepoPath, "file://") {
			repoUrl = localRepoPath
		} else {
			repoUrl = "file://" + localRepoPath
		}
	}
	slog.Debug("Creating TUF updater", "repo", repoUrl, "local_only", localOnly)

	tag := config.Get("pacman.tags")
	localMetadataDir := filepath.Join(config.GetDefault("storage.path", defaultStorageDir), "tuf")
	// Only trust a root from the device gateway, and only when going online
	fetchRoot := localRepoPath == "" && !localOnly
	tufCfg, err := getTufCfg(client, repoUrl, tag, localMetadataDir, fetchRoot)
	if err != nil {
		return nil, err
	}
	tufCfg.UnsafeLocalMode = localOnly

	// create a new Updater instance
	up, err := updater.New(tufCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create TUF updater: %w", err)
	}
	return up, nil
}

// debugHandler logs every record through slog's default handler, at debug level.
type debugHandler struct{ attrs []slog.Attr }

func (h debugHandler) Enabled(ctx context.Context, _ slog.Level) bool {
	return slog.Default().Handler().Enabled(ctx, slog.LevelDebug)
}

func (h debugHandler) Handle(ctx context.Context, r slog.Record) error {
	r.Level = slog.LevelDebug
	r.AddAttrs(h.attrs...)
	return slog.Default().Handler().Handle(ctx, r)
}

func (h debugHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return debugHandler{attrs: append(append([]slog.Attr{}, h.attrs...), attrs...)}
}

func (h debugHandler) WithGroup(string) slog.Handler {
	return h
}
