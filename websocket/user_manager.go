package websocket

import (
	"hash/fnv"
	"sync"
)

const userManagerShardCount = 32

type userShard struct {
	mu    sync.RWMutex
	conns map[string]map[*Conn]struct{}
}

// UserManager manages websocket connections grouped by user ID.
type UserManager struct {
	shards [userManagerShardCount]*userShard
}

var DefaultUserManager = NewUserManager()

func NewUserManager() *UserManager {
	m := &UserManager{}
	for i := range m.shards {
		m.shards[i] = &userShard{
			conns: make(map[string]map[*Conn]struct{}),
		}
	}
	return m
}

func (m *UserManager) Add(userID string, c *Conn) bool {
	if m == nil || userID == "" || c == nil {
		return false
	}

	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	if c.closed.Load() {
		return false
	}
	if oldUserID, ok := c.registrations.get(m).(string); ok {
		if oldUserID == userID {
			return true
		}
		m.removeFromUser(oldUserID, c)
	}

	shard := m.shard(userID)
	shard.mu.Lock()
	if shard.conns[userID] == nil {
		shard.conns[userID] = make(map[*Conn]struct{})
	}
	shard.conns[userID][c] = struct{}{}
	shard.mu.Unlock()

	c.registrations.set(m, userID)
	return true
}

func (m *UserManager) Remove(c *Conn) bool {
	return m != nil && c != nil && c.unregister(m)
}

func (m *UserManager) detach(c *Conn, value any) {
	m.removeFromUser(value.(string), c)
}

func (m *UserManager) SendToUser(userID string, data []byte) bool {
	conns := m.Connections(userID)
	if len(conns) == 0 {
		return false
	}
	for _, c := range conns {
		c.Send(data)
	}
	return true
}

func (m *UserManager) SendToUsers(userIDs []string, data []byte) bool {
	conns := make(map[*Conn]struct{})
	for _, userID := range userIDs {
		for _, c := range m.Connections(userID) {
			conns[c] = struct{}{}
		}
	}
	if len(conns) == 0 {
		return false
	}
	for c := range conns {
		c.Send(data)
	}
	return true
}

func (m *UserManager) Online(userID string) bool {
	return m.Count(userID) > 0
}

func (m *UserManager) Count(userID string) int {
	if m == nil || userID == "" {
		return 0
	}
	shard := m.shard(userID)
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	return len(shard.conns[userID])
}

func (m *UserManager) Connections(userID string) []*Conn {
	if m == nil || userID == "" {
		return nil
	}
	shard := m.shard(userID)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	conns := shard.conns[userID]
	if len(conns) == 0 {
		return nil
	}
	out := make([]*Conn, 0, len(conns))
	for c := range conns {
		out = append(out, c)
	}
	return out
}

func (m *UserManager) removeFromUser(userID string, c *Conn) {
	shard := m.shard(userID)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	conns := shard.conns[userID]
	if len(conns) == 0 {
		return
	}
	delete(conns, c)
	if len(conns) == 0 {
		delete(shard.conns, userID)
	}
}

func (m *UserManager) shard(userID string) *userShard {
	return m.shards[hashUserID(userID)%userManagerShardCount]
}

func hashUserID(userID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return h.Sum32()
}
