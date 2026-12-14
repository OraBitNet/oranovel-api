package novel

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Taxonomy 管理 content_categories 的物化路径分类树与 content_tags 标签矩阵。
//
// 所有写操作都在事务内完成：分类树一旦出现半更新的 path，子孙节点的子树查询
// 会立刻失准，因此宁可整事务回滚。
type Taxonomy struct {
	db *gorm.DB
}

// NewTaxonomy 构造分类/标签服务。
func NewTaxonomy(db *gorm.DB) *Taxonomy { return &Taxonomy{db: db} }

// CategoryInput 是分类的创建/更新入参。
type CategoryInput struct {
	ParentID    int64  `json:"parent_id"`
	ContentType string `json:"content_type"`
	Channel     string `json:"channel"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	SortOrder   int    `json:"sort_order"`
	IconURL     string `json:"icon_url"`
	IsVisible   *bool  `json:"is_visible"`
}

// TagInput 是标签的创建/更新入参。
type TagInput struct {
	ContentType string `json:"content_type"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	TagGroup    string `json:"tag_group"`
}

const maxPathLen = 256 // 与 content_categories.path VARCHAR(256) 对齐

// ListCategories 返回某内容类型的全部分类，父节点始终排在子节点前，兄弟节点按排序值排列。
// includeHidden 为 true 时包含 is_visible=FALSE 的节点（后台用）。
func (t *Taxonomy) ListCategories(ctx context.Context, contentType string, includeHidden bool) ([]ContentCategory, error) {
	if contentType == "" {
		contentType = "novel"
	}
	q := t.db.WithContext(ctx).Model(&ContentCategory{}).Where("content_type = ?", contentType)
	if !includeHidden {
		q = q.Where("is_visible = TRUE")
	}
	var items []ContentCategory
	err := q.Order("path ASC").Find(&items).Error
	if err != nil {
		return nil, err
	}
	return orderCategoryTree(items), nil
}

// ReorderSiblings 按给定 id 顺序重写同一父节点下分类的 sort_order（0 起）。
//
// 只接受同一父节点下的兄弟分类：跨父拖动会破坏树形结构，那种操作走
// MoveCategory。整体在一个事务里写，避免中途失败留下半截顺序。
func (t *Taxonomy) ReorderSiblings(ctx context.Context, ids []int64) error {
	if t == nil || t.db == nil {
		return httpx.New(http.StatusServiceUnavailable, "taxonomy_unavailable", "分类服务不可用", nil)
	}
	if len(ids) == 0 {
		return httpx.BadRequest("invalid_payload", "排序列表为空")
	}
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var parentID int64
		for index, id := range ids {
			var row struct {
				ParentID int64 `gorm:"column:parent_id"`
			}
			// 每行都读一次父节点：第一次读到的父节点成为基准，后续必须一致。
			if err := tx.Model(&ContentCategory{}).Select("parent_id").Where("id = ?", id).Take(&row).Error; err != nil {
				return err
			}
			if index == 0 {
				parentID = row.ParentID
			} else if row.ParentID != parentID {
				return httpx.BadRequest("cross_parent_reorder", "只能在同一父级下调整顺序")
			}
			if err := tx.Model(&ContentCategory{}).Where("id = ?", id).
				Update("sort_order", index).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// orderCategoryTree preserves parent-before-child order while applying SortOrder
// among siblings. The materialized path gives us hierarchy, but its numeric IDs
// cannot express an editor-defined sibling order.
func orderCategoryTree(items []ContentCategory) []ContentCategory {
	if len(items) < 2 {
		return items
	}

	known := make(map[int64]struct{}, len(items))
	children := make(map[int64][]ContentCategory, len(items))
	for _, item := range items {
		known[item.ID] = struct{}{}
		children[item.ParentID] = append(children[item.ParentID], item)
	}
	for parentID := range children {
		sort.SliceStable(children[parentID], func(i, j int) bool {
			left, right := children[parentID][i], children[parentID][j]
			if left.SortOrder != right.SortOrder {
				return left.SortOrder < right.SortOrder
			}
			return left.ID < right.ID
		})
	}

	// A visible child of a hidden parent is promoted to the returned forest. This
	// retains the previous includeHidden=false behavior while still giving that
	// child deterministic sibling ordering.
	roots := make([]ContentCategory, 0, len(children[0]))
	for _, item := range items {
		if item.ParentID == 0 {
			roots = append(roots, item)
			continue
		}
		if _, ok := known[item.ParentID]; !ok {
			roots = append(roots, item)
		}
	}
	sort.SliceStable(roots, func(i, j int) bool {
		if roots[i].SortOrder != roots[j].SortOrder {
			return roots[i].SortOrder < roots[j].SortOrder
		}
		return roots[i].ID < roots[j].ID
	})

	ordered := make([]ContentCategory, 0, len(items))
	seen := make(map[int64]struct{}, len(items))
	var visit func(ContentCategory)
	visit = func(item ContentCategory) {
		if _, ok := seen[item.ID]; ok {
			return
		}
		seen[item.ID] = struct{}{}
		ordered = append(ordered, item)
		for _, child := range children[item.ID] {
			visit(child)
		}
	}
	for _, root := range roots {
		visit(root)
	}

	// MoveCategory prevents cycles, but a manually corrupted database should not
	// make the complete taxonomy disappear. Append those records predictably.
	if len(ordered) != len(items) {
		remaining := make([]ContentCategory, 0, len(items)-len(ordered))
		for _, item := range items {
			if _, ok := seen[item.ID]; !ok {
				remaining = append(remaining, item)
			}
		}
		sort.SliceStable(remaining, func(i, j int) bool { return remaining[i].Path < remaining[j].Path })
		for _, item := range remaining {
			visit(item)
		}
	}
	return ordered
}

// CreateCategory 新建分类：先插入占位行拿到自增 id，再用 id 回填物化路径。
func (t *Taxonomy) CreateCategory(ctx context.Context, in CategoryInput) (*ContentCategory, error) {
	ctype := strings.TrimSpace(in.ContentType)
	if ctype == "" {
		ctype = "novel"
	}
	channel := strings.TrimSpace(in.Channel)
	if channel == "" {
		channel = ChannelMale
	}
	if !ValidChannel(channel) {
		return nil, httpx.BadRequest("invalid_channel", "频道取值无效")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, httpx.BadRequest("invalid_name", "分类名称不能为空")
	}
	slug := strings.TrimSpace(in.Slug)
	if slug == "" {
		return nil, httpx.BadRequest("invalid_slug", "分类别名不能为空")
	}

	var out ContentCategory
	err := t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		parentPath := "/"
		if in.ParentID > 0 {
			var parent ContentCategory
			if err := tx.Raw(`SELECT id, content_type, path FROM content_categories WHERE id = ?`,
				in.ParentID).Scan(&parent).Error; err != nil {
				return err
			}
			if parent.ID == 0 {
				return httpx.BadRequest("invalid_parent", "父分类不存在")
			}
			if parent.ContentType != ctype {
				return httpx.BadRequest("invalid_parent", "父分类的内容类型不一致")
			}
			parentPath = parent.Path
		}

		visible := true
		if in.IsVisible != nil {
			visible = *in.IsVisible
		}
		err := tx.Exec(`
			INSERT INTO content_categories
				(parent_id, content_type, channel, name, slug, path, sort_order, icon_url, is_visible)
			VALUES (?, ?, ?, ?, ?, '/', ?, ?, ?)`,
			in.ParentID, ctype, channel, name, slug, in.SortOrder, strings.TrimSpace(in.IconURL), visible).Error
		if err != nil {
			return translateSlugConflict(err)
		}
		var id int64
		if err := tx.Raw(`SELECT id FROM content_categories WHERE slug = ?`, slug).Scan(&id).Error; err != nil {
			return err
		}
		path := buildPath(parentPath, id)
		if len(path) > maxPathLen {
			return httpx.BadRequest("path_too_deep", "分类层级过深")
		}
		if err := tx.Exec(`UPDATE content_categories SET path = ? WHERE id = ?`, path, id).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT * FROM content_categories WHERE id = ?`, id).Scan(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateCategory 更新分类元数据。路径由 MoveCategory 单独维护，这里不碰 path。
func (t *Taxonomy) UpdateCategory(ctx context.Context, id int64, in CategoryInput) (*ContentCategory, error) {
	fields := map[string]any{}
	if strings.TrimSpace(in.Name) != "" {
		fields["name"] = strings.TrimSpace(in.Name)
	}
	if strings.TrimSpace(in.Slug) != "" {
		fields["slug"] = strings.TrimSpace(in.Slug)
	}
	if in.Channel != "" {
		if !ValidChannel(in.Channel) {
			return nil, httpx.BadRequest("invalid_channel", "频道取值无效")
		}
		fields["channel"] = in.Channel
	}
	if in.IconURL != "" {
		fields["icon_url"] = strings.TrimSpace(in.IconURL)
	}
	fields["sort_order"] = in.SortOrder
	if in.IsVisible != nil {
		fields["is_visible"] = *in.IsVisible
	}

	var out ContentCategory
	err := t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(fields) > 0 {
			if err := tx.Model(&ContentCategory{}).Where("id = ?", id).Updates(fields).Error; err != nil {
				return translateSlugConflict(err)
			}
		}
		res := tx.Raw(`SELECT * FROM content_categories WHERE id = ?`, id).Scan(&out)
		if res.Error != nil {
			return res.Error
		}
		if out.ID == 0 {
			return httpx.NotFound("分类不存在")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// MoveCategory 把分类（连同整棵子树）挂到新父节点下，重写受影响节点的 path。
func (t *Taxonomy) MoveCategory(ctx context.Context, id, newParentID int64) error {
	if id <= 0 {
		return httpx.BadRequest("invalid_id", "id 无效")
	}
	if id == newParentID {
		return httpx.BadRequest("invalid_parent", "不能把分类挂到自己下面")
	}
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 锁住自身与新父，避免两个并发移动同时通过「不是后代」的校验。
		var self ContentCategory
		if err := tx.Raw(`SELECT * FROM content_categories WHERE id = ? FOR UPDATE`, id).
			Scan(&self).Error; err != nil {
			return err
		}
		if self.ID == 0 {
			return httpx.NotFound("分类不存在")
		}
		newParentPath := "/"
		if newParentID > 0 {
			var parent ContentCategory
			if err := tx.Raw(`SELECT * FROM content_categories WHERE id = ? FOR UPDATE`, newParentID).
				Scan(&parent).Error; err != nil {
				return err
			}
			if parent.ID == 0 {
				return httpx.BadRequest("invalid_parent", "父分类不存在")
			}
			if parent.ContentType != self.ContentType {
				return httpx.BadRequest("invalid_parent", "父分类的内容类型不一致")
			}
			if isDescendant(parent.Path, self.Path) {
				return httpx.Conflict("invalid_parent", "不能把分类移动到自己的子分类下")
			}
			newParentPath = parent.Path
		}
		newPath := buildPath(newParentPath, self.ID)
		// 最深后代的路径长度：newPath 加上原子树的最大相对深度。
		var maxDepth int
		if err := tx.Raw(`
			SELECT COALESCE(MAX(length(path) - length(?)), 0)
			FROM content_categories WHERE path LIKE ? || '%'`, self.Path, self.Path).
			Scan(&maxDepth).Error; err != nil {
			return err
		}
		if len(newPath)+maxDepth > maxPathLen {
			return httpx.BadRequest("path_too_deep", "移动后分类层级过深")
		}
		// 一条语句完成整棵子树重挂：Postgres 的 WHERE 使用更新前快照，
		// 且 substring(path FROM length(old)+1) 对节点自身返回空串。
		return tx.Exec(`
			UPDATE content_categories
			SET path = ? || substr(path, length(?) + 1),
			    parent_id = CASE WHEN id = ? THEN ? ELSE parent_id END
			WHERE path LIKE ? || '%'`,
			newPath, self.Path, self.ID, newParentID, self.Path).Error
	})
}

// DeleteCategory 删除分类。有子分类或被作品引用时返回 409。
func (t *Taxonomy) DeleteCategory(ctx context.Context, id int64) error {
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var children int64
		if err := tx.Raw(`SELECT COUNT(*) FROM content_categories WHERE parent_id = ?`, id).
			Scan(&children).Error; err != nil {
			return err
		}
		if children > 0 {
			return httpx.Conflict("has_children", "请先删除或移动子分类")
		}
		var books int64
		if err := tx.Raw(`SELECT COUNT(*) FROM novel_books WHERE category_id = ? AND deleted_at IS NULL`, id).
			Scan(&books).Error; err != nil {
			return err
		}
		if books > 0 {
			return httpx.Conflict("in_use", "该分类下仍有作品，无法删除")
		}
		return tx.Exec(`DELETE FROM content_categories WHERE id = ?`, id).Error
	})
}

// ListTags 返回某内容类型的标签。
func (t *Taxonomy) ListTags(ctx context.Context, contentType string) ([]ContentTag, error) {
	if contentType == "" {
		contentType = "novel"
	}
	var tags []ContentTag
	err := t.db.WithContext(ctx).Raw(`
		SELECT * FROM content_tags WHERE content_type = ?
		ORDER BY usage_count DESC, id ASC`, contentType).Scan(&tags).Error
	return tags, err
}

// CreateTag 新建标签。
func (t *Taxonomy) CreateTag(ctx context.Context, in TagInput) (*ContentTag, error) {
	ctype := strings.TrimSpace(in.ContentType)
	if ctype == "" {
		ctype = "novel"
	}
	name := strings.TrimSpace(in.Name)
	slug := strings.TrimSpace(in.Slug)
	if name == "" || slug == "" {
		return nil, httpx.BadRequest("invalid_payload", "标签名称与别名不能为空")
	}
	group := strings.TrimSpace(in.TagGroup)
	if group == "" {
		group = "style"
	}
	if err := t.db.WithContext(ctx).Exec(`
		INSERT INTO content_tags (content_type, name, slug, tag_group) VALUES (?, ?, ?, ?)`,
		ctype, name, slug, group).Error; err != nil {
		return nil, translateTagConflict(err)
	}
	var out ContentTag
	if err := t.db.WithContext(ctx).Raw(`SELECT * FROM content_tags WHERE slug = ?`, slug).
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateTag 更新标签。
func (t *Taxonomy) UpdateTag(ctx context.Context, id int64, in TagInput) (*ContentTag, error) {
	fields := map[string]any{}
	if v := strings.TrimSpace(in.Name); v != "" {
		fields["name"] = v
	}
	if v := strings.TrimSpace(in.Slug); v != "" {
		fields["slug"] = v
	}
	if v := strings.TrimSpace(in.TagGroup); v != "" {
		fields["tag_group"] = v
	}
	if len(fields) > 0 {
		if err := t.db.WithContext(ctx).Model(&ContentTag{}).Where("id = ?", id).
			Updates(fields).Error; err != nil {
			return nil, translateTagConflict(err)
		}
	}
	var out ContentTag
	if err := t.db.WithContext(ctx).Raw(`SELECT * FROM content_tags WHERE id = ?`, id).
		Scan(&out).Error; err != nil {
		return nil, err
	}
	if out.ID == 0 {
		return nil, httpx.NotFound("标签不存在")
	}
	return &out, nil
}

// DeleteTag 删除标签并解除全部关联。
func (t *Taxonomy) DeleteTag(ctx context.Context, id int64) error {
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// content_tag_relations.tag_id 有 ON DELETE CASCADE，这里显式删除以便审计。
		if err := tx.Exec(`DELETE FROM content_tag_relations WHERE tag_id = ?`, id).Error; err != nil {
			return err
		}
		return tx.Exec(`DELETE FROM content_tags WHERE id = ?`, id).Error
	})
}

// SetBookTags 用给定标签集合替换作品的全部标签，并同步 usage_count。
func (t *Taxonomy) SetBookTags(ctx context.Context, bookID int64, tagIDs []int64) error {
	if bookID <= 0 {
		return httpx.BadRequest("invalid_id", "id 无效")
	}
	// 去重，避免同一标签重复计入 usage_count。
	seen := map[int64]bool{}
	clean := make([]int64, 0, len(tagIDs))
	for _, id := range tagIDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	return t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing []int64
		if err := tx.Raw(`
			SELECT tag_id FROM content_tag_relations WHERE content_type = 'novel' AND target_id = ?`,
			bookID).Scan(&existing).Error; err != nil {
			return err
		}
		old := map[int64]bool{}
		for _, id := range existing {
			old[id] = true
		}
		var added, removed []int64
		for _, id := range clean {
			if !old[id] {
				added = append(added, id)
			}
		}
		for _, id := range existing {
			if !seen[id] {
				removed = append(removed, id)
			}
		}
		for _, id := range added {
			if err := tx.Exec(`
				INSERT INTO content_tag_relations (content_type, target_id, tag_id) VALUES ('novel', ?, ?)
				ON CONFLICT DO NOTHING`, bookID, id).Error; err != nil {
				return err
			}
		}
		if len(removed) > 0 {
			if err := tx.Exec(`
				DELETE FROM content_tag_relations
				WHERE content_type = 'novel' AND target_id = ? AND tag_id IN ?`,
				bookID, removed).Error; err != nil {
				return err
			}
		}
		if len(added) > 0 {
			if err := tx.Exec(`
				UPDATE content_tags SET usage_count = usage_count + 1 WHERE id IN ?`,
				added).Error; err != nil {
				return err
			}
		}
		if len(removed) > 0 {
			if err := tx.Exec(`
				UPDATE content_tags SET usage_count = GREATEST(usage_count - 1, 0) WHERE id IN ?`,
				removed).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// BookTagIDs 返回作品已绑定的标签 id。
func (t *Taxonomy) BookTagIDs(ctx context.Context, bookID int64) ([]int64, error) {
	var ids []int64
	err := t.db.WithContext(ctx).Raw(`
		SELECT tag_id FROM content_tag_relations WHERE content_type = 'novel' AND target_id = ?
		ORDER BY tag_id`, bookID).Scan(&ids).Error
	return ids, err
}

// decrementBookTagUsage 在作品删除时把标签使用数减回去。
func decrementBookTagUsage(tx *gorm.DB, bookID int64) error {
	var ids []int64
	if err := tx.Raw(`
		SELECT tag_id FROM content_tag_relations WHERE content_type = 'novel' AND target_id = ?`,
		bookID).Scan(&ids).Error; err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := tx.Exec(`
			UPDATE content_tags SET usage_count = GREATEST(usage_count - 1, 0) WHERE id IN ?`,
			ids).Error; err != nil {
			return err
		}
	}
	return tx.Exec(`DELETE FROM content_tag_relations WHERE content_type = 'novel' AND target_id = ?`,
		bookID).Error
}

// translateSlugConflict 把 slug 唯一约束冲突翻译成 409。
func translateSlugConflict(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique") {
		return httpx.Conflict("slug_conflict", "别名已被占用")
	}
	return err
}

// translateTagConflict 把标签唯一约束冲突翻译成 409。
func translateTagConflict(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique") {
		return httpx.Conflict("tag_conflict", "标签名称或别名已存在")
	}
	return err
}
