package websocket

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	wire "github.com/gorilla/websocket"
)

func TestSubscriptionSets(t *testing.T) {
	type key struct{ Scope, ID int }
	x, y, z := key{1, 1}, key{1, 2}, key{2, 1}
	topics := NewSubscriptionManager[key]()
	a, b := testConn(), testConn()
	defer a.Close()
	defer b.Close()
	if ok, err := topics.Subscribe(a, x, x, y); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := topics.Subscribe(a, y); ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := topics.Replace(a, y, x, x); ok || err != nil {
		t.Fatal(ok, err)
	}
	topics.Subscribe(b, x)
	if topics.Count(x) != 2 || !topics.HasSubscribers(z, y) {
		t.Fatal("主题数量错误")
	}
	snapshot := topics.Match(x, y, x)
	if len(snapshot) != 2 || snapshot[0] == snapshot[1] {
		t.Fatal("快照未去重")
	}
	if r := topics.SendToTopics([]byte("ok"), x, x, y); r != (SendResult{Matched: 2, Queued: 2}) {
		t.Fatal(r)
	}
	for _, c := range snapshot {
		if readTextMessage(t, c) != "ok" {
			t.Fatal("正文不符")
		}
		assertNoMessage(t, c)
	}
	if ok, err := topics.Replace(a, y, z); !ok || err != nil || topics.Count(x) != 1 || topics.Count(y) != 1 || topics.Count(z) != 1 {
		t.Fatal("替换差集错误")
	}
	if !topics.Unsubscribe(a, z, z) || topics.Unsubscribe(a, z) || topics.Count(y) != 1 {
		t.Fatal("重复取消影响其它主题")
	}
	if ok, err := topics.Replace(a); !ok || err != nil || topics.Remove(a) || topics.HasSubscribers(y, z) {
		t.Fatal("清空失败")
	}
	if !topics.Remove(b) || topics.Remove(b) || topics.HasSubscribers(x) {
		t.Fatal("释放失败")
	}
	for i := range topics.shards {
		if len(topics.shards[i].topics) != 0 {
			t.Fatal("残留空主题")
		}
	}
}

func TestSubscriptionBackpressure(t *testing.T) {
	m := NewSubscriptionManager[string]()
	slow, fast := testConn(), testConn()
	defer fast.Close()
	for range cap(slow.send) {
		slow.TrySend([]byte("pending"))
	}
	m.Subscribe(slow, "a", "b")
	m.Subscribe(fast, "a")
	if got := m.SendToTopics([]byte("new"), "a", "b"); got != (SendResult{2, 1, 1}) {
		t.Fatal(got)
	}
	if m.Count("a") != 1 || m.HasSubscribers("b") || readTextMessage(t, fast) != "new" {
		t.Fatal("慢连接未独立释放")
	}
	if ok, err := m.Subscribe(slow, "b"); ok || err != net.ErrClosed {
		t.Fatal(ok, err)
	}
}

func TestSubscriptionEndpointLifecycle(t *testing.T) {
	custom := NewManager()
	users := NewUserManager()
	topics, other := NewSubscriptionManager[int](), NewSubscriptionManager[int]()
	for _, tc := range []struct {
		name string
		ws   *WS
		want *Manager
	}{
		{"默认", New(), DefaultManager}, {"隔离", New().WithManager(custom), custom}, {"禁用", New().WithManager(nil), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, closed := make(chan *Conn, 1), make(chan struct{}, 1)
			s := wsTestServer(t, tc.ws.OnConnect(func(c *Conn) {
				c.SetMeta("session")
				topics.Subscribe(c, 1, 2)
				other.Subscribe(c, 1)
				users.Add("old", c)
				users.Add("new", c)
				ready <- c
			}).OnClose(func(*Conn) { closed <- struct{}{} }))
			for range 2 {
				client, _, err := wire.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/ws", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				c := <-ready
				for _, m := range []*Manager{DefaultManager, custom} {
					registered := false
					for _, s := range m.shards {
						if _, ok := s.load()[c]; ok {
							registered = true
						}
					}
					if registered != (m == tc.want) {
						t.Fatal("广播管理器登记错误")
					}
				}
				if users.Online("old") || users.Count("new") != 1 {
					t.Fatal("用户切换失败")
				}
				topics.Remove(c)
				if topics.HasSubscribers(1, 2) || other.Count(1) != 1 {
					t.Fatal("管理器相互影响")
				}
				for _, candidate := range other.Match(1) {
					if id, ok := GetMeta[string](candidate); ok && id == "session" {
						candidate.TrySend([]byte("hello"))
					}
				}
				client.SetReadDeadline(time.Now().Add(3 * time.Second))
				if _, body, err := client.ReadMessage(); err != nil || string(body) != "hello" {
					t.Fatal(string(body), err)
				}
				client.Close()
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("关闭超时")
				}
				if other.Count(1) != 0 || users.Online("new") || users.Add("again", c) {
					t.Fatal("关闭后残留关系")
				}
				for _, m := range []*Manager{DefaultManager, custom} {
					for _, s := range m.shards {
						if _, ok := s.load()[c]; ok {
							t.Fatal("广播集合未释放")
						}
					}
				}
			}
		})
	}
}

func TestSubscriptionConcurrentClose(t *testing.T) {
	m := NewSubscriptionManager[int]()
	var wg sync.WaitGroup
	for i := range 64 {
		c := testConn()
		m.Subscribe(c, 0, i)
		wg.Go(func() {
			for j := range 100 {
				m.Replace(c, i, j)
				m.Unsubscribe(c, j)
			}
		})
		wg.Go(func() {
			for j := range 100 {
				m.Subscribe(c, j)
				m.Match(i, j, 0)
			}
		})
		wg.Go(c.Close)
	}
	wg.Wait()
	for i := range m.shards {
		if len(m.shards[i].topics) != 0 {
			t.Fatal("关闭后索引未清空")
		}
	}
}

func TestMultipleManagerMemberships(t *testing.T) {
	a, b := NewManager(), NewManager()
	users := NewUserManager()
	topics := NewSubscriptionManager[string]()
	c := testConn()
	a.Add(c)
	a.Add(c)
	b.Add(c)
	users.Add("u", c)
	topics.Subscribe(c, "x")
	a.Remove(c)
	users.Add("v", c)
	if users.Online("u") || !users.Online("v") || topics.Count("x") != 1 {
		t.Fatal("解绑后其它管理器关系错误")
	}
	for _, s := range a.shards {
		if len(s.load()) != 0 {
			t.Fatal("重复登记未完全释放")
		}
	}
	b.Broadcast([]byte("b"))
	select {
	case msg := <-c.send:
		defer putBuffer(msg.data)
		if string(*msg.data) != "b" {
			t.Fatal("广播正文错误")
		}
	case <-time.After(time.Second):
		t.Fatal("错误移除了其它广播集合")
	}
	c.Close()
	if users.Online("v") || topics.HasSubscribers("x") {
		t.Fatal("关闭后残留用户或主题")
	}
	for _, s := range b.shards {
		if len(s.load()) != 0 {
			t.Fatal("独立管理器仍保留连接")
		}
	}
}
