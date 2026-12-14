package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 认证挑战的保存与一次性取用。
//
// 挑战本身不能下发给浏览器之外的任何地方：它必须在服务端等认证器响应
// 回来，由 FinishRegistration / FinishLogin 比对。因此这里只回传一个随机 id，
// 真正的 SessionData 存在服务端。

const challengeTTL = 5 * time.Minute

// memStore 是 Redis 不可用时的退路。
//
// 进程内存储意味着多副本部署时「挑战可能落到另一台机器上」，
// 表现为偶发的「验证已过期，请重试」——可接受，但不能是默认路径。
type memStore struct {
	mu    sync.Mutex
	items map[string]memItem
}

type memItem struct {
	value   []byte
	expires time.Time
}

func newMemStore() *memStore { return &memStore{items: map[string]memItem{}} }

func (m *memStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) > 4096 {
		now := time.Now()
		for k, v := range m.items {
			if now.After(v.expires) {
				delete(m.items, k)
			}
		}
	}
	m.items[key] = memItem{value: value, expires: time.Now().Add(ttl)}
	return nil
}

func (m *memStore) Take(_ context.Context, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[key]
	if !ok {
		return nil, false
	}
	delete(m.items, key)
	if time.Now().After(item.expires) {
		return nil, false
	}
	return item.value, true
}

// Peek 只读不消费。过期项同样视为不存在。
func (m *memStore) Peek(_ context.Context, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(item.expires) {
		delete(m.items, key)
		return nil, false
	}
	return item.value, true
}

// redisStore 把 Redis 客户端包装成 challengeStore。
//
// 挑战只活 5 分钟且只取一次，用 SET + GETDEL：中间不需要读改写，
// 也就没有并发窗口。
type redisStore struct{ rdb *redis.Client }

func NewRedisChallengeStore(rdb *redis.Client) challengeStore {
	if rdb == nil {
		return newMemStore()
	}
	return &redisStore{rdb: rdb}
}

func (r *redisStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if r.rdb == nil {
		return errors.New("redis unavailable")
	}
	return r.rdb.Set(ctx, key, value, ttl).Err()
}

func (r *redisStore) Take(ctx context.Context, key string) ([]byte, bool) {
	if r.rdb == nil {
		return nil, false
	}
	buf, err := r.rdb.GetDel(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return buf, true
}

// Peek 用 GET 而非 GETDEL：凭证的生命周期不受这次读取影响。
func (r *redisStore) Peek(ctx context.Context, key string) ([]byte, bool) {
	if r.rdb == nil {
		return nil, false
	}
	buf, err := r.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return buf, true
}

func (s *PasskeyService) stash(ctx context.Context, scope string, session *webauthn.SessionData) (string, error) {
	if session == nil {
		return "", httpx.Internal("缺少挑战数据")
	}
	buf, err := json.Marshal(session)
	if err != nil {
		return "", httpx.Internal("序列化挑战失败")
	}
	id := randomKey()
	if err := s.cache.Set(ctx, "wa:"+scope+":"+id, buf, challengeTTL); err != nil {
		return "", httpx.Internal("保存挑战失败")
	}
	return id, nil
}

func (s *PasskeyService) pop(ctx context.Context, scope, id string) (webauthn.SessionData, bool) {
	var session webauthn.SessionData
	if id == "" || len(id) > 128 {
		return session, false
	}
	buf, ok := s.cache.Take(ctx, "wa:"+scope+":"+id)
	if !ok {
		return session, false
	}
	if err := json.Unmarshal(buf, &session); err != nil {
		return session, false
	}
	return session, true
}

func randomKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
