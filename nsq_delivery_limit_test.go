package core

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
)

type deliveryLimitReply struct{ finished, requeued atomic.Int32 }

func (r *deliveryLimitReply) OnFinish(*nsq.Message)                             { r.finished.Add(1) }
func (r *deliveryLimitReply) OnTouch(*nsq.Message)                              {}
func (r *deliveryLimitReply) OnRequeue(_ *nsq.Message, _ time.Duration, _ bool) { r.requeued.Add(1) }

func deliveryLimitMessage(attempts uint16) (*nsq.Message, *deliveryLimitReply) {
	msg := nsq.NewMessage(nsq.MessageID{}, nil)
	msg.Attempts = attempts
	reply := &deliveryLimitReply{}
	msg.Delegate = reply
	return msg, reply
}

func TestNSQDeliveryLimitRetainsMessageAndPauses(t *testing.T) {
	c, err := NewNSQConsumer(NSQConsumerConfig{Topic: "limit", Channel: "limit", MaxDeliveryAttempts: 2, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(); c.waitStopped() })
	if c.config.MaxAttempts != 0 {
		t.Fatal("底层重试上限会自动丢弃消息")
	}
	var called atomic.Int32
	if err := c.beginStart(func(*nsq.Message) error { called.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	msg, _ := deliveryLimitMessage(2)
	if err := c.handler(msg); err != nil || called.Load() != 1 || c.DeliveryPaused() {
		t.Fatal("上限内的最后一次处理未执行")
	}
	msg, reply := deliveryLimitMessage(3)
	if err := c.handler(msg); err != nil || !c.DeliveryPaused() || called.Load() != 1 || reply.finished.Load() != 0 || reply.requeued.Load() != 1 {
		t.Fatal("超限没有保留原消息并暂停")
	}
	state := c.DeliveryState()
	if !state.Paused || state.Topic != "limit" || state.Channel != "limit" || state.Attempts != 3 || state.Limit != 2 {
		t.Fatal("暂停观测不完整")
	}
	c.ChangeMaxInFlight(100)
	if !c.DeliveryPaused() {
		t.Fatal("容量调整解除暂停")
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, r := deliveryLimitMessage(1)
			if err := c.handler(m); err != nil || r.finished.Load() != 0 || r.requeued.Load() != 1 {
				t.Error("暂停后的并发消息未保留")
			}
		}()
	}
	wg.Wait()
	if called.Load() != 1 {
		t.Fatal("暂停后仍执行业务")
	}
	c.Stop()
	msg, _ = deliveryLimitMessage(3)
	if err := c.handler(msg); err == nil {
		t.Fatal("停止后仍接纳消息")
	}
}

func TestNSQDeliveryPausedHealthIsApplicationScoped(t *testing.T) {
	paused, healthy := New(), New()
	c, err := paused.NewNSQConsumer(NSQConsumerConfig{Topic: "paused-health", Channel: "health", MaxDeliveryAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(); c.waitStopped() })
	if err := c.beginStart(func(*nsq.Message) error { return nil }); err != nil {
		t.Fatal(err)
	}
	message, reply := deliveryLimitMessage(2)
	if err := c.handler(message); err != nil {
		t.Fatal(err)
	}
	if reply.finished.Load() != 0 || reply.requeued.Load() != 1 {
		t.Fatal("暂停丢失原消息")
	}
	for _, test := range []struct {
		app    *Core
		want   int
		paused bool
	}{{paused, http.StatusServiceUnavailable, true}, {healthy, http.StatusNoContent, false}} {
		if test.app.NSQDeliveryPaused() != test.paused {
			t.Fatal("暂停状态跨应用泄漏")
		}
		rec := httptest.NewRecorder()
		test.app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != test.want {
			t.Fatalf("健康状态=%d want=%d", rec.Code, test.want)
		}
	}
}
