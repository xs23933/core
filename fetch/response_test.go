package fetch

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponseConfigurationPreservesClientAndRejectsRedirect(t *testing.T) {
	var targetCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		targetCalls.Add(1)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	originalTransport := &http.Transport{}
	defer originalTransport.CloseIdleConnections()
	original := &http.Client{Timeout: time.Second, Jar: jar, Transport: originalTransport}
	transport := &http.Transport{Proxy: nil, DisableCompression: true, ResponseHeaderTimeout: time.Second}
	defer transport.CloseIdleConnections()
	client := New(server.URL).Client(original).Transport(transport).FollowRedirects(false)
	configured := client.httpClient()
	if original.Transport != originalTransport || original.CheckRedirect != nil || original.Timeout != time.Second || original.Jar != jar {
		t.Fatal("配置修改了调用方原HTTP客户端")
	}
	if configured.Transport != transport || configured.Timeout != time.Second || configured.Jar != jar || configured.CheckRedirect == nil {
		t.Fatal("配置丢失transport、timeout、Cookie或跳转限制")
	}
	result, err := client.Get("/redirect").Result(t.Context())
	var failure *FetchError
	if !errors.As(err, &failure) || result == nil || result.StatusCode != http.StatusFound || targetCalls.Load() != 0 {
		t.Fatalf("禁止跳转仍访问目标：result=%+v err=%v calls=%d", result, err, targetCalls.Load())
	}
	client.FollowRedirects(true)
	if _, err := client.Get("/redirect").Result(t.Context()); err != nil || targetCalls.Load() != 1 {
		t.Fatalf("恢复标准跳转失败：err=%v calls=%d", err, targetCalls.Load())
	}
}

func TestResponseConfigurationKeepsRequestAndParentTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	for _, tc := range []struct {
		name            string
		request, parent time.Duration
	}{
		{"请求期限", 15 * time.Millisecond, time.Second},
		{"父期限", time.Second, 15 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &http.Transport{Proxy: nil, DisableCompression: true}
			defer transport.CloseIdleConnections()
			client := New(server.URL).Timeout(tc.request).FollowRedirects(false).Transport(transport).MaxResponseBytes(128).DecodeGzip(false)
			ctx, cancel := context.WithTimeout(t.Context(), tc.parent)
			defer cancel()
			if _, err := client.Get("/").Result(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("请求或父期限失效：%v", err)
			}
		})
	}
}

func TestMaxResponseBytesCoversExactOverflowAndChunked(t *testing.T) {
	const payload = `{"value":"changed"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		}
		_, _ = io.WriteString(w, payload)
	}))
	defer server.Close()
	for _, path := range []string{"/length", "/chunked"} {
		for _, limit := range []int64{int64(len(payload) - 1), int64(len(payload)), 0, -1} {
			t.Run(path+"/"+strconv.FormatInt(limit, 10), func(t *testing.T) {
				hookCalls := 0
				client := New(server.URL).MaxResponseBytes(limit).After(func(_ context.Context, _ *http.Response, body []byte) ([]byte, error) {
					hookCalls++
					return body, nil
				})
				out := struct{ Value string }{Value: "unchanged"}
				result, err := client.Get(path).Result(t.Context(), &out)
				if limit > 0 && limit < int64(len(payload)) {
					if !errors.Is(err, ErrResponseTooLarge) || result != nil || hookCalls != 0 || out.Value != "unchanged" {
						t.Fatalf("超限正文泄漏给hook或解码器：result=%+v err=%v hooks=%d out=%+v", result, err, hookCalls, out)
					}
				} else if err != nil || result == nil || string(result.Body) != payload || hookCalls != 1 || out.Value != "changed" {
					t.Fatalf("合法正文未保留：result=%+v err=%v hooks=%d out=%+v", result, err, hookCalls, out)
				}
			})
		}
	}
}

// responseReadCounter 只核对实际读取的字节，不实现正文边界判断。
type responseReadCounter struct {
	io.Reader
	bytes int
}

func (r *responseReadCounter) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += n
	return n, err
}

func TestMaxResponseBytesReadsOnlyLimitAndOneProbeByte(t *testing.T) {
	reader := &responseReadCounter{Reader: strings.NewReader(strings.Repeat("x", 1024))}
	client := New("http://bounded.invalid").MaxResponseBytes(8).Transport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(reader)}, nil
	}))
	if result, err := client.Get("/").Result(t.Context()); result != nil || !errors.Is(err, ErrResponseTooLarge) || reader.bytes != 9 {
		t.Fatalf("读取超出上限加一字节：result=%+v err=%v read=%d", result, err, reader.bytes)
	}
}

func TestResponseLimitAppliesAfterGzipOrToPreservedRawBody(t *testing.T) {
	payload := strings.Repeat("a", 2048)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(writer, payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()
	for _, tc := range []struct {
		name              string
		decode, transport bool
		limit             int64
		tooLarge          bool
	}{
		{"默认传输解压后限制", true, false, int64(compressed.Len()), true},
		{"手动解压后限制", true, true, int64(compressed.Len()), true},
		{"手动解压恰好上限", true, true, int64(len(payload)), false},
		{"原文恰好上限", false, true, int64(compressed.Len()), false},
		{"原文超限", false, true, int64(compressed.Len() - 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New(server.URL).DecodeGzip(tc.decode).MaxResponseBytes(tc.limit)
			if tc.transport {
				transport := &http.Transport{Proxy: nil, DisableCompression: true}
				defer transport.CloseIdleConnections()
				client.Transport(transport)
			}
			result, err := client.Get("/").Result(t.Context())
			if tc.tooLarge {
				if result != nil || !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("压缩模式未限制正文：result=%+v err=%v", result, err)
				}
				return
			}
			if err != nil || result == nil {
				t.Fatalf("有效正文失败：%v", err)
			}
			want := []byte(payload)
			if !tc.decode {
				want = compressed.Bytes()
			}
			if !bytes.Equal(result.Body, want) {
				t.Fatal("原文或解压后的正文发生变化")
			}
		})
	}
}
