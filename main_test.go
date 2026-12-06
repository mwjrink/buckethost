package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
)

func newTestApp(t *testing.T, mutate func(*config)) (*app, *httptest.Server) {
	t.Helper()
	cfg := config{
		dataDir:   filepath.Join(t.TempDir(), "data"),
		port:      "0",
		maxUpload: 8 << 20,
		maxBucket: 8 << 20,
		maxFiles:  100,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	if err := os.MkdirAll(filepath.Join(cfg.dataDir, "_tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	return a, srv
}

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range sortedKeys(files) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range sortedKeys(files) {
		data := []byte(files[name])
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func brotliBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	bw := brotli.NewWriter(&buf)
	if _, err := bw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := bw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func postWrite(t *testing.T, srv *httptest.Server, body []byte, contentType, encoding, bucket string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/write", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	if bucket != "" {
		req.Header.Set("X-Bucket", bucket)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var decoded map[string]any
	json.NewDecoder(resp.Body).Decode(&decoded)
	return resp, decoded
}

func bucketFrom(t *testing.T, body map[string]any) string {
	t.Helper()
	word, _ := body["bucket"].(string)
	if !validWord(word) {
		t.Fatalf("bad bucket in response: %v", body)
	}
	return word
}

func getFile(t *testing.T, srv *httptest.Server, bucket, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/get", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Bucket", bucket)
	if path != "" {
		req.Header.Set("X-Path", path)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestZipRoundTrip(t *testing.T) {
	_, srv := newTestApp(t, nil)
	zipBody := buildZip(t, map[string]string{
		"index.html":   "<h1>hello</h1>",
		"css/site.css": "body{color:red}",
	})

	resp, body := postWrite(t, srv, zipBody, "application/zip", "", "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("write: %d %v", resp.StatusCode, body)
	}
	word := bucketFrom(t, body)

	resp, data := getFile(t, srv, word, "")
	if resp.StatusCode != http.StatusOK || string(data) != "<h1>hello</h1>" {
		t.Fatalf("get index: %d %q", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("index content-type: %q", ct)
	}

	resp, data = getFile(t, srv, word, "css/site.css")
	if resp.StatusCode != http.StatusOK || string(data) != "body{color:red}" {
		t.Fatalf("get css: %d %q", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("css content-type: %q", ct)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/ls", nil)
	req.Header.Set("X-Bucket", word)
	lr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer lr.Body.Close()
	var listing struct {
		Bucket string `json:"bucket"`
		Files  []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.NewDecoder(lr.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	if listing.Bucket != word || len(listing.Files) != 2 {
		t.Fatalf("ls: %+v", listing)
	}

	pr, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Body.Close()
	page, _ := io.ReadAll(pr.Body)
	if pr.StatusCode != http.StatusOK || !strings.Contains(string(page), `href="/`+word+`/"`) ||
		!strings.Contains(string(page), `name="bucket"`) {
		t.Fatalf("admin page missing bucket link: %d", pr.StatusCode)
	}

	resp, data = getPublic(t, srv, "/"+word+"/")
	if resp.StatusCode != http.StatusOK || string(data) != "<h1>hello</h1>" {
		t.Fatalf("public index: %d %q", resp.StatusCode, data)
	}
	resp, data = getPublic(t, srv, "/"+word+"/css/site.css")
	if resp.StatusCode != http.StatusOK || string(data) != "body{color:red}" {
		t.Fatalf("public asset: %d %q", resp.StatusCode, data)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	rr, err := noRedirect.Get(srv.URL + "/" + word)
	if err != nil {
		t.Fatal(err)
	}
	rr.Body.Close()
	if rr.StatusCode != http.StatusMovedPermanently || rr.Header.Get("Location") != "/"+word+"/" {
		t.Fatalf("bucket redirect: %d %q", rr.StatusCode, rr.Header.Get("Location"))
	}
}

func getPublic(t *testing.T, srv *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestGeneratedListingAndOverwrite(t *testing.T) {
	_, srv := newTestApp(t, nil)
	resp, body := postWrite(t, srv, buildZip(t, map[string]string{"notes.txt": "hi"}), "application/zip", "", "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("write: %d", resp.StatusCode)
	}
	word := bucketFrom(t, body)

	resp, data := getFile(t, srv, word, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "notes.txt") {
		t.Fatalf("listing: %d %q", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("listing content-type: %q", ct)
	}
	if !strings.Contains(string(data), `href="/`+word+`/notes.txt"`) {
		t.Fatalf("listing has no link: %q", data)
	}

	resp, body = postWrite(t, srv, buildZip(t, map[string]string{"index.html": "v2"}), "application/zip", "", word)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overwrite: %d %v", resp.StatusCode, body)
	}
	resp, data = getFile(t, srv, word, "")
	if string(data) != "v2" {
		t.Fatalf("index after overwrite: %q", data)
	}
}

func TestMultipartRelativePaths(t *testing.T) {
	_, srv := newTestApp(t, nil)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range []struct{ name, data string }{
		{"index.html", "multi"},
		{"css/x.css", "x{}"},
	} {
		w, err := mw.CreateFormFile("file", f.name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, f.data)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	resp, body := postWrite(t, srv, buf.Bytes(), mw.FormDataContentType(), "", "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("multipart write: %d %v", resp.StatusCode, body)
	}
	word := bucketFrom(t, body)
	resp, data := getFile(t, srv, word, "css/x.css")
	if resp.StatusCode != http.StatusOK || string(data) != "x{}" {
		t.Fatalf("nested multipart: %d %q", resp.StatusCode, data)
	}
}

func TestTarGzipBrotli(t *testing.T) {
	_, srv := newTestApp(t, nil)
	files := map[string]string{"index.html": "archived"}

	cases := []struct {
		name        string
		body        []byte
		contentType string
		encoding    string
	}{
		{"tar", buildTar(t, files), "application/x-tar", ""},
		{"tar.gz sniffed", gzipBytes(t, buildTar(t, files)), "application/octet-stream", ""},
		{"tar with gzip encoding", gzipBytes(t, buildTar(t, files)), "application/x-tar", "gzip"},
		{"tar.brotli", brotliBytes(t, buildTar(t, files)), "application/x-tar", "br"},
	}
	for _, tc := range cases {
		resp, body := postWrite(t, srv, tc.body, tc.contentType, tc.encoding, "")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %d %v", tc.name, resp.StatusCode, body)
		}
		word := bucketFrom(t, body)
		_, data := getFile(t, srv, word, "")
		if string(data) != "archived" {
			t.Fatalf("%s: body %q", tc.name, data)
		}
	}
}

func TestRejectsTraversal(t *testing.T) {
	a, srv := newTestApp(t, nil)
	resp, _ := postWrite(t, srv, buildZip(t, map[string]string{"../escape.txt": "no"}), "application/zip", "", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("zip traversal status: %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(a.cfg.dataDir), "escape.txt")); err == nil {
		t.Fatal("file escaped the data dir")
	}
	entries, _ := os.ReadDir(a.cfg.dataDir)
	for _, e := range entries {
		if e.Name() != "_tmp" {
			t.Fatalf("failed create left bucket behind: %s", e.Name())
		}
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	w, _ := mw.CreateFormFile("file", "../evil.txt")
	io.WriteString(w, "no")
	mw.Close()
	resp, _ = postWrite(t, srv, buf.Bytes(), mw.FormDataContentType(), "", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("multipart traversal status: %d", resp.StatusCode)
	}
}

func TestLimitsAndUnsupported(t *testing.T) {
	a, srv := newTestApp(t, func(c *config) { c.maxBucket = 1024 })
	big := strings.Repeat("a", 4096)
	resp, _ := postWrite(t, srv, buildZip(t, map[string]string{"big.txt": big}), "application/zip", "", "")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status: %d", resp.StatusCode)
	}
	entries, _ := os.ReadDir(a.cfg.dataDir)
	for _, e := range entries {
		if e.Name() != "_tmp" {
			t.Fatalf("oversize create left bucket behind: %s", e.Name())
		}
	}

	resp, _ = postWrite(t, srv, buildTar(t, map[string]string{"x": "y"}), "application/x-tar", "zstd", "")
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("unknown encoding status: %d", resp.StatusCode)
	}
}

func TestAdminDeleteAndCleanup(t *testing.T) {
	a, srv := newTestApp(t, nil)

	create := func() string {
		resp, body := postWrite(t, srv, buildZip(t, map[string]string{"index.html": "x"}), "application/zip", "", "")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d", resp.StatusCode)
		}
		return bucketFrom(t, body)
	}
	keep := create()
	drop := create()

	resp, err := http.PostForm(srv.URL+"/admin/delete", url.Values{"bucket": {drop}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete redirect: %d", resp.StatusCode)
	}
	if r, _ := getFile(t, srv, drop, ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted bucket still served: %d", r.StatusCode)
	}

	old := time.Now().Add(-40 * 24 * time.Hour)
	root := a.bucketDir(keep)
	var paths []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil {
			paths = append(paths, p)
		}
		return nil
	})
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Chtimes(paths[i], old, old); err != nil {
			t.Fatal(err)
		}
	}

	resp, err = http.PostForm(srv.URL+"/admin/cleanup", url.Values{"days": {"7"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if r, _ := getFile(t, srv, keep, ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("aged bucket not cleaned up: %d", r.StatusCode)
	}
}

func TestAdminAuth(t *testing.T) {
	_, srv := newTestApp(t, func(c *config) { c.adminToken = "s3cret" })

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated admin page: %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req.SetBasicAuth("admin", "s3cret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated admin page: %d", resp.StatusCode)
	}

	resp, err = http.PostForm(srv.URL+"/admin/delete", url.Values{"bucket": {"zebra"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated delete: %d", resp.StatusCode)
	}
}

func TestHeaderErrors(t *testing.T) {
	_, srv := newTestApp(t, nil)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/ls", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ls without header: %d", resp.StatusCode)
	}

	if r, _ := getFile(t, srv, "mongoose", ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown bucket: %d", r.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/write", bytes.NewReader(buildZip(t, map[string]string{"a": "b"})))
	req.Header.Set("Content-Type", "application/zip")
	req.Header.Set("X-Bucket", "mongoose")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("write to unknown bucket: %d", resp.StatusCode)
	}
}
