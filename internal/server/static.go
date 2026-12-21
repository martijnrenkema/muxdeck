package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// buildMark is replaced in sw.js by a hash over all web files, so any change
// to one of them changes the service worker, which makes browsers fetch the
// new set.
const buildMark = "__BUILD__"

// staticFiles serves the embedded web files compressed and with ETags.
// embed.FS has no modification times, so http.FileServerFS sent every file
// in full on every load: some 750 KB over a phone connection where 200 KB,
// or a handful of 304s, will do.
type staticFiles struct {
	src   fs.FS
	once  sync.Once
	files map[string]*staticFile
}

type staticFile struct {
	ctype    string
	etag     string
	raw, zip []byte // zip is nil when compressing does not pay
}

func (h *staticFiles) load() {
	h.files = map[string]*staticFile{}
	all := sha256.New()
	fs.WalkDir(h.src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(h.src, p)
		if err != nil {
			return err
		}
		all.Write([]byte(p))
		all.Write(b)
		h.files[p] = &staticFile{ctype: contentType(p, b), raw: b}
		return nil
	})
	build := hex.EncodeToString(all.Sum(nil))[:12]
	if sw := h.files["sw.js"]; sw != nil {
		sw.raw = bytes.ReplaceAll(sw.raw, []byte(buildMark), []byte(build))
	}
	for _, f := range h.files {
		sum := sha256.Sum256(f.raw)
		f.etag = hex.EncodeToString(sum[:8])
		var z bytes.Buffer
		w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
		w.Write(f.raw)
		w.Close()
		if z.Len() < len(f.raw)*9/10 {
			f.zip = z.Bytes()
		}
	}
}

func contentType(p string, b []byte) string {
	switch path.Ext(p) {
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".webmanifest":
		return "application/manifest+json"
	}
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	return http.DetectContentType(b)
}

func (h *staticFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h.once.Do(h.load)
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	f := h.files[name]
	if f == nil {
		http.NotFound(w, r)
		return
	}
	body, etag := f.raw, `"`+f.etag+`"`
	hd := w.Header()
	if f.zip != nil {
		hd.Set("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			body, etag = f.zip, `"`+f.etag+`-gz"`
			hd.Set("Content-Encoding", "gzip")
		}
	}
	hd.Set("ETag", etag)
	// Kept by the browser, but checked on every use: a new build is never
	// masked by an old copy.
	hd.Set("Cache-Control", "no-cache")
	// Contains, not equality: a proxy may list several or mark them weak.
	if strings.Contains(r.Header.Get("If-None-Match"), etag) {
		hd.Del("Content-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	hd.Set("Content-Type", f.ctype)
	hd.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodGet {
		w.Write(body)
	}
}
