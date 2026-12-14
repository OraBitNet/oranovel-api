package contract

import (
	"context"
	"errors"
	"io"
	"time"

	"gorm.io/gorm"
)

// HookBus is the small in-process filter/action seam used by core services.
// It is an internal application contract, not an extension SDK surface.
type HookBus interface {
	ApplyFilters(context.Context, string, any) (any, error)
	PublishAction(context.Context, string, any) error
}

// ErrSignedURLUnsupported 表示当前存储驱动不支持防盗链签名（例如本地磁盘）。
// 调用方应回落到受控令牌下载，而不是当作错误终止请求。
var ErrSignedURLUnsupported = errors.New("存储驱动不支持签名 URL")

// ObjectInfo 描述一个存储对象。
type ObjectInfo struct {
	Size        int64
	ContentType string
	ModTime     time.Time
}

// StorageDriver 是可插拔存储驱动。
//
// 与 internal/storage.Driver 的区别：这里的 GetSignedURL 是统一契约，
// 由 internal/extension 的适配器把既有 local / S3 驱动包进来。
type StorageDriver interface {
	ID() string
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	Delete(ctx context.Context, key string) error
	Exists(ctx context.Context, key string) bool
	// GetSignedURL 生成短时防盗链地址（S3/OSS/COS 的预签名 GET）。
	// 本地驱动返回 ErrSignedURLUnsupported。
	GetSignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// Verdict 是审核结论。
type Verdict string

const (
	VerdictSafe       Verdict = "safe"
	VerdictSuspicious Verdict = "suspicious"
	VerdictViolation  Verdict = "violation"
)

// ModerationInput 是待审内容。金额无关，全部为文本与标识。
type ModerationInput struct {
	TargetType string // 'novel_chapter' | 'para_comment' | 'forum_topic' | …
	TargetID   int64
	AuthorID   int64
	Title      string
	Content    string
	// HitWords 是 L1 自动机的命中词，供 L3 提示词定位风险位置。
	HitWords []string
}

// ModerationResult 是审核结论与可解释信息。
type ModerationResult struct {
	Verdict   Verdict
	RiskLevel string // 'safe' | 'suspicious' | 'violation'，与 moderation_tasks.ai_risk_level 对齐
	Reason    string
	Snippets  []string // 命中的风险片段
}

// ModerationDriver 是可插拔内容审核驱动（L3 语义审核）。
type ModerationDriver interface {
	ID() string
	Check(ctx context.Context, in ModerationInput) (ModerationResult, error)
}

// ChapterPromoter 把「已发布章节的待审修订」原子转正。
//
// 由 novel 模块实现、审核服务消费：段落切分、TTS 作废等业务规则必须留在
// 模块内部（CLAUDE.md 铁律 5），核心包只通过本接口触发。
//
// 实现方必须在调用方传入的 tx 内完成全部写操作，且调用前已持有该章节的行锁；
// 无待审副本时只清审核状态（作者可能只改了标题或提交了空修订）。
type ChapterPromoter interface {
	PromotePendingInTx(ctx context.Context, tx *gorm.DB, chapterID int64) error
}

// TTSInput 是语音合成请求。Speed 用千分比整数表示（1000 = 原速），避免浮点。
type TTSInput struct {
	Text   string
	Voice  string
	Speed  int64  // 千分比：1000 = 1.0x
	Format string // mp3 / aac
}

// TTSResult 是合成结果。
type TTSResult struct {
	Audio        []byte
	DurationSecs int
	ContentType  string
}

// TTSDriver 是可插拔听书语音驱动。
type TTSDriver interface {
	ID() string
	Synthesize(ctx context.Context, in TTSInput) (TTSResult, error)
}

// ProvisionRequest 是资产生命周期开通请求（对应 service_instances）。
type ProvisionRequest struct {
	InstanceID  int64
	UserID      int64
	ProductType string // 'vip_membership' | 'knowledge_column' | 'saas_license'
	ProductID   int64
	Metadata    map[string]any
}

// ProvisionResult 是开通结果。
type ProvisionResult struct {
	ExternalID string
	Metadata   map[string]any
}

// Provisioner 是资产生命周期履约驱动，映射 service_instances.status 状态机：
// pending → active → suspended → active → terminated。
type Provisioner interface {
	ID() string
	// Provision 把 pending 实例激活（写入 activated_at / expires_at）。
	Provision(ctx context.Context, in ProvisionRequest) (ProvisionResult, error)
	// Renew 顺延到期时间（自动续费）。
	Renew(ctx context.Context, instanceID int64, until time.Time) error
	// Suspend 挂起权益（到期未续费）。
	Suspend(ctx context.Context, instanceID int64, reason string) error
	// Resume 恢复挂起实例。
	Resume(ctx context.Context, instanceID int64) error
	// Terminate 销毁实例（挂起超期或人工终止）。
	Terminate(ctx context.Context, instanceID int64, reason string) error
}
