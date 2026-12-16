package pgbackup

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pocketbase/pocketbase/tools/filesystem"
)

// S3Config selects a dedicated PocketBase file bucket.
type S3Config struct {
	Bucket, Region, Endpoint, AccessKey, Secret string
	ForcePathStyle                              bool
}

func (o Options) validateStorage() error {
	if o.S3 != nil {
		if o.StorageDir != "" {
			return errors.New("choose only one of --storage-dir and --s3")
		}
		s := o.S3
		if s.Bucket == "" || s.Endpoint == "" || s.Region == "" || s.AccessKey == "" || s.Secret == "" {
			return errors.New("incomplete S3 configuration")
		}
	}
	return nil
}

func (s *S3Config) open(ctx context.Context) (*filesystem.System, error) {
	bucket, err := filesystem.NewS3(s.Bucket, s.Region, s.Endpoint, s.AccessKey, s.Secret, s.ForcePathStyle)
	if err != nil {
		return nil, errors.New("cannot open S3 storage")
	}
	bucket.SetContext(ctx)
	return bucket, nil
}

func (s *S3Config) export(ctx context.Context, z *zip.Writer) error {
	bucket, err := s.open(ctx)
	if err != nil {
		return err
	}
	defer bucket.Close()
	list, err := bucket.List("")
	if err != nil {
		return errors.New("cannot list S3 storage")
	}
	for _, obj := range list {
		if obj.IsDir || (obj.Size == 0 && strings.HasSuffix(obj.Key, "/")) {
			continue
		}
		if !validPath(obj.Key) {
			return errors.New("unsafe S3 object key")
		}
		reader, err := bucket.GetReader(obj.Key)
		if err != nil {
			return errors.New("cannot read S3 object")
		}
		if err := errors.Join(addFile(ctx, z, "storage/"+obj.Key, reader), reader.Close()); err != nil {
			return errors.New("cannot archive S3 object")
		}
	}
	return nil
}

func walkStorage(dir string, visit func(string, *os.File) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(key string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || !validPath(key) {
			return errors.New("unsafe storage entry")
		}
		r, err := root.Open(key)
		if err != nil {
			return err
		}
		defer r.Close()
		return visit(key, r)
	})
}

func (o Options) restoreStorage(ctx context.Context, dir string) error {
	src := filepath.Join(dir, "storage")
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if o.S3 != nil {
		bucket, err := o.S3.open(ctx)
		if err != nil {
			return err
		}
		defer bucket.Close()
		return walkStorage(src, func(key string, r *os.File) error {
			w, err := bucket.NewWriter(key, nil)
			if err != nil {
				return errors.New("cannot open S3 object for writing")
			}
			if err := errors.Join(copyStream(ctx, w, r), w.Close()); err != nil {
				return errors.New("cannot restore S3 object")
			}
			return nil
		})
	}
	if err := os.MkdirAll(o.StorageDir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(o.StorageDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return walkStorage(src, func(key string, r *os.File) error {
		if err := root.MkdirAll(filepath.Dir(key), 0700); err != nil {
			return err
		}
		// Rename a new file to avoid truncating linked files in the destination.
		tmp := filepath.Join(filepath.Dir(key), ".restore-"+rand.Text())
		w, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer root.Remove(tmp)
		if err := errors.Join(copyStream(ctx, w, r), w.Close()); err != nil {
			return err
		}
		return root.Rename(tmp, key)
	})
}
