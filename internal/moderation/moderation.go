// Package moderation 实现举报与处理流程。
package moderation

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Report 对应 reports 表。
type Report struct {
	ID         int64     `gorm:"column:id;primaryKey" json:"id"`
	ReporterID int64     `gorm:"column:reporter_id" json:"reporter_id"`
	TargetType string    `gorm:"column:target_type" json:"target_type"`
	TargetID   int64     `gorm:"column:target_id" json:"target_id"`
	Category   string    `gorm:"column:category" json:"category"`
	Reason     string    `gorm:"column:reason" json:"reason"`
	Status     string    `gorm:"column:status" json:"status"`
	NotesJSON  JSONMap   `gorm:"column:notes_json;type:jsonb" json:"notes_json"`
	CreatedAt  time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Report) TableName() string { return "reports" }

// Service 举报服务。
type Service struct{ db *gorm.DB }

// NewService 构造。
func NewService(db *gorm.DB) *Service { return &Service{db: db} }

var validTargets = map[string]bool{
	"article": true, "comment": true, "user": true,
	"forum_topic": true, "forum_reply": true,
}
var validStatuses = map[string]bool{"pending": true, "processing": true, "resolved": true, "rejected": true}

// CreateInput 提交举报。
type CreateInput struct {
	ReporterID int64
	TargetType string
	TargetID   int64
	Category   string
	Reason     string
}

// Create 提交举报。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Report, error) {
	if !validTargets[in.TargetType] {
		return nil, httpx.BadRequest("invalid_target", "举报对象无效")
	}
	if in.TargetID <= 0 {
		return nil, httpx.BadRequest("invalid_target", "举报对象无效")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, httpx.BadRequest("empty_reason", "请填写举报理由")
	}
	now := time.Now().UTC()
	r := &Report{
		ReporterID: in.ReporterID, TargetType: in.TargetType, TargetID: in.TargetID,
		Category: strings.TrimSpace(in.Category), Reason: reason, Status: "pending",
		NotesJSON: JSONMap{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.db.WithContext(ctx).Create(r).Error; err != nil {
		return nil, err
	}
	return r, nil
}

// ListFilter 列表条件。
type ListFilter struct {
	Status, TargetType string
	Page, PageSize     int
}

// List 分页举报。
func (s *Service) List(ctx context.Context, f ListFilter) ([]Report, int64, error) {
	q := s.db.WithContext(ctx).Model(&Report{})
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.TargetType != "" {
		q = q.Where("target_type = ?", f.TargetType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	var items []Report
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

// Process 处理举报（状态流转 + 备注）。
func (s *Service) Process(ctx context.Context, id int64, status, note string, operatorID int64) (*Report, error) {
	if !validStatuses[status] {
		return nil, httpx.BadRequest("invalid_status", "状态无效")
	}
	var r Report
	if err := s.db.WithContext(ctx).Take(&r, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("举报不存在")
		}
		return nil, err
	}
	notes := JSONMap{}
	for k, v := range r.NotesJSON {
		notes[k] = v
	}
	if strings.TrimSpace(note) != "" {
		list, _ := notes["history"].([]any)
		list = append(list, map[string]any{
			"status": status, "note": strings.TrimSpace(note),
			"operator_id": operatorID, "at": time.Now().UTC().Format(time.RFC3339),
		})
		notes["history"] = list
	}
	res := s.db.WithContext(ctx).Model(&Report{}).Where("id = ?", id).Updates(map[string]any{
		"status": status, "notes_json": notes, "updated_at": time.Now().UTC(),
	})
	if res.Error != nil {
		return nil, res.Error
	}
	return &Report{ID: r.ID, Status: status, NotesJSON: notes}, nil
}
