package forum

import (
	"context"
	"strings"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
)

// ---------- 分区 ----------

// CategoryInput 分区写入参数。
type CategoryInput struct {
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
	Sort        int    `json:"sort"`
	Status      string `json:"status"`
}

func (in *CategoryInput) normalize() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return httpx.BadRequest("missing_name", "分区名称不能为空")
	}
	in.Slug = normalizeSlug(in.Slug, in.Name)
	switch in.Status {
	case "":
		in.Status = StatusPublished
	case StatusPublished, StatusHidden:
	default:
		return httpx.BadRequest("invalid_status", "状态无效")
	}
	return nil
}

// ListCategories 返回全部分区（带版块数量）。
func (s *Service) ListCategories(ctx context.Context, includeHidden bool) ([]Category, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	q := s.db.WithContext(ctx).Model(&Category{})
	if !includeHidden {
		q = q.Where("status = ?", StatusPublished)
	}
	var out []Category
	if err := q.Order("sort ASC, id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	type countRow struct {
		CategoryID int64
		N          int64
	}
	var counts []countRow
	_ = s.db.WithContext(ctx).Raw(
		"SELECT category_id, COUNT(*) AS n FROM forum_plates WHERE status = ? GROUP BY category_id",
		StatusPublished).Scan(&counts).Error
	byID := map[int64]int64{}
	for _, c := range counts {
		byID[c.CategoryID] = c.N
	}
	for i := range out {
		out[i].PlateCount = byID[out[i].ID]
	}
	return out, nil
}

// Category 读取分区。
func (s *Service) Category(ctx context.Context, id int64) (*Category, error) {
	var c Category
	if err := s.db.WithContext(ctx).Take(&c, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, httpx.NotFound("分区不存在")
		}
		return nil, err
	}
	return &c, nil
}

// CreateCategory 新建分区。
func (s *Service) CreateCategory(ctx context.Context, in CategoryInput) (*Category, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	c := &Category{Name: in.Name, Slug: in.Slug, Description: in.Description, Sort: in.Sort, Status: in.Status}
	if err := s.db.WithContext(ctx).Create(c).Error; err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("slug_taken", "分区标识已存在")
		}
		return nil, err
	}
	return c, nil
}

// UpdateCategory 更新分区。
func (s *Service) UpdateCategory(ctx context.Context, id int64, in CategoryInput) (*Category, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	c, err := s.Category(ctx, id)
	if err != nil {
		return nil, err
	}
	err = s.db.WithContext(ctx).Model(&Category{}).Where("id = ?", c.ID).Updates(map[string]any{
		"name": in.Name, "slug": in.Slug, "description": in.Description,
		"sort": in.Sort, "status": in.Status,
	}).Error
	if err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("slug_taken", "分区标识已存在")
		}
		return nil, err
	}
	return s.Category(ctx, id)
}

// DeleteCategory 删除分区（版块保留，category_id 置 0）。
func (s *Service) DeleteCategory(ctx context.Context, id int64) error {
	if s == nil || s.db == nil {
		return errNilDB
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE forum_plates SET category_id = 0 WHERE category_id = ?", id).Error; err != nil {
			return err
		}
		return tx.Delete(&Category{}, id).Error
	})
}

// ---------- 版块 ----------

// PlateInput 版块写入参数。
type PlateInput struct {
	CategoryID       int64  `json:"category_id"`
	OwnerID          int64  `json:"owner_id"`
	Name             string `json:"name"`
	Slug             string `json:"slug"`
	Description      string `json:"description"`
	CoverAttachment  int64  `json:"cover_attachment"`
	Sort             int    `json:"sort"`
	Status           string `json:"status"`
	ViewPolicy       string `json:"view_policy"`
	ViewMinVIP       int16  `json:"view_min_vip"`
	ViewMinLevel     int16  `json:"view_min_level"`
	ViewPlanID       int64  `json:"view_plan_id"`
	ViewPriceMinor   int64  `json:"view_price_minor"`
	PostPolicy       string `json:"post_policy"`
	PostMinVIP       int16  `json:"post_min_vip"`
	PostMinLevel     int16  `json:"post_min_level"`
	PostPlanID       int64  `json:"post_plan_id"`
	FollowMode       string `json:"follow_mode"`
	FollowPriceMinor int64  `json:"follow_price_minor"`
	FollowPoints     int64  `json:"follow_points"`
	AllowGuestRead   bool   `json:"allow_guest_read"`
	IsFeatured       bool   `json:"is_featured"`
}

func (in *PlateInput) normalize() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return httpx.BadRequest("missing_name", "版块名称不能为空")
	}
	in.Slug = normalizeSlug(in.Slug, in.Name)
	switch in.Status {
	case "":
		in.Status = StatusPublished
	case StatusDraft, StatusPublished, StatusHidden, StatusArchived:
	default:
		return httpx.BadRequest("invalid_status", "版块状态无效")
	}
	if !validViewPolicy(in.ViewPolicy) {
		return httpx.BadRequest("invalid_policy", "查看策略无效")
	}
	if in.ViewPolicy == "" {
		in.ViewPolicy = PolicyAll
	}
	if !validPostPolicy(in.PostPolicy) {
		return httpx.BadRequest("invalid_policy", "发帖策略无效")
	}
	if in.PostPolicy == "" {
		in.PostPolicy = PolicyLogin
	}
	switch in.FollowMode {
	case "":
		in.FollowMode = FollowFree
	case FollowFree, FollowPoints, FollowPay:
	default:
		return httpx.BadRequest("invalid_follow_mode", "关注模式无效")
	}
	if in.ViewMinVIP < 0 || in.ViewMinVIP > 2 || in.PostMinVIP < 0 || in.PostMinVIP > 2 {
		return httpx.BadRequest("invalid_policy", "VIP 等级无效")
	}
	if in.ViewPriceMinor < 0 || in.FollowPriceMinor < 0 || in.FollowPoints < 0 {
		return httpx.BadRequest("invalid_price", "金额不能为负")
	}
	if in.ViewPolicy == PolicyPay && in.ViewPriceMinor <= 0 {
		return httpx.BadRequest("invalid_price", "付费查看版块必须设置价格")
	}
	if in.FollowMode == FollowPay && in.FollowPriceMinor <= 0 {
		return httpx.BadRequest("invalid_price", "付费关注必须设置价格")
	}
	if in.FollowMode == FollowPoints && in.FollowPoints <= 0 {
		return httpx.BadRequest("invalid_price", "积分关注必须设置积分")
	}
	if in.CategoryID < 0 || in.OwnerID < 0 || in.CoverAttachment < 0 || in.ViewPlanID < 0 || in.PostPlanID < 0 {
		return httpx.BadRequest("invalid_payload", "参数无效")
	}
	return nil
}

func validViewPolicy(p string) bool {
	switch p {
	case "", PolicyAll, PolicyLogin, PolicyVIP, PolicyLevels, PolicySubscription, PolicyFollow, PolicyPay:
		return true
	}
	return false
}

func validPostPolicy(p string) bool {
	switch p {
	case "", PolicyAll, PolicyLogin, PolicyVIP, PolicyLevels, PolicySubscription, PolicyFollow:
		return true
	}
	return false
}

// ListPlates 返回版块列表（前台仅 published）。
func (s *Service) ListPlates(ctx context.Context, includeHidden bool, categoryID int64) ([]Plate, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	q := s.db.WithContext(ctx).Model(&Plate{})
	if !includeHidden {
		q = q.Where("status = ?", StatusPublished)
	}
	if categoryID > 0 {
		q = q.Where("category_id = ?", categoryID)
	}
	var out []Plate
	if err := q.Order("sort ASC, id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	s.attachPlateCategoryNames(ctx, out)
	return out, nil
}

// PlateByID 读取版块。
func (s *Service) PlateByID(ctx context.Context, id int64) (*Plate, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	var p Plate
	if err := s.db.WithContext(ctx).Take(&p, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, httpx.NotFound("版块不存在")
		}
		return nil, err
	}
	out := []Plate{p}
	s.attachPlateCategoryNames(ctx, out)
	p.CategoryName = out[0].CategoryName
	return &p, nil
}

// PlateBySlug 按 slug 读取版块。
func (s *Service) PlateBySlug(ctx context.Context, slug string) (*Plate, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	var p Plate
	if err := s.db.WithContext(ctx).Where("slug = ?", slug).Take(&p).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, httpx.NotFound("版块不存在")
		}
		return nil, err
	}
	return &p, nil
}

func (s *Service) attachPlateCategoryNames(ctx context.Context, plates []Plate) {
	if len(plates) == 0 {
		return
	}
	ids := make([]int64, 0, len(plates))
	seen := map[int64]bool{}
	for _, p := range plates {
		if p.CategoryID > 0 && !seen[p.CategoryID] {
			seen[p.CategoryID] = true
			ids = append(ids, p.CategoryID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var rows []Category
	if err := s.db.WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return
	}
	byID := map[int64]string{}
	for _, c := range rows {
		byID[c.ID] = c.Name
	}
	for i := range plates {
		plates[i].CategoryName = byID[plates[i].CategoryID]
	}
}

// CreatePlate 新建版块：自动把 owner 设为版主。
func (s *Service) CreatePlate(ctx context.Context, in PlateInput) (*Plate, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	p := &Plate{
		CategoryID: in.CategoryID, OwnerID: in.OwnerID, Name: in.Name, Slug: in.Slug,
		Description: in.Description, CoverAttachment: in.CoverAttachment, Sort: in.Sort,
		Status: in.Status, ViewPolicy: in.ViewPolicy, ViewMinVIP: in.ViewMinVIP,
		ViewMinLevel: in.ViewMinLevel, ViewPlanID: in.ViewPlanID, ViewPriceMinor: in.ViewPriceMinor,
		PostPolicy: in.PostPolicy, PostMinVIP: in.PostMinVIP, PostMinLevel: in.PostMinLevel,
		PostPlanID: in.PostPlanID, FollowMode: in.FollowMode, FollowPriceMinor: in.FollowPriceMinor,
		FollowPoints: in.FollowPoints, AllowGuestRead: in.AllowGuestRead, IsFeatured: in.IsFeatured,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(p).Error; err != nil {
			return err
		}
		if p.OwnerID > 0 {
			return tx.Exec(
				"INSERT INTO forum_plate_moderators (plate_id, user_id, granted_by) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
				p.ID, p.OwnerID, p.OwnerID).Error
		}
		return nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("slug_taken", "版块标识已存在")
		}
		return nil, err
	}
	return p, nil
}

// UpdatePlate 更新版块。
func (s *Service) UpdatePlate(ctx context.Context, id int64, in PlateInput) (*Plate, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	p, err := s.PlateByID(ctx, id)
	if err != nil {
		return nil, err
	}
	err = s.db.WithContext(ctx).Model(&Plate{}).Where("id = ?", p.ID).Updates(map[string]any{
		"category_id": in.CategoryID, "name": in.Name, "slug": in.Slug, "description": in.Description,
		"cover_attachment": in.CoverAttachment, "sort": in.Sort, "status": in.Status,
		"view_policy": in.ViewPolicy, "view_min_vip": in.ViewMinVIP, "view_min_level": in.ViewMinLevel,
		"view_plan_id": in.ViewPlanID, "view_price_minor": in.ViewPriceMinor,
		"post_policy": in.PostPolicy, "post_min_vip": in.PostMinVIP, "post_min_level": in.PostMinLevel,
		"post_plan_id": in.PostPlanID, "follow_mode": in.FollowMode,
		"follow_price_minor": in.FollowPriceMinor, "follow_points": in.FollowPoints,
		"allow_guest_read": in.AllowGuestRead, "is_featured": in.IsFeatured,
	}).Error
	if err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("slug_taken", "版块标识已存在")
		}
		return nil, err
	}
	return s.PlateByID(ctx, id)
}

// DeletePlate 归档版块（数据保留，前台隐藏）。
func (s *Service) DeletePlate(ctx context.Context, id int64) error {
	if s == nil || s.db == nil {
		return errNilDB
	}
	return s.db.WithContext(ctx).Model(&Plate{}).Where("id = ?", id).
		Update("status", StatusArchived).Error
}

// ---------- 版主 ----------

// IsModerator 判断用户是否为版块版主（owner 或显式版主；管理员由调用方另判）。
func (s *Service) IsModerator(ctx context.Context, plate *Plate, userID int64) bool {
	if plate == nil || userID <= 0 {
		return false
	}
	if plate.OwnerID == userID {
		return true
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_plate_moderators WHERE plate_id = ? AND user_id = ?",
		plate.ID, userID).Scan(&n).Error
	return err == nil && n > 0
}

// ModeratorIDs 返回版块版主 id 列表。
func (s *Service) ModeratorIDs(ctx context.Context, plateID int64) ([]int64, error) {
	var ids []int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT user_id FROM forum_plate_moderators WHERE plate_id = ? ORDER BY created_at ASC",
		plateID).Scan(&ids).Error
	return ids, err
}

// AddModerator 委任版主。
func (s *Service) AddModerator(ctx context.Context, plateID, userID, operatorID int64) error {
	if s == nil || s.db == nil {
		return errNilDB
	}
	if plateID <= 0 || userID <= 0 {
		return httpx.BadRequest("invalid_payload", "参数无效")
	}
	return s.db.WithContext(ctx).Exec(
		"INSERT INTO forum_plate_moderators (plate_id, user_id, granted_by) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
		plateID, userID, operatorID).Error
}

// RemoveModerator 解除版主（版主所有者不可被解除）。
func (s *Service) RemoveModerator(ctx context.Context, plateID, userID int64) error {
	p, err := s.PlateByID(ctx, plateID)
	if err != nil {
		return err
	}
	if p.OwnerID == userID {
		return httpx.BadRequest("owner_moderator", "版块所有者不能被解除版主")
	}
	return s.db.WithContext(ctx).Where("plate_id = ? AND user_id = ?", plateID, userID).
		Delete(&PlateModerator{}).Error
}

// ---------- 关注 ----------

// IsFollowing 判断用户是否关注版块。
func (s *Service) IsFollowing(ctx context.Context, plateID, userID int64) bool {
	if plateID <= 0 || userID <= 0 || s == nil || s.db == nil {
		return false
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_plate_follows WHERE plate_id = ? AND user_id = ?",
		plateID, userID).Scan(&n).Error
	return err == nil && n > 0
}

// FollowResult 关注操作结果。
type FollowResult struct {
	Following  bool   `json:"following"`
	NeedPay    bool   `json:"need_pay"`
	PriceMinor int64  `json:"price_minor"`
	Points     int64  `json:"points"`
	Message    string `json:"message"`
}

// FollowPlate 免费关注；积分/付费关注需要调用支付路径，这里只做免费关注与状态查询。
func (s *Service) FollowPlate(ctx context.Context, plate *Plate, userID int64) (*FollowResult, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	if plate.FollowMode != FollowFree {
		return &FollowResult{
			Following: false, NeedPay: true,
			PriceMinor: plate.FollowPriceMinor, Points: plate.FollowPoints,
			Message: "该版块需要付费或积分关注",
		}, nil
	}
	if err := s.insertFollow(ctx, s.db, plate.ID, userID, FollowFree, ""); err != nil {
		return nil, err
	}
	return &FollowResult{Following: true, Message: "已关注"}, nil
}

// insertFollow 幂等写入关注关系并维护计数。
func (s *Service) insertFollow(ctx context.Context, db *gorm.DB, plateID, userID int64, source, orderNo string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			INSERT INTO forum_plate_follows (plate_id, user_id, source, order_number)
			VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, plateID, userID, source, orderNo)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			if err := tx.Exec("UPDATE forum_plates SET follower_count = follower_count + 1 WHERE id = ?", plateID).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// UnfollowPlate 取消关注（付费关注不做退款，仅移除关系）。
func (s *Service) UnfollowPlate(ctx context.Context, plateID, userID int64) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec("DELETE FROM forum_plate_follows WHERE plate_id = ? AND user_id = ?", plateID, userID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			return tx.Exec("UPDATE forum_plates SET follower_count = GREATEST(follower_count - 1, 0) WHERE id = ?", plateID).Error
		}
		return nil
	})
}

// ---------- 版主申请 ----------

// ApplyModerator 提交版主申请。
func (s *Service) ApplyModerator(ctx context.Context, plateID, userID int64, reason string) (*ModeratorApplication, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	plate, err := s.PlateByID(ctx, plateID)
	if err != nil {
		return nil, err
	}
	if s.IsModerator(ctx, plate, userID) {
		return nil, httpx.Conflict("already_moderator", "你已经是该版块版主")
	}
	var n int64
	_ = s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_moderator_applications WHERE plate_id = ? AND user_id = ? AND status = ?",
		plateID, userID, ApplicationPending).Scan(&n).Error
	if n > 0 {
		return nil, httpx.Conflict("already_pending", "你已提交过申请，请等待处理")
	}
	app := &ModeratorApplication{PlateID: plateID, UserID: userID,
		Reason: strings.TrimSpace(reason), Status: ApplicationPending}
	if err := s.db.WithContext(ctx).Create(app).Error; err != nil {
		return nil, err
	}
	if s.notify != nil && plate.OwnerID > 0 {
		_ = s.notify.Send(ctx, notifySendInput(plate.OwnerID, "forum_moderation", "新的版主申请",
			"用户申请成为「"+plate.Name+"」版主", "/admin"))
	}
	return app, nil
}

// ListApplications 后台申请列表。
func (s *Service) ListApplications(ctx context.Context, status string, page, size int) ([]ModeratorApplication, int64, error) {
	page, size = clampPage(page, size, 20)
	q := s.db.WithContext(ctx).Model(&ModeratorApplication{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []ModeratorApplication
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// ProcessApplication 处理申请。
func (s *Service) ProcessApplication(ctx context.Context, id, operatorID int64, approve bool) error {
	app := new(ModeratorApplication)
	if err := s.db.WithContext(ctx).Take(app, id).Error; err != nil {
		return httpx.NotFound("申请不存在")
	}
	if app.Status != ApplicationPending {
		return httpx.Conflict("already_processed", "申请已处理")
	}
	status := ApplicationRejected
	if approve {
		status = ApplicationApproved
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`UPDATE forum_moderator_applications SET status = ?, processed_by = ?, processed_at = now()
			WHERE id = ? AND status = ?`, status, operatorID, id, ApplicationPending)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return httpx.Conflict("already_processed", "申请已处理")
		}
		if approve {
			return tx.Exec(
				"INSERT INTO forum_plate_moderators (plate_id, user_id, granted_by) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
				app.PlateID, app.UserID, operatorID).Error
		}
		return nil
	})
	if err != nil {
		return err
	}
	if s.notify != nil {
		msg := "你的版主申请未通过"
		if approve {
			msg = "你的版主申请已通过"
		}
		_ = s.notify.Send(ctx, notifySendInput(app.UserID, "forum_moderation", "版主申请结果", msg, "/forum"))
	}
	return nil
}

// notifySendInput 是 notify.SendInput 的本地别名，避免在多个文件重复写类型名。
func notifySendInput(userID int64, typ, title, body, url string) notify.SendInput {
	return notify.SendInput{UserID: userID, Type: typ, Title: title, Body: body, TargetURL: url}
}
