package localcomic

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"strings"
)

type archive struct {
	file  *os.File
	files map[string]*zip.File
}

// Bound central-directory parsing before archive/zip constructs its file list.
// The entry count in the end record is untrusted.
type zipReader struct {
	ctx context.Context
	io.ReaderAt
	remaining int
}

func (r *zipReader) ReadAt(p []byte, off int64) (int, error) {
	if r.ctx.Err() != nil || len(p) > r.remaining {
		return 0, errInvalid
	}
	r.remaining -= len(p)
	return r.ReaderAt.ReadAt(p, off)
}

func openArchive(ctx context.Context, root *os.Root, name string) (*archive, error) {
	f, err := openLocal(root, name, false)
	if err != nil {
		return nil, errInvalid
	}
	a := &archive{file: f, files: make(map[string]*zip.File)}
	if !a.index(ctx) {
		f.Close()
		return nil, errInvalid
	}
	return a, nil
}

func (a *archive) index(ctx context.Context) bool {
	st, err := a.file.Stat()
	if err != nil || st.Size() <= 0 || st.Size() > 512<<20 {
		return false
	}
	reader := &zipReader{ctx, a.file, 4 << 20}
	z, err := zip.NewReader(reader, st.Size())
	if err != nil || len(z.File) > 10000 {
		return false
	}
	reader.remaining = 768 << 20
	var total uint64
	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		if !validName(name) || f.Flags&1 != 0 || a.files[name] != nil || f.Method != zip.Store && f.Method != zip.Deflate {
			return false
		}
		a.files[name] = f
		if f.Mode().IsDir() {
			if !strings.HasSuffix(f.Name, "/") || f.UncompressedSize64 != 0 {
				return false
			}
			continue
		}
		if !f.Mode().IsRegular() || f.UncompressedSize64 > maxImage || f.CompressedSize64 > maxImage+1<<20 || f.UncompressedSize64 > 200*f.CompressedSize64 {
			return false
		}
		total += f.UncompressedSize64
		if total > 1<<30 {
			return false
		}
	}
	return true
}

func member(ctx context.Context, f *zip.File, metadata bool) ([]byte, string, error) {
	r, err := f.Open()
	if err != nil {
		return nil, "", errInvalid
	}
	defer r.Close()
	return content(ctx, r, int64(f.UncompressedSize64), metadata)
}
