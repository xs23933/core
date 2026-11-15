package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
)

func pausedRecoveryConsumer(t *testing.T, handler nsq.HandlerFunc) *NSQConsumer {
	t.Helper()
	c, err := NewNSQConsumer(NSQConsumerConfig{Topic: "bounded-recovery-unit", Channel: "original", Concurrency: 4, MaxInFlight: 16, MaxDeliveryAttempts: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(); c.waitStopped() })
	if err := c.beginStart(NSQHandlerFunc(handler)); err != nil {
		t.Fatal(err)
	}
	original, reply := deliveryLimitMessage(21)
	if err := c.handler(original); err != nil || !c.DeliveryPaused() || reply.requeued.Load() != 1 || reply.finished.Load() != 0 {
		t.Fatal("原20次边界未暂停保留", err)
	}
	return c
}

func TestNSQDeliveryRecoveryConcurrentBudgetCountsEveryHandlerAndKeepsOriginalAttempts(t *testing.T) {
	const budget = 7
	var calls atomic.Int32
	var entered sync.Map
	var c *NSQConsumer
	c = pausedRecoveryConsumer(t, func(message *nsq.Message) error {
		number := calls.Add(1)
		entered.Store(message, number)
		if number == budget {
			state := c.DeliveryState()
			if state.Recovery == nil || state.Recovery.Active || state.Recovery.Used != budget {
				t.Error("最后一条进入业务前未关闭恢复预算", state.Recovery)
			}
		}
		switch number % 3 {
		case 0:
			return io.ErrUnexpectedEOF
		case 1:
			message.RequeueWithoutBackoff(time.Second)
		}
		return nil
	})
	deadline := time.Now().Add(time.Minute)
	if grant, err := c.RecoverDelivery("original-recovery", budget, deadline); err != nil || !grant.Active || grant.Used != 0 {
		t.Fatal(grant, err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 40 {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			attempts := uint16(65535)
			if index%2 == 0 {
				attempts = 1
			}
			message, reply := deliveryLimitMessage(attempts)
			message.Body = []byte("same-original-duplicate")
			err := c.handler(message)
			if err != nil {
				message.Requeue(-1)
			} else {
				message.Finish()
			}
			if message.Attempts != attempts || string(message.Body) != "same-original-duplicate" {
				t.Error("恢复修改原消息次数或正文")
			}
			number, admitted := entered.Load(message)
			if !admitted {
				if reply.finished.Load() != 0 || reply.requeued.Load() != 1 {
					t.Error("额外在途消息未原地REQ")
				}
				return
			}
			n := number.(int32)
			if n%3 == 0 && (!errors.Is(err, io.ErrUnexpectedEOF) || reply.finished.Load() != 0 || reply.requeued.Load() != 1) {
				t.Error("业务错误被FIN或吞掉")
			}
			if n%3 == 1 && (reply.finished.Load() != 0 || reply.requeued.Load() != 1) {
				t.Error("业务主动REQ被重复响应")
			}
		}(i)
	}
	close(start)
	wg.Wait()
	grant, err := c.RecoverDelivery("original-recovery", budget, deadline)
	if err != nil || calls.Load() != budget || grant.Used != budget || grant.Active || !c.DeliveryPaused() {
		t.Fatal("并发恢复超出预算或同键充值", calls.Load(), grant, err)
	}
	if state := c.DeliveryState(); state.Limit != 20 || state.Attempts != 21 || c.config.MaxInFlight != 16 || c.config.Concurrency != 4 || c.config.MaxAttempts != 0 {
		t.Fatal("恢复改变原投递上限或并发配置", state, c.config)
	}
	if _, err := c.RecoverDelivery("original-recovery", budget+1, deadline); err == nil {
		t.Fatal("同键换预算未冲突")
	}
	if _, err := c.RecoverDelivery("original-recovery", budget, deadline.Add(time.Second)); err == nil {
		t.Fatal("同键换截止时间未冲突")
	}
}

func TestNSQDeliveryRecoveryDeadlineEmptyQueueAndStopCannotRecharge(t *testing.T) {
	c := pausedRecoveryConsumer(t, func(*nsq.Message) error { t.Error("空队列授权不应执行业务"); return nil })
	deadline := time.Now().Add(100 * time.Millisecond)
	if _, err := c.RecoverDelivery("empty-window", 9, deadline); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(time.Second)
	for c.DeliveryState().Recovery.Active && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	grant, err := c.RecoverDelivery("empty-window", 9, deadline)
	if err != nil || grant.Active || grant.Used != 0 || !c.DeliveryPaused() {
		t.Fatal("空队列到期未关闭或重放充值", grant, err)
	}
	message, reply := deliveryLimitMessage(1)
	if err := c.handler(message); err != nil || reply.requeued.Load() != 1 || reply.finished.Load() != 0 {
		t.Fatal("到期仍接纳额外业务", err)
	}
	nextDeadline := time.Now().Add(50 * time.Millisecond)
	if _, err := c.RecoverDelivery("stopping-window", 1, nextDeadline); err != nil {
		t.Fatal(err)
	}
	c.Stop()
	c.waitStopped()
	time.Sleep(60 * time.Millisecond)
	grant, err = c.RecoverDelivery("stopping-window", 1, nextDeadline)
	if err != nil || grant.Active || grant.Used != 0 {
		t.Fatal("Stop后定时器或重放复活授权", grant, err)
	}
	if _, err := c.RecoverDelivery("after-stop", 1, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("Stop后接受新授权")
	}
	fresh := pausedRecoveryConsumer(t, func(*nsq.Message) error { return nil })
	if state := fresh.DeliveryState(); state.Recovery != nil || state.Limit != 20 || !state.Paused {
		t.Fatal("重建消费者继承恢复授权或绕过原20", state)
	}
}

func TestNSQDeliveryRecoveryValidatesWindowStateAndBoundedGrantHistory(t *testing.T) {
	c := pausedRecoveryConsumer(t, func(*nsq.Message) error { return nil })
	for _, tc := range []struct {
		key      string
		budget   uint32
		deadline time.Time
	}{
		{"", 1, time.Now().Add(time.Minute)}, {strings.Repeat("a", 129), 1, time.Now().Add(time.Minute)},
		{"zero-budget", 0, time.Now().Add(time.Minute)}, {"large-budget", 1000001, time.Now().Add(time.Minute)},
		{"zero-deadline", 1, time.Time{}}, {"past", 1, time.Now().Add(-time.Second)}, {"long-window", 1, time.Now().Add(16 * time.Minute)},
	} {
		if _, err := c.RecoverDelivery(tc.key, tc.budget, tc.deadline); err == nil {
			t.Fatal("接受无效恢复参数", tc.key)
		}
	}
	deadline := time.Now().Add(time.Minute)
	for i := range 128 {
		key := fmt.Sprintf("grant:%d", i)
		if _, err := c.RecoverDelivery(key, 1, deadline); err != nil {
			t.Fatal(i, err)
		}
		message, _ := deliveryLimitMessage(65535)
		if err := c.handler(message); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RecoverDelivery("grant:overflow", 1, deadline); err == nil {
		t.Fatal("恢复授权历史超过128条")
	}
	if grant, err := c.RecoverDelivery("grant:0", 1, deadline); err != nil || grant.Used != 1 || grant.Active {
		t.Fatal("历史满时原键不能恢复原状态", grant, err)
	}
	for _, state := range []string{"not-started", "not-paused", "unbounded"} {
		t.Run(state, func(t *testing.T) {
			candidate, err := NewNSQConsumer(NSQConsumerConfig{Topic: "recovery-state", Channel: "original", MaxDeliveryAttempts: 20})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { candidate.Stop(); candidate.waitStopped() })
			if state != "not-started" {
				if err := candidate.beginStart(func(*nsq.Message) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			candidate.lifecycleMu.Lock()
			candidate.deliveryPaused = state != "not-paused"
			if state == "unbounded" {
				candidate.config.MaxDeliveryAttempts = 0
			}
			candidate.lifecycleMu.Unlock()
			if _, err := candidate.RecoverDelivery("invalid-state", 1, time.Now().Add(time.Minute)); err == nil {
				t.Fatal("不允许的消费者状态接纳授权", state)
			}
		})
	}
}

func TestNSQDeliveryRecoveryWithIsolatedBrokerPreservesRDYAndUnfinishedMessages(t *testing.T) {
	address, base := os.Getenv("WPAY_INFRA_NSQD_ADDR"), os.Getenv("WPAY_INFRA_NSQ_HTTP_URL")
	if address == "" || base == "" {
		t.Skip("需要显式独占NSQ")
	}
	host, _, err := net.SplitHostPort(address)
	endpoint, e := url.Parse(base)
	if err != nil || e != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || endpoint.Scheme != "http" || endpoint.User != nil || net.ParseIP(endpoint.Hostname()) == nil || !net.ParseIP(endpoint.Hostname()).IsLoopback() {
		t.Fatal("只允许独占回环broker")
	}
	topic := fmt.Sprintf("core-bounded-recovery-%d", time.Now().UnixNano())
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
	wait := func(condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("真实NSQ恢复状态未及时到达")
	}
	queue := func() (ready int64, retained int64) {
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
					for _, peer := range row.Clients {
						ready += peer.Ready
					}
					retained = row.Depth + row.Deferred + row.InFlight
				}
			}
		}
		return
	}
	c, err := NewNSQConsumer(NSQConsumerConfig{Topic: topic, Channel: channel, NSQDs: []string{address}, Concurrency: 4, MaxInFlight: 16, MaxDeliveryAttempts: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(); c.waitStopped() })
	var automatic, recovered atomic.Int32
	var mode atomic.Bool
	lastEntered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	if err := c.StartAsync(func(message *nsq.Message) error {
		if !mode.Load() {
			automatic.Add(1)
			message.RequeueWithoutBackoff(0)
			return nil
		}
		number := recovered.Add(1)
		if number == 3 {
			state := c.DeliveryState()
			if state.Recovery == nil || state.Recovery.Active || state.Recovery.Used != 3 {
				t.Error("末条进入handler前预算未关")
			}
			close(lastEntered)
			<-release
			return io.ErrUnexpectedEOF
		}
		message.RequeueWithoutBackoff(time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	producer, err := NewNSQProducer(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Stop()
	if err := producer.Publish(topic, []byte("original-message")); err != nil {
		t.Fatal(err)
	}
	wait(c.DeliveryPaused)
	if automatic.Load() != 20 || c.Stats().MessagesFinished != 0 {
		t.Fatal("原20次上限未保持", automatic.Load(), c.Stats())
	}
	// 到期必须在没有可消费消息的窗口主动撤回RDY，而不是等待下条消息触发。
	deadline := time.Now().Add(300 * time.Millisecond)
	if _, err := c.RecoverDelivery("empty-broker-window", 5, deadline); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { ready, _ := queue(); return ready == 16 })
	wait(func() bool { ready, _ := queue(); return ready == 0 && !c.DeliveryState().Recovery.Active })
	if state, err := c.RecoverDelivery("empty-broker-window", 5, deadline); err != nil || state.Used != 0 || state.Active {
		t.Fatal("空闲窗口重放充值", state, err)
	}
	mode.Store(true)
	deadline = time.Now().Add(2 * time.Second)
	if _, err := c.RecoverDelivery("limited-backlog", 3, deadline); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if err := producer.Publish(topic, []byte(fmt.Sprintf("pending:%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-lastEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("有限恢复未到达最后一条")
	}
	wait(func() bool { ready, _ := queue(); return ready == 0 })
	unblock()
	wait(func() bool { return c.Stats().MessagesRequeued >= 24 })
	ready, retained := queue()
	if recovered.Load() != 3 || c.Stats().MessagesFinished != 0 || ready != 0 || retained != 7 {
		t.Fatal("预算溢出、增加并发或丢失原消息", recovered.Load(), c.Stats(), ready, retained)
	}
	if state := c.DeliveryState(); state.Limit != 20 || state.Attempts != 21 || state.Recovery.Used != 3 || state.Recovery.Active || c.config.Concurrency != 4 || c.config.MaxInFlight != 16 {
		t.Fatal("恢复改变原消费者边界", state)
	}
}
