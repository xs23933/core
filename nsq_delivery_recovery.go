package core

import (
	"errors"
	"time"
)

var ErrNSQRecoveryConflict = errors.New("nsq recovery command conflict")

// NSQDeliveryRecovery 只记录当前进程的有限恢复授权，不修改 broker 消息身份和次数。
type NSQDeliveryRecovery struct {
	CommandKey string    `json:"command_key"`
	Budget     uint32    `json:"budget"`
	Used       uint32    `json:"used"`
	Deadline   time.Time `json:"deadline"`
	Active     bool      `json:"active"`
}

// RecoverDelivery 仅供已验证的运维入口调用；调用方必须验证当前进程代次及订阅作用域。
func (nc *NSQConsumer) RecoverDelivery(key string, budget uint32, deadline time.Time) (NSQDeliveryRecovery, error) {
	nc.lifecycleMu.Lock()
	defer nc.lifecycleMu.Unlock()
	if prior := nc.recoveries[key]; prior != nil {
		if prior.Budget != budget || !prior.Deadline.Equal(deadline) {
			return NSQDeliveryRecovery{}, ErrNSQRecoveryConflict
		}
		return *prior, nil
	}
	if _, exists := nc.resumes[key]; exists {
		return NSQDeliveryRecovery{}, ErrNSQRecoveryConflict
	}
	now := time.Now()
	if key == "" || len(key) > 128 || budget == 0 || budget > 1000000 || !deadline.After(now) || deadline.Sub(now) > 15*time.Minute {
		return NSQDeliveryRecovery{}, errors.New("invalid nsq recovery budget or deadline")
	}
	if !nc.started || nc.stopped || !nc.deliveryPaused || nc.config.MaxDeliveryAttempts == 0 || len(nc.recoveries) >= 128 || (nc.recovery != nil && nc.recovery.Active && now.Before(nc.recovery.Deadline)) {
		return NSQDeliveryRecovery{}, ErrNSQRecoveryConflict
	}
	if nc.recovery != nil {
		nc.pauseRecoveryLocked()
	}
	if nc.recoveries == nil {
		nc.recoveries = make(map[string]*NSQDeliveryRecovery)
	}
	// 用本机单调时钟限定运行窗口，外部截止时间只参与规范请求比较与观测。
	grant := &NSQDeliveryRecovery{CommandKey: key, Budget: budget, Deadline: now.Add(deadline.Sub(now)), Active: true}
	nc.recoveries[key], nc.recovery = grant, grant
	nc.recoveryTimer = time.AfterFunc(time.Until(grant.Deadline), func() {
		nc.lifecycleMu.Lock()
		defer nc.lifecycleMu.Unlock()
		if nc.recovery == grant && grant.Active {
			nc.pauseRecoveryLocked()
		}
	})
	nc.consumer.ChangeMaxInFlight(nc.config.MaxInFlight)
	Info("NSQ bounded recovery started: topic=%s channel=%s budget=%d deadline=%s", nc.config.Topic, nc.config.Channel, budget, deadline.UTC().Format(time.RFC3339Nano))
	return *grant, nil
}

func (nc *NSQConsumer) pauseRecoveryLocked() {
	if nc.recoveryTimer != nil {
		nc.recoveryTimer.Stop()
	}
	if nc.recovery == nil || !nc.recovery.Active {
		return
	}
	nc.recovery.Active = false
	nc.consumer.ChangeMaxInFlight(0)
	Info("NSQ bounded recovery paused: topic=%s channel=%s used=%d budget=%d", nc.config.Topic, nc.config.Channel, nc.recovery.Used, nc.recovery.Budget)
}

// NSQDeliveryResume 固定一次恢复正常准入的结果，不代表原消息已完成。
type NSQDeliveryResume struct {
	CommandKey string `json:"command_key"`
	Resumed    bool   `json:"resumed"`
}

// ResumeDelivery 仅解除已诊断修复的暂停；原次数边界再次触发时仍会暂停。
// 调用方必须校验当前进程代次及精确订阅，同键重放绝不再次修改准入。
func (nc *NSQConsumer) ResumeDelivery(key string) (NSQDeliveryResume, error) {
	nc.lifecycleMu.Lock()
	defer nc.lifecycleMu.Unlock()
	if !nc.started || nc.stopped {
		return NSQDeliveryResume{}, ErrNSQRecoveryConflict
	}
	if prior, ok := nc.resumes[key]; ok {
		return prior, nil
	}
	if key == "" || len(key) > 128 {
		return NSQDeliveryResume{}, errors.New("invalid nsq resume key")
	}
	if _, exists := nc.recoveries[key]; exists {
		return NSQDeliveryResume{}, ErrNSQRecoveryConflict
	}
	if !nc.deliveryPaused || nc.config.MaxDeliveryAttempts == 0 || len(nc.resumes) >= 128 || (nc.recovery != nil && nc.recovery.Active) {
		return NSQDeliveryResume{}, ErrNSQRecoveryConflict
	}
	if nc.resumes == nil {
		nc.resumes = make(map[string]NSQDeliveryResume)
	}
	result := NSQDeliveryResume{CommandKey: key, Resumed: true}
	nc.resumes[key] = result
	nc.deliveryPaused = false
	nc.consumer.ChangeMaxInFlight(nc.config.MaxInFlight)
	Info("NSQ normal delivery resumed: topic=%s channel=%s; original attempt limit retained", nc.config.Topic, nc.config.Channel)
	return result, nil
}
