// Package compress negotiates zstd, Brotli and gzip response compression. It reuses the
// standalone middleware's streaming writers, thresholds and compressor pools.
package compress

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	zstdcodec "github.com/klauspost/compress/zstd"
	"github.com/xs23933/core/v3"
	"github.com/xs23933/core/v3/internal/acceptencoding"
	"github.com/xs23933/core/v3/middleware/brotli"
	"github.com/xs23933/core/v3/middleware/gzip"
	"github.com/xs23933/core/v3/middleware/zstd"
)

// Config shares response eligibility settings across both encoders.
// Zero values retain the standalone middleware defaults.
type Config struct {
	ContentTypes []string               // nil uses defaults; a non-nil empty slice disables compression.
	MinLength    int                    // Default 1024 bytes; negative disables the threshold.
	EnableSSE    bool                   // Opt into SSE compression; event Flush bypasses MinLength.
	BrotliLevel  int                    // Zero defaults to Brotli quality 6; explicit levels 1..11.
	GzipLevel    int                    // compress/gzip level; zero uses DefaultCompression.
	ZstdLevel    zstdcodec.EncoderLevel // Zero uses SpeedDefault.
	Skip         func(core.Ctx) bool
}

// New selects the highest positive q weight, preferring zstd, then Brotli, then gzip on ties. An
// explicit identity entry can outrank compression; implicit identity is a
// fallback. Missing/empty Accept-Encoding retains uncompressed responses.
// Install this once, instead of stacking the standalone gzip/zstd middleware.
func New(config ...Config) core.HandlerFunc {
	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}
	if err := validate(cfg); err != nil {
		return func(core.Ctx) error { return err }
	}
	gzipHandler := gzip.New(gzip.Config{ContentTypes: cfg.ContentTypes, MinLength: cfg.MinLength, EnableSSE: cfg.EnableSSE, Level: cfg.GzipLevel})
	zstdHandler := zstd.New(zstd.Config{ContentTypes: cfg.ContentTypes, MinLength: cfg.MinLength, EnableSSE: cfg.EnableSSE, Level: cfg.ZstdLevel})
	brotliHandler := brotli.New(brotli.Config{ContentTypes: cfg.ContentTypes, MinLength: cfg.MinLength, EnableSSE: cfg.EnableSSE, Level: cfg.BrotliLevel})
	return func(c core.Ctx) error {
		if c.GetHeader("Upgrade") != "" || c.Method() == http.MethodConnect {
			return c.Next()
		}
		if cfg.Skip != nil && cfg.Skip(c) {
			return c.Next()
		}
		original := c.Response()
		if original.Written() {
			return c.Next()
		}
		acceptencoding.AddVary(original.Header())
		coding, identityAllowed := negotiate(c.Request().Header.Values("Accept-Encoding"))
		w := &responseWriter{ResponseWriter: original, identityAllowed: identityAllowed, head: c.Method() == http.MethodHead}
		c.SetResponseWriter(w)
		defer c.SetResponseWriter(original)
		if coding == "" && !identityAllowed && !hasEncoding(original.Header()) {
			w.reject()
			return w.err
		}
		var err error
		switch coding {
		case "zstd":
			err = zstdHandler(c)
		case "br":
			err = brotliHandler(c)
		case "gzip":
			err = gzipHandler(c)
		default:
			err = c.Next()
		}
		if !identityAllowed && !w.Written() {
			if err == nil {
				w.DoWriteHeader()
			} else if !w.head && !hasEncoding(w.Header()) {
				w.reject()
			}
		}
		return errors.Join(withoutRejection(err), w.err)
	}
}

var errNotAcceptable = errors.New("compress: representation not acceptable")

// Policy refusal stops producers but is not a server error. Keep unrelated
// errors returned alongside it by a handler or an encoder's Close.
func withoutRejection(err error) error {
	if !errors.Is(err, errNotAcceptable) {
		return err
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		children := wrapped.Unwrap()
		kept := make([]error, 0, len(children))
		for _, child := range children {
			if next := withoutRejection(child); next != nil {
				kept = append(kept, next)
			}
		}
		return errors.Join(kept...)
	case interface{ Unwrap() error }:
		return withoutRejection(wrapped.Unwrap())
	default:
		return nil
	}
}

func validate(cfg Config) error {
	for _, value := range cfg.ContentTypes {
		if _, _, err := mime.ParseMediaType(value); err != nil {
			return fmt.Errorf("compress content type %q: %w", value, err)
		}
	}
	if cfg.BrotliLevel < 0 || cfg.BrotliLevel > 11 {
		return fmt.Errorf("compress brotli level: %d", cfg.BrotliLevel)
	}
	if cfg.GzipLevel < -2 || cfg.GzipLevel > 9 {
		return fmt.Errorf("compress gzip level: %d", cfg.GzipLevel)
	}
	if cfg.ZstdLevel < 0 || cfg.ZstdLevel > zstdcodec.SpeedBestCompression {
		return fmt.Errorf("compress zstd level: %d", cfg.ZstdLevel)
	}
	return nil
}

func negotiate(values []string) (string, bool) {
	p := acceptencoding.Parse(values, []string{"zstd", "br", "gzip"})
	return p.Codings[0], p.Identity
}

// Only the negotiation boundary is wrapped here. Compression and transport
// lifecycles remain owned by the existing standalone writers.
type responseWriter struct {
	core.ResponseWriter
	identityAllowed bool
	head            bool
	rejected        bool
	err             error
}

func hasEncoding(h http.Header) bool {
	encoding := strings.TrimSpace(h.Get("Content-Encoding"))
	return encoding != "" && !strings.EqualFold(encoding, "identity")
}

func (w *responseWriter) prepare() {
	acceptencoding.AddVary(w.Header())
	status := w.Status()
	if w.rejected || w.ResponseWriter.Written() || w.identityAllowed || w.head || status < 200 || status == 204 || status == 304 || hasEncoding(w.Header()) {
		return
	}
	w.reject()
}

func (w *responseWriter) reject() {
	if w.rejected {
		return
	}
	w.rejected = true
	// The handler's representation was refused; retain unrelated headers/cookies.
	for _, name := range []string{"Content-Length", "Content-Encoding", "Content-Range", "Accept-Ranges", "Content-MD5", "Content-Digest", "ETag", "Last-Modified", "Content-Disposition", "Cache-Control"} {
		w.Header().Del(name)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(http.StatusNotAcceptable)
	if w.head {
		w.ResponseWriter.DoWriteHeader()
		return
	}
	_, w.err = w.ResponseWriter.Write([]byte("Not Acceptable\n"))
}

func (w *responseWriter) WriteHeader(code int) {
	if w.rejected {
		return
	}
	acceptencoding.AddVary(w.Header())
	w.ResponseWriter.WriteHeader(code)
}
func (w *responseWriter) Write(p []byte) (int, error) {
	w.prepare()
	if w.rejected {
		if w.err != nil {
			return 0, w.err
		}
		return 0, errNotAcceptable
	}
	return w.ResponseWriter.Write(p)
}
func (w *responseWriter) WriteString(s string) (int, error) {
	w.prepare()
	if w.rejected {
		if w.err != nil {
			return 0, w.err
		}
		return 0, errNotAcceptable
	}
	return w.ResponseWriter.WriteString(s)
}
func (w *responseWriter) DoWriteHeader() { w.prepare(); w.ResponseWriter.DoWriteHeader() }
func (w *responseWriter) Flush()         { w.DoWriteHeader(); w.ResponseWriter.Flush() }
func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	w.prepare()
	if w.rejected {
		if w.err != nil {
			return 0, w.err
		}
		return 0, errNotAcceptable
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{w}, r)
}
