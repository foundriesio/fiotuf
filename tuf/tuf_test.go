package tuf

import (
	"crypto"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/foundriesio/fioconfig/sotatoml"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/theupdateframework/go-tuf/v2/metadata"
)

// testRepo serves a signed TUF repository with one target, as a device gateway does under /repo
type testRepo struct {
	server   *httptest.Server
	files    map[string][]byte
	mu       sync.Mutex
	requests []string
}

type signable interface {
	Sign(signature.Signer) (*metadata.Signature, error)
	ToBytes(bool) ([]byte, error)
}

func newTestRepo(t *testing.T) *testRepo {
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key, err := metadata.KeyFromPublicKey(priv.Public())
	require.NoError(t, err)
	signer, err := signature.LoadSigner(priv, crypto.Hash(0))
	require.NoError(t, err)

	expires := time.Now().AddDate(0, 0, 7)
	root := metadata.Root(expires)
	for _, role := range []string{metadata.ROOT, metadata.TARGETS, metadata.SNAPSHOT, metadata.TIMESTAMP} {
		require.NoError(t, root.Signed.AddKey(key, role))
	}
	targets := metadata.Targets(expires)
	custom := json.RawMessage(`{"hardwareIds":["amd64-linux"],"version":"1"}`)
	targets.Signed.Targets["default-1"] = &metadata.TargetFiles{
		Length: 1,
		Hashes: metadata.Hashes{"sha256": metadata.HexBytes(make([]byte, 32))},
		Custom: &custom,
	}

	sign := func(m signable) []byte {
		_, err := m.Sign(signer)
		require.NoError(t, err)
		b, err := m.ToBytes(true)
		require.NoError(t, err)
		return b
	}
	r := &testRepo{files: map[string][]byte{
		"1.root.json":     sign(root),
		"1.targets.json":  sign(targets),
		"1.snapshot.json": sign(metadata.Snapshot(expires)),
		"timestamp.json":  sign(metadata.Timestamp(expires)),
	}}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(req.URL.Path, "/repo/")
		r.mu.Lock()
		r.requests = append(r.requests, name)
		r.mu.Unlock()
		if data, ok := r.files[name]; ok {
			_, _ = w.Write(data)
		} else {
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *testRepo) requested(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, req := range r.requests {
		if req == name {
			count++
		}
	}
	return count
}

// newTestConfig returns a device config for the repository, with its own storage and no provisioned root
func newTestConfig(t *testing.T, r *testRepo) (*sotatoml.AppConfig, string) {
	provisionedRootDir = t.TempDir()
	dir := t.TempDir()
	toml := "[tls]\nserver = \"" + r.server.URL + "\"\n[storage]\npath = \"" + dir + "\"\n[pacman]\ntags = \"main\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sota.toml"), []byte(toml), 0o644))
	cfg, err := sotatoml.NewAppConfig([]string{dir})
	require.NoError(t, err)
	return cfg, filepath.Join(dir, "tuf")
}

func TestFetchesAndSavesInitialRoot(t *testing.T) {
	r := newTestRepo(t)
	cfg, tufDir := newTestConfig(t, r)

	tufClient, err := NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	saved, err := os.ReadFile(filepath.Join(tufDir, "root.json"))
	require.NoError(t, err)
	assert.Equal(t, r.files["1.root.json"], saved)
	assert.Nil(t, tufClient.GetTargets(), "no targets before a refresh")

	require.NoError(t, tufClient.RefreshTuf(""))
	assert.Contains(t, tufClient.GetTargets(), "default-1")

	// The saved root is trusted from now on: the repository's is not fetched again
	_, err = NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	assert.Equal(t, 1, r.requested("1.root.json"))
}

func TestPrefersProvisionedRoot(t *testing.T) {
	r := newTestRepo(t)
	cfg, _ := newTestConfig(t, r)
	require.NoError(t, os.MkdirAll(filepath.Join(provisionedRootDir, "ci"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(provisionedRootDir, "ci", "1.root.json"), r.files["1.root.json"], 0o644))

	tufClient, err := NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	assert.Equal(t, 0, r.requested("1.root.json"))

	require.NoError(t, tufClient.RefreshTuf(""))
	assert.Contains(t, tufClient.GetTargets(), "default-1")
}

func TestRejectsInvalidInitialRoot(t *testing.T) {
	r := newTestRepo(t)
	cfg, tufDir := newTestConfig(t, r)
	var root map[string]any
	require.NoError(t, json.Unmarshal(r.files["1.root.json"], &root))
	root["signatures"] = []any{}
	r.files["1.root.json"], _ = json.Marshal(root)

	_, err := NewFioTuf(cfg, r.server.Client())
	require.ErrorContains(t, err, "invalid initial root metadata")
	assert.NoFileExists(t, filepath.Join(tufDir, "root.json"))
}

func TestLoadLocal(t *testing.T) {
	r := newTestRepo(t)
	cfg, _ := newTestConfig(t, r)

	tufClient, err := NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	require.ErrorIs(t, tufClient.LoadLocal(), os.ErrNotExist, "nothing saved before a refresh")
	require.NoError(t, tufClient.RefreshTuf(""))

	// The saved metadata loads without the repository
	r.server.Close()
	tufClient, err = NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	require.NoError(t, tufClient.LoadLocal())
	assert.Contains(t, tufClient.GetTargets(), "default-1")
}

func TestLoadLocalOnlyReads(t *testing.T) {
	r := newTestRepo(t)
	cfg, tufDir := newTestConfig(t, r)

	tufClient, err := NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	require.NoError(t, tufClient.RefreshTuf(""))

	require.NoError(t, os.Chmod(tufDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(tufDir, 0o755) })
	before, err := os.Stat(filepath.Join(tufDir, "root.json"))
	require.NoError(t, err)
	tufClient, err = NewFioTuf(cfg, r.server.Client())
	require.NoError(t, err)
	assert.NotNil(t, tufClient.GetRoot())
	require.NoError(t, tufClient.LoadLocal())
	assert.Contains(t, tufClient.GetTargets(), "default-1")
	after, err := os.Stat(filepath.Join(tufDir, "root.json"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "root.json was rewritten")
}
