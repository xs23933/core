package core

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
)

func TestNSQDeliveryResumeWithIsolatedBrokerKeepsOriginalGuardAndReceipt(t *testing.T) {
	address, base := os.Getenv("WPAY_INFRA_NSQD_ADDR"), os.Getenv("WPAY_INFRA_NSQ_HTTP_URL")
	if address == "" || base == "" {
		t.Skip("需要显式独占NSQ")
	}
	host, _, err := net.SplitHostPort(address)
	endpoint, parseErr := url.Parse(base)
	if err != nil || parseErr != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || endpoint.Scheme != "http" || endpoint.User != nil || net.ParseIP(endpoint.Hostname()) == nil || !net.ParseIP(endpoint.Hostname()).IsLoopback() {
		t.Fatal("只允许独占回环broker")
	}
	topic := fmt.Sprintf("core-resume-infra-%d", time.Now().UnixNano())
	const channel = "original"
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	t.Cleanup(client.CloseIdleConnections)
	for _, path := range []string{"/topic/create?topic=", "/channel/create?channel=" + channel + "&topic="} {
		response, err := client.Post(base+path+topic, "application/octet-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatal(response.Status)
		}
	}
	t.Cleanup(func() {
		response, err := client.Post(base+"/topic/delete?topic="+topic, "application/octet-stream", nil)
		if err == nil {
			response.Body.Close()
		}
	})
	wait := func(timeout time.Duration, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("真实NSQ状态未及时到达")
	}
	queue := func() (ready, retained int64) {
		t.Helper()
		response, err := client.Get(base + "/stats?format=json&topic=" + topic)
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
					Clients  []struct {
						Ready int64 `json:"ready_count"`
					} `json:"clients"`
				} `json:"channels"`
			} `json:"topics"`
		}
		if err := json.NewDecoder(response.Body).Decode(&stats); err != nil {
			t.Fatal(err)
		}
		for _, entry := range stats.Topics {
			for _, row := range entry.Channels {
				if entry.Name == topic && row.Name == channel {
					retained = row.Depth + row.Deferred + row.InFlight
					for _, peer := range row.Clients {
						ready += peer.Ready
					}
				}
			}
		}
		return
	}
	c, err := NewNSQConsumer(NSQConsumerConfig{Topic: topic, Channel: channel, NSQDs: []string{address}, Concurrency: 1, MaxInFlight: 1, MaxDeliveryAttempts: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(); c.waitStopped() })
	var repaired atomic.Bool
	var firstCalls, secondCalls atomic.Int32
	var identityMu sync.Mutex
	var originalID nsq.MessageID
	completed := make(chan uint16, 1)
	if err := c.StartAsync(func(message *nsq.Message) error {
		switch string(message.Body) {
		case "original":
			identityMu.Lock()
			if firstCalls.Load() == 0 {
				originalID = message.ID
			} else if originalID != message.ID {
				t.Error("原消息身份改变")
			}
			identityMu.Unlock()
			firstCalls.Add(1)
			if !repaired.Load() {
				message.RequeueWithoutBackoff(0)
			} else {
				completed <- message.Attempts
			}
		case "next-normal":
		case "next-poison":
			secondCalls.Add(1)
			message.RequeueWithoutBackoff(0)
		default:
			t.Error("出现未知测试正文")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	producer, err := NewNSQProducer(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Stop()
	publish := func(body string) {
		t.Helper()
		if err := producer.Publish(topic, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	publish("original")
	wait(10*time.Second, c.DeliveryPaused)
	wait(5*time.Second, func() bool { ready, retained := queue(); return ready == 0 && retained == 1 })
	if firstCalls.Load() != 20 || c.Stats().MessagesFinished != 0 || c.DeliveryState().Attempts != 21 {
		t.Fatal("原20次保护或保留事实不符", firstCalls.Load(), c.DeliveryState(), c.Stats())
	}
	repaired.Store(true)
	// 原超限消息保留一分钟延迟；真实broker验收等待原消息，不改次数或队列期限。
	if _, err := c.RecoverDelivery("repair-original", 1, time.Now().Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case attempts := <-completed:
		if attempts != 22 {
			t.Fatal("恢复未沿用原消息次数", attempts)
		}
	case <-time.After(70 * time.Second):
		t.Fatal("原延迟消息未完成有限恢复")
	}
	wait(5*time.Second, func() bool { return c.Stats().MessagesFinished == 1 })
	if firstCalls.Load() != 21 || c.DeliveryState().Recovery.Used != 1 || c.DeliveryState().Recovery.Active {
		t.Fatal("有限恢复未按原预算耗尽")
	}
	result, err := c.ResumeDelivery("resume-fixed")
	if err != nil || !result.Resumed || c.DeliveryPaused() {
		t.Fatal(result, err)
	}
	publish("next-normal")
	wait(5*time.Second, func() bool { return c.Stats().MessagesFinished == 2 })
	publish("next-poison")
	wait(10*time.Second, c.DeliveryPaused)
	if secondCalls.Load() != 20 || c.DeliveryState().Attempts != 21 {
		t.Fatal("正常恢复绕过原次数保护", secondCalls.Load(), c.DeliveryState())
	}
	if replay, err := c.ResumeDelivery("resume-fixed"); err != nil || replay != result || !c.DeliveryPaused() {
		t.Fatal("原键重放解除了后续暂停", replay, err)
	}
	wait(5*time.Second, func() bool { ready, retained := queue(); return ready == 0 && retained == 1 })
	if c.Stats().MessagesFinished != 2 || c.config.MaxDeliveryAttempts != 20 || c.config.MaxInFlight != 1 {
		t.Fatal("消息丢失或原保护配置改变", c.Stats())
	}
	t.Log("原消息Attempts1..20重试、21保护保留、22原身份有限恢复FIN；正常恢复后新消息FIN，再次超限仍保留，原resume键无重复副作用")
}
