package websocket

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// 每个连接共享热点 0，另有独立键和分别命中 10、100 个连接的主题。
func subscriptionFixture(n, width int) (*SubscriptionManager[int], []*Conn, []int) {
	m := NewSubscriptionManager[int]()
	conns := make([]*Conn, n)
	keys := make([]int, width)
	for i := range keys {
		keys[i] = i
	}
	for i := range conns {
		c := testConn()
		conns[i] = c
		keys[1], keys[2], keys[3] = width+i, width+n+i/10, width+2*n+i/100
		m.Subscribe(c, keys...)
	}
	return m, conns, keys
}

func BenchmarkSubscriptions(b *testing.B) {
	for _, size := range [][2]int{{100, 10}, {1000, 20}, {10000, 20}, {10000, 100}} {
		n, width := size[0], size[1]
		b.Run(fmt.Sprintf("%dx%d", n, width), func(b *testing.B) {
			m, conns, keys := subscriptionFixture(n, width)
			for _, tc := range []struct {
				name string
				keys []int
			}{
				{"none", []int{-1}}, {"one", keys[1:2]}, {"ten", keys[2:3]}, {"hundred", keys[3:4]}, {"all", keys[:1]}, {"overlap", keys[1:4]},
			} {
				b.Run("Match/"+tc.name, func(b *testing.B) {
					for b.Loop() {
						m.Match(tc.keys...)
					}
				})
			}
			b.Run("HasSubscribers", func(b *testing.B) {
				for b.Loop() {
					m.HasSubscribers(keys[1])
				}
			})
			b.Run("Count", func(b *testing.B) {
				for b.Loop() {
					m.Count(0)
				}
			})
			b.Run("Replace", func(b *testing.B) {
				for b.Loop() {
					keys[4] = -keys[4]
					m.Replace(conns[n-1], keys...)
				}
			})
			b.Run("ParallelMatch", func(b *testing.B) {
				b.RunParallel(func(p *testing.PB) {
					for p.Next() {
						m.Match(keys[2])
					}
				})
			})
		})
	}
}

// 分位数单独测，避免把恢复订阅的耗时计入 Remove。
func BenchmarkSubscriptionLatency(b *testing.B) {
	const n = 10000
	m, conns, keys := subscriptionFixture(n, 20)
	c := conns[n-1]
	for _, name := range []string{"HasSubscribers", "Match10", "Replace", "Remove"} {
		b.Run(name, func(b *testing.B) {
			samples := make([]int64, 0, min(100000, b.N))
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				switch name {
				case "HasSubscribers":
					m.HasSubscribers(keys[1])
				case "Match10":
					m.Match(keys[2])
				case "Replace":
					keys[4] = -keys[4]
					m.Replace(c, keys...)
				case "Remove":
					m.Remove(c)
				}
				elapsed := time.Since(start).Nanoseconds()
				if i < cap(samples) {
					samples = append(samples, elapsed)
				}
				if name == "Remove" {
					m.Subscribe(c, keys...)
				}
			}
			b.StopTimer()
			slices.Sort(samples)
			for _, p := range []int{50, 95, 99} {
				b.ReportMetric(float64(samples[len(samples)*p/100]), fmt.Sprintf("p%d-ns", p))
			}
		})
	}
}

func BenchmarkRegistration(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			m := NewManager()
			for range n {
				m.Add(testConn())
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				c := testConn()
				m.Add(c)
				m.Remove(c)
			}
		})
	}
}

func BenchmarkUserRegistration(b *testing.B) {
	m := NewUserManager()
	for b.Loop() {
		c := testConn()
		m.Add("123", c)
		m.Remove(c)
	}
}

// 逐轮取出全部队列消息，确保异步广播已写入队列。这里不含实际网络写出。
func BenchmarkManagerDelivery(b *testing.B) {
	m := NewManager()
	users := NewUserManager()
	conns := make([]*Conn, 1000)
	for i := range conns {
		conns[i] = testConn()
		m.Add(conns[i])
		users.Add(fmt.Sprint(i), conns[i])
	}
	data := []byte("status")
	b.Run("Broadcast1000", func(b *testing.B) {
		for b.Loop() {
			m.Broadcast(data)
			for _, c := range conns {
				putBuffer((<-c.send).data)
			}
		}
	})
	b.Run("User", func(b *testing.B) {
		for b.Loop() {
			users.SendToUser("0", data)
			putBuffer((<-conns[0].send).data)
		}
	})
}
