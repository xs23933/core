package core

import (
	"sync"
	"testing"
	"time"
)

func TestLogMonitorConcurrentBroadcastAndUnregister(t *testing.T) {
	monitor := NewLogMonitor()
	start := make(chan struct{})
	var work sync.WaitGroup
	for range 4 {
		work.Go(func() {
			<-start
			for range 2000 {
				monitor.Broadcast("并发日志原文")
			}
		})
	}
	for range 4 {
		work.Go(func() {
			<-start
			for range 200 {
				client := make(chan string, 1)
				monitor.Register(client)
				monitor.Broadcast("注册后日志")
				monitor.UnRegister(client)
				// 注销拥有关闭权；排空已投递消息后，接收必须结束。
				for range client {
				}
				monitor.UnRegister(client)
			}
		})
	}
	close(start)
	done := make(chan struct{})
	go func() { work.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("日志广播与注销并发后未退出")
	}
	if count := len(monitor.loadClients()); count != 0 {
		t.Fatalf("注销后仍保留订阅引用: %d", count)
	}
	monitor.Broadcast("全部退出后日志")
}

func TestLogMonitorSlowClientsNeverBlockBroadcast(t *testing.T) {
	monitor := NewLogMonitor()
	unbuffered := make(chan string)
	full := make(chan string, 1)
	full <- "已排队日志"
	fast := make(chan string, 1)
	for _, client := range []chan string{unbuffered, full, fast} {
		monitor.Register(client)
		t.Cleanup(func() { monitor.UnRegister(client) })
	}
	done := make(chan struct{})
	go func() { defer close(done); monitor.Broadcast("新日志原文") }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("慢订阅阻塞了业务日志广播")
	}
	select {
	case message := <-fast:
		if message != "新日志原文" {
			t.Fatalf("在线客户端收到错误日志: %q", message)
		}
	default:
		t.Fatal("慢订阅影响了正常客户端投递")
	}
	if queued := <-full; queued != "已排队日志" {
		t.Fatalf("满队列中的已投递日志被改写: %q", queued)
	}
	select {
	case message := <-unbuffered:
		t.Fatalf("无接收者的慢订阅不应阻塞待送: %q", message)
	default:
	}
}
