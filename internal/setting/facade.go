// Package setting 提供设置读写门面。
//
// 存储：settings 表按 domain 一行，section 是 JSONB 内键。
// 读取永远合并 schema 默认值，因此升级新增字段无需数据迁移；
// 写入按 section 合并，不会覆盖同域其他 section。
package setting

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// secretMask 是回填给前端的秘密字段占位；提交原样返回表示不改。
const secretMask = "***"

// clearSecret 与旧 SPA 契约一致：提交该值表示清除秘密。
const clearSecret = "__ORANOVEL_CLEAR_SECRET__"

// Facade 是设置门面。
type Facade struct {
	db  *gorm.DB
	rdb *redis.Client
	reg *schema.Registry
	log *slog.Logger
	// ver 实现跨进程缓存失效：多节点部署时任一节点写入，其余节点下次读会发现版本变化。
	ver *versionTracker

	mu    sync.RWMutex
	cache map[string]sectionMap
}

type sectionMap map[string]map[string]any

// NewFacade 构造设置门面。
func NewFacade(db *gorm.DB, rdb *redis.Client, reg *schema.Registry, log *slog.Logger) *Facade {
	return &Facade{
		db: db, rdb: rdb, reg: reg, log: log,
		cache: map[string]sectionMap{},
		ver:   newVersionTracker(rdb),
	}
}

// Registry 暴露 schema 注册表。
func (f *Facade) Registry() *schema.Registry { return f.reg }

// DomainValues 返回某域全部 section 的当前值（已合并默认值）。
func (f *Facade) DomainValues(ctx context.Context, domain string) (map[string]map[string]any, error) {
	if v, ok := f.cached(ctx, domain); ok {
		return v, nil
	}
	d, ok := f.reg.Domain(domain)
	if !ok {
		return nil, httpx.NotFound("设置域不存在")
	}
	values := map[string]map[string]any{}
	for key, sec := range d.Sections {
		values[key] = sec.Defaults()
	}

	var row SettingRow
	err := f.db.WithContext(ctx).Where("domain = ?", domain).Take(&row).Error
	if err == nil && len(row.Value) > 0 {
		var stored map[string]map[string]any
		if jsonErr := json.Unmarshal(row.Value, &stored); jsonErr == nil {
			for key, vals := range stored {
				if sec, ok := d.Sections[key]; ok {
					merged := sec.Defaults()
					for k, v := range vals {
						merged[k] = v
					}
					values[key] = merged
				}
			}
		}
	} else if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}

	f.store(ctx, domain, values)
	return values, nil
}

// Section 返回某域某节的当前值；秘密字段返回给前端时做掩码。
func (f *Facade) Section(ctx context.Context, domain, section string, maskSecrets bool) (map[string]any, *schema.Section, error) {
	sec, ok := f.reg.Section(domain, section)
	if !ok {
		return nil, nil, httpx.NotFound("设置分区不存在")
	}
	values, err := f.DomainValues(ctx, domain)
	if err != nil {
		return nil, nil, err
	}
	cur := map[string]any{}
	for k, v := range sec.Defaults() {
		cur[k] = v
	}
	for k, v := range values[section] {
		cur[k] = v
	}
	if maskSecrets {
		for _, field := range sec.Fields() {
			if field.Secret {
				if s, ok := cur[field.Key].(string); ok && s != "" {
					cur[field.Key] = secretMask
				}
			}
		}
	}
	return cur, sec, nil
}

// SaveSection 合并写入某节。返回写入后的值（未掩码）。
// clearSecrets 由 SPA 的 __clear_secrets 传下，用于显式清空秘密字段。
func (f *Facade) SaveSection(ctx context.Context, domain, section string, input map[string]any, clear []string,
	actorID int64) (map[string]any, error) {
	sec, ok := f.reg.Section(domain, section)
	if !ok {
		return nil, httpx.NotFound("设置分区不存在")
	}
	current, _, err := f.Section(ctx, domain, section, false)
	if err != nil {
		return nil, err
	}
	cleared := map[string]bool{}
	for _, k := range clear {
		cleared[k] = true
	}
	for _, field := range sec.Fields() {
		raw, present := input[field.Key]
		if field.Secret {
			if cleared[field.Key] || raw == clearSecret {
				current[field.Key] = ""
				continue
			}
			if !present || raw == "" || raw == secretMask {
				continue // 掩码或空表示保留原值
			}
		}
		if !present {
			continue
		}
		val, err := ValidateField(field, raw)
		if err != nil {
			return nil, err
		}
		current[field.Key] = val
	}

	if err := f.persistSection(ctx, domain, section, current, actorID); err != nil {
		return nil, err
	}
	// 写入必须立刻失效缓存，否则本进程（单机部署时就是全部）会继续读到旧值。
	// InvalidateCtx 同时递增跨进程版本号，让多机部署的其他节点也失效。
	//
	// 注意：这里刻意在返回前失效，而不是让调用方负责——调用方漏调是
	// 「保存成功但页面还是旧值」的典型成因，这种不变量不该外包。
	f.InvalidateCtx(ctx)
	return current, nil
}

func (f *Facade) persistSection(ctx context.Context, domain, section string, values map[string]any, actorID int64) error {
	return f.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row SettingRow
		all := map[string]map[string]any{}
		// 单独保存「查不到行」这一判定。之前把 err 复用给 json.Marshal，
		// 后续的 err == gorm.ErrRecordNotFound 永远不成立，首次保存会走
		// UPDATE 分支影响 0 行，接口返回 200 但什么都没写进去。
		lookupErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("domain = ?", domain).Take(&row).Error
		if lookupErr != nil && lookupErr != gorm.ErrRecordNotFound {
			return lookupErr
		}
		firstWrite := lookupErr == gorm.ErrRecordNotFound
		if !firstWrite && len(row.Value) > 0 {
			_ = json.Unmarshal(row.Value, &all)
			if all == nil {
				all = map[string]map[string]any{}
			}
		}
		all[section] = values
		b, err := json.Marshal(all)
		if err != nil {
			return err
		}
		if firstWrite {
			row = SettingRow{Domain: domain, Value: b, UpdatedBy: actorID, UpdatedAt: time.Now().UTC()}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			return nil
		}
		res := tx.Model(&SettingRow{}).Where("domain = ?", domain).
			Updates(map[string]any{"value": b, "updated_by": actorID, "updated_at": time.Now().UTC()})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("settings: 保存 %s 未命中任何行", domain)
		}
		return nil
	})
}

// Stored 读取某域某节某键，**只**返回设置表里真实存过的值。
//
// 与 Get 的区别：Get 会补上 schema 默认值，对调用方来说无法区分「用户填的」
// 与「schema 默认的」。装配层需要在「环境变量提供默认值、后台设置覆盖」的
// 场景里判断后者是否真的存在过，用 Get 会把 schema 默认值当成用户选择，
// 反过来压掉环境变量。
func (f *Facade) Stored(ctx context.Context, domain, section, key string) (any, bool) {
	if f == nil || f.reg == nil {
		return nil, false
	}
	if _, ok := f.reg.Section(domain, section); !ok {
		return nil, false
	}
	values, err := f.DomainValues(ctx, domain)
	if err != nil {
		return nil, false
	}
	sec, ok := values[section]
	if !ok {
		return nil, false
	}
	// DomainValues 已把默认值合并进来，这里再对一遍 schema：值等于默认值时
	// 视为「没存过」——用户几乎不可能刻意把开关拨回默认值再来指望它覆盖 env。
	impl, ok := f.reg.Section(domain, section)
	if ok {
		for _, field := range impl.Fields() {
			if field.Key != key || field.Default == nil {
				continue
			}
			if v, exists := sec[key]; exists && v == field.Default {
				return v, false
			}
		}
	}
	v, exists := sec[key]
	return v, exists
}

// Get 读取某域某节某键，缺失返回默认值。
func (f *Facade) Get(ctx context.Context, domain, section, key string, fallback any) any {
	sec, ok := f.reg.Section(domain, section)
	if !ok {
		return fallback
	}
	defaults := sec.Defaults()
	for _, field := range sec.Fields() {
		if field.Key == key && field.Default != nil {
			fallback = field.Default
		}
	}
	values, err := f.DomainValues(ctx, domain)
	if err != nil {
		return fallback
	}
	if v, ok := values[section][key]; ok && v != nil {
		return v
	}
	_ = defaults
	return fallback
}

// Invalidate 清空缓存（写入后调用）。
//
// 同时递增 Redis 里的全局版本号，让其他节点在下一次读取时丢弃本地缓存。
// 这是多节点部署下设置能及时生效的唯一途径——进程内缓存各管各的。
func (f *Facade) Invalidate() {
	f.InvalidateCtx(context.Background())
}

// InvalidateCtx 与 Invalidate 相同，但允许传入 ctx（写入路径已有请求 ctx）。
func (f *Facade) InvalidateCtx(ctx context.Context) {
	f.mu.Lock()
	f.cache = map[string]sectionMap{}
	f.mu.Unlock()
	if f.ver != nil {
		f.ver.bump(ctx)
	}
}

// cached 读取本地缓存，并先校验跨进程版本号。
//
// 版本不一致说明别的节点写过设置：本地缓存整体作废。不是只丢这个 domain，
// 因为 settings 表本来就很小，整体重载的成本远低于维护「哪个 domain 受影响」
// 的映射关系。
func (f *Facade) cached(ctx context.Context, domain string) (sectionMap, bool) {
	if f.ver != nil && !f.ver.fresh(ctx) {
		f.mu.Lock()
		f.cache = map[string]sectionMap{}
		f.mu.Unlock()
		return nil, false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	v, ok := f.cache[domain]
	return v, ok
}

func (f *Facade) store(ctx context.Context, domain string, values sectionMap) {
	f.mu.Lock()
	f.cache[domain] = values
	f.mu.Unlock()
	if f.ver != nil {
		f.ver.mark(ctx)
	}
}

// SettingRow 对应 settings 表一行。domain 即主键，没有自增 id。
type SettingRow struct {
	Domain    string    `gorm:"column:domain;primaryKey"`
	Value     []byte    `gorm:"column:value;type:jsonb"`
	UpdatedBy int64     `gorm:"column:updated_by"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

func (SettingRow) TableName() string { return "settings" }
