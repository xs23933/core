package core_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xs23933/core/v3"
	"github.com/xs23933/core/v3/middleware/compress"
)

func TestStaticVariants(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"app.css": "original", "app.css.br": "brotli", "app.css.zst": "zstandard", "app.css.gz": "gzip", "index.html": "page", "index.html.br": "entry", "missing.css.br": "orphan"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 0)
		if err := os.Chtimes(filepath.Join(root, name), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	app := core.New()
	cfg := core.StaticConfig{Precompressed: true, Immutable: true}
	app.Static("/static", root, cfg)
	app.StaticFS("/fs", http.Dir(root), cfg)
	app.StaticFile("/file", filepath.Join(root, "app.css"), cfg)
	app.StaticFileFS("/alias", "app.css", http.Dir(root), cfg)
	app.Static("/plain", root)
	app.Use("/dynamic", compress.New(compress.Config{MinLength: -1}))
	app.Static("/dynamic", root, cfg)
	run := func(method, path, accept, key, val string, status int, encoding, body string) http.Header {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Accept-Encoding", accept)
		if key != "" {
			r.Header.Set(key, val)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		h := w.Result().Header
		if w.Code != status || h.Get("Content-Encoding") != encoding || (body != "-" && w.Body.String() != body) {
			t.Fatalf("%s %s %s %d %v %q", method, path, accept, w.Code, h, w.Body.String())
		}
		return h
	}
	for _, p := range []string{"/static/app.css", "/fs/app.css", "/file", "/alias", "/dynamic/app.css"} {
		h := run("GET", p, "gzip, br", "", "", 200, "br", "brotli")
		if !strings.HasPrefix(h.Get("Content-Type"), "text/css") || h.Get("Content-Length") != "6" || h.Get("Vary") != "Accept-Encoding" || !strings.Contains(h.Get("Cache-Control"), "immutable") || h.Get("ETag") == "" {
			t.Fatal(h)
		}
		run("HEAD", p, "br", "", "", 200, "br", "")
		run("GET", p, "br", "If-None-Match", h.Get("ETag"), 304, "", "")
		run("GET", p, "gzip", "If-None-Match", h.Get("ETag"), 200, "gzip", "gzip")
	}
	const url = "/static/app.css"
	run("GET", url, "gzip;q=0.5, zstd", "", "", 200, "zstd", "zstandard")
	if h := run("GET", url, "br", "If-Match", `"different"`, 412, "", ""); h.Get("Content-Length") != "" {
		t.Fatal(h)
	}
	run("GET", url, "br;q=0", "", "", 200, "", "original")
	run("GET", url, "br", "Range", "bytes=0-2", 206, "", "ori")
	run("GET", url, "*;q=0", "", "", 406, "", "-")
	run("GET", "/plain/app.css", "br", "", "", 200, "", "original")
	run("GET", "/static/missing.css", "br", "", "", 404, "", "-")
	run("GET", "/static/index.html", "br", "", "", 301, "", "-")
	if run("GET", "/static/", "br", "", "", 200, "br", "entry").Get("Cache-Control") != "no-cache" {
		t.Fatal("入口缓存策略错误")
	}
	old := time.Unix(100, 0)
	if err := os.Chtimes(filepath.Join(root, "app.css.br"), old, old); err != nil {
		t.Fatal(err)
	}
	run("GET", url, "br,gzip", "", "", 200, "gzip", "gzip")
	run("GET", url, "br", "", "", 200, "", "original")
}
