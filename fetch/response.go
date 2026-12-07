package fetch

import (
	"errors"
	"net/http"
)

// ErrResponseTooLarge 表示正文超过配置上限，截断内容不交给解码器或 After hook。
var ErrResponseTooLarge = errors.New("fetch: response body exceeds configured limit")

// Transport 直接设置可复用 transport，沿用现有客户端的超时、Cookie 和跳转配置。
// transport 的连接生命周期由调用方负责，不修改已在使用的客户端。
func (f *Fetch) Transport(transport http.RoundTripper) *Fetch {
	f.storeTransport(transport)
	return f
}

// FollowRedirects 控制是否使用标准跳转策略；关闭时返回原跳转响应。
// 复制客户端后原子替换，不修改传入 Client 或已开始请求使用的客户端。
func (f *Fetch) FollowRedirects(enabled bool) *Fetch {
	f.mu.Lock()
	defer f.mu.Unlock()
	client := *f.httpClient()
	client.CheckRedirect = nil
	if !enabled {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	f.client.Store(&client)
	return f
}

// MaxResponseBytes 限制交给 After 和解码器前的正文长度；非正值保持默认不限。
// 启用手动 gzip 解压时限制解压后正文；禁用时限制读取的原文。
func (f *Fetch) MaxResponseBytes(limit int64) *Fetch {
	f.maxResponseBytes.Store(limit)
	return f
}

// DecodeGzip 控制 Fetch 的手动 gzip 解压，默认启用。
// 需要保留原文时，还应在 Transport 禁用自动压缩解码。
func (f *Fetch) DecodeGzip(enabled bool) *Fetch {
	f.disableGzip.Store(!enabled)
	return f
}
