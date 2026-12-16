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
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/filesystem/blob"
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
	const key = "items/record/file.pdf"
	const original = "Sample file.pdf"
	const body = "%PDF-1.7\ncontent"
	const disposition = `inline; filename="Sample file.pdf"`
	var mu sync.Mutex
	var object []byte
	var headers http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") == "" {
			t.Error("unsigned request")
		}
		switch {
		case r.URL.Query().Get("list-type") == "2":
			io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key><Size>"+strconv.Itoa(len(object))+"</Size></Contents></ListBucketResult>")
		case r.URL.Path != "/files/"+key:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		case r.Method == "HEAD" || r.Method == "GET":
			for name, values := range headers {
				if strings.HasPrefix(name, "Content-") || strings.HasPrefix(name, "X-Amz-Meta-") || name == "Cache-Control" {
					w.Header()[name] = values
				}
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(object)))
			if r.Method == "GET" {
				w.Write(object)
			}
		case r.Method == "PUT":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			object, headers = b, r.Header.Clone()
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()
	opt := Options{S3: &S3Config{Endpoint: server.URL, Region: "region", Bucket: "files", AccessKey: "key", Secret: "secret", ForcePathStyle: true}}
	dir := t.TempDir()
	src, err := filesystem.NewLocal(filepath.Join(dir, "storage"))
	check(t, err)
	writer, err := src.NewWriter(key, &blob.WriterOptions{ContentType: "application/pdf", ContentDisposition: disposition,
		CacheControl: "private", ContentLanguage: "en", Metadata: map[string]string{filesystem.MetadataOriginalName: original, "custom": "a/b"}})
	check(t, err)
	_, err = io.WriteString(writer, body)
	check(t, err)
	check(t, writer.Close())
	check(t, src.Close())
	verifyPDF := func(fs *filesystem.System) {
		t.Helper()
		defer fs.Close()
		a, err := fs.Attributes(key)
		check(t, err)
		if a.ContentType != "application/pdf" || a.ContentDisposition != disposition || a.Metadata[filesystem.MetadataOriginalName] != original ||
			a.Metadata["custom"] != "a/b" || a.CacheControl != "private" || a.ContentLanguage != "en" {
			t.Fatalf("incorrect file metadata: %+v", a)
		}
		res := httptest.NewRecorder()
		check(t, fs.Serve(res, httptest.NewRequest("GET", "/", nil), key, a.Metadata[filesystem.MetadataOriginalName]))
		if res.Code != http.StatusOK || res.Body.String() != body || res.Header().Get("Content-Type") != "application/pdf" || res.Header().Get("Content-Disposition") != disposition {
			t.Fatalf("incorrect PDF response: %d %v %q", res.Code, res.Header(), res.Body)
		}
	}
	check(t, opt.restoreStorage(t.Context(), dir))
	remote, err := opt.S3.open(t.Context())
	check(t, err)
	verifyPDF(remote)

	for _, file := range []string{"data.db", "auxiliary.db"} {
		check(t, os.WriteFile(filepath.Join(dir, file), []byte("db"), 0600))
	}
	output := filepath.Join(t.TempDir(), "backup.zip")
	check(t, opt.writeArchive(t.Context(), dir, output))
	dst := t.TempDir()
	check(t, Options{}.extract(t.Context(), output, dst, true))
	local := Options{StorageDir: t.TempDir()}
	check(t, local.restoreStorage(t.Context(), dst))
	restored, err := filesystem.NewLocal(local.StorageDir)
	check(t, err)
	verifyPDF(restored)
}

func TestS3SourceReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		t.Errorf("unexpected upload of %d bytes to %s", n, r.URL.Path)
	}))
	defer server.Close()
	cfg := S3Config{Endpoint: server.URL, Region: "region", Bucket: "files", AccessKey: "key", Secret: "secret", ForcePathStyle: true}
	bucket, err := cfg.open(t.Context())
	check(t, err)
	defer bucket.Close()
	src := io.MultiReader(strings.NewReader(strings.Repeat("x", 1500)), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := uploadObject(t.Context(), bucket, "partial", src, nil); err == nil {
		t.Fatal("ignored source failure")
	}
}

func TestStripNUL(t *testing.T) {
	in := `{"n":9007199254740993,"raw":"a` + "\x00" + `b","e":"\u0000","pair":"\\u0000","odd":"\\\u0000"}`
	want := `{"n":9007199254740993,"raw":"ab","e":"","pair":"\\u0000","odd":"\\"}`
	if got := stripNUL(in); got != want {
		t.Fatalf("got %s", got)
	}
}

func TestExtractionLimits(t *testing.T) {
	dir := t.TempDir()
	opt := Options{StorageDir: t.TempDir()}
	for _, file := range []string{"data.db", "auxiliary.db"} {
		check(t, os.WriteFile(filepath.Join(dir, file), []byte("1234"), 0600))
	}
	check(t, os.WriteFile(filepath.Join(opt.StorageDir, "large"), []byte(strings.Repeat("x", 1<<20)), 0600))
	file := filepath.Join(t.TempDir(), "limits.zip")
	check(t, opt.writeArchive(t.Context(), dir, file))
	for _, tc := range []struct {
		entries  int
		expanded int64
		storage  bool
		want     string
	}{
		{-1, 0, false, "negative"},
		{0, -1, false, "negative"},
		{2, 0, false, "entry limit"},
		{3, 7, false, "byte limit"},
		{3, 8, false, ""},
		{3, (1 << 20) + 7, true, "byte limit"},
		{3, (1 << 20) + 8, true, ""},
		{0, 0, true, ""},
	} {
		o := ImportOptions{MaxEntries: tc.entries, MaxExpandedBytes: tc.expanded}
		err := o.extract(t.Context(), file, t.TempDir(), tc.storage)
		if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

const errorMarker = "synthetic-private-marker"

func failingS3(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>"+errorMarker+"</Message></Error>")
	}))
	t.Cleanup(server.Close)
	return server
}

func TestS3FailureRedaction(t *testing.T) {
	cfg := S3Config{Endpoint: failingS3(t).URL, Region: "region", Bucket: "files", AccessKey: "key", Secret: errorMarker, ForcePathStyle: true}
	z := zip.NewWriter(io.Discard)
	defer z.Close()
	if err := cfg.export(t.Context(), z); err == nil || strings.Contains(err.Error(), errorMarker) || !strings.Contains(err.Error(), "cannot list S3") {
		t.Fatal("expected a redacted S3 list error")
	}
}
