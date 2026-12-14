package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// ProvisionerResolver 按 provisioner_id 取履约驱动。未命中时引擎回落到内置 noop。
type ProvisionerResolver func(ctx context.Context, id string) (contract.Provisioner, bool)

// Options 构造参数。
type Options struct {
	DB           *gorm.DB
	Ledger       *ledger.Service
	Provisioners ProvisionerResolver
	Log          *slog.Logger
	Loc          *time.Location
}

// Service 是资产生命周期引擎。
type Service struct {
	db   *gorm.DB
	led  *ledger.Service
	res  ProvisionerResolver
	log  *slog.Logger
	loc  *time.Location
	noop contract.Provisioner
}

// NewService 构造引擎。
func NewService(o Options) *Service {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	loc := o.Loc
	if loc == nil {
		loc = time.UTC
	}
	return &Service{
		db: o.DB, led: o.Ledger, res: o.Provisioners, log: log, loc: loc,
		noop: &noopProvisioner{},
	}
}

// CreateRequest 开通一个资产实例。
type CreateRequest struct {
	UserID          int64
	ProductType     string
	ProductID       int64
	SKUID           int64
	SourceOrderID   int64
	ProvisionerID   string
	BillingCycle    string
	AutoRenew       bool
	RenewPriceMinor int64
	Metadata        map[string]any
}

// RenewRequest 续费。
type RenewRequest struct {
	InstanceID int64
	// AmountMinor 为 0 时取实例上的 renew_price_minor。
	AmountMinor int64
	// ExpectedVersion 是调用方观察到的实例版本（0 = 不校验）。
	//
	// 它同时参与幂等键：两个 worker 读到同一个版本并发续费时，只有一笔真正扣款，
	// 另一个命中账本幂等重放。若不传，续费按「当前状态再来一期」处理——
	// 那是合法的第二次购买，会扣两期的钱。
	ExpectedVersion int32
}

// CreateAndActivate 开通实例：先落 pending，调履约器，再 CAS 到 active。
//
// 外部副作用（Provisioner.Provision）在事务之外执行：失败时实例留在 pending
// 供重试，而 CAS 保证重复调用不会二次开通。同一订单同一商品由唯一索引兜底。
func (s *Service) CreateAndActivate(ctx context.Context, req CreateRequest) (*Instance, error) {
	if err := s.validateCreate(req); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	provID := req.ProvisionerID
	if provID == "" {
		provID = ProvisionerInternal
	}
	inst := &Instance{
		InstanceNo:      money.NewNumber(now, s.loc),
		UserID:          req.UserID,
		ProductType:     req.ProductType,
		ProductID:       req.ProductID,
		SKUID:           req.SKUID,
		SourceOrderID:   req.SourceOrderID,
		ProvisionerID:   provID,
		Status:          StatusPending,
		BillingCycle:    req.BillingCycle,
		AutoRenew:       req.AutoRenew,
		RenewPriceMinor: req.RenewPriceMinor,
		// metadata 是 NOT NULL 列，nil map 会被写成 SQL NULL。
		Metadata:  JSONMap(orEmpty(req.Metadata)),
		Version:   1,
		CreatedAt: now,
		UpdatedAt: now,
	}

	// 唯一索引冲突时读回既有实例：支付回调重试不应创建第二个实例。
	err := s.db.WithContext(ctx).Create(inst).Error
	if err != nil {
		if isUniqueViolation(err) {
			var existing Instance
			if e := s.db.WithContext(ctx).
				Where("source_order_id = ? AND product_type = ? AND product_id = ?",
					req.SourceOrderID, req.ProductType, req.ProductID).
				Take(&existing).Error; e != nil {
				return nil, e
			}
			return &existing, nil
		}
		return nil, err
	}

	provisioner := s.provisioner(ctx, provID)
	result, provErr := provisioner.Provision(ctx, contract.ProvisionRequest{
		InstanceID: inst.ID, UserID: inst.UserID, ProductType: inst.ProductType,
		ProductID: inst.ProductID, Metadata: req.Metadata,
	})
	if provErr != nil {
		// 实例留 pending，巡检/重试可再次开通。
		s.log.Warn("资产开通失败，实例保持 pending",
			"instance_id", inst.ID, "provisioner", provID, "err", provErr)
		return inst, fmt.Errorf("资产开通失败: %w", provErr)
	}

	expires := expiresFromMetadata(req.Metadata, req.BillingCycle, now)
	updates := map[string]any{
		"status":       StatusActive,
		"activated_at": now,
		"expires_at":   expires,
		"version":      gorm.Expr("version + 1"),
		"updated_at":   now,
	}
	meta := JSONMap{}
	for k, v := range req.Metadata {
		meta[k] = v
	}
	if result.ExternalID != "" {
		meta["external_id"] = result.ExternalID
	}
	for k, v := range result.Metadata {
		meta[k] = v
	}
	updates["metadata"] = meta

	res := s.db.WithContext(ctx).Model(&Instance{}).
		Where("id = ? AND version = ? AND status = ?", inst.ID, inst.Version, StatusPending).
		Updates(updates)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		// 另一个 worker 已激活：读回最新状态，不报错。
		var current Instance
		if err := s.db.WithContext(ctx).Take(&current, inst.ID).Error; err != nil {
			return nil, err
		}
		return &current, nil
	}
	return s.load(ctx, inst.ID)
}

// Renew 续费一个实例：先扣款（赠币优先），再 CAS 顺延到期时间。
//
// operation_key 带上顺延前的 expires_at，保证连续两次续费不会被当成重放。
func (s *Service) Renew(ctx context.Context, req RenewRequest) (*Instance, error) {
	inst, err := s.load(ctx, req.InstanceID)
	if err != nil {
		return nil, err
	}
	if inst.Status != StatusActive && inst.Status != StatusSuspended {
		return nil, httpx.Conflict("invalid_state", "当前状态不可续费")
	}
	if _, _, _, ok := cycleDuration(inst.BillingCycle); !ok {
		return nil, httpx.Conflict("not_renewable", "一次性商品不支持续费")
	}

	now := time.Now().UTC()
	until, ok := nextExpiry(inst.BillingCycle, now, inst.ExpiresAt)
	if !ok {
		return nil, httpx.Conflict("not_renewable", "计费周期无效")
	}
	amount := req.AmountMinor
	if amount <= 0 {
		amount = inst.RenewPriceMinor
	}

	// 幂等键 = 实例 + 本次观察到的版本。
	//
	// 这是并发续费只扣一次的关键：同一版本上的并发续费算出同一个 key，
	// 第二笔命中账本幂等重放，不再扣款；而真正隔了一期的续费版本已变，key 不同，
	// 会正常扣第二期的钱。
	ver := inst.Version
	if req.ExpectedVersion > 0 {
		if req.ExpectedVersion != inst.Version {
			return nil, httpx.Conflict("transition_conflict", "实例状态已变化，请重试")
		}
		ver = req.ExpectedVersion
	}
	opKey := fmt.Sprintf("instance-renew:%d:v%d", inst.ID, ver)

	if amount > 0 {
		if s.led == nil {
			return nil, httpx.Internal("账本不可用，无法续费")
		}
		_, err = s.led.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
			OperationKey:  opKey,
			UserID:        inst.UserID,
			AmountMinor:   amount,
			AuthorID:      0, // 平台自营资产，无作者分成
			AuthorShareBP: 0,
			Reason:        "instance_renew",
			RefType:       "service_instance",
			RefKey:        inst.InstanceNo,
			ActorUserID:   inst.UserID,
			Metadata:      map[string]any{"instance_id": inst.ID, "billing_cycle": inst.BillingCycle},
		}, ledger.Options{
			Mutation: func(_ context.Context, tx *gorm.DB, _ *ledger.Result) error {
				return s.casRenewTx(tx, inst, until, now)
			},
		})
		if err != nil {
			return nil, err
		}
	} else if err := s.casRenewTx(s.db.WithContext(ctx), inst, until, now); err != nil {
		return nil, err
	}

	updated, err := s.load(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	// 外部副作用在事务外：失败只留痕，状态已由 CAS 提交，巡检可重试。
	if err := s.provisioner(ctx, inst.ProvisionerID).Renew(ctx, inst.ID, until); err != nil {
		s.log.Warn("履约续费通知失败", "instance_id", inst.ID, "err", err)
		s.markProvisionError(ctx, inst.ID, "renew", err)
	}
	return updated, nil
}

// casRenewTx 在给定连接/事务上做 version CAS 顺延。
func (s *Service) casRenewTx(db *gorm.DB, inst *Instance, until, now time.Time) error {
	res := db.Model(&Instance{}).
		Where("id = ? AND version = ? AND status IN ?", inst.ID, inst.Version,
			[]string{StatusActive, StatusSuspended}).
		Updates(map[string]any{
			"expires_at": until,
			"status":     StatusActive,
			"version":    gorm.Expr("version + 1"),
			"updated_at": now,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return httpx.Conflict("transition_conflict", "实例状态已变化，请重试")
	}
	return nil
}

// Suspend 挂起权益（到期未续费）。
func (s *Service) Suspend(ctx context.Context, id int64, reason string) (*Instance, error) {
	return s.transition(ctx, id, StatusSuspended, reason, func(tx *gorm.DB, now time.Time) map[string]any {
		return map[string]any{"suspended_at": now}
	}, func(p contract.Provisioner) error {
		return p.Suspend(ctx, id, reason)
	})
}

// Terminate 销毁实例（挂起超期或人工终止）。
func (s *Service) Terminate(ctx context.Context, id int64, reason string) (*Instance, error) {
	return s.transition(ctx, id, StatusTerminated, reason, func(tx *gorm.DB, now time.Time) map[string]any {
		return map[string]any{"terminated_at": now}
	}, func(p contract.Provisioner) error {
		return p.Terminate(ctx, id, reason)
	})
}

// Resume 恢复挂起实例。
func (s *Service) Resume(ctx context.Context, id int64) (*Instance, error) {
	return s.transition(ctx, id, StatusActive, "恢复", func(tx *gorm.DB, now time.Time) map[string]any {
		return map[string]any{"suspended_at": nil}
	}, func(p contract.Provisioner) error {
		return p.Resume(ctx, id)
	})
}

// transition 是 Suspend/Terminate/Resume 的共用实现：CAS 状态 → 外部履约。
func (s *Service) transition(ctx context.Context, id int64, to, reason string,
	extra func(tx *gorm.DB, now time.Time) map[string]any,
	call func(contract.Provisioner) error) (*Instance, error) {
	inst, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if !canTransition(inst.Status, to) {
		return nil, httpx.Conflict("invalid_transition",
			fmt.Sprintf("不允许从 %s 变更为 %s", inst.Status, to))
	}
	now := time.Now().UTC()
	updates := extra(nil, now)
	updates["status"] = to
	updates["version"] = gorm.Expr("version + 1")
	updates["updated_at"] = now
	updates["metadata"] = mergeMeta(inst.Metadata, "last_reason", reason)

	res := s.db.WithContext(ctx).Model(&Instance{}).
		Where("id = ? AND version = ? AND status = ?", inst.ID, inst.Version, inst.Status).
		Updates(updates)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, httpx.Conflict("transition_conflict", "实例状态已变化，请重试")
	}

	updated, err := s.load(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	if err := call(s.provisioner(ctx, inst.ProvisionerID)); err != nil {
		s.log.Warn("履约状态同步失败", "instance_id", inst.ID, "to", to, "err", err)
		s.markProvisionError(ctx, inst.ID, to, err)
	}
	return updated, nil
}

// SweepStats 巡检统计。
type SweepStats struct {
	Renewed     int
	RenewFailed int
	Suspended   int
	Terminated  int
}

// Sweep 每日巡检：自动续费 → 到期挂起 → 挂起超期销毁。
//
// 三段都靠 status/expires_at 条件 + version CAS 保证幂等，多实例并发巡检安全。
func (s *Service) Sweep(ctx context.Context, limit int) (SweepStats, error) {
	var stats SweepStats
	if limit <= 0 {
		limit = 500
	}
	now := time.Now().UTC()

	// 1. 到期前 3 天自动续费。
	var dueRenew []Instance
	if err := s.db.WithContext(ctx).
		Where("status = ? AND auto_renew = TRUE AND billing_cycle <> ?", StatusActive, CycleOnce).
		Where("expires_at IS NOT NULL AND expires_at > ? AND expires_at <= ?", now, now.AddDate(0, 0, 3)).
		Order("expires_at ASC").Limit(limit).Find(&dueRenew).Error; err != nil {
		return stats, err
	}
	for i := range dueRenew {
		// 带上巡检读到的版本：多个 worker 并发巡检时只有一笔真正扣款。
		if _, err := s.Renew(ctx, RenewRequest{
			InstanceID: dueRenew[i].ID, ExpectedVersion: dueRenew[i].Version,
		}); err != nil {
			// 余额不足是正常业务结果：留痕后下一轮重试，不中断巡检。
			if e, ok := ledger.IsError(err); ok && e.Status == http.StatusPaymentRequired {
				stats.RenewFailed++
				s.markAutoRenewFailed(ctx, dueRenew[i].ID, err)
				continue
			}
			stats.RenewFailed++
			s.log.Warn("自动续费失败", "instance_id", dueRenew[i].ID, "err", err)
			continue
		}
		stats.Renewed++
	}

	// 2. 到期未续费 → 挂起。
	var dueSuspend []Instance
	if err := s.db.WithContext(ctx).
		Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", StatusActive, now).
		Order("expires_at ASC").Limit(limit).Find(&dueSuspend).Error; err != nil {
		return stats, err
	}
	for i := range dueSuspend {
		if _, err := s.Suspend(ctx, dueSuspend[i].ID, "到期未续费"); err != nil {
			s.log.Warn("挂起失败", "instance_id", dueSuspend[i].ID, "err", err)
			continue
		}
		stats.Suspended++
	}

	// 3. 挂起超 7 天 → 销毁。
	var dueTerminate []Instance
	if err := s.db.WithContext(ctx).
		Where("status = ? AND suspended_at IS NOT NULL AND suspended_at <= ?",
			StatusSuspended, now.AddDate(0, 0, -7)).
		Order("suspended_at ASC").Limit(limit).Find(&dueTerminate).Error; err != nil {
		return stats, err
	}
	for i := range dueTerminate {
		if _, err := s.Terminate(ctx, dueTerminate[i].ID, "挂起超期"); err != nil {
			s.log.Warn("销毁失败", "instance_id", dueTerminate[i].ID, "err", err)
			continue
		}
		stats.Terminated++
	}
	return stats, nil
}

// ---- 内部工具 ----

func (s *Service) load(ctx context.Context, id int64) (*Instance, error) {
	var inst Instance
	if err := s.db.WithContext(ctx).Take(&inst, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("资产实例不存在")
		}
		return nil, err
	}
	return &inst, nil
}

func (s *Service) provisioner(ctx context.Context, id string) contract.Provisioner {
	if s.res != nil {
		if p, ok := s.res(ctx, id); ok && p != nil {
			return p
		}
	}
	return s.noop
}

func (s *Service) validateCreate(req CreateRequest) error {
	if req.UserID <= 0 {
		return httpx.BadRequest("invalid_user", "用户无效")
	}
	if !ValidProductType(req.ProductType) {
		return httpx.BadRequest("invalid_product_type", "产品类型无效")
	}
	if req.ProductID <= 0 {
		return httpx.BadRequest("invalid_product", "产品无效")
	}
	if req.BillingCycle == "" {
		return httpx.BadRequest("invalid_cycle", "计费周期不能为空")
	}
	if req.RenewPriceMinor < 0 {
		return httpx.BadRequest("invalid_price", "续费价格不能为负")
	}
	return nil
}

func (s *Service) markProvisionError(ctx context.Context, id int64, phase string, cause error) {
	upd := map[string]any{
		"provision_error":    cause.Error(),
		"provision_phase":    phase,
		"provision_error_at": time.Now().UTC().Format(time.RFC3339),
	}
	// 这里刻意不 bump version：履约失败不是状态机流转，不应让业务 CAS 失败。
	_ = s.db.WithContext(ctx).Model(&Instance{}).Where("id = ?", id).
		Update("metadata", gorm.Expr("metadata || ?::jsonb", mustJSON(upd))).Error
}

func (s *Service) markAutoRenewFailed(ctx context.Context, id int64, cause error) {
	upd := map[string]any{
		"auto_renew_failed_at": time.Now().UTC().Format(time.RFC3339),
		"auto_renew_error":     cause.Error(),
	}
	_ = s.db.WithContext(ctx).Model(&Instance{}).Where("id = ?", id).
		Update("metadata", gorm.Expr("metadata || ?::jsonb", mustJSON(upd))).Error
}

// expiresFromMetadata 读取履约器返回的到期时间；缺失时按计费周期推算。
func expiresFromMetadata(meta map[string]any, cycle string, now time.Time) *time.Time {
	if meta != nil {
		if v, ok := meta["expires_at"].(string); ok {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return &t
			}
		}
		if t, ok := meta["expires_at"].(time.Time); ok {
			u := t.UTC()
			return &u
		}
	}
	if years, months, days, ok := cycleDuration(cycle); ok {
		t := now.AddDate(years, months, days)
		return &t
	}
	return nil // once：无到期时间
}

func mergeMeta(m JSONMap, key string, val any) JSONMap {
	out := JSONMap{}
	for k, v := range m {
		out[k] = v
	}
	out[key] = val
	return out
}

func mustJSON(v any) string {
	b, err := jsonMarshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
