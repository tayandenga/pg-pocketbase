package pgbackup

import (
	"archive/zip"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveValidation(t *testing.T) {
	for _, test := range []struct {
		name string
		mode fs.FileMode
		want string
	}{
		{"../evil", 0600, "unsafe"},
		{"/absolute", 0600, "unsafe"},
		{"storage/../../evil", 0600, "unsafe"},
		{`storage\..\evil`, 0600, "unsafe"},
		{`C:/evil`, 0600, "unsafe"},
		{"storage/link", fs.ModeSymlink | 0777, "non-regular"},
		{"storage/pipe", fs.ModeNamedPipe | 0600, "non-regular"},
		{"other", 0600, "missing"},
		{"data.db", 0600, "invalid SQLite"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "input.zip")
			f, err := os.Create(file)
			check(t, err)
			w := zip.NewWriter(f)
			h := &zip.FileHeader{Name: test.name}
			h.SetMode(test.mode)
			entry, err := w.CreateHeader(h)
			check(t, err)
			_, err = io.WriteString(entry, "not sqlite")
			check(t, err)
			check(t, w.Close())
			check(t, f.Close())
			err = Import(t.Context(), file, Options{})
			if err == nil || (!strings.Contains(err.Error(), test.want) && !errors.Is(err, zip.ErrInsecurePath)) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestStorageLinksAndAtomicWrite(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	for _, file := range []string{"data.db", "auxiliary.db", "storage/key/file"} {
		full := filepath.Join(dir, file)
		check(t, os.MkdirAll(filepath.Dir(full), 0700))
		check(t, os.WriteFile(full, []byte("content"), 0600))
	}
	opt := Options{StorageDir: t.TempDir()}
	check(t, os.Symlink(outside, filepath.Join(opt.StorageDir, "key")))
	if err := opt.restoreStorage(t.Context(), dir); err == nil {
		t.Fatal("followed a link on import")
	}
	output := filepath.Join(outside, "archive.zip")
	check(t, os.WriteFile(output, []byte("original"), 0600))
	if err := opt.writeArchive(t.Context(), dir, output); err == nil {
		t.Fatal("followed a link on export")
	}
	data, err := os.ReadFile(output)
	check(t, err)
	entries, err := os.ReadDir(outside)
	check(t, err)
	if string(data) != "original" || len(entries) != 1 {
		t.Fatal("partial output left after failure")
	}
}

func TestS3Storage(t *testing.T) {
	const key = "items/record/file.txt"
	put := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("unsigned request")
		}
		switch {
		case r.URL.Query().Get("list-type") == "2":
			io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key><Size>4</Size></Contents></ListBucketResult>")
		case r.URL.Path != "/files/"+key:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		case r.Method == "GET":
			io.WriteString(w, "body")
		case r.Method == "PUT":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			put <- string(b)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()
	opt := Options{S3: &S3Config{Endpoint: server.URL, Region: "region", Bucket: "files", AccessKey: "key", Secret: "secret", ForcePathStyle: true}}
	dir := t.TempDir()
	for _, file := range []string{"data.db", "auxiliary.db"} {
		check(t, os.WriteFile(filepath.Join(dir, file), []byte("db"), 0600))
	}
	output := filepath.Join(t.TempDir(), "backup.zip")
	check(t, opt.writeArchive(t.Context(), dir, output))
	dst := t.TempDir()
	check(t, extract(t.Context(), output, dst, true))
	check(t, opt.restoreStorage(t.Context(), dst))
	select {
	case got := <-put:
		if got != "body" {
			t.Fatalf("unexpected object body %q", got)
		}
	default:
		t.Fatal("missing upload")
	}
}

func TestStripNUL(t *testing.T) {
	in := `{"n":9007199254740993,"raw":"a` + "\x00" + `b","e":"\u0000","pair":"\\u0000","odd":"\\\u0000"}`
	want := `{"n":9007199254740993,"raw":"ab","e":"","pair":"\\u0000","odd":"\\"}`
	if got := stripNUL(in); got != want {
		t.Fatalf("got %s", got)
	}
}
