// Package lifecycle 实现魔方财务式的资产生命周期状态机。
//
// 围绕 service_instances 表，覆盖开通 → 续费 → 挂起 → 恢复 → 销毁全流程。
// 所有状态变更都走 version 乐观锁（WHERE id = ? AND version = ?），
// 并发续费/巡检不会重复扣款或把状态推进两次。
package lifecycle

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// 实例状态，与 service_instances.status 对齐。
const (
	StatusPending    = "pending"
	StatusActive     = "active"
	StatusSuspended  = "suspended"
	StatusTerminated = "terminated"
	StatusCancelled  = "cancelled"
)

// 计费周期，与 service_instances.billing_cycle 对齐。
const (
	CycleOnce      = "once"
	CycleMonthly   = "monthly"
	CycleQuarterly = "quarterly"
	CycleYearly    = "yearly"
)

// JSONMap 把 map[string]any 映射到 jsonb 列。
type JSONMap map[string]any

// Value 实现 driver.Valuer。
func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan 实现 sql.Scanner。
func (m *JSONMap) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("JSONMap: 不支持的类型 %T", src)
	}
	if len(raw) == 0 {
		*m = nil
		return nil
	}
	return json.Unmarshal(raw, m)
}

// Instance 映射 service_instances。
type Instance struct {
	ID              int64      `gorm:"column:id;primaryKey" json:"id"`
	InstanceNo      string     `gorm:"column:instance_no" json:"instance_no"`
	UserID          int64      `gorm:"column:user_id" json:"user_id"`
	ProductType     string     `gorm:"column:product_type" json:"product_type"`
	ProductID       int64      `gorm:"column:product_id" json:"product_id"`
	SKUID           int64      `gorm:"column:sku_id" json:"sku_id"`
	SourceOrderID   int64      `gorm:"column:source_order_id" json:"source_order_id"`
	ProvisionerID   string     `gorm:"column:provisioner_id" json:"provisioner_id"`
	Status          string     `gorm:"column:status" json:"status"`
	BillingCycle    string     `gorm:"column:billing_cycle" json:"billing_cycle"`
	AutoRenew       bool       `gorm:"column:auto_renew" json:"auto_renew"`
	RenewPriceMinor int64      `gorm:"column:renew_price_minor" json:"renew_price_minor"`
	ActivatedAt     *time.Time `gorm:"column:activated_at" json:"activated_at,omitempty"`
	ExpiresAt       *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	SuspendedAt     *time.Time `gorm:"column:suspended_at" json:"suspended_at,omitempty"`
	TerminatedAt    *time.Time `gorm:"column:terminated_at" json:"terminated_at,omitempty"`
	Metadata        JSONMap    `gorm:"column:metadata;type:jsonb" json:"metadata"`
	Version         int32      `gorm:"column:version" json:"version"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Instance) TableName() string { return "service_instances" }

// canTransition 是状态机的唯一真相。
//
//	pending   → active | cancelled
//	active    → suspended | terminated
//	suspended → active | terminated
func canTransition(from, to string) bool {
	switch from {
	case StatusPending:
		return to == StatusActive || to == StatusCancelled
	case StatusActive:
		return to == StatusSuspended || to == StatusTerminated
	case StatusSuspended:
		return to == StatusActive || to == StatusTerminated
	}
	return false
}

// cycleDuration 返回一个计费周期的顺延时长。once 表示不自动续费。
func cycleDuration(cycle string) (years, months, days int, ok bool) {
	switch cycle {
	case CycleMonthly:
		return 0, 1, 0, true
	case CycleQuarterly:
		return 0, 3, 0, true
	case CycleYearly:
		return 1, 0, 0, true
	}
	return 0, 0, 0, false
}

// nextExpiry 计算顺延后的到期时间。
//
// 基准取 max(now, expiresAt)：停机期间堆积的续费不应把到期日算到过去。
func nextExpiry(cycle string, now time.Time, current *time.Time) (time.Time, bool) {
	years, months, days, ok := cycleDuration(cycle)
	if !ok {
		return time.Time{}, false
	}
	base := now
	if current != nil && current.After(now) {
		base = *current
	}
	return base.AddDate(years, months, days), true
}

// ValidProductType 报告产品类型是否是引擎支持的三类之一。
func ValidProductType(v string) bool {
	switch v {
	case ProductVIPMembership, ProductKnowledgeColumn, ProductSaaSLicense:
		return true
	}
	return false
}

// 产品类型，与 service_instances.product_type 的注释对齐。
const (
	ProductVIPMembership   = "vip_membership"
	ProductKnowledgeColumn = "knowledge_column"
	ProductSaaSLicense     = "saas_license"
)

// ProvisionerInternal 是内置履约器的 id。
const ProvisionerInternal = "internal"
