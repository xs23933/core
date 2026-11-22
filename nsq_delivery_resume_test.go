package core

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsqio/go-nsq"
)

func TestNSQDeliveryResumeConcurrentReplayCannotClearLaterPause(t *testing.T) {
	var calls atomic.Int32
	c := pausedRecoveryConsumer(t, func(*nsq.Message) error { calls.Add(1); return nil })
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := c.ResumeDelivery("fixed-resume")
			if err != nil || !result.Resumed || result.CommandKey != "fixed-resume" {
				t.Error(result, err)
			}
		}()
	}
	wg.Wait()
	if c.DeliveryPaused() || c.config.MaxInFlight != 16 {
		t.Fatal("未恢复原准入", c.DeliveryState())
	}
	normal, normalReply := deliveryLimitMessage(20)
	if err := c.handler(normal); err != nil || calls.Load() != 1 || normal.Attempts != 20 {
		t.Fatal("原上限内未正常处理", err)
	}
	normal.Finish()
	if normalReply.finished.Load() != 1 {
		t.Fatal("正常完成未原消息FIN")
	}
	over, reply := deliveryLimitMessage(21)
	if err := c.handler(over); err != nil || !c.DeliveryPaused() || reply.requeued.Load() != 1 || reply.finished.Load() != 0 || over.Attempts != 21 || calls.Load() != 1 {
		t.Fatal("恢复绕过了原次数保护", err)
	}
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := c.ResumeDelivery("fixed-resume")
			if err != nil || !result.Resumed {
				t.Error(result, err)
			}
		}()
	}
	wg.Wait()
	if !c.DeliveryPaused() {
		t.Fatal("原键重放清除了后续暂停")
	}
	if _, err := c.RecoverDelivery("fixed-resume", 1, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("同键跨操作改变语义")
	}
	if _, err := c.ResumeDelivery("next-resume"); err != nil || c.DeliveryPaused() {
		t.Fatal("新诊断命令无法恢复", err)
	}
}

func TestNSQDeliveryResumeRejectsActiveBudgetInvalidStoppedAndConflictingKey(t *testing.T) {
	c := pausedRecoveryConsumer(t, func(*nsq.Message) error { return nil })
	for _, key := range []string{"", string(make([]byte, 129))} {
		if _, err := c.ResumeDelivery(key); err == nil {
			t.Fatal("非法键被接受")
		}
	}
	deadline := time.Now().Add(time.Minute)
	if _, err := c.RecoverDelivery("budget", 1, deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResumeDelivery("resume"); err == nil {
		t.Fatal("活动预算中解除暂停")
	}
	original, _ := deliveryLimitMessage(22)
	if err := c.handler(original); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResumeDelivery("budget"); err == nil {
		t.Fatal("预算键被复用为恢复命令")
	}
	if _, err := c.ResumeDelivery("resume"); err != nil {
		t.Fatal(err)
	}
	c.Stop()
	for _, key := range []string{"resume", "new"} {
		if _, err := c.ResumeDelivery(key); err == nil {
			t.Fatal("停止后接受命令", key)
		}
	}
}

func TestNSQDeliveryResumeConcurrentStopNeverReopensStoppedConsumer(t *testing.T) {
	c := pausedRecoveryConsumer(t, func(*nsq.Message) error { return nil })
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.ResumeDelivery("resume-stop") }()
	}
	c.Stop()
	wg.Wait()
	if _, err := c.ResumeDelivery("resume-stop"); err == nil {
		t.Fatal("停止后重放仍可恢复")
	}
	message, reply := deliveryLimitMessage(1)
	if err := c.handler(message); err == nil || reply.finished.Load() != 0 {
		t.Fatal("关闭后仍准入业务")
	}
}
