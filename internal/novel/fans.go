package novel

import (
	"context"
	"strconv"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 粉丝贡献值与粉丝榜。
//
// 写路径的双写顺序：先落库（authoritative），再更新 Redis ZSET（加速榜单）。
// 反过来会让 Redis 因为一次失败的数据库写入而永久领先，榜单与书架对不上。
// 榜单读取时若 Redis 为空或不一致，回落到 PG 扫描——Redis 只是缓存。

// fanRankKeyPrefix 是 Redis 榜单键前缀。
const fanRankKeyPrefix = "novel:fan_rank:"

// FanRankEntry 是粉丝榜的一行。
type FanRankEntry struct {
	UserID   int64  `json:"user_id"`
	Name     string `json:"name"`
	Points   int64  `json:"points"`
	Title    string `json:"title"`
	Level    int    `json:"level"`
	NextNeed int64  `json:"next_need"`
}

// AddFanExp 累加某读者对某书的粉丝贡献值并同步榜单。
//
// points <= 0 是 no-op：退款/撤销不应回扣贡献值（否则读者会被踢出榜单，
// 且历史打赏记录会与头衔不一致）。
func (s *Service) AddFanExp(ctx context.Context, bookID, userID, points int64) error {
	if bookID <= 0 || userID <= 0 || points <= 0 {
		return nil
	}
	// 单语句原子自增：并发订阅/打赏不需要先查后改。
	err := s.db.WithContext(ctx).Exec(`
		INSERT INTO novel_bookshelves (user_id, book_id, fan_exp_points)
		VALUES (?, ?, ?)
		ON CONFLICT (user_id, book_id) DO UPDATE
			SET fan_exp_points = novel_bookshelves.fan_exp_points + EXCLUDED.fan_exp_points`,
		userID, bookID, points).Error
	if err != nil {
		return err
	}
	s.zincrFanRank(ctx, bookID, userID, points)
	if s.actions != nil {
		_ = s.actions.PublishAction(ctx, contract.EventEngagementFan, map[string]any{
			"media_type": "novel", "series_id": bookID, "user_id": userID, "score": points,
		})
	}
	return nil
}

// zincrFanRank 更新 Redis 榜单；Redis 不可用时静默跳过（PG 是权威来源）。
func (s *Service) zincrFanRank(ctx context.Context, bookID, userID, points int64) {
	if s.rdb == nil {
		return
	}
	if err := s.rdb.ZIncrBy(ctx, fanRankKey(bookID), float64(points),
		strconv.FormatInt(userID, 10)).Err(); err != nil {
		s.log.Warn("更新粉丝榜缓存失败", "book_id", bookID, "user_id", userID, "err", err)
	}
}

func fanRankKey(bookID int64) string {
	return fanRankKeyPrefix + strconv.FormatInt(bookID, 10)
}

// FanRank 返回本书粉丝贡献榜 Top N。
//
// 先读 Redis；键不存在或为空时回落到 PG。回落本身就是一种自愈：
// 首次访问或缓存被清理后，榜单直接从权威表重建。
func (s *Service) FanRank(ctx context.Context, bookID int64, limit int) ([]FanRankEntry, error) {
	if bookID <= 0 {
		return nil, httpx.BadRequest("invalid_book", "作品无效")
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	var entries []FanRankEntry
	if s.rdb != nil {
		rows, err := s.rdb.ZRevRangeWithScores(ctx, fanRankKey(bookID), 0, int64(limit-1)).Result()
		if err == nil && len(rows) > 0 {
			entries = make([]FanRankEntry, 0, len(rows))
			for _, z := range rows {
				member, ok := z.Member.(string)
				if !ok {
					continue
				}
				uid, perr := strconv.ParseInt(member, 10, 64)
				if perr != nil || uid <= 0 {
					continue
				}
				entries = append(entries, newFanRankEntry(uid, int64(z.Score)))
			}
		} else if err != nil {
			s.log.Warn("读取粉丝榜缓存失败，回落到数据库", "book_id", bookID, "err", err)
		}
	}
	if len(entries) > 0 {
		s.fillFanNames(ctx, entries)
		return entries, nil
	}

	// PG 回落。
	var rows []struct {
		UserID int64 `gorm:"column:user_id"`
		Points int64 `gorm:"column:fan_exp_points"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT user_id, fan_exp_points FROM novel_bookshelves
		WHERE book_id = ? AND fan_exp_points > 0
		ORDER BY fan_exp_points DESC, user_id ASC
		LIMIT ?`, bookID, limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	entries = make([]FanRankEntry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, newFanRankEntry(r.UserID, r.Points))
	}
	s.fillFanNames(ctx, entries)
	return entries, nil
}

func newFanRankEntry(userID, points int64) FanRankEntry {
	title, next := FanTitle(points)
	need := int64(0)
	if next > 0 {
		need = next - points
		if need < 0 {
			need = 0
		}
	}
	return FanRankEntry{
		UserID: userID, Points: points, Title: title,
		Level: FanLevel(points), NextNeed: need,
	}
}

// fillFanNames 批量补昵称。
func (s *Service) fillFanNames(ctx context.Context, entries []FanRankEntry) {
	if len(entries) == 0 {
		return
	}
	ids := make([]int64, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.UserID)
	}
	var users []struct {
		ID          int64  `gorm:"column:id"`
		Username    string `gorm:"column:username"`
		DisplayName string `gorm:"column:display_name"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, username, display_name FROM users WHERE id IN ? AND deleted_at IS NULL`,
		ids).Scan(&users).Error; err != nil {
		s.log.Warn("读取粉丝昵称失败", "err", err)
		return
	}
	names := make(map[int64]string, len(users))
	for _, u := range users {
		name := u.DisplayName
		if name == "" {
			name = u.Username
		}
		names[u.ID] = name
	}
	for i := range entries {
		entries[i].Name = names[entries[i].UserID]
	}
}

// EnsureCircleTx 为作品初始化 1:1 书友圈（幂等）。
func (s *Service) EnsureCircleTx(tx *gorm.DB, bookID int64, name string) error {
	if bookID <= 0 {
		return nil
	}
	if name == "" {
		name = "书友圈"
	}
	return tx.Exec(`
		INSERT INTO novel_circles (book_id, name) VALUES (?, ?)
		ON CONFLICT (book_id) DO NOTHING`, bookID, truncateRunes(name, 128)).Error
}

// CircleBookID 由书友圈 id 反查作品 id；找不到返回 0。
//
// 论坛模块不 import novel，site 层用这个反查把「圈」映射回「书」，
// 再判断作品是否允许互动。
func (s *Service) CircleBookID(ctx context.Context, circleID int64) (int64, error) {
	if circleID <= 0 {
		return 0, nil
	}
	var bookID int64
	err := s.db.WithContext(ctx).Raw(
		`SELECT book_id FROM novel_circles WHERE id = ?`, circleID).Scan(&bookID).Error
	return bookID, err
}

// BookCircle 读取作品的书友圈；未初始化返回 (nil, nil)。
func (s *Service) BookCircle(ctx context.Context, bookID int64) (*NovelCircle, error) {
	if bookID <= 0 {
		return nil, httpx.BadRequest("invalid_book", "作品无效")
	}
	var c NovelCircle
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_circles WHERE book_id = ?`, bookID).Scan(&c).Error; err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, nil
	}
	return &c, nil
}

// LinkCirclePlate 把书友圈绑定到论坛版块（幂等：只写一次）。
func (s *Service) LinkCirclePlate(ctx context.Context, bookID, plateID int64) error {
	if bookID <= 0 || plateID <= 0 {
		return httpx.BadRequest("invalid_payload", "参数无效")
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE novel_circles SET plate_id = ? WHERE book_id = ? AND plate_id = 0`,
		plateID, bookID).Error
}
