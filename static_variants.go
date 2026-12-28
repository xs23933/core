package core

import (
	"fmt"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/xs23933/core/v3/internal/acceptencoding"
)

// 原文件和压缩文件必须经过同一文件系统的访问限制。普通响应继续使用原处理链。
func staticVariants(next HandlerFunc, fs http.FileSystem, prefix, fixed string, cfg StaticConfig) HandlerFunc {
	order := strings.Fields(cfg.Encodings)
	if len(order) == 0 {
		order = []string{"br", "zstd", "gzip"}
	}
	suffix := map[string]string{"br": ".br", "zstd": ".zst", "gzip": ".gz"}
	for i, k := range order {
		if suffix[k] == "" || slices.Contains(order[:i], k) {
			panic("invalid static encoding: " + k)
		}
	}
	return func(c Ctx) error {
		req := c.Request()
		h := c.Response().Header()
		acceptencoding.AddVary(h)
		p := acceptencoding.Parse(req.Header.Values("Accept-Encoding"), order)
		fallback := func() error {
			if !p.Identity {
				return c.SendStatus(http.StatusNotAcceptable, "")
			}
			return next(c)
		}
		if h.Get("Content-Encoding") != "" {
			return next(c)
		}
		if p.Codings[0] == "" || req.Header.Get("Range") != "" {
			return fallback()
		}
		name := fixed
		if name == "" {
			raw, ok := strings.CutPrefix(req.URL.Path, prefix)
			if !ok || strings.HasSuffix(req.URL.Path, "/index.html") || (req.URL.RawPath != "" && !strings.HasPrefix(req.URL.RawPath, prefix)) {
				return fallback()
			}
			name = path.Clean("/" + raw)
			if strings.HasSuffix(req.URL.Path, "/") {
				dir, err := fs.Open(name)
				if err != nil {
					return fallback()
				}
				info, err := dir.Stat()
				dir.Close()
				if err != nil || !info.IsDir() {
					return fallback()
				}
				name = path.Join(name, "index.html")
			}
		}
		if strings.Contains(req.URL.Path, "..") || strings.HasSuffix(req.URL.Path, "/index.html") || strings.HasSuffix(fixed, "/index.html") {
			return fallback()
		}
		for _, coding := range p.Codings {
			if coding == "" {
				break
			}
			encoded, err := fs.Open(name + suffix[coding])
			if err != nil {
				continue
			}
			info, err := encoded.Stat()
			if err != nil || !info.Mode().IsRegular() {
				encoded.Close()
				continue
			}
			source, err := fs.Open(name)
			if err != nil {
				encoded.Close()
				return fallback()
			}
			original, err := source.Stat()
			source.Close()
			if err != nil || !original.Mode().IsRegular() {
				encoded.Close()
				return fallback()
			}
			if info.ModTime().Before(original.ModTime()) {
				encoded.Close()
				continue
			}
			defer encoded.Close()
			if h.Get("Content-Type") == "" {
				typ := mime.TypeByExtension(path.Ext(name))
				if typ == "" {
					typ = "application/octet-stream"
				}
				h.Set("Content-Type", typ)
			}
			h.Set("Content-Encoding", coding)
			h.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
			if !info.ModTime().IsZero() {
				h.Set("ETag", fmt.Sprintf(`W/"%x-%x-%s"`, info.ModTime().UnixNano(), info.Size(), coding))
			} else {
				h.Del("ETag")
			}
			http.ServeContent(c.Response(), req, name, info.ModTime(), encoded)
			c.Response().DoWriteHeader()
			return nil
		}
		return fallback()
	}
}
