package localcomic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/MERURUXD/shiki/internal/images"
	_ "golang.org/x/image/webp"
)

const (
	maxImage  = 32 << 20
	maxXML    = 1 << 20
	maxPixels = 32 << 20
)

var (
	errInvalid = errors.New("invalid or unavailable local comic")
	// ErrRoot reports that a local comic root directory is unavailable or not authorized.
	ErrRoot = errors.New("local comic root unavailable")
	errRoot = ErrRoot
)

func validName(name string) bool {
	return len(name) <= 1024 && name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, ":\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func isImage(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

func isArchive(name string) bool {
	ext := path.Ext(name)
	return strings.EqualFold(ext, ".cbz") || strings.EqualFold(ext, ".zip")
}

func statLocal(root *os.Root, name string) (os.FileInfo, error) {
	if !validName(name) {
		return nil, errInvalid
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return nil, errInvalid
	}
	info, err := root.Lstat(local)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errInvalid
	}
	return info, nil
}

func openLocal(root *os.Root, name string, dir bool) (*os.File, error) {
	if name != "." && !validName(name) {
		return nil, errInvalid
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return nil, errInvalid
	}
	info, err := root.Lstat(local)
	if err != nil || !(dir && info.IsDir() || !dir && info.Mode().IsRegular()) {
		return nil, errInvalid
	}
	f, err := root.OpenFile(local, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, errInvalid
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Mode().Type() != info.Mode().Type() {
		f.Close()
		return nil, errInvalid
	}
	return f, nil
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func content(ctx context.Context, r io.Reader, size int64, metadata bool) ([]byte, string, error) {
	data, mime, _, err := contentWithVerify(ctx, r, size, metadata, nil)
	return data, mime, err
}

func contentWithVerify(ctx context.Context, r io.Reader, size int64, metadata bool, verify func([sha256.Size]byte) (bool, func())) ([]byte, string, [sha256.Size]byte, error) {
	limit := int64(maxImage)
	if metadata {
		limit = maxXML
	}
	if size <= 0 || size > limit {
		return nil, "", [sha256.Size]byte{}, errInvalid
	}
	data := make([]byte, size)
	src := cancelReader{ctx, r}
	if _, err := io.ReadFull(src, data); err != nil {
		return nil, "", [sha256.Size]byte{}, errInvalid
	}
	var extra [1]byte
	if n, err := src.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, "", [sha256.Size]byte{}, errInvalid
	}
	if metadata {
		return data, "", [sha256.Size]byte{}, nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 65535 || cfg.Height > 65535 || cfg.Width > maxPixels/cfg.Height {
		return nil, "", [sha256.Size]byte{}, errInvalid
	}
	switch format {
	case "webp":
		// VP8 allocates from the RIFF chunk length before it reads the payload.
		if len(data) < 12 || uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
			return nil, "", [sha256.Size]byte{}, errInvalid
		}
	case "jpeg", "png", "gif":
	default:
		return nil, "", [sha256.Size]byte{}, errInvalid
	}
	var sum [sha256.Size]byte
	fullDecode := true
	var onDecoded func()
	if verify != nil {
		sum = sha256.Sum256(data)
		fullDecode, onDecoded = verify(sum)
	}
	if fullDecode {
		if _, _, err = image.Decode(cancelReader{ctx, bytes.NewReader(data)}); err != nil {
			return nil, "", [sha256.Size]byte{}, errInvalid
		}
		if onDecoded != nil {
			onDecoded()
		}
	}
	return data, "image/" + format, sum, nil
}

func loose(ctx context.Context, root *os.Root, name string, metadata bool) ([]byte, string, error) {
	f, err := openLocal(root, name, false)
	if err != nil {
		return nil, "", errInvalid
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", errInvalid
	}
	return content(ctx, f, st.Size(), metadata)
}

func Read(ctx context.Context, root string, p Page) (*images.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, errRoot
	}
	defer r.Close()
	return readRoot(ctx, r, p)
}

// Keep the verified directory handle pinned across the operation.
func readRoot(ctx context.Context, r *os.Root, p Page) (*images.Image, error) {
	var data []byte
	var mime string
	var err error
	switch {
	case p.Entry == "" && isImage(p.Path):
		data, mime, err = loose(ctx, r, p.Path, false)
	case isArchive(p.Path) && isImage(p.Entry) && validName(p.Entry):
		a, e := openArchive(ctx, r, p.Path)
		if e != nil {
			return nil, e
		}
		defer a.file.Close()
		entry := a.files[p.Entry]
		if entry == nil {
			return nil, errInvalid
		}
		data, mime, err = member(ctx, entry, false)
	default:
		return nil, errInvalid
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errInvalid
	}
	return images.FromBytes(mime, data, time.Time{}), nil
}
