package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func getStatic(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestStaticFiles(t *testing.T) {
	page := strings.Repeat("<p>hello</p>", 200)
	src := fstest.MapFS{
		"index.html":    {Data: []byte(page)},
		"sw.js":         {Data: []byte(`const CACHE = "muxdeck-__BUILD__";`)},
		"icons/a.png":   {Data: []byte("\x89PNG\r\n\x1a\nxx")},
		"vendor/lib.js": {Data: []byte("x")},
	}
	h := &staticFiles{src: src}

	w := getStatic(h, "/", map[string]string{"Accept-Encoding": "gzip, br"})
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("got %d %v", w.Code, w.Header())
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != page {
		t.Fatal("compressed page differs")
	}
	tag := w.Header().Get("ETag")
	if w = getStatic(h, "/", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": tag}); w.Code != 304 || w.Body.Len() != 0 {
		t.Fatalf("known version: got %d, %d bytes", w.Code, w.Body.Len())
	}
	// The compressed copy's tag is no answer for a client that wants it plain.
	if w = getStatic(h, "/", map[string]string{"If-None-Match": tag}); w.Code != 200 || w.Body.String() != page {
		t.Fatalf("plain: got %d", w.Code)
	}
	for _, p := range []string{"/nope", "/vendor/", "/../server.go"} {
		if w = getStatic(h, p, nil); w.Code != 404 {
			t.Errorf("%s: got %d, want 404", p, w.Code)
		}
	}

	// Any changed file gives another service worker.
	first := getStatic(h, "/sw.js", nil).Body.String()
	if strings.Contains(first, buildMark) {
		t.Fatal("build mark left in sw.js")
	}
	src["vendor/lib.js"] = &fstest.MapFile{Data: []byte("y")}
	if getStatic(&staticFiles{src: src}, "/sw.js", nil).Body.String() == first {
		t.Fatal("sw.js did not change with the files")
	}
}

// A file the page loads but the service worker does not keep would be
// missing from the very start the cache is there for.
func TestServiceWorkerKeepsWhatThePageLoads(t *testing.T) {
	html, err := os.ReadFile("../../web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	sw, err := os.ReadFile("../../web/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sw), buildMark) {
		t.Error("sw.js has no build mark")
	}
	refs := regexp.MustCompile(`(?:src|href)="([^"#:]+)"`).FindAllStringSubmatch(string(html), -1)
	if len(refs) < 10 {
		t.Fatalf("found only %d references in index.html", len(refs))
	}
	for _, m := range refs {
		if !strings.Contains(string(sw), `"/`+m[1]+`"`) {
			t.Errorf("sw.js does not keep %s", m[1])
		}
	}
	for _, m := range regexp.MustCompile(`(?m)^  "/(.+)",$`).FindAllStringSubmatch(string(sw), -1) {
		if _, err := os.Stat("../../web/" + m[1]); err != nil {
			t.Errorf("sw.js lists %s, which does not exist: its install would fail", m[1])
		}
	}
}
