package pgbackup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/filesystem/blob"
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
		if !validPath(obj.Key) || strings.HasSuffix(obj.Key, ".attrs") {
			return errors.New("unsafe S3 object key")
		}
		attrs, err := bucket.Attributes(obj.Key)
		if err != nil {
			return errors.New("cannot read S3 object attributes")
		}
		reader, err := bucket.GetReader(obj.Key)
		if err != nil {
			return errors.New("cannot read S3 object")
		}
		// PocketBase's fileblob driver stores these keys in a JSON sidecar.
		// Multipart ETags need not be MD5s, so hash the archived bytes.
		sum := md5.New()
		path := "storage/" + obj.Key
		if err := errors.Join(addFile(ctx, z, path, io.TeeReader(reader, sum)), reader.Close()); err != nil {
			return errors.New("cannot archive S3 object")
		}
		sidecar, err := json.Marshal(map[string]any{
			"user.cache_control":       attrs.CacheControl,
			"user.content_disposition": attrs.ContentDisposition,
			"user.content_encoding":    attrs.ContentEncoding,
			"user.content_language":    attrs.ContentLanguage,
			"user.content_type":        attrs.ContentType,
			"user.metadata":            attrs.Metadata,
			"md5":                      sum.Sum(nil),
		})
		if err != nil {
			return err
		}
		if err := addFile(ctx, z, path+".attrs", bytes.NewReader(sidecar)); err != nil {
			return err
		}
	}
	return nil
}

func uploadObject(ctx context.Context, bucket *filesystem.System, key string, r io.Reader, opts *blob.WriterOptions) error {
	upload, cancel := context.WithCancel(ctx)
	defer cancel()
	bucket.SetContext(upload)
	defer bucket.SetContext(ctx)
	w, err := bucket.NewWriter(key, opts)
	if err != nil {
		return errors.New("cannot open S3 object for writing")
	}
	if err := copyStream(upload, w, r); err != nil {
		// Close normally commits the upload, even after a source read error.
		cancel()
		_ = w.Close()
		return errors.New("cannot restore S3 object")
	}
	if err := w.Close(); err != nil {
		return errors.New("cannot restore S3 object")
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
		local, err := filesystem.NewLocal(src)
		if err != nil {
			return err
		}
		defer local.Close()
		return walkStorage(src, func(key string, r *os.File) error {
			if strings.HasSuffix(key, ".attrs") {
				return nil
			}
			attrs, err := local.Attributes(key)
			if err != nil {
				return errors.New("cannot read storage attributes")
			}
			return uploadObject(ctx, bucket, key, r, &blob.WriterOptions{
				CacheControl: attrs.CacheControl, ContentDisposition: attrs.ContentDisposition,
				ContentEncoding: attrs.ContentEncoding, ContentLanguage: attrs.ContentLanguage,
				ContentType: attrs.ContentType, Metadata: attrs.Metadata,
			})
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
