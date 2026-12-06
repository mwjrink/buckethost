package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type config struct {
	dataDir    string
	port       string
	maxUpload  int64
	maxBucket  int64
	maxFiles   int
	adminToken string
}

type app struct {
	cfg config
}

var wordRe = regexp.MustCompile(`^[a-z]{2,24}$`)

func main() {
	health := flag.Bool("healthcheck", false, "probe the local server and exit nonzero if it is down")
	flag.Parse()

	cfg := loadConfig()
	if *health {
		os.Exit(healthcheck(cfg.port))
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func loadConfig() config {
	return config{
		dataDir:    env("DATA_DIR", "/data"),
		port:       env("PORT", "8000"),
		maxUpload:  int64(envInt("MAX_UPLOAD_MB", 32)) << 20,
		maxBucket:  int64(envInt("MAX_BUCKET_MB", 128)) << 20,
		maxFiles:   envInt("MAX_FILES", 2000),
		adminToken: os.Getenv("ADMIN_TOKEN"),
	}
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func healthcheck(port string) int {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 2*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	conn.Close()
	return 0
}

func run(cfg config) error {
	if err := os.MkdirAll(filepath.Join(cfg.dataDir, "_tmp"), 0o755); err != nil {
		return err
	}
	a := &app{cfg: cfg}
	a.cleanTmp()

	srv := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("buckethost listening on :%s (data %s)", cfg.port, cfg.dataDir)
	return srv.ListenAndServe()
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /write", a.handleWrite)
	mux.HandleFunc("GET /ls", a.handleList)
	mux.HandleFunc("GET /get", a.handleGet)
	mux.HandleFunc("GET /{word}", a.handlePublicRedirect)
	mux.HandleFunc("GET /{word}/{$}", a.handlePublic)
	mux.HandleFunc("GET /{word}/{path...}", a.handlePublic)
	mux.HandleFunc("GET /{$}", a.adminOnly(a.handleAdminPage))
	mux.HandleFunc("POST /admin/delete", a.adminOnly(a.handleAdminDelete))
	mux.HandleFunc("POST /admin/cleanup", a.adminOnly(a.handleAdminCleanup))
	return mux
}

func (a *app) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.adminToken == "" {
			next(w, r)
			return
		}
		_, pass, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(a.cfg.adminToken)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="buckethost"`)
			httpError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		next(w, r)
	}
}

func (a *app) handleWrite(w http.ResponseWriter, r *http.Request) {
	word := strings.TrimSpace(r.Header.Get("X-Bucket"))
	created := false
	if word == "" {
		var err error
		word, err = a.newBucket()
		if err != nil {
			log.Printf("create bucket: %v", err)
			httpError(w, http.StatusInternalServerError, "could not allocate a bucket")
			return
		}
		created = true
	} else if !validWord(word) || !a.bucketExists(word) {
		httpError(w, http.StatusNotFound, "unknown bucket")
		return
	}

	budget := a.cfg.maxBucket - a.bucketUsed(word)
	if budget <= 0 {
		if created {
			os.RemoveAll(a.bucketDir(word))
		}
		httpError(w, http.StatusRequestEntityTooLarge, "bucket quota exceeded")
		return
	}

	count, err := a.ingest(w, r, word, &budget)
	if err != nil {
		if created {
			os.RemoveAll(a.bucketDir(word))
		}
		a.writeErr(w, err)
		return
	}

	if created {
		log.Printf("created bucket %s (%d files)", word, count)
	} else {
		log.Printf("updated bucket %s (%d files)", word, count)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"bucket": word, "files": count})
}

func (a *app) handleList(w http.ResponseWriter, r *http.Request) {
	word := strings.TrimSpace(r.Header.Get("X-Bucket"))
	if word == "" {
		httpError(w, http.StatusBadRequest, "missing X-Bucket header")
		return
	}
	if !validWord(word) || !a.bucketExists(word) {
		httpError(w, http.StatusNotFound, "unknown bucket")
		return
	}

	root := a.bucketDir(word)
	type fileInfo struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	files := []fileInfo{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		files = append(files, fileInfo{Name: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"bucket": word, "files": files})
}

func (a *app) handleGet(w http.ResponseWriter, r *http.Request) {
	word := strings.TrimSpace(r.Header.Get("X-Bucket"))
	if word == "" {
		httpError(w, http.StatusBadRequest, "missing X-Bucket header")
		return
	}
	if !validWord(word) || !a.bucketExists(word) {
		httpError(w, http.StatusNotFound, "unknown bucket")
		return
	}

	xp := strings.TrimSpace(r.Header.Get("X-Path"))
	if xp == "" || xp == "/" {
		xp = "index.html"
	}
	rel, err := sanitizeRel(xp)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid path")
		return
	}
	a.serveBucketPath(w, r, word, rel, true)
}

func (a *app) handlePublicRedirect(w http.ResponseWriter, r *http.Request) {
	word := r.PathValue("word")
	if !validWord(word) || !a.bucketExists(word) {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/"+word+"/", http.StatusMovedPermanently)
}

func (a *app) handlePublic(w http.ResponseWriter, r *http.Request) {
	word := r.PathValue("word")
	if !validWord(word) || !a.bucketExists(word) {
		http.NotFound(w, r)
		return
	}
	rel := r.PathValue("path")
	if rel == "" {
		rel = "index.html"
	}
	rel, err := sanitizeRel(rel)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	a.serveBucketPath(w, r, word, rel, false)
}

func (a *app) serveBucketPath(w http.ResponseWriter, r *http.Request, word, rel string, api bool) {
	fail := func(status int, msg string) {
		if api {
			httpError(w, status, msg)
			return
		}
		http.Error(w, msg, status)
	}

	root := a.bucketDir(word)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		fail(http.StatusInternalServerError, "storage error")
		return
	}
	full := filepath.Join(realRoot, filepath.FromSlash(rel))
	realFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		if rel == "index.html" {
			a.serveListing(w, r, word, realRoot, realRoot)
			return
		}
		fail(http.StatusNotFound, "not found")
		return
	}
	if !within(realRoot, realFull) {
		fail(http.StatusNotFound, "not found")
		return
	}

	fi, err := os.Stat(realFull)
	if err != nil {
		fail(http.StatusNotFound, "not found")
		return
	}
	if fi.IsDir() {
		idx := filepath.Join(realFull, "index.html")
		if idxInfo, err := os.Stat(idx); err == nil && idxInfo.Mode().IsRegular() {
			a.serveFile(w, r, idx, idxInfo)
			return
		}
		a.serveListing(w, r, word, realRoot, realFull)
		return
	}
	if !fi.Mode().IsRegular() {
		fail(http.StatusNotFound, "not found")
		return
	}
	a.serveFile(w, r, realFull, fi)
}

func (a *app) serveFile(w http.ResponseWriter, r *http.Request, name string, fi os.FileInfo) {
	f, err := os.Open(name)
	if err != nil {
		httpError(w, http.StatusNotFound, "not found")
		return
	}
	defer f.Close()

	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, fi.ModTime().UnixNano(), fi.Size()))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func (a *app) serveListing(w http.ResponseWriter, r *http.Request, word, root, dir string) {
	type entry struct {
		Name string
		Size int64
		Mod  time.Time
	}
	entries := []entry{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		entries = append(entries, entry{Name: filepath.ToSlash(rel), Size: info.Size(), Mod: info.ModTime()})
		return nil
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>bucket listing</title>")
	b.WriteString("<style>body{font:14px/1.5 ui-monospace,monospace;max-width:48rem;margin:2rem auto;padding:0 1rem}ul{list-style:none;padding:0}li{margin:.2rem 0}span{color:#666}a{color:#0645ad}</style>")
	b.WriteString("</head><body><h1>bucket listing</h1><ul>")
	if len(entries) == 0 {
		b.WriteString("<li>empty</li>")
	}
	for _, e := range entries {
		fmt.Fprintf(&b, `<li><a href="%s">%s</a> <span>%s · %s</span></li>`,
			html.EscapeString(bucketHref(word, e.Name)), html.EscapeString(e.Name),
			fmtBytes(e.Size), e.Mod.Format("2006-01-02 15:04"))
	}
	b.WriteString("</ul></body></html>")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, b.String())
}

func bucketHref(word, rel string) string {
	parts := strings.Split(rel, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return "/" + word + "/" + strings.Join(parts, "/")
}

func (a *app) writeErr(w http.ResponseWriter, err error) {
	status, msg := statusFor(err)
	if status >= 500 {
		log.Printf("request failed: %v", err)
	}
	httpError(w, status, msg)
}

func statusFor(err error) (int, string) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return http.StatusRequestEntityTooLarge, "request body too large"
	case errors.Is(err, errTooLarge):
		return http.StatusRequestEntityTooLarge, "upload exceeds size limits"
	case errors.Is(err, errTooMany):
		return http.StatusRequestEntityTooLarge, "too many files"
	case errors.Is(err, errBadPath), errors.Is(err, errBadEntry), errors.Is(err, errBadData):
		return http.StatusBadRequest, "invalid path or malformed upload"
	case errors.Is(err, errUnsupported):
		return http.StatusUnsupportedMediaType, "unsupported body: send multipart, zip, tar, tar.gz, or a compressed tar via Content-Encoding"
	default:
		return http.StatusInternalServerError, "internal error"
	}
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func validWord(w string) bool { return wordRe.MatchString(w) }

func sanitizeRel(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", errBadPath
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "/") {
		return "", errBadPath
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errBadPath
		}
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errBadPath
	}
	return clean, nil
}

func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func fmtBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
