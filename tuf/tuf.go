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
	"github.com/theupdateframework/go-tuf/v2/metadata/updater"
)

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

func NewFioTuf(config *sotatoml.AppConfig, client *http.Client) (*FioTuf, error) {
	up, err := newFioUpdater(config, client, "")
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
	up, err := newFioUpdater(fiotuf.config, fiotuf.client, localRepoPath)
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

func (fiotuf *FioTuf) GetTargets() map[string]*metadata.TargetFiles {
	return fiotuf.fioUpdater.GetTopLevelTargets()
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
	// // Although the size has been checked above, use a LimitReader in case
	// // the reported size is inaccurate, or size is -1 which indicates an
	// // unknown length. We read maxLength + 1 in order to check if the read data
	// // surpassed our set limit.
	// data, err := io.ReadAll(io.LimitReader(res.Body, maxLength+1))
	// if err != nil {
	// 	return nil, err
	// }
	// Error if the reported size is greater than what is expected.
	length = int64(len(res.Body))
	if length > maxLength {
		return nil, &metadata.ErrDownloadLengthMismatch{Msg: fmt.Sprintf("download failed for %s, length %d is larger than expected %d", urlPath, length, maxLength)}
	}

	return res.Body, nil
}

func getTufCfg(client *http.Client, repoUrl string, tag string) (*config.UpdaterConfig, error) {
	// TODO: do not hardcode paths:
	localMetadataDir := "/var/sota/tuf/"
	provPath := "/usr/lib/sota/tuf/"

	rootPath := filepath.Join(localMetadataDir, "root.json")
	if _, err := os.Stat(rootPath); errors.Is(err, os.ErrNotExist) {
		slog.Debug("Importing initial root metadata", "missing", rootPath)
		deviceType := "ci" // or "prod"
		existingRootPath := ""
		for i := 1; i < 100; i++ {
			importRootPath := filepath.Join(provPath, deviceType, strconv.Itoa(i)+".root.json")
			if _, err := os.Stat(importRootPath); errors.Is(err, os.ErrNotExist) {
				break
			} else {
				existingRootPath = importRootPath
			}
		}

		if existingRootPath != "" {
			slog.Debug("Importing initial root metadata", "path", existingRootPath)
			rootPath = existingRootPath
		} else {
			return nil, errors.New("unable to find initial root metadata")
		}
	}

	rootBytes, err := os.ReadFile(rootPath)
	if err != nil {
		return nil, err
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
	cfg.Fetcher = &FioFetcher{
		client:  client,
		tag:     tag,
		repoUrl: repoUrl,
	}
	return cfg, nil
}

func newFioUpdater(config *sotatoml.AppConfig, client *http.Client, localRepoPath string) (*updater.Updater, error) {
	repoUrl := ""
	if localRepoPath == "" {
		repoUrl = config.GetDefault("tls.server", "https://ota-lite.foundries.io:8443") + "/repo"
	} else {
		if strings.HasPrefix(localRepoPath, "file://") {
			repoUrl = localRepoPath
		} else {
			repoUrl = "file://" + localRepoPath
		}
	}

	slog.Debug("Creating TUF updater", "repo", repoUrl)

	tag := config.Get("pacman.tags")
	tufCfg, err := getTufCfg(client, repoUrl, tag)
	if err != nil {
		return nil, err
	}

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
