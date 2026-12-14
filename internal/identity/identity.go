// Package identity 实现实名认证（V1 仅人工审核）。
package identity

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Application 对应 identity_applications 表。
type Application struct {
	ID              int64      `gorm:"column:id;primaryKey" json:"id"`
	ApplicationUUID string     `gorm:"column:application_uuid" json:"application_uuid"`
	UserID          int64      `gorm:"column:user_id" json:"user_id"`
	Type            string     `gorm:"column:type" json:"type"`
	Channel         string     `gorm:"column:channel" json:"channel"`
	Status          string     `gorm:"column:status" json:"status"`
	PublicName      string     `gorm:"column:public_name" json:"public_name"`
	ManualReason    string     `gorm:"column:manual_reason" json:"manual_reason"`
	ReviewNote      string     `gorm:"column:review_note" json:"review_note"`
	ReviewerID      int64      `gorm:"column:reviewer_id" json:"reviewer_id"`
	EvidenceIDs     JSONList   `gorm:"column:evidence_ids;type:jsonb" json:"evidence_ids"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
	CompletedAt     *time.Time `gorm:"column:completed_at" json:"completed_at,omitempty"`
	UpdatedAt       time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Application) TableName() string { return "identity_applications" }

// Event 对应 identity_events 表。
type Event struct {
	ID            int64     `gorm:"column:id;primaryKey" json:"id"`
	ApplicationID int64     `gorm:"column:application_id" json:"application_id"`
	Source        string    `gorm:"column:source" json:"source"`
	EventType     string    `gorm:"column:event_type" json:"event_type"`
	FromStatus    string    `gorm:"column:from_status" json:"from_status"`
	ToStatus      string    `gorm:"column:to_status" json:"to_status"`
	ActorUserID   int64     `gorm:"column:actor_user_id" json:"actor_user_id"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Event) TableName() string { return "identity_events" }

// Service 认证服务。
type Service struct{ db *gorm.DB }

// NewService 构造。
func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// SubmitInput 提交申请。
type SubmitInput struct {
	UserID      int64
	PublicName  string
	Reason      string
	EvidenceIDs []any
}

// Submit 提交实名申请。同一用户同时只能有一个待审核申请。
func (s *Service) Submit(ctx context.Context, in SubmitInput) (*Application, error) {
	name := strings.TrimSpace(in.PublicName)
	if n := len([]rune(name)); n < 2 || n > 32 {
		return nil, httpx.BadRequest("invalid_name", "真实姓名需 2-32 个字符")
	}
	var open int64
	if err := s.db.WithContext(ctx).Model(&Application{}).
		Where("user_id = ? AND status IN ('created','manual_pending')", in.UserID).Count(&open).Error; err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, httpx.Conflict("application_pending", "已有待审核的实名申请")
	}
	now := time.Now().UTC()
	app := &Application{
		UserID: in.UserID, Type: "general", Channel: "manual", Status: "manual_pending",
		PublicName: name, ManualReason: strings.TrimSpace(in.Reason),
		EvidenceIDs: JSONList(in.EvidenceIDs), CreatedAt: now, UpdatedAt: now,
	}
	if app.EvidenceIDs == nil {
		app.EvidenceIDs = JSONList{}
	}
	// application_uuid 由数据库默认值（gen_random_uuid）生成，不要显式写入空串。
	err := s.db.WithContext(ctx).Omit("application_uuid").Create(app).Error
	if err != nil {
		return nil, err
	}
	var uuid string
	_ = s.db.WithContext(ctx).Raw("SELECT application_uuid FROM identity_applications WHERE id = ?", app.ID).Scan(&uuid).Error
	app.ApplicationUUID = uuid
	return app, nil
}

// List 管理端列表。
func (s *Service) List(ctx context.Context, status string, page, size int) ([]Application, int64, error) {
	q := s.db.WithContext(ctx).Model(&Application{})
	// status=todo 是后台待办口径：'created' 与 'manual_pending' 都算待审核，
	// 与 identity 服务自己的 open 口径一致。
	if status == "todo" {
		q = q.Where("status IN ?", []string{"created", "manual_pending"})
	} else if status != "" {
		q = q.Where("status = ?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	var items []Application
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

// Review 审核通过/驳回。
func (s *Service) Review(ctx context.Context, id, reviewerID int64, approve bool, note string) (*Application, error) {
	var app Application
	if err := s.db.WithContext(ctx).Take(&app, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("申请不存在")
		}
		return nil, err
	}
	if app.Status != "manual_pending" {
		return nil, httpx.Conflict("invalid_status", "该申请已处理")
	}
	toStatus := "rejected"
	if approve {
		toStatus = "verified"
	}
	now := time.Now().UTC()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Application{}).Where("id = ? AND status = 'manual_pending'", id).Updates(map[string]any{
			"status": toStatus, "review_note": strings.TrimSpace(note),
			"reviewer_id": reviewerID, "completed_at": now, "updated_at": now,
		})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return httpx.Conflict("review_conflict", "申请状态已变化")
		}
		if err := tx.Create(&Event{
			ApplicationID: id, Source: "admin", EventType: "review",
			FromStatus: app.Status, ToStatus: toStatus, ActorUserID: reviewerID, CreatedAt: now,
		}).Error; err != nil {
			return err
		}
		// 通过时在用户资料上打认证标记（auth=1）。
		if approve {
			return tx.Exec(`UPDATE user_profiles SET prefs = jsonb_set(COALESCE(prefs,'{}'::jsonb), '{auth}', 'true'::jsonb) WHERE user_id = ?`, app.UserID).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	app.Status = toStatus
	app.ReviewNote = note
	app.ReviewerID = reviewerID
	app.CompletedAt = &now
	return &app, nil
}

// MyLatest 用户最近一次申请。
func (s *Service) MyLatest(ctx context.Context, userID int64) (*Application, error) {
	var app Application
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).Order("id DESC").Take(&app).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &app, nil
}
