// Package ext4img is a graph driver that stores every layer as a read-only
// ext4 disk image.
//
// It is meant for engines that run containers in a virtual machine: the
// images are attached to the VM as block devices and stacked there with
// overlayfs, so nothing is ever extracted onto, or mounted by, the host. That
// keeps the owners, modes, device nodes, xattrs and case-sensitive names of
// Linux files without privileges, on any host file system.
package ext4img

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	graphdriver "go.podman.io/storage/drivers"
	"go.podman.io/storage/internal/driver"
	"go.podman.io/storage/internal/tempdir"
	"go.podman.io/storage/pkg/archive"
	"go.podman.io/storage/pkg/directory"
	"go.podman.io/storage/pkg/fileutils"
	"go.podman.io/storage/pkg/idtools"
	"go.podman.io/storage/pkg/system"
)

const (
	driverName = "ext4img"

	layersDir  = "layers"     // one directory per layer
	imageFile  = "layer.ext4" // the contents of the layer, relative to its parent
	upperFile  = "upper.ext4" // the disk of a writable layer
	parentFile = "parent"     // the ID of the parent layer, if any
	tempDir    = "tempdirs"

	// MetadataImage is the key of Driver.Metadata for the path of the
	// layer's own image. It is not set for a layer with no contents.
	MetadataImage = "Image"
	// MetadataLowerImages is the key of Driver.Metadata for the paths of
	// the images of the layer's ancestors, nearest first, separated by ":".
	MetadataLowerImages = "LowerImages"
	// MetadataUpper is the key of Driver.Metadata for the path of the
	// writable disk of the layer. It is only set for a layer created with
	// CreateReadWrite. The disk holds an overlayfs upper directory, not
	// the contents of the layer themselves.
	MetadataUpper = "Upper"

	// upperTemplateOption is the driver option for the path of an empty
	// ext4 file system, which the disks of writable layers are cloned from.
	upperTemplateOption = "upper_template"
)

func init() {
	graphdriver.MustRegister(driverName, Init)
}

// Driver stores layers as ext4 images.
type Driver struct {
	home          string
	upperTemplate string // may be empty
}

var (
	_ graphdriver.Driver           = (*Driver)(nil)
	_ graphdriver.DiffGetterDriver = (*Driver)(nil)
)

// Init returns a new ext4img driver that keeps its layers in home.
func Init(home string, options graphdriver.Options) (graphdriver.Driver, error) {
	if options.ImageStore != "" {
		return nil, errors.New("the ext4img driver does not support a separate image store")
	}
	d := &Driver{home: home}
	for _, option := range options.DriverOptions {
		name, key, value, err := driver.ParseDriverOption(option)
		if err != nil {
			return nil, err
		}
		if name != "" && name != driverName {
			continue // meant for another driver
		}
		switch key {
		case upperTemplateOption:
			d.upperTemplate = value
		default:
			return nil, fmt.Errorf("ext4img driver: unknown option %q (%q)", key, option)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, layersDir), 0o700); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *Driver) dir(id string) string {
	return filepath.Join(d.home, layersDir, filepath.Base(id))
}

func (d *Driver) imagePath(id string) string {
	return filepath.Join(d.dir(id), imageFile)
}

func (d *Driver) upperPath(id string) string {
	return filepath.Join(d.dir(id), upperFile)
}

// String returns the name of the driver.
func (d *Driver) String() string { return driverName }

// Status returns no information.
func (d *Driver) Status() [][2]string { return nil }

// Cleanup has nothing to release.
func (d *Driver) Cleanup() error { return nil }

// SyncMode returns the sync mode of the driver. The images are on the same
// file system as the metadata.
func (d *Driver) SyncMode() graphdriver.SyncMode { return graphdriver.SyncModeNone }

// AdditionalImageStores returns none.
func (d *Driver) AdditionalImageStores() []string { return nil }

// Dedup does nothing: layer images have few identical files.
func (d *Driver) Dedup(graphdriver.DedupArgs) (graphdriver.DedupResult, error) {
	return graphdriver.DedupResult{}, nil
}

// Metadata returns the images to attach to see the contents of the layer.
func (d *Driver) Metadata(id string) (map[string]string, error) {
	if !d.Exists(id) {
		return nil, fmt.Errorf("layer %s: %w", id, graphdriver.ErrLayerUnknown)
	}
	res := map[string]string{}
	var lower []string
	seen := map[string]struct{}{}
	for layer := id; layer != ""; {
		if _, ok := seen[layer]; ok {
			return nil, fmt.Errorf("layer %s is its own ancestor", layer)
		}
		seen[layer] = struct{}{}

		// A layer that no diff was applied to has no image.
		image := d.imagePath(layer)
		err := fileutils.Exists(image)
		switch {
		case err == nil && layer == id:
			res[MetadataImage] = image
		case err == nil:
			lower = append(lower, image)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}

		parent, err := d.parent(layer)
		if err != nil {
			return nil, err
		}
		if parent != "" && !d.Exists(parent) {
			return nil, fmt.Errorf("parent %s of layer %s: %w", parent, layer, graphdriver.ErrLayerUnknown)
		}
		layer = parent
	}
	if len(lower) > 0 {
		res[MetadataLowerImages] = strings.Join(lower, ":")
	}
	upper := d.upperPath(id)
	switch err := fileutils.Exists(upper); {
	case err == nil:
		res[MetadataUpper] = upper
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return res, nil
}

// parent returns the parent of a layer, "" if it has none.
func (d *Driver) parent(id string) (string, error) {
	b, err := os.ReadFile(filepath.Join(d.dir(id), parentFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

// Create creates a layer with no contents.
func (d *Driver) Create(id, parent string, opts *graphdriver.CreateOpts) (retErr error) {
	if opts != nil && len(opts.StorageOpt) != 0 {
		return errors.New("--storage-opt is not supported for ext4img")
	}
	if parent != "" && !d.Exists(parent) {
		return fmt.Errorf("parent layer %s: %w", parent, graphdriver.ErrLayerUnknown)
	}
	dir := d.dir(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			os.RemoveAll(dir)
		}
	}()
	if parent == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(dir, parentFile), []byte(parent), 0o600)
}

// CreateReadWrite creates a layer with a writable disk, cloned from an empty
// file system.
func (d *Driver) CreateReadWrite(id, parent string, opts *graphdriver.CreateOpts) error {
	if d.upperTemplate == "" {
		return fmt.Errorf("ext4img: creating a writable layer needs the option %s.%s: %w", driverName, upperTemplateOption, graphdriver.ErrNotSupported)
	}
	if err := d.Create(id, parent, opts); err != nil {
		return err
	}
	if err := cloneFile(d.upperTemplate, d.upperPath(id)); err != nil {
		os.RemoveAll(d.dir(id))
		return fmt.Errorf("ext4img: creating a writable layer: %w", err)
	}
	return nil
}

// CreateFromTemplate is not supported: it is used to change the ID mappings
// of a layer, see SupportsShifting.
func (d *Driver) CreateFromTemplate(_, _ string, _ *idtools.IDMappings, _ string, _ *idtools.IDMappings, _ *graphdriver.CreateOpts, _ bool) error {
	return fmt.Errorf("ext4img: creating a layer from a template: %w", graphdriver.ErrNotSupported)
}

// Remove deletes a layer.
func (d *Driver) Remove(id string) error {
	return system.EnsureRemoveAll(d.dir(id))
}

// GetTempDirRootDirs returns the directory that removed layers move to.
func (d *Driver) GetTempDirRootDirs() []string {
	return []string{filepath.Join(d.home, tempDir)}
}

// DeferredRemove makes a layer unusable; the returned function deletes it.
func (d *Driver) DeferredRemove(id string) (tempdir.CleanupTempDirFunc, error) {
	t, err := tempdir.NewTempDir(filepath.Join(d.home, tempDir))
	if err != nil {
		return nil, err
	}
	return t.Cleanup, t.StageDeletion(d.dir(id))
}

// Get is not supported: the host cannot mount the layers. Use Metadata to find
// the images to attach to a virtual machine.
func (d *Driver) Get(id string, _ graphdriver.MountOpts) (string, error) {
	return "", fmt.Errorf("ext4img: mounting layer %s: %w", id, graphdriver.ErrNotSupported)
}

// Put has nothing to release.
func (d *Driver) Put(_ string) error { return nil }

// Exists returns whether the layer exists.
func (d *Driver) Exists(id string) bool {
	return fileutils.Exists(d.dir(id)) == nil
}

// ListLayers returns the layers of the driver.
func (d *Driver) ListLayers() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(d.home, layersDir))
	if err != nil {
		return nil, err
	}
	layers := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			layers = append(layers, entry.Name())
		}
	}
	return layers, nil
}

// ReadWriteDiskUsage returns the disk usage of the layer's files. The disk of
// a writable layer is sparse: it counts for the space that it takes.
func (d *Driver) ReadWriteDiskUsage(id string) (*directory.DiskUsage, error) {
	usage, err := directory.Usage(d.dir(id))
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(d.upperPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return usage, nil
	}
	if err != nil {
		return nil, err
	}
	usage.Size += allocatedSize(st) - st.Size()
	return usage, nil
}

// ApplyDiff converts the layer tar stream into the image of the layer. The
// owners in the stream are stored as they are, whoever runs this.
func (d *Driver) ApplyDiff(id string, options graphdriver.ApplyDiffOpts) (_ int64, retErr error) {
	if options.Mappings != nil && !options.Mappings.Empty() {
		return -1, fmt.Errorf("ext4img: ID-mapped layers: %w", graphdriver.ErrNotSupported)
	}
	f, err := os.CreateTemp(d.dir(id), imageFile+".tmp-")
	if err != nil {
		return -1, err
	}
	defer func() {
		if retErr != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	size, err := convert(options.Diff, f)
	if err != nil {
		return -1, fmt.Errorf("converting layer %s to ext4: %w", id, err)
	}
	if err := f.Chmod(0o400); err != nil {
		return -1, err
	}
	if err := f.Close(); err != nil {
		return -1, err
	}
	return size, os.Rename(f.Name(), d.imagePath(id))
}

// DiffGetter reads the files of a layer, to rebuild its tar stream from the
// tar-split metadata.
func (d *Driver) DiffGetter(id string) (graphdriver.FileGetCloser, error) {
	img, err := openImage(d.imagePath(id))
	if err != nil {
		return nil, err
	}
	return &fileGetter{img}, nil
}

type fileGetter struct {
	*image
}

func (g *fileGetter) Get(name string) (io.ReadCloser, error) {
	ino, err := g.lookup(name)
	if err != nil {
		return nil, err
	}
	if !ino.isType(modeRegular) {
		return nil, fmt.Errorf("%s: not a regular file", name)
	}
	r, err := g.open(ino)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return io.NopCloser(r), nil
}

// DiffSize returns the size of the files of a layer. Only the difference
// with the layer's own parent is supported. For a writable layer it is the
// space that its disk takes.
func (d *Driver) DiffSize(id string, _ *idtools.IDMappings, parent string, _ *idtools.IDMappings, _ string) (int64, error) {
	actual, err := d.parent(id)
	if err != nil {
		return -1, err
	}
	if parent != actual {
		return -1, fmt.Errorf("ext4img: comparing layer %s with %q: %w", id, parent, graphdriver.ErrNotSupported)
	}
	if st, err := os.Stat(d.upperPath(id)); err == nil {
		return allocatedSize(st), nil
	}
	img, err := openImage(d.imagePath(id))
	if errors.Is(err, fs.ErrNotExist) && d.Exists(id) {
		return 0, nil // no diff was applied
	}
	if err != nil {
		return -1, err
	}
	defer img.Close()

	var size int64
	seen := map[uint32]struct{}{} // hard links count once
	err = img.walk(func(_ string, ino *inode) error {
		if _, ok := seen[ino.number]; !ok && ino.isType(modeRegular) {
			seen[ino.number] = struct{}{}
			size += ino.size
		}
		return nil
	})
	return size, err
}

// Diff is not supported. The tar stream of a layer is rebuilt with DiffGetter.
func (d *Driver) Diff(id string, _ *idtools.IDMappings, _ string, _ *idtools.IDMappings, _ string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("ext4img: computing the diff of layer %s: %w", id, graphdriver.ErrNotSupported)
}

// Changes is not supported yet.
func (d *Driver) Changes(id string, _ *idtools.IDMappings, _ string, _ *idtools.IDMappings, _ string) ([]archive.Change, error) {
	return nil, fmt.Errorf("ext4img: listing the changes of layer %s: %w", id, graphdriver.ErrNotSupported)
}

// UpdateLayerIDMap is not supported: the images are immutable.
func (d *Driver) UpdateLayerIDMap(id string, _, _ *idtools.IDMappings, _ string) error {
	return fmt.Errorf("ext4img: changing the ID mappings of layer %s: %w", id, graphdriver.ErrNotSupported)
}

// SupportsShifting returns false: the host does not mount the layers, so it
// cannot shift their IDs either.
func (d *Driver) SupportsShifting(_, _ []idtools.IDMap) bool { return false }
