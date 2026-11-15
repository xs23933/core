package core

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
)

// TestNSQDeliveryLimitWithIsolatedBroker 只使用显式独占回环实例和随机主题。
func TestNSQDeliveryLimitWithIsolatedBroker(t *testing.T) {
	address, base := os.Getenv("WPAY_INFRA_NSQD_ADDR"), os.Getenv("WPAY_INFRA_NSQ_HTTP_URL")
	if address == "" || base == "" {
		t.Skip("需要显式独占NSQ地址")
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal("只允许独占回环NSQ")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("只允许独占回环NSQ HTTP")
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	topic, channel := "core-delivery-limit-"+hex.EncodeToString(random[:]), "retained"
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	post := func(path string) {
		t.Helper()
		response, err := client.Post(base+path+"topic="+url.QueryEscape(topic), "application/octet-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("隔离NSQ操作失败: %s", response.Status)
		}
	}
	post("/topic/create?")
	t.Cleanup(func() { post("/topic/delete?"); client.CloseIdleConnections() })
	post("/channel/create?channel=" + channel + "&")
	wait := func(timeout time.Duration, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("独占NSQ状态等待超时")
	}
	assertRetained := func() {
		t.Helper()
		response, err := client.Get(base + "/stats?format=json&topic=" + url.QueryEscape(topic))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var stats struct {
			Topics []struct {
				Name     string `json:"topic_name"`
				Channels []struct {
					Name     string `json:"channel_name"`
					Depth    int64  `json:"depth"`
					Deferred int64  `json:"deferred_count"`
					InFlight int64  `json:"in_flight_count"`
				} `json:"channels"`
			} `json:"topics"`
		}
		if err := json.NewDecoder(response.Body).Decode(&stats); err != nil {
			t.Fatal(err)
		}
		for _, topicStats := range stats.Topics {
			for _, queue := range topicStats.Channels {
				if topicStats.Name == topic && queue.Name == channel {
					if queue.Depth+queue.Deferred+queue.InFlight != 1 {
						t.Fatalf("原消息丢失或复制: %+v", queue)
					}
					return
				}
			}
		}
		t.Fatal("原持久队列丢失")
	}
	config := NSQConsumerConfig{Topic: topic, Channel: channel, NSQDs: []string{address}, Concurrency: 1, MaxInFlight: 1, MaxDeliveryAttempts: 2}
	first, err := NewNSQConsumer(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Stop(); first.waitStopped() })
	var calls atomic.Int32
	body := []byte(`{"status":"unknown","original_command":"unchanged"}`)
	if err := first.StartAsync(func(message *nsq.Message) error {
		calls.Add(1)
		if !bytes.Equal(message.Body, body) {
			t.Error("重投改变原消息正文")
		}
		message.RequeueWithoutBackoff(0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	producer, err := NewNSQProducer(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Stop()
	if err := producer.Publish(topic, body); err != nil {
		t.Fatal(err)
	}
	wait(10*time.Second, first.DeliveryPaused)
	if calls.Load() != 2 || first.Stats().MessagesFinished != 0 {
		t.Fatal("自动处理超限或FIN原消息")
	}
	assertRetained()
	first.Stop()
	first.waitStopped()
	second, err := NewNSQConsumer(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Stop(); second.waitStopped() })
	if err := second.StartAsync(func(message *nsq.Message) error { calls.Add(1); message.RequeueWithoutBackoff(0); return nil }); err != nil {
		t.Fatal(err)
	}
	// 超限原消息按一分钟退避，等待原消息再次到达以验证重建不刷新预算。
	wait(70*time.Second, second.DeliveryPaused)
	if calls.Load() != 2 || second.Stats().MessagesFinished != 0 || second.DeliveryState().Attempts <= 2 {
		t.Fatal("消费者重建绕过原投递上限")
	}
	assertRetained()
}
