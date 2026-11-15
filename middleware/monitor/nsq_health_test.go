package monitor

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
	"github.com/xs23933/core/v3"
)

// TestPausedNSQStatsWithIsolatedBroker 只向显式独占回环 broker 的随机主题写入测试消息。
func TestPausedNSQStatsWithIsolatedBroker(t *testing.T) {
	address, base := os.Getenv("WPAY_INFRA_NSQD_ADDR"), os.Getenv("WPAY_INFRA_NSQ_HTTP_URL")
	if address == "" || base == "" {
		t.Skip("需要显式独占NSQ")
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal("只允许独占回环NSQ")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("只允许独占回环HTTP")
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	topic := "monitor-pause-" + hex.EncodeToString(random[:])
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	app, healthy := core.New(), core.New()
	app.GET("/sys/stats", StatsHandler())
	healthy.GET("/sys/stats", StatsHandler())
	consumer, err := app.NewNSQConsumer(core.NSQConsumerConfig{Topic: topic, Channel: "monitor", NSQDs: []string{address}, MaxDeliveryAttempts: 1, MaxInFlight: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		consumer.Stop()
		response, err := client.Post(base+"/topic/delete?topic="+topic, "application/octet-stream", nil)
		if err != nil {
			t.Error(err)
		} else {
			response.Body.Close()
		}
		client.CloseIdleConnections()
	})
	if err := consumer.StartAsync(func(message *nsq.Message) error { message.RequeueWithoutBackoff(0); return nil }); err != nil {
		t.Fatal(err)
	}
	response, err := client.Post(base+"/pub?topic="+topic, "application/octet-stream", bytes.NewReader([]byte("test")))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal(response.Status)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !app.NSQDeliveryPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !app.NSQDeliveryPaused() {
		t.Fatal("消费者没有暂停")
	}
	for _, test := range []struct {
		app    *core.Core
		status int
		paused bool
	}{{app, http.StatusServiceUnavailable, true}, {healthy, http.StatusOK, false}} {
		recorder := httptest.NewRecorder()
		test.app.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/sys/stats", nil))
		if recorder.Code != test.status || bytes.Contains(recorder.Body.Bytes(), []byte(`"nsq_delivery_paused":true`)) != test.paused {
			t.Fatalf("状态或暂停投影错误: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	}
}
