package websocket

import (
	"hash/maphash"
	"net"
	"sync"
)

// SubscriptionManager 管理本进程的多对多订阅。键须适合作为 Go map 键且等于自身。
// 同一连接的变更串行执行，匹配逐主题取快照。订阅不授予业务权限。
type SubscriptionManager[K comparable] struct {
	seed   maphash.Seed
	shards [32]topicShard[K]
}

type topicShard[K comparable] struct {
	sync.RWMutex
	topics map[K]map[*Conn]struct{}
}

// NewSubscriptionManager 创建独立索引，无后台任务。
func NewSubscriptionManager[K comparable]() *SubscriptionManager[K] {
	return &SubscriptionManager[K]{seed: maphash.MakeSeed()}
}

func (m *SubscriptionManager[K]) shard(key K) *topicShard[K] {
	return &m.shards[maphash.Comparable(m.seed, key)%uint64(len(m.shards))]
}

// Subscribe 增量订阅，返回集合是否改变。连接已关闭时返回 net.ErrClosed。
func (m *SubscriptionManager[K]) Subscribe(c *Conn, keys ...K) (bool, error) {
	return m.update(c, keys, false)
}

// Replace 仅修改差集，空集合取消全部。与 Subscribe 使用相同返回语义。
func (m *SubscriptionManager[K]) Replace(c *Conn, keys ...K) (bool, error) {
	return m.update(c, keys, true)
}

func (m *SubscriptionManager[K]) update(c *Conn, keys []K, replace bool) (bool, error) {
	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	if c.closed.Load() {
		return false, net.ErrClosed
	}
	current, _ := c.registrations.get(m).(map[K]struct{})
	changed := false
	if replace && len(current) > 0 {
		desired := make(map[K]struct{}, len(keys))
		for _, k := range keys {
			desired[k] = struct{}{}
		}
		for k := range current {
			if _, keep := desired[k]; !keep {
				m.unlink(c, k)
				delete(current, k)
				changed = true
			}
		}
	}
	for _, k := range keys {
		if _, ok := current[k]; ok {
			continue
		}
		if current == nil {
			current = make(map[K]struct{}, len(keys))
			c.registrations.set(m, current)
		}
		current[k] = struct{}{}
		s := m.shard(k)
		s.Lock()
		if s.topics == nil {
			s.topics = make(map[K]map[*Conn]struct{})
		}
		if s.topics[k] == nil {
			s.topics[k] = make(map[*Conn]struct{})
		}
		s.topics[k][c] = struct{}{}
		s.Unlock()
		changed = true
	}
	if len(current) == 0 {
		c.registrations.remove(m)
	}
	return changed, nil
}

// Unsubscribe 取消指定主题，返回是否删除了有效订阅。
func (m *SubscriptionManager[K]) Unsubscribe(c *Conn, keys ...K) bool {
	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	current, _ := c.registrations.get(m).(map[K]struct{})
	n := len(current)
	for _, k := range keys {
		if _, ok := current[k]; ok {
			m.unlink(c, k)
			delete(current, k)
		}
	}
	if len(current) == 0 {
		c.registrations.remove(m)
	}
	return n != len(current)
}

func (m *SubscriptionManager[K]) unlink(c *Conn, k K) {
	s := m.shard(k)
	s.Lock()
	delete(s.topics[k], c)
	if len(s.topics[k]) == 0 {
		delete(s.topics, k)
	}
	s.Unlock()
}

// Remove 释放该连接在当前管理器内的全部关系，不关闭连接。
func (m *SubscriptionManager[K]) Remove(c *Conn) bool { return c.unregister(m) }

func (m *SubscriptionManager[K]) detach(c *Conn, value any) {
	for k := range value.(map[K]struct{}) {
		m.unlink(c, k)
	}
}

// Count 返回一个主题当前登记的连接数。
func (m *SubscriptionManager[K]) Count(key K) int {
	s := m.shard(key)
	s.RLock()
	n := len(s.topics[key])
	s.RUnlock()
	return n
}

// HasSubscribers 命中任意主题即返回，只反映本实例。
func (m *SubscriptionManager[K]) HasSubscribers(keys ...K) bool {
	for _, k := range keys {
		if m.Count(k) > 0 {
			return true
		}
	}
	return false
}

// Match 返回去重后的候选快照。快照取得后订阅和权限可能变化，业务须自行授权。
func (m *SubscriptionManager[K]) Match(keys ...K) []*Conn {
	var result []*Conn
	var seen map[*Conn]struct{}
	for _, k := range keys {
		s := m.shard(k)
		s.RLock()
		members := s.topics[k]
		if len(members) > 0 && result == nil {
			result = make([]*Conn, 0, len(members))
		}
		for c := range members {
			if len(keys) > 1 {
				if seen == nil {
					seen = make(map[*Conn]struct{}, len(members))
				}
				if _, ok := seen[c]; ok {
					continue
				}
				seen[c] = struct{}{}
			}
			result = append(result, c)
		}
		s.RUnlock()
	}
	return result
}

// SendResult 只统计本地队列，不代表客户端收到消息。
type SendResult struct{ Matched, Queued, Failed int }

// SendToTopics 给可共享同一正文的连接发送文本。差异化授权请用 Match。
func (m *SubscriptionManager[K]) SendToTopics(data []byte, keys ...K) SendResult {
	conns := m.Match(keys...)
	r := SendResult{Matched: len(conns)}
	for _, c := range conns {
		if c.TrySend(data) {
			r.Queued++
		} else {
			r.Failed++
		}
	}
	return r
}
