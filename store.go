package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

var (
	errBadPath     = errors.New("invalid path")
	errBadEntry    = errors.New("invalid archive entry")
	errBadData     = errors.New("malformed upload")
	errTooLarge    = errors.New("upload too large")
	errTooMany     = errors.New("too many files")
	errUnsupported = errors.New("unsupported upload")
)

func (a *app) bucketDir(word string) string { return filepath.Join(a.cfg.dataDir, word) }
func (a *app) tmpDir() string               { return filepath.Join(a.cfg.dataDir, "_tmp") }

func (a *app) bucketExists(word string) bool {
	fi, err := os.Stat(a.bucketDir(word))
	return err == nil && fi.IsDir()
}

func (a *app) newBucket() (string, error) {
	for range 64 {
		idx, err := randIndex(len(animals))
		if err != nil {
			return "", err
		}
		word := animals[idx]
		err = os.Mkdir(a.bucketDir(word), 0o755)
		if err == nil {
			return word, nil
		}
		if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("no free bucket word")
}

func randIndex(n int) (int, error) {
	if n <= 0 {
		return 0, errors.New("empty word list")
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

func (a *app) cleanTmp() {
	entries, err := os.ReadDir(a.tmpDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		os.RemoveAll(filepath.Join(a.tmpDir(), e.Name()))
	}
}

func (a *app) bucketUsed(word string) int64 {
	_, size, _ := bucketStats(a.bucketDir(word))
	return size
}

func bucketStats(root string) (files int, size int64, modified time.Time) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(modified) {
			modified = info.ModTime()
		}
		if d.IsDir() {
			return nil
		}
		if info.Mode().IsRegular() {
			files++
			size += info.Size()
		}
		return nil
	})
	if modified.IsZero() {
		if fi, err := os.Stat(root); err == nil {
			modified = fi.ModTime()
		}
	}
	return files, size, modified
}

func (a *app) storeFile(bucket, rel string, src io.Reader, budget *int64, count *int) error {
	if *count >= a.cfg.maxFiles {
		return errTooMany
	}
	dst := filepath.Join(a.bucketDir(bucket), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(a.tmpDir(), "up-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}

	n, err := io.Copy(tmp, io.LimitReader(src, *budget+1))
	if err != nil {
		cleanup()
		return err
	}
	if n > *budget {
		cleanup()
		return errTooLarge
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		if fi, statErr := os.Stat(dst); statErr == nil && fi.IsDir() {
			return errBadPath
		}
		return err
	}
	*budget -= n
	*count++
	return nil
}

func (a *app) ingest(w http.ResponseWriter, r *http.Request, bucket string, budget *int64) (int, error) {
	r.Body = http.MaxBytesReader(w, r.Body, a.cfg.maxUpload)
	ct := r.Header.Get("Content-Type")
	enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))

	if strings.HasPrefix(ct, "multipart/form-data") {
		if enc != "" && enc != "identity" {
			return 0, errUnsupported
		}
		return a.ingestMultipart(r, bucket, budget)
	}

	var src io.Reader = r.Body
	switch enc {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return 0, errBadData
		}
		defer zr.Close()
		src = zr
	case "br":
		src = brotli.NewReader(r.Body)
	default:
		return 0, errUnsupported
	}

	f, err := os.CreateTemp(a.tmpDir(), "body-*")
	if err != nil {
		return 0, err
	}
	name := f.Name()
	defer os.Remove(name)

	n, err := io.Copy(f, io.LimitReader(src, a.cfg.maxBucket+1))
	closeErr := f.Close()
	if err != nil {
		return 0, err
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if n > a.cfg.maxBucket {
		return 0, errTooLarge
	}

	count := 0
	if err := a.dispatchArchive(name, ct, bucket, budget, &count, 0); err != nil {
		return count, err
	}
	return count, nil
}

func partFilename(p *multipart.Part) string {
	_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	if err != nil {
		return ""
	}
	return params["filename"]
}

func (a *app) ingestMultipart(r *http.Request, bucket string, budget *int64) (int, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return 0, errBadData
	}
	count := 0
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
		name := partFilename(p)
		if name == "" {
			p.Close()
			continue
		}
		rel, err := sanitizeRel(name)
		if err != nil {
			p.Close()
			return count, err
		}
		if err := a.storeFile(bucket, rel, p, budget, &count); err != nil {
			p.Close()
			return count, err
		}
		p.Close()
	}
	return count, nil
}

func (a *app) dispatchArchive(file, ct, bucket string, budget *int64, count *int, depth int) error {
	if depth > 2 {
		return errBadEntry
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()

	hdr := make([]byte, 512)
	n, _ := io.ReadFull(f, hdr)
	hdr = hdr[:n]

	switch {
	case isZip(hdr):
		return a.processZip(file, bucket, budget, count)
	case isGzip(hdr):
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			return errBadData
		}
		defer gz.Close()
		inner, err := os.CreateTemp(a.tmpDir(), "inner-*")
		if err != nil {
			return err
		}
		innerName := inner.Name()
		defer os.Remove(innerName)
		m, err := io.Copy(inner, io.LimitReader(gz, a.cfg.maxBucket+1))
		closeErr := inner.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if m > a.cfg.maxBucket {
			return errTooLarge
		}
		return a.dispatchArchive(innerName, "application/x-tar", bucket, budget, count, depth+1)
	case isTar(hdr), strings.Contains(strings.ToLower(ct), "tar"):
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return a.processTar(f, bucket, budget, count)
	default:
		return errUnsupported
	}
}

func (a *app) processZip(file, bucket string, budget *int64, count *int) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return errBadData
	}
	defer zr.Close()

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/") {
			continue
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			return errBadEntry
		}
		rel, err := sanitizeRel(zf.Name)
		if err != nil {
			return err
		}
		if *count >= a.cfg.maxFiles {
			return errTooMany
		}
		if int64(zf.UncompressedSize64) > *budget {
			return errTooLarge
		}
		rc, err := zf.Open()
		if err != nil {
			return errBadData
		}
		err = a.storeFile(bucket, rel, rc, budget, count)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *app) processTar(r io.Reader, bucket string, budget *int64, count *int) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errBadData
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, tar.TypeRegA:
		default:
			return errBadEntry
		}
		rel, err := sanitizeRel(hdr.Name)
		if err != nil {
			return err
		}
		if *count >= a.cfg.maxFiles {
			return errTooMany
		}
		if hdr.Size > *budget {
			return errTooLarge
		}
		if err := a.storeFile(bucket, rel, tr, budget, count); err != nil {
			return err
		}
	}
}

func isZip(hdr []byte) bool {
	return bytes.HasPrefix(hdr, []byte("PK\x03\x04")) ||
		bytes.HasPrefix(hdr, []byte("PK\x05\x06")) ||
		bytes.HasPrefix(hdr, []byte("PK\x07\x08"))
}

func isGzip(hdr []byte) bool {
	return len(hdr) >= 2 && hdr[0] == 0x1f && hdr[1] == 0x8b
}

func isTar(hdr []byte) bool {
	return len(hdr) >= 262 && string(hdr[257:262]) == "ustar"
}
