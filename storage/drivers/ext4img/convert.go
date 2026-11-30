package ext4img

import (
	"archive/tar"
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
	"go.podman.io/storage/pkg/archive"
)

const (
	// maxImageSize bounds the size of a layer image. tar2ext4 only reserves
	// room for group descriptors, which stays a hole in the file.
	maxImageSize = 1 << 40

	xattrPAXPrefix = "SCHILY.xattr."
	pipeBufferSize = 1 << 20
)

// convert writes the layer in the (uncompressed) tar stream r to f as a
// read-only ext4 file system, with OCI whiteouts converted to overlay ones.
// It returns the total size of the regular files in the layer.
func convert(r io.Reader, f *os.File) (int64, error) {
	type result struct {
		size int64
		err  error
	}
	pr, pw := io.Pipe()
	done := make(chan result, 1)
	go func() {
		bw := bufio.NewWriterSize(pw, pipeBufferSize)
		size, err := normalize(r, bw)
		if err == nil {
			err = bw.Flush()
		}
		_ = pw.CloseWithError(err) // nil means EOF
		done <- result{size, err}
	}()

	err := tar2ext4.ConvertTarToExt4(pr, f, tar2ext4.ConvertWhiteout, tar2ext4.MaximumDiskSize(maxImageSize))
	if err == nil {
		// Let the writer finish: it may still have tar padding to send.
		_, err = io.Copy(io.Discard, pr)
	}
	_ = pr.CloseWithError(err) // unblocks normalize if the conversion failed
	res := <-done
	if err != nil {
		return 0, err // wraps the error of normalize if that is what failed
	}
	return res.size, res.err
}

// normalize copies a layer tar stream, leaving out the entries that are not
// part of the file system and that tar2ext4 would turn into files: PAX global
// headers and aufs metadata. It mirrors what archive.UnpackLayer accepts.
func normalize(r io.Reader, w io.Writer) (size int64, _ error) {
	tr, tw := tar.NewReader(r), tar.NewWriter(w)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return size, tw.Close()
		}
		if err != nil {
			return size, err
		}

		typeflag := hdr.Typeflag
		switch typeflag {
		case tar.TypeReg, tar.TypeLink, tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeDir, tar.TypeFifo:
		case tar.TypeGNUSparse:
			typeflag = tar.TypeReg // the reader expands the holes
		case tar.TypeXGlobalHeader:
			continue
		default:
			return size, fmt.Errorf("%s: unhandled tar header type %d", hdr.Name, hdr.Typeflag)
		}
		name := path.Clean("/" + hdr.Name)[1:]
		if strings.HasPrefix(name, archive.WhiteoutMetaPrefix) && name != archive.WhiteoutOpaqueDir {
			continue
		}

		out := &tar.Header{
			Typeflag:   typeflag,
			Name:       hdr.Name,
			Linkname:   hdr.Linkname,
			Mode:       hdr.Mode & 0o7777,
			Uid:        hdr.Uid,
			Gid:        hdr.Gid,
			ModTime:    hdr.ModTime,
			AccessTime: hdr.AccessTime,
			ChangeTime: hdr.ChangeTime,
			Devmajor:   hdr.Devmajor,
			Devminor:   hdr.Devminor,
			PAXRecords: make(map[string]string),
			Format:     tar.FormatPAX,
		}
		if typeflag == tar.TypeReg {
			out.Size = hdr.Size
			size += hdr.Size
		}
		for k, v := range hdr.PAXRecords {
			if strings.HasPrefix(k, xattrPAXPrefix) {
				out.PAXRecords[k] = v
			}
		}
		if err := tw.WriteHeader(out); err != nil {
			return size, fmt.Errorf("%s: %w", hdr.Name, err)
		}
		if typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return size, fmt.Errorf("%s: %w", hdr.Name, err)
			}
		}
	}
}
