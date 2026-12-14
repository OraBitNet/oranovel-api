// Package event 提供进程内同步事件总线。
//
// 设计目标：让模块之间、模块与核心之间以「主题 + 载荷」通信，而不是互相 import
// （计划书 §1.2 的红线）。总线是同步的：Publish 依次调用订阅者，便于在同一次请求
// 内完成通知、奖励等副作用；订阅者出错只记日志，绝不阻断业务写入。
//
// 事件主题使用点号命名，例如 forum.topic.created、forum.reply.created。
// 载荷是 any，订阅者负责类型断言；断言失败按「不关心此事件」处理，不报错。
package event

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Handler 是订阅者。payload 的具体类型由发布方与订阅方约定。
type Handler func(ctx context.Context, payload any)

// Bus 是同步事件总线。零值不可用，必须用 New 构造。
//
// 并发模型：订阅与发布都可能来自不同 goroutine，因此用 RWMutex 保护。
// 发布时在锁内复制订阅者切片，避免订阅者在回调中再次 Subscribe 造成死锁。
type Bus struct {
	mu       sync.RWMutex
	handlers map[string][]Handler
	log      *slog.Logger
}

// ActionPublisher adapts the fixed in-process event bus to the small publisher
// contract used by domain services. It intentionally has no plugin semantics.
type ActionPublisher struct{ Bus *Bus }

func (p ActionPublisher) PublishAction(ctx context.Context, topic string, payload any) error {
	if p.Bus != nil {
		p.Bus.Publish(ctx, topic, payload)
	}
	return nil
}

// New 构造事件总线。log 为 nil 时使用 slog.Default。
func New(log *slog.Logger) *Bus {
	if log == nil {
		log = slog.Default()
	}
	return &Bus{handlers: map[string][]Handler{}, log: log}
}

// Subscribe 订阅一个主题。重复订阅会收到多次调用，调用方自行去重。
func (b *Bus) Subscribe(topic string, fn Handler) {
	if b == nil || topic == "" || fn == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[topic] = append(b.handlers[topic], fn)
}

// Publish 同步发布事件。返回成功执行的订阅者数量。
//
// 单个订阅者 panic 会被 recover 并记日志；错误同样只记日志。业务写入已经完成，
// 事件副作用失败不应回滚主流程（例如奖励发放失败不能导致发帖失败）。
func (b *Bus) Publish(ctx context.Context, topic string, payload any) int {
	if b == nil || topic == "" {
		return 0
	}
	b.mu.RLock()
	list := b.handlers[topic]
	if len(list) == 0 {
		b.mu.RUnlock()
		return 0
	}
	// 复制一份，避免回调内 Subscribe/Unsubscribe 触发锁升级或死锁。
	snapshot := make([]Handler, len(list))
	copy(snapshot, list)
	b.mu.RUnlock()

	done := 0
	for i, fn := range snapshot {
		func() {
			defer func() {
				if r := recover(); r != nil {
					b.log.Error("事件订阅者 panic",
						"topic", topic, "index", i, "panic", fmt.Sprint(r))
				}
			}()
			fn(ctx, payload)
			done++
		}()
	}
	return done
}

// Topics 返回已订阅的主题（便于自检与后台展示，按首次订阅顺序不保证）。
func (b *Bus) Topics() []string {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.handlers))
	for t := range b.handlers {
		out = append(out, t)
	}
	return out
}

// 论坛事件主题常量。核心与模块共用同一份字符串，避免拼写漂移。
const (
	TopicForumTopicCreated  = "forum.topic.created"
	TopicForumTopicUpdated  = "forum.topic.updated"
	TopicForumTopicDeleted  = "forum.topic.deleted"
	TopicForumTopicFlagged  = "forum.topic.flagged" // 置顶/精华等人工操作
	TopicForumReplyCreated  = "forum.reply.created"
	TopicForumReplyDeleted  = "forum.reply.deleted"
	TopicForumReplyAdopted  = "forum.reply.adopted"
	TopicForumReplyLiked    = "forum.reply.liked"
	TopicForumTopicScored   = "forum.topic.scored"
	TopicForumTopicFavorite = "forum.topic.favorited"
	TopicForumPlateFollowed = "forum.plate.followed"
)

// 全品类内容事件主题。
//
// 载荷类型见 contract.EpisodePublished：发布方是各内容模块（novel/comic/drama），
// 订阅方是核心 engagement 服务（追更红点扇出），双方都只依赖 contract。
const (
	// TopicContentEpisodePublished 表示作品发布了新的章节/话/集。
	TopicContentEpisodePublished = "content.episode_published"
)
