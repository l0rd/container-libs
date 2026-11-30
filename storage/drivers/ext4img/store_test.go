package ext4img_test

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/storage"
	"go.podman.io/storage/drivers/ext4img"
	"go.podman.io/storage/pkg/archive"
	"go.podman.io/storage/pkg/reexec"
)

func TestMain(m *testing.M) {
	if reexec.Init() {
		return
	}
	os.Exit(m.Run())
}

func newStore(t *testing.T) storage.Store {
	t.Helper()
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		t.Skip("stores need root on linux")
	}
	store, err := storage.GetStore(storage.StoreOptions{
		RunRoot:         t.TempDir(),
		GraphRoot:       t.TempDir(),
		GraphDriverName: "ext4img",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := store.Shutdown(true)
		assert.NoError(t, err)
	})
	return store
}

func layerTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for name, data := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Uid: 1234, Gid: 5678, Size: int64(len(data))}))
		_, err := tw.Write([]byte(data))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return b.Bytes()
}

func TestStore(t *testing.T) {
	store := newStore(t)
	baseTar := layerTar(t, map[string]string{"etc/a": "a", "etc/b": "b"})
	topTar := layerTar(t, map[string]string{"etc/.wh.a": "", "etc/c": "c"})

	base, _, err := store.PutLayer("", "", nil, "", false, nil, bytes.NewReader(baseTar))
	require.NoError(t, err)
	top, _, err := store.PutLayer("", base.ID, nil, "", false, nil, bytes.NewReader(topTar))
	require.NoError(t, err)
	image, err := store.CreateImage("", []string{"image"}, top.ID, "", nil)
	require.NoError(t, err)

	uncompressed := archive.Uncompressed
	for _, layer := range []struct {
		id, parent string
		want       []byte
	}{{base.ID, "", baseTar}, {top.ID, base.ID, topTar}} {
		rc, err := store.Diff(layer.parent, layer.id, &storage.DiffOptions{Compression: &uncompressed})
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		assert.Equal(t, layer.want, got)
	}

	driver, err := store.GraphDriver()
	require.NoError(t, err)
	metadata, err := driver.Metadata(top.ID)
	require.NoError(t, err)
	topImage, baseImage := metadata[ext4img.MetadataImage], metadata[ext4img.MetadataLowerImages]
	assert.FileExists(t, topImage)
	assert.FileExists(t, baseImage)

	// Layers that the host cannot mount are not damaged ones.
	report, err := store.Check(storage.CheckEverything())
	require.NoError(t, err)
	assert.Empty(t, report.Layers)
	assert.Empty(t, report.Images)

	// But damage is found.
	b, err := os.ReadFile(baseImage)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(baseImage, 0o600))
	require.NoError(t, os.WriteFile(baseImage, b[:len(b)/2], 0o600))
	report, err = store.Check(storage.CheckEverything())
	require.NoError(t, err)
	assert.Contains(t, report.Layers, base.ID)

	_, err = store.DeleteImage(image.ID, true)
	require.NoError(t, err)
	left, err := os.ReadDir(filepath.Dir(filepath.Dir(baseImage)))
	require.NoError(t, err)
	assert.Empty(t, left, "deleting the image deletes its layers")
}
