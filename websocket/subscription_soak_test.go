package websocket

import (
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/gorilla/websocket"
)

// 显式启用的本机长测。需至少 21000 个文件描述符，客户端与服务端同进程。
func TestSubscriptionSoak(t *testing.T) {
	if os.Getenv("CORE_WS_SOAK") != "1" {
		t.Skip("设置 CORE_WS_SOAK=1 并指定 -timeout 40m")
	}
	const n = 10000
	topics := NewSubscriptionManager[int]()
	accepted := make(chan *Conn, 1)
	var received, closed atomic.Int64
	retired := make(chan struct{}, n)
	server := wsTestServer(t, New().WithManager(nil).
		WithOptions(Options{WriteTimeout: 3 * time.Second}).
		OnConnect(func(c *Conn) { accepted <- c }).
		OnClose(func(*Conn) {
			closed.Add(1)
			retired <- struct{}{}
		}))
	clients := make([]*wire.Conn, n)
	connections := make([]*Conn, n)
	var keys [20]int
	replace := func(i, step int) {
		for j := range keys {
			keys[j] = j*10000 + i%1000
		}
		keys[0] = 0
		keys[19] += step % 2 * 1000
		if _, err := topics.Replace(connections[i], keys[:]...); err != nil {
			t.Fatal(err)
		}
	}
	dial := func(i int) {
		client, _, err := wire.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
		if err != nil {
			t.Fatal(i, err)
		}
		clients[i], connections[i] = client, <-accepted
		replace(i, 0)
		go func() {
			for {
				if _, _, err := client.ReadMessage(); err != nil {
					return
				}
				if i%1000 == 0 {
					time.Sleep(50 * time.Millisecond)
				}
				received.Add(1)
			}
		}()
	}
	report := func(step int) {
		runtime.GC()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		t.Logf("轮次=%d 在线=%d 关闭=%d 收到=%d 协程=%d 存活堆=%d GC=%d", step, topics.Count(0), closed.Load(), received.Load(), runtime.NumGoroutine(), mem.HeapAlloc, mem.NumGC)
	}
	report(-1)
	for i := range n {
		dial(i)
	}
	report(0)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	start := time.Now()
	queued := int64(0)
	step := 0
	for time.Since(start) < 30*time.Minute {
		<-tick.C
		step++
		if step%100 == 0 {
			// 在主动断开前确认上一批已被客户端读取，避免把主动丢弃算成漏发。
			deadline := time.Now().Add(5 * time.Second)
			for received.Load() < queued && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if received.Load() != queued {
				t.Fatal("前一批未读完")
			}
			i := step / 100 % n
			clients[i].Close()
			select {
			case <-retired:
			case <-time.After(5 * time.Second):
				t.Fatal("连接未关闭")
			}
			dial(i)
		}
		replace(step%n, step/n)
		key := 10000 + step%1000
		want := 10
		if step%500 == 0 {
			key = 0
			want = n
		}
		r := topics.SendToTopics([]byte("update"), key, key)
		if r.Queued != want || r.Failed != 0 {
			t.Fatalf("第 %d 轮 %+v", step, r)
		}
		queued += int64(r.Queued)
		if step%30000 == 0 {
			report(step)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for received.Load() != queued && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if received.Load() != queued {
		t.Fatalf("入队 %d 收到 %d", queued, received.Load())
	}
	report(step)
	for i, c := range clients {
		c.Close()
		clients[i] = nil
		connections[i] = nil
	}
	deadline = time.Now().Add(10 * time.Second)
	for closed.Load() != int64(n+step/100) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	report(step)
	if closed.Load() != int64(n+step/100) {
		t.Fatal("关闭数量不一致")
	}
	for i := range topics.shards {
		if len(topics.shards[i].topics) != 0 {
			t.Fatal("残留订阅")
		}
	}
}
