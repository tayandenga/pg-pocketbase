package pgbackup

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func validPath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, ":\\\x00") && filepath.IsLocal(name)
}

// Validate even skipped entries. Only materialize the selected files in a
// new private directory, never directly into an existing storage tree.
func (o Options) extract(ctx context.Context, input, dir string, storage bool) error {
	if o.MaxEntries < 0 || o.MaxExpandedBytes < 0 {
		return errors.New("archive limits cannot be negative")
	}
	z, err := zip.OpenReader(input)
	if err != nil {
		return err
	}
	defer z.Close()
	if o.MaxEntries > 0 && len(z.File) > o.MaxEntries {
		return errors.New("archive exceeds entry limit")
	}
	budget := extractionBudget{remaining: o.MaxExpandedBytes}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := map[string]bool{}
	for _, entry := range z.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !validPath(name) || seen[name] {
			return fmt.Errorf("unsafe or duplicate archive path %q", entry.Name)
		}
		seen[name] = true
		mode := entry.Mode()
		if mode.Type() == fs.ModeDir && strings.HasSuffix(entry.Name, "/") && entry.UncompressedSize64 == 0 {
			continue
		}
		if !mode.IsRegular() || entry.Name != name {
			return errors.New("non-regular archive entry")
		}
		if name != "data.db" && name != "auxiliary.db" && !(storage && strings.HasPrefix(name, "storage/")) {
			continue
		}
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		r, err := entry.Open()
		if err != nil {
			return err
		}
		w, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			r.Close()
			return err
		}
		var dst io.Writer = w
		if o.MaxExpandedBytes > 0 {
			budget.dst = w
			dst = &budget
		}
		if err := errors.Join(copyStream(ctx, dst, r), r.Close(), w.Close()); err != nil {
			return err
		}
	}
	info, err := root.Stat("data.db")
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("missing or empty data.db")
	}
	return nil
}

// Count actual writes across files, independently of ZIP size metadata.
type extractionBudget struct {
	dst       io.Writer
	remaining int64
}

func (b *extractionBudget) Write(p []byte) (int, error) {
	if int64(len(p)) > b.remaining {
		return 0, errors.New("archive exceeds expanded byte limit")
	}
	n, err := b.dst.Write(p)
	b.remaining -= int64(n)
	return n, err
}

func (o Options) writeArchive(ctx context.Context, dir, output string) error {
	tmp, err := os.CreateTemp(filepath.Dir(output), ".pgbackup-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	z := zip.NewWriter(tmp)
	err = o.addFiles(ctx, z, dir, tmp, output)
	if err := errors.Join(err, z.Close(), tmp.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), output)
}

func (o Options) addFiles(ctx context.Context, z *zip.Writer, dir string, tmp *os.File, output string) error {
	for _, name := range []string{"data.db", "auxiliary.db"} {
		r, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if err := errors.Join(addFile(ctx, z, name, r), r.Close()); err != nil {
			return err
		}
	}
	if o.S3 != nil {
		return o.S3.export(ctx, z)
	}
	if o.StorageDir == "" {
		return nil
	}
	info, err := tmp.Stat()
	if err != nil {
		return err
	}
	old, _ := os.Stat(output)
	return walkStorage(o.StorageDir, func(name string, r *os.File) error {
		fi, err := r.Stat()
		if err != nil {
			return err
		}
		if os.SameFile(info, fi) || os.SameFile(old, fi) {
			return errors.New("archive must be outside storage")
		}
		return addFile(ctx, z, "storage/"+name, r)
	})
}

func addFile(ctx context.Context, z *zip.Writer, name string, r io.Reader) error {
	if !validPath(name) {
		return errors.New("unsafe storage key")
	}
	w, err := z.Create(name)
	if err != nil {
		return err
	}
	return copyStream(ctx, w, r)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func copyStream(ctx context.Context, w io.Writer, r io.Reader) error {
	_, err := io.Copy(w, contextReader{ctx, r})
	return err
}
