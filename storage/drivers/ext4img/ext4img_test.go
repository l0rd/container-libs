package ext4img

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vbatts/tar-split/tar/asm"
	"github.com/vbatts/tar-split/tar/storage"
	graphdriver "go.podman.io/storage/drivers"
	"go.podman.io/storage/pkg/idtools"
)

type entry struct {
	hdr  tar.Header
	data []byte
}

func file(name string, mode int64, data []byte) entry {
	return entry{tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(len(data))}, data}
}

func dir(name string, mode int64) entry {
	return entry{tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: mode}, nil}
}

func makeTar(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		if e.hdr.Typeflag != tar.TypeXGlobalHeader {
			e.hdr.ModTime = time.Unix(1700000000, 0)
		}
		require.NoError(t, tw.WriteHeader(&e.hdr), e.hdr.Name)
		_, err := tw.Write(e.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	// Tools pad the stream to a multiple of the record size.
	b.Write(make([]byte, 10240-b.Len()%10240))
	return b.Bytes()
}

func randomData(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

func newDriver(t *testing.T) *Driver {
	t.Helper()
	d, err := Init(t.TempDir(), graphdriver.Options{})
	require.NoError(t, err)
	return d.(*Driver)
}

// applyLayer creates a layer the way c/storage does, through tar-split, and
// returns the tar-split metadata.
func applyLayer(t *testing.T, d *Driver, id, parent string, layer []byte) ([]byte, int64) {
	t.Helper()
	require.NoError(t, d.Create(id, parent, nil))
	var metadata bytes.Buffer
	payload, err := asm.NewInputTarStream(bytes.NewReader(layer), storage.NewJSONPacker(&metadata), storage.NewDiscardFilePutter())
	require.NoError(t, err)
	size, err := d.ApplyDiff(id, graphdriver.ApplyDiffOpts{Diff: payload})
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, payload)
	require.NoError(t, err)
	return metadata.Bytes(), size
}

// requireSameTar rebuilds the layer tar like layerStore.Diff does.
func requireSameTar(t *testing.T, d *Driver, id string, metadata, layer []byte) {
	t.Helper()
	getter, err := d.DiffGetter(id)
	require.NoError(t, err)
	defer getter.Close()
	rc := asm.NewOutputTarStream(getter, storage.NewJSONUnpacker(bytes.NewReader(metadata)))
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, rc)
	require.NoError(t, err)
	assert.Equal(t, int64(len(layer)), n)
	want := sha256.Sum256(layer)
	assert.Equal(t, want[:], h.Sum(nil), "the rebuilt tar differs")
}

func TestRoundTrip(t *testing.T) {
	long := strings.Repeat("long-target/", 20)
	xattrs := tar.Header{
		Typeflag: tar.TypeReg, Name: "bin/ping", Mode: 0o4755, Uid: 70000, Gid: 200001, Size: 3,
		PAXRecords: map[string]string{"SCHILY.xattr.security.capability": "\x01\x00\x00\x02\x00\x20"},
	}
	entries := []entry{
		dir("./", 0o755),
		dir("./bin/", 0o755),
		{xattrs, []byte("abc")},
		file("bin/empty", 0o600, nil),
		file("bin/small", 0o644, []byte("small")),
		file("bin/block", 0o644, randomData(4096)),
		file("bin/block+1", 0o644, randomData(4097)),
		file("bin/large", 0o644, randomData(3<<20+17)),
		file("Makefile", 0o644, []byte("upper case")),
		file("makefile", 0o644, []byte("lower case")),
		file(strings.Repeat("n", 255), 0o644, []byte("long name")),
		{tar.Header{Typeflag: tar.TypeLink, Name: "bin/hard", Linkname: "bin/small"}, nil},
		{tar.Header{Typeflag: tar.TypeSymlink, Name: "bin/soft", Linkname: "/bin/small"}, nil},
		{tar.Header{Typeflag: tar.TypeSymlink, Name: "bin/softlong", Linkname: long}, nil},
		{tar.Header{Typeflag: tar.TypeChar, Name: "null", Mode: 0o666, Devmajor: 1, Devminor: 3}, nil},
		{tar.Header{Typeflag: tar.TypeFifo, Name: "fifo", Mode: 0o600}, nil},
		file("a/b/c/implicit", 0o644, []byte("implicit parents")),
	}
	// Enough entries for a directory to need several blocks.
	entries = append(entries, dir("many/", 0o755))
	for i := range 1000 {
		entries = append(entries, file("many/"+strings.Repeat("x", i%50)+string(rune('a'+i%26))+time.Duration(i).String(), 0o644, []byte{byte(i)}))
	}
	layer := makeTar(t, entries...)

	d := newDriver(t)
	metadata, size := applyLayer(t, d, "one", "", layer)
	requireSameTar(t, d, "one", metadata, layer)

	var want int64
	for _, e := range entries {
		want += int64(len(e.data))
	}
	assert.Equal(t, want, size)
	diffSize, err := d.DiffSize("one", nil, "", nil, "")
	require.NoError(t, err)
	assert.Equal(t, want, diffSize)

	img, err := openImage(d.imagePath("one"))
	require.NoError(t, err)
	defer img.Close()
	ping, err := img.lookup("/bin/ping")
	require.NoError(t, err)
	assert.Equal(t, uint16(modeRegular|0o4755), ping.mode)
	assert.Equal(t, uint32(70000), ping.uid)
	assert.Equal(t, uint32(200001), ping.gid)
	small, err := img.lookup("bin/small")
	require.NoError(t, err)
	hard, err := img.lookup("bin/hard")
	require.NoError(t, err)
	assert.Equal(t, small.number, hard.number)
	assert.Equal(t, uint16(2), hard.links)
	for name, target := range map[string]string{"bin/soft": "/bin/small", "bin/softlong": long} {
		ino, err := img.lookup(name)
		require.NoError(t, err)
		got, err := img.readlink(ino)
		require.NoError(t, err)
		assert.Equal(t, target, got)
	}
	null, err := img.lookup("null")
	require.NoError(t, err)
	assert.True(t, null.isType(modeChar))
	assert.False(t, null.isWhiteout())
	_, err = img.lookup("bin/missing")
	assert.ErrorIs(t, err, fs.ErrNotExist)
	_, err = img.lookup("bin/small/below-a-file")
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

// Files over 128 MiB have several extents, and over 512 MiB an extent tree.
func TestRoundTripExtentTree(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 600 MiB")
	}
	data := bytes.Repeat(randomData(1<<20), 600)
	layer := makeTar(t, file("huge", 0o644, data), file("after", 0o644, []byte("after")))
	d := newDriver(t)
	metadata, _ := applyLayer(t, d, "huge", "", layer)
	requireSameTar(t, d, "huge", metadata, layer)
}

func TestWhiteouts(t *testing.T) {
	layer := makeTar(t,
		dir("etc/", 0o755),
		file("etc/.wh.removed", 0, nil),
		dir("opaque/", 0o755),
		file("opaque/.wh..wh..opq", 0, nil),
		file("opaque/new", 0o644, []byte("new")),
	)
	d := newDriver(t)
	metadata, _ := applyLayer(t, d, "wh", "", layer)
	requireSameTar(t, d, "wh", metadata, layer)

	img, err := openImage(d.imagePath("wh"))
	require.NoError(t, err)
	defer img.Close()
	removed, err := img.lookup("etc/removed")
	require.NoError(t, err)
	assert.True(t, removed.isWhiteout())
	require.NoError(t, img.walk(func(name string, _ *inode) error {
		assert.NotContains(t, name, ".wh.")
		return nil
	}))
}

// Entries that are not files must not become files.
func TestMetadataEntriesAreDropped(t *testing.T) {
	layer := makeTar(t,
		entry{tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "commit"}}, nil},
		dir(".wh..wh.plnk/", 0o700),
		file("real", 0o644, []byte("real")),
	)
	d := newDriver(t)
	metadata, size := applyLayer(t, d, "meta", "", layer)
	assert.Equal(t, int64(4), size)
	requireSameTar(t, d, "meta", metadata, layer)
	img, err := openImage(d.imagePath("meta"))
	require.NoError(t, err)
	defer img.Close()
	var names []string
	require.NoError(t, img.walk(func(name string, _ *inode) error {
		names = append(names, name)
		return nil
	}))
	assert.ElementsMatch(t, []string{"lost+found", "real"}, names)
}

func TestApplyDiffErrors(t *testing.T) {
	good := makeTar(t, file("file", 0o644, randomData(2<<20)))
	failing := errors.New("network went away")
	for name, tc := range map[string]struct {
		diff     io.Reader
		mappings *idtools.IDMappings
		is       error
	}{
		"not a tar":       {diff: strings.NewReader(strings.Repeat("not a tar", 1000))},
		"truncated":       {diff: bytes.NewReader(good[:1<<20])},
		"reader error":    {diff: io.MultiReader(bytes.NewReader(good[:1<<20]), &errReader{failing}), is: failing},
		"dangling link":   {diff: bytes.NewReader(makeTar(t, entry{tar.Header{Typeflag: tar.TypeLink, Name: "l", Linkname: "missing"}, nil}))},
		"link then large": {diff: bytes.NewReader(makeTar(t, entry{tar.Header{Typeflag: tar.TypeLink, Name: "l", Linkname: "missing"}, nil}, file("big", 0o644, randomData(8<<20))))},
		"mapped":          {diff: bytes.NewReader(good), mappings: idtools.NewIDMappingsFromMaps([]idtools.IDMap{{HostID: 1000, Size: 1}}, nil), is: graphdriver.ErrNotSupported},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t)
			require.NoError(t, d.Create("bad", "", nil))
			_, err := d.ApplyDiff("bad", graphdriver.ApplyDiffOpts{Diff: tc.diff, Mappings: tc.mappings})
			require.Error(t, err)
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
			left, err := os.ReadDir(d.dir("bad"))
			require.NoError(t, err)
			assert.Empty(t, left, "a failed conversion must leave no image")
		})
	}
}

type errReader struct{ err error }

func (r *errReader) Read([]byte) (int, error) { return 0, r.err }

func TestLayers(t *testing.T) {
	d := newDriver(t)
	layer := makeTar(t, file("f", 0o644, []byte("f")))
	applyLayer(t, d, "base", "", layer)
	require.NoError(t, d.Create("empty", "base", nil)) // no diff
	applyLayer(t, d, "top", "empty", layer)
	require.Error(t, d.Create("base", "", nil), "already exists")
	assert.ErrorIs(t, d.Create("orphan", "missing", nil), graphdriver.ErrLayerUnknown)

	layers, err := d.ListLayers()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"base", "empty", "top"}, layers)

	for id, want := range map[string]map[string]string{
		"base":  {MetadataImage: d.imagePath("base")},
		"empty": {MetadataLowerImages: d.imagePath("base")},
		"top":   {MetadataImage: d.imagePath("top"), MetadataLowerImages: d.imagePath("base")},
	} {
		got, err := d.Metadata(id)
		require.NoError(t, err)
		assert.Equal(t, want, got, id)
	}
	_, err = d.Metadata("missing")
	assert.ErrorIs(t, err, graphdriver.ErrLayerUnknown)

	size, err := d.DiffSize("empty", nil, "base", nil, "")
	require.NoError(t, err)
	assert.Zero(t, size)
	_, err = d.DiffSize("top", nil, "base", nil, "")
	assert.ErrorIs(t, err, graphdriver.ErrNotSupported, "base is not the parent of top")
	_, err = d.Get("top", graphdriver.MountOpts{})
	assert.ErrorIs(t, err, graphdriver.ErrNotSupported)

	cleanup, err := d.DeferredRemove("top")
	require.NoError(t, err)
	assert.False(t, d.Exists("top"))
	require.NoError(t, cleanup())
	require.NoError(t, d.Remove("empty"))
	require.NoError(t, d.Remove("empty"), "removing twice")
	assert.True(t, d.Exists("base"))
}

func TestWritableLayers(t *testing.T) {
	require.ErrorIs(t, newDriver(t).CreateReadWrite("rw", "", nil), graphdriver.ErrNotSupported, "no template")
	if runtime.GOOS != "darwin" {
		t.Skip("needs clonefile")
	}

	// A sparse template, read-only as if it were installed.
	template := filepath.Join(t.TempDir(), "template")
	require.NoError(t, os.WriteFile(template, []byte("template"), 0o600))
	require.NoError(t, os.Truncate(template, 1<<40))
	require.NoError(t, os.Chmod(template, 0o444))

	gd, err := Init(t.TempDir(), graphdriver.Options{DriverOptions: []string{"ext4img.upper_template=" + template}})
	require.NoError(t, err)
	d := gd.(*Driver)
	applyLayer(t, d, "base", "", makeTar(t, file("f", 0o644, []byte("f"))))
	require.NoError(t, d.CreateReadWrite("rw", "base", nil))
	require.NoError(t, d.CreateReadWrite("rw2", "base", nil))

	metadata, err := d.Metadata("rw")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{MetadataUpper: d.upperPath("rw"), MetadataLowerImages: d.imagePath("base")}, metadata)

	// The clone is writable, and independent of the template and others.
	f, err := os.OpenFile(d.upperPath("rw"), os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = f.WriteString("changed!")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	for _, name := range []string{template, d.upperPath("rw2")} {
		f, err := os.Open(name)
		require.NoError(t, err)
		b := make([]byte, 8)
		_, err = io.ReadFull(f, b)
		require.NoError(t, err)
		assert.Equal(t, "template", string(b))
		require.NoError(t, f.Close())
	}

	usage, err := d.ReadWriteDiskUsage("rw")
	require.NoError(t, err)
	assert.Less(t, usage.Size, int64(1<<20))
	size, err := d.DiffSize("rw", nil, "base", nil, "")
	require.NoError(t, err)
	assert.Less(t, size, int64(1<<20))

	require.Error(t, d.CreateReadWrite("rw", "base", nil), "already exists")
	assert.True(t, d.Exists("rw"))
	require.NoError(t, d.Remove("rw"))
	assert.False(t, d.Exists("rw"))

	d.upperTemplate = "/missing"
	require.ErrorIs(t, d.CreateReadWrite("rw", "", nil), fs.ErrNotExist)
	assert.False(t, d.Exists("rw"))
}

func TestInitOptions(t *testing.T) {
	_, err := Init(t.TempDir(), graphdriver.Options{DriverOptions: []string{"overlay.mountopt=nodev"}})
	require.NoError(t, err, "options of other drivers are ignored")
	_, err = Init(t.TempDir(), graphdriver.Options{DriverOptions: []string{"ext4img.unknown=1"}})
	require.Error(t, err)
	_, err = Init(t.TempDir(), graphdriver.Options{ImageStore: "/elsewhere"})
	require.Error(t, err)
}

// A damaged image must produce errors, not panics or endless loops.
func TestCorruptImages(t *testing.T) {
	d := newDriver(t)
	layer := makeTar(t, dir("d/", 0o755), file("d/f", 0o644, randomData(10000)), file("g", 0o644, randomData(100)))
	applyLayer(t, d, "ok", "", layer)
	good, err := os.ReadFile(d.imagePath("ok"))
	require.NoError(t, err)

	name := filepath.Join(t.TempDir(), "image")
	readAll := func() {
		img, err := openImage(name)
		if err != nil {
			return
		}
		defer img.Close()
		_ = img.walk(func(_ string, ino *inode) error {
			if ino.isType(modeRegular) && ino.size < 1<<20 {
				if r, err := img.open(ino); err == nil {
					_, _ = io.Copy(io.Discard, r)
				}
			}
			return nil
		})
	}
	rnd := rand.New(rand.NewSource(1))
	for range 2000 {
		bad := bytes.Clone(good)
		for range 1 + rnd.Intn(4) {
			bad[rnd.Intn(len(bad))] = byte(rnd.Intn(256))
		}
		require.NoError(t, os.WriteFile(name, bad[:len(bad)-rnd.Intn(2)*rnd.Intn(len(bad))], 0o600))
		readAll()
	}
}
