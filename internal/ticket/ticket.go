// Package ticket 实现工单：用户提交、回复、催单，管理端接单、回复、流转状态。
package ticket

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// Ticket 对应 tickets 表。
type Ticket struct {
	ID               int64      `gorm:"column:id;primaryKey" json:"id"`
	TicketNumber     string     `gorm:"column:ticket_number" json:"ticket_number"`
	UserID           int64      `gorm:"column:user_id" json:"user_id"`
	Title            string     `gorm:"column:title" json:"title"`
	TicketTypeID     int64      `gorm:"column:ticket_type_id" json:"ticket_type_id"`
	Content          string     `gorm:"column:content" json:"content"`
	Status           string     `gorm:"column:status" json:"status"`
	OrderNumber      string     `gorm:"column:order_number" json:"order_number"`
	Attachment       JSONList   `gorm:"column:attachment;type:jsonb" json:"attachment"`
	AdminID          int64      `gorm:"column:admin_id" json:"admin_id"`
	LastReplyAdminID int64      `gorm:"column:last_reply_admin_id" json:"last_reply_admin_id"`
	UrgeCount        int        `gorm:"column:urge_count" json:"urge_count"`
	LastUrgeAt       *time.Time `gorm:"column:last_urge_at" json:"last_urge_at,omitempty"`
	LastReplyAt      *time.Time `gorm:"column:last_reply_at" json:"last_reply_at,omitempty"`
	PostTime         time.Time  `gorm:"column:post_time" json:"post_time"`
	CreatedAt        time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Ticket) TableName() string { return "tickets" }

// Reply 对应 ticket_replies 表。
type Reply struct {
	ID           int64     `gorm:"column:id;primaryKey" json:"id"`
	TicketID     int64     `gorm:"column:ticket_id" json:"ticket_id"`
	AuthorType   string    `gorm:"column:author_type" json:"author_type"`
	AuthorID     int64     `gorm:"column:author_id" json:"author_id"`
	Content      string    `gorm:"column:content" json:"content"`
	Attachment   JSONList  `gorm:"column:attachment;type:jsonb" json:"attachment"`
	QuoteReplyID int64     `gorm:"column:quote_reply_id" json:"quote_reply_id"`
	CreatedAt    time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Reply) TableName() string { return "ticket_replies" }

// Note 对应对 internal notes。
type Note struct {
	ID        int64     `gorm:"column:id;primaryKey" json:"id"`
	TicketID  int64     `gorm:"column:ticket_id" json:"ticket_id"`
	AdminID   int64     `gorm:"column:admin_id" json:"admin_id"`
	Content   string    `gorm:"column:content" json:"content"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Note) TableName() string { return "ticket_notes" }

// Type 工单类型（部门）。
type Type struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	Name        string    `gorm:"column:name" json:"name"`
	Description string    `gorm:"column:description" json:"description"`
	AdminIDs    JSONList  `gorm:"column:admin_ids;type:jsonb" json:"admin_ids"`
	SortOrder   int       `gorm:"column:sort_order" json:"sort_order"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Type) TableName() string { return "ticket_types" }

// Status 工单状态字典。
type Status struct {
	ID        int64  `gorm:"column:id;primaryKey" json:"id"`
	StatusKey string `gorm:"column:status_key" json:"status_key"`
	Name      string `gorm:"column:name" json:"name"`
	Color     string `gorm:"column:color" json:"color"`
	IsClosed  bool   `gorm:"column:is_closed" json:"is_closed"`
	IsDefault bool   `gorm:"column:is_default" json:"is_default"`
	SortOrder int    `gorm:"column:sort_order" json:"sort_order"`
}

// TableName 固定表名。
func (Status) TableName() string { return "ticket_statuses" }

// Service 工单服务。
type Service struct {
	db  *gorm.DB
	loc *time.Location
}

// NewService 构造工单服务。
func NewService(db *gorm.DB, loc *time.Location) *Service {
	if loc == nil {
		loc = time.UTC
	}
	return &Service{db: db, loc: loc}
}

// CreateInput 提交工单。
type CreateInput struct {
	UserID      int64
	Title       string
	TypeID      int64
	Content     string
	OrderNumber string
	Attachment  []any
}

// Create 创建工单。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Ticket, error) {
	title := strings.TrimSpace(in.Title)
	content := strings.TrimSpace(in.Content)
	if title == "" || content == "" {
		return nil, httpx.BadRequest("invalid_payload", "标题和内容不能为空")
	}
	if len([]rune(title)) > 200 {
		return nil, httpx.BadRequest("title_too_long", "标题过长")
	}
	now := time.Now().UTC()
	t := &Ticket{
		TicketNumber: "TK" + money.NewNumber(now, s.loc),
		UserID:       in.UserID, Title: title, TicketTypeID: in.TypeID, Content: content,
		Status: "pending", OrderNumber: strings.TrimSpace(in.OrderNumber),
		Attachment: JSONList(in.Attachment), PostTime: now, CreatedAt: now, UpdatedAt: now,
	}
	if t.Attachment == nil {
		t.Attachment = JSONList{}
	}
	if err := s.db.WithContext(ctx).Create(t).Error; err != nil {
		return nil, err
	}
	return t, nil
}

// Get 读取工单（含回复），并校验归属（userID>0 时）。
func (s *Service) Get(ctx context.Context, id, userID int64) (*Ticket, []Reply, error) {
	var t Ticket
	if err := s.db.WithContext(ctx).Take(&t, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, httpx.NotFound("工单不存在")
		}
		return nil, nil, err
	}
	if userID > 0 && t.UserID != userID {
		return nil, nil, httpx.NotFound("工单不存在")
	}
	var replies []Reply
	if err := s.db.WithContext(ctx).Where("ticket_id = ?", id).Order("id ASC").Find(&replies).Error; err != nil {
		return nil, nil, err
	}
	return &t, replies, nil
}

// AddReply 回复工单。authorType 为 user 或 admin。
func (s *Service) AddReply(ctx context.Context, ticketID, authorID int64, authorType, content string, quoteID int64) (*Reply, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, httpx.BadRequest("empty_reply", "回复内容不能为空")
	}
	var t Ticket
	if err := s.db.WithContext(ctx).Take(&t, ticketID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("工单不存在")
		}
		return nil, err
	}
	now := time.Now().UTC()
	r := &Reply{
		TicketID: ticketID, AuthorType: authorType, AuthorID: authorID,
		Content: content, Attachment: JSONList{}, QuoteReplyID: quoteID, CreatedAt: now,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(r).Error; err != nil {
			return err
		}
		updates := map[string]any{"last_reply_at": now, "updated_at": now}
		if authorType == "admin" {
			updates["status"] = "admin_replied"
			updates["last_reply_admin_id"] = authorID
			if t.AdminID == 0 {
				updates["admin_id"] = authorID
			}
		} else {
			updates["status"] = "user_replied"
		}
		return tx.Model(&Ticket{}).Where("id = ?", ticketID).Updates(updates).Error
	})
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Urge 催单（带冷却）。
func (s *Service) Urge(ctx context.Context, ticketID, userID int64, cooldown time.Duration) error {
	var t Ticket
	if err := s.db.WithContext(ctx).Take(&t, ticketID).Error; err != nil {
		return httpx.NotFound("工单不存在")
	}
	if userID > 0 && t.UserID != userID {
		return httpx.NotFound("工单不存在")
	}
	now := time.Now().UTC()
	if t.LastUrgeAt != nil && now.Sub(*t.LastUrgeAt) < cooldown {
		return httpx.Conflict("urge_too_frequent", "催单过于频繁，请稍后再试")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Ticket{}).Where("id = ?", ticketID).Updates(map[string]any{
			"urge_count": gorm.Expr("urge_count + 1"), "last_urge_at": now, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		return tx.Create(&Reply{
			TicketID: ticketID, AuthorType: "system", AuthorID: 0,
			Content: "用户催单", Attachment: JSONList{}, CreatedAt: now,
		}).Error
	})
}

// ChangeStatus 管理端流转状态。
func (s *Service) ChangeStatus(ctx context.Context, ticketID, adminID int64, status, note string) error {
	var st Status
	if err := s.db.WithContext(ctx).Where("status_key = ?", status).Take(&st).Error; err != nil {
		return httpx.BadRequest("invalid_status", "状态无效")
	}
	var t Ticket
	if err := s.db.WithContext(ctx).Take(&t, ticketID).Error; err != nil {
		return httpx.NotFound("工单不存在")
	}
	updates := map[string]any{"status": status, "updated_at": time.Now().UTC()}
	if t.AdminID == 0 {
		updates["admin_id"] = adminID
	}
	if err := s.db.WithContext(ctx).Model(&Ticket{}).Where("id = ?", ticketID).Updates(updates).Error; err != nil {
		return err
	}
	if strings.TrimSpace(note) != "" {
		return s.db.WithContext(ctx).Create(&Note{
			TicketID: ticketID, AdminID: adminID, Content: strings.TrimSpace(note), CreatedAt: time.Now().UTC(),
		}).Error
	}
	return nil
}

// ListFilter 列表条件。
type ListFilter struct {
	UserID   int64
	Status   string
	Page     int
	PageSize int
}

// List 分页工单。
func (s *Service) List(ctx context.Context, f ListFilter) ([]Ticket, int64, error) {
	q := s.db.WithContext(ctx).Model(&Ticket{})
	if f.UserID > 0 {
		q = q.Where("user_id = ?", f.UserID)
	}
	// status=todo 是后台待办口径：待接单 + 待回复，即需要管理员先动作的工单。
	if f.Status == "todo" {
		q = q.Where("status IN ?", []string{"pending", "user_replied"})
	} else if f.Status != "" {
		q = q.Where("status = ?", f.Status)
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
	var items []Ticket
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

// ListTypes 工单类型。
func (s *Service) ListTypes(ctx context.Context) ([]Type, error) {
	var items []Type
	err := s.db.WithContext(ctx).Order("sort_order ASC, id ASC").Find(&items).Error
	return items, err
}

// ListStatuses 工单状态。
func (s *Service) ListStatuses(ctx context.Context) ([]Status, error) {
	var items []Status
	err := s.db.WithContext(ctx).Order("sort_order ASC, id ASC").Find(&items).Error
	return items, err
}

// CreateType 新建类型。
func (s *Service) CreateType(ctx context.Context, name, desc string) (*Type, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, httpx.BadRequest("missing_name", "名称不能为空")
	}
	t := &Type{Name: name, Description: strings.TrimSpace(desc), AdminIDs: JSONList{}, CreatedAt: time.Now().UTC()}
	if err := s.db.WithContext(ctx).Create(t).Error; err != nil {
		return nil, err
	}
	return t, nil
}

// DeleteType 删除类型。
func (s *Service) DeleteType(ctx context.Context, id int64) error {
	return s.db.WithContext(ctx).Delete(&Type{}, id).Error
}

// ListNotes 管理端内部备注。
func (s *Service) ListNotes(ctx context.Context, ticketID int64) ([]Note, error) {
	var items []Note
	err := s.db.WithContext(ctx).Where("ticket_id = ?", ticketID).Order("id ASC").Find(&items).Error
	return items, err
}

// AddNote 添加内部备注。
func (s *Service) AddNote(ctx context.Context, ticketID, adminID int64, content string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return httpx.BadRequest("empty_note", "备注不能为空")
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&Note{
		TicketID: ticketID, AdminID: adminID, Content: content, CreatedAt: time.Now().UTC(),
	}).Error
}
