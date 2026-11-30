package ext4img

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

// This is a reader for the ext4 images written by tar2ext4, not a general
// one: 32-bit block numbers, 32-byte group descriptors, extent-mapped files,
// linear directories and no inline data. openImage refuses anything else.

const (
	superBlockOffset = 1024
	superBlockSize   = 1024
	superBlockMagic  = 0xef53

	incompatFiletype = 0x2
	incompatExtents  = 0x40
	incompatFlexBg   = 0x200
	incompatExpected = incompatFiletype | incompatExtents | incompatFlexBg

	groupDescriptorSize = 32
	minInodeSize        = 128
	rootInode           = 2

	inodeFlagExtents  = 0x80000
	extentMagic       = 0xf30a
	extentEntrySize   = 12
	maxExtentDepth    = 5
	maxExtentLength   = 0x8000
	maxFastSymlinkLen = 59

	modeTypeMask = 0xf000
	modeChar     = 0x2000
	modeDir      = 0x4000
	modeRegular  = 0x8000
	modeSymlink  = 0xa000
)

var errBadImage = errors.New("invalid or unsupported ext4 image")

// image is an open ext4 image.
type image struct {
	f              *os.File
	blockSize      int64
	inodeSize      int64
	inodesCount    uint32
	inodesPerGroup uint32

	// dirs caches the directories that lookup went through. A layer's files
	// are looked up one by one, so reading the directory every time would
	// be quadratic. It makes lookup unsafe for concurrent use.
	dirs map[uint32]map[string]uint32
}

// inode holds the fields of an on-disk inode that the driver needs.
type inode struct {
	number   uint32
	mode     uint16
	uid, gid uint32
	links    uint16
	flags    uint32
	size     int64
	block    [60]byte
}

func (i *inode) isType(t uint16) bool { return i.mode&modeTypeMask == t }

// isWhiteout reports whether the inode is an overlay whiteout, a character
// device with device number 0/0.
func (i *inode) isWhiteout() bool {
	return i.isType(modeChar) && binary.LittleEndian.Uint64(i.block[:8]) == 0
}

type extent struct {
	logical, length uint32
	start           uint64
}

type dirEntry struct {
	name  string
	inode uint32
}

func openImage(name string) (_ *image, retErr error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			f.Close()
		}
	}()

	sb := make([]byte, superBlockSize)
	if _, err := f.ReadAt(sb, superBlockOffset); err != nil {
		return nil, fmt.Errorf("reading superblock of %s: %w", name, err)
	}
	if binary.LittleEndian.Uint16(sb[0x38:]) != superBlockMagic {
		return nil, fmt.Errorf("%s: bad superblock magic: %w", name, errBadImage)
	}
	if v := binary.LittleEndian.Uint32(sb[0x60:]); v != incompatExpected {
		return nil, fmt.Errorf("%s: unexpected features %#x: %w", name, v, errBadImage)
	}
	logBlockSize := binary.LittleEndian.Uint32(sb[0x18:])
	img := &image{
		f:              f,
		dirs:           make(map[uint32]map[string]uint32),
		inodesCount:    binary.LittleEndian.Uint32(sb[0x00:]),
		inodesPerGroup: binary.LittleEndian.Uint32(sb[0x28:]),
		inodeSize:      int64(binary.LittleEndian.Uint16(sb[0x58:])),
	}
	if logBlockSize > 6 || img.inodesPerGroup == 0 || img.inodeSize < minInodeSize {
		return nil, fmt.Errorf("%s: bad superblock geometry: %w", name, errBadImage)
	}
	img.blockSize = 1024 << logBlockSize
	return img, nil
}

func (img *image) Close() error { return img.f.Close() }

func (img *image) readInode(n uint32) (*inode, error) {
	if n == 0 || n > img.inodesCount {
		return nil, fmt.Errorf("inode %d out of range: %w", n, errBadImage)
	}
	group := int64((n - 1) / img.inodesPerGroup)
	index := int64((n - 1) % img.inodesPerGroup)

	// The group descriptors start in the block after the superblock's.
	gdt := img.blockSize
	if img.blockSize == superBlockOffset {
		gdt = 2 * img.blockSize
	}
	gd := make([]byte, groupDescriptorSize)
	if _, err := img.f.ReadAt(gd, gdt+group*groupDescriptorSize); err != nil {
		return nil, fmt.Errorf("reading group descriptor %d: %w", group, err)
	}
	table := int64(binary.LittleEndian.Uint32(gd[8:])) * img.blockSize

	b := make([]byte, minInodeSize)
	if _, err := img.f.ReadAt(b, table+index*img.inodeSize); err != nil {
		return nil, fmt.Errorf("reading inode %d: %w", n, err)
	}
	le := binary.LittleEndian
	ino := &inode{
		number: n,
		mode:   le.Uint16(b[0x00:]),
		uid:    uint32(le.Uint16(b[0x02:])) | uint32(le.Uint16(b[0x78:]))<<16,
		gid:    uint32(le.Uint16(b[0x18:])) | uint32(le.Uint16(b[0x7a:]))<<16,
		links:  le.Uint16(b[0x1a:]),
		flags:  le.Uint32(b[0x20:]),
		size:   int64(le.Uint32(b[0x04:])) | int64(le.Uint32(b[0x6c:]))<<32,
	}
	copy(ino.block[:], b[0x28:])
	if ino.size < 0 {
		return nil, fmt.Errorf("inode %d has a negative size: %w", n, errBadImage)
	}
	return ino, nil
}

// extents returns the extents of an inode, in logical order.
func (img *image) extents(ino *inode) ([]extent, error) {
	if ino.size == 0 {
		return nil, nil
	}
	if ino.flags&inodeFlagExtents == 0 {
		return nil, fmt.Errorf("inode %d is not extent-mapped: %w", ino.number, errBadImage)
	}
	extents, err := img.readExtentNode(ino.block[:], maxExtentDepth)
	if err != nil {
		return nil, fmt.Errorf("extents of inode %d: %w", ino.number, err)
	}
	if !sort.SliceIsSorted(extents, func(i, j int) bool { return extents[i].logical < extents[j].logical }) {
		return nil, fmt.Errorf("extents of inode %d are not sorted: %w", ino.number, errBadImage)
	}
	return extents, nil
}

func (img *image) readExtentNode(node []byte, maxDepth int) ([]extent, error) {
	le := binary.LittleEndian
	entries, depth := int(le.Uint16(node[2:])), int(le.Uint16(node[6:]))
	if le.Uint16(node) != extentMagic || depth > maxDepth || (entries+1)*extentEntrySize > len(node) {
		return nil, fmt.Errorf("bad extent header: %w", errBadImage)
	}
	var res []extent
	for i := range entries {
		e := node[(i+1)*extentEntrySize:]
		if depth == 0 {
			ext := extent{
				logical: le.Uint32(e),
				length:  uint32(le.Uint16(e[4:])),
				start:   uint64(le.Uint16(e[6:]))<<32 | uint64(le.Uint32(e[8:])),
			}
			if ext.length > maxExtentLength {
				return nil, fmt.Errorf("uninitialized extent: %w", errBadImage)
			}
			res = append(res, ext)
			continue
		}
		child := make([]byte, img.blockSize)
		block := int64(le.Uint16(e[8:]))<<32 | int64(le.Uint32(e[4:]))
		if _, err := img.f.ReadAt(child, block*img.blockSize); err != nil {
			return nil, err
		}
		// Every level must get closer to the leaves, or a corrupted image
		// could make this recurse forever.
		sub, err := img.readExtentNode(child, depth-1)
		if err != nil {
			return nil, err
		}
		res = append(res, sub...)
	}
	return res, nil
}

// fileData reads the contents of an inode.
type fileData struct {
	img     *image
	extents []extent
	size    int64
}

// ReadAt implements io.ReaderAt.
func (d *fileData) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	n := 0
	for n < len(p) {
		if off >= d.size {
			return n, io.EOF
		}
		want := min(int64(len(p)-n), d.size-off)
		block := off / d.img.blockSize
		// The last extent starting at or before the block.
		i := sort.Search(len(d.extents), func(i int) bool { return int64(d.extents[i].logical) > block }) - 1
		if i < 0 || block >= int64(d.extents[i].logical)+int64(d.extents[i].length) {
			return n, fmt.Errorf("block %d is not mapped: %w", block, errBadImage)
		}
		e := d.extents[i]
		inExtent := off - int64(e.logical)*d.img.blockSize
		want = min(want, int64(e.length)*d.img.blockSize-inExtent)
		m, err := d.img.f.ReadAt(p[n:n+int(want)], int64(e.start)*d.img.blockSize+inExtent)
		n += m
		off += int64(m)
		if err != nil && (!errors.Is(err, io.EOF) || int64(m) < want) {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF // the image is truncated
			}
			return n, err
		}
	}
	return n, nil
}

// open returns a reader for the contents of an inode.
func (img *image) open(ino *inode) (*io.SectionReader, error) {
	extents, err := img.extents(ino)
	if err != nil {
		return nil, err
	}
	return io.NewSectionReader(&fileData{img: img, extents: extents, size: ino.size}, 0, ino.size), nil
}

// readlink returns the target of a symbolic link.
func (img *image) readlink(ino *inode) (string, error) {
	if ino.size <= maxFastSymlinkLen {
		return string(ino.block[:ino.size]), nil
	}
	r, err := img.open(ino)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	return string(b), err
}

func (img *image) readDir(ino *inode) ([]dirEntry, error) {
	if !ino.isType(modeDir) {
		return nil, &fs.PathError{Op: "readdir", Path: fmt.Sprintf("inode %d", ino.number), Err: errors.New("not a directory")}
	}
	r, err := img.open(ino)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var res []dirEntry
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, fmt.Errorf("truncated directory inode %d: %w", ino.number, errBadImage)
		}
		number := binary.LittleEndian.Uint32(b)
		recLen, nameLen := int(binary.LittleEndian.Uint16(b[4:])), int(b[6])
		if recLen < 8 || recLen > len(b) || 8+nameLen > recLen {
			return nil, fmt.Errorf("bad entry in directory inode %d: %w", ino.number, errBadImage)
		}
		name := string(b[8 : 8+nameLen])
		if number != 0 && name != "." && name != ".." {
			res = append(res, dirEntry{name: name, inode: number})
		}
		b = b[recLen:]
	}
	return res, nil
}

// lookup finds a path in the image, without following symbolic links.
func (img *image) lookup(name string) (*inode, error) {
	ino, err := img.readInode(rootInode)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.FieldsFunc(path.Clean("/"+name), func(r rune) bool { return r == '/' }) {
		if !ino.isType(modeDir) {
			return nil, &fs.PathError{Op: "lookup", Path: name, Err: fs.ErrNotExist}
		}
		children, ok := img.dirs[ino.number]
		if !ok {
			entries, err := img.readDir(ino)
			if err != nil {
				return nil, err
			}
			children = make(map[string]uint32, len(entries))
			for _, e := range entries {
				children[e.name] = e.inode
			}
			img.dirs[ino.number] = children
		}
		found, ok := children[part]
		if !ok {
			return nil, &fs.PathError{Op: "lookup", Path: name, Err: fs.ErrNotExist}
		}
		if ino, err = img.readInode(found); err != nil {
			return nil, err
		}
	}
	return ino, nil
}

// walk calls fn for every entry of the image except the root, parents first.
func (img *image) walk(fn func(name string, ino *inode) error) error {
	root, err := img.readInode(rootInode)
	if err != nil {
		return err
	}
	seen := map[uint32]struct{}{rootInode: {}}
	var walkDir func(prefix string, dir *inode) error
	walkDir = func(prefix string, dir *inode) error {
		entries, err := img.readDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			ino, err := img.readInode(e.inode)
			if err != nil {
				return err
			}
			name := path.Join(prefix, e.name)
			if err := fn(name, ino); err != nil {
				return err
			}
			if !ino.isType(modeDir) {
				continue
			}
			// Directories have one parent; a second visit is a loop.
			if _, ok := seen[e.inode]; ok {
				return fmt.Errorf("directory %s is linked twice: %w", name, errBadImage)
			}
			seen[e.inode] = struct{}{}
			if err := walkDir(name, ino); err != nil {
				return err
			}
		}
		return nil
	}
	return walkDir("", root)
}
