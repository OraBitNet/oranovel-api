package recommend

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// 千人千面兴趣画像（铁律 6：实时信号只写 Redis，定时批量落库）。
//
// 行为 → 权重：加书架 2、深度阅读 3、付费 5。权重按标签与分类分别累加，
// 落进 user_taste_profiles.tag_weights / category_weights 两个 JSONB 对象：
//
//	{"12": 7, "45": 3}
//
// 用字符串键是因为 JSONB 的对象键只能是字符串；读取时以 ::bigint 取值。

// BumpTaste 记录一次用户兴趣信号。用户 ID 或书籍 ID 非法时静默返回。
//
// Redis 不可用时退化为单条 UPSERT（正确但有写压力，仅在降级部署出现）。
func (s *Service) BumpTaste(ctx context.Context, userID, bookID int64, signal string) error {
	if s == nil || s.db == nil || userID <= 0 || bookID <= 0 {
		return nil
	}
	weight := SignalWeight(signal)
	if weight <= 0 {
		return nil
	}
	// 深度阅读是高频心跳，同一用户对同一本书 10 分钟内只记一次，
	// 否则一次长阅读就能把画像刷成单本书的独角戏。
	if signal == SignalDeepRead && s.rdb != nil {
		ok, err := s.rdb.SetNX(ctx, tasteThrottle+strconv.FormatInt(userID, 10)+":"+strconv.FormatInt(bookID, 10),
			"1", tasteThrottleTTL).Result()
		if err == nil && !ok {
			return nil
		}
	}

	tags, categoryID, err := s.bookSignals(ctx, bookID)
	if err != nil {
		return err
	}

	if s.rdb == nil {
		return s.bumpTasteDirect(ctx, userID, tags, categoryID, weight)
	}

	key := tasteBufPrefix + strconv.FormatInt(userID, 10)
	pipe := s.rdb.TxPipeline()
	for _, tagID := range tags {
		pipe.HIncrBy(ctx, key, "tag:"+strconv.FormatInt(tagID, 10), weight)
	}
	if categoryID > 0 {
		pipe.HIncrBy(ctx, key, "cat:"+strconv.FormatInt(categoryID, 10), weight)
	}
	pipe.SAdd(ctx, tasteDirtyUsers, strconv.FormatInt(userID, 10))
	pipe.Expire(ctx, key, tasteBufTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写兴趣画像缓冲失败，降级直写数据库", "user_id", userID, "err", err)
		return s.bumpTasteDirect(ctx, userID, tags, categoryID, weight)
	}
	return nil
}

// bookSignals 返回作品的标签集合与分类。
func (s *Service) bookSignals(ctx context.Context, bookID int64) ([]int64, int64, error) {
	var tags []int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT tag_id FROM content_tag_relations
		WHERE content_type = 'novel' AND target_id = ?`, bookID).Scan(&tags).Error; err != nil {
		return nil, 0, err
	}
	var categoryID int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT category_id FROM novel_books WHERE id = ?`, bookID).Scan(&categoryID).Error; err != nil {
		return nil, 0, err
	}
	return tags, categoryID, nil
}

// bumpTasteDirect 无 Redis 时的直写路径。
func (s *Service) bumpTasteDirect(ctx context.Context, userID int64, tags []int64, categoryID, weight int64) error {
	delta := map[string]int64{}
	for _, id := range tags {
		delta["tag:"+strconv.FormatInt(id, 10)] += weight
	}
	if categoryID > 0 {
		delta["cat:"+strconv.FormatInt(categoryID, 10)] += weight
	}
	return s.mergeTaste(ctx, userID, delta, nil)
}

// FlushTaste 把画像缓冲批量落库，返回处理的用户数。
func (s *Service) FlushTaste(ctx context.Context, limit int) (int, error) {
	if s == nil || s.rdb == nil || s.db == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 200
	}
	users, err := s.rdb.SRandMemberN(ctx, tasteDirtyUsers, int64(limit)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	if len(users) == 0 {
		return 0, nil
	}

	done := 0
	for _, raw := range users {
		uid, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || uid <= 0 {
			_ = s.rdb.SRem(ctx, tasteDirtyUsers, raw).Err()
			continue
		}
		if err := s.flushOneTaste(ctx, uid); err != nil {
			s.log.Warn("落库兴趣画像失败", "user_id", uid, "err", err)
			continue
		}
		done++
	}
	return done, nil
}

func (s *Service) flushOneTaste(ctx context.Context, uid int64) error {
	key := tasteBufPrefix + strconv.FormatInt(uid, 10)
	snapshot, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return err
	}
	if len(snapshot) == 0 {
		return s.rdb.SRem(ctx, tasteDirtyUsers, strconv.FormatInt(uid, 10)).Err()
	}

	delta := make(map[string]int64, len(snapshot))
	for field, raw := range snapshot {
		v, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || v == 0 {
			continue
		}
		delta[field] = v
	}
	if err := s.mergeTaste(ctx, uid, delta, nil); err != nil {
		return err
	}

	// 比较后 HDEL：落库期间的新信号值已经变大，保留给下一轮。
	args := make([]any, 0, len(snapshot)*2)
	for field, raw := range snapshot {
		args = append(args, field, raw)
	}
	if err := counterFlushLua.Run(ctx, s.rdb, []string{key}, args...).Err(); err != nil {
		return err
	}
	// 缓冲为空时把用户从脏集合摘掉。
	if n, err := s.rdb.HLen(ctx, key).Result(); err == nil && n == 0 {
		return s.rdb.SRem(ctx, tasteDirtyUsers, strconv.FormatInt(uid, 10)).Err()
	}
	return nil
}

// mergeTaste 把增量并入 user_taste_profiles。
//
// 读改写而不是纯 SQL jsonb 聚合：画像行很小（几十个键），
// 而 jsonb 的逐键累加写出来会是一条难以维护的长 SQL。
// 依然用 UPSERT + 行锁保证并发安全（Transaction 内的 SELECT FOR UPDATE）。
func (s *Service) mergeTaste(ctx context.Context, uid int64, delta map[string]int64, _ any) error {
	if len(delta) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			TagWeights      []byte `gorm:"column:tag_weights"`
			CategoryWeights []byte `gorm:"column:category_weights"`
		}
		err := tx.Raw(`SELECT tag_weights, category_weights FROM user_taste_profiles
			WHERE user_id = ? FOR UPDATE`, uid).Scan(&row).Error
		if err != nil {
			return err
		}
		tags := decodeWeights(row.TagWeights)
		cats := decodeWeights(row.CategoryWeights)
		for field, v := range delta {
			switch {
			case len(field) > 4 && field[:4] == "tag:":
				tags[field[4:]] += v
			case len(field) > 4 && field[:4] == "cat:":
				cats[field[4:]] += v
			}
		}
		tagJSON, err := json.Marshal(tags)
		if err != nil {
			return err
		}
		catJSON, err := json.Marshal(cats)
		if err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO user_taste_profiles (user_id, tag_weights, category_weights, updated_at)
			VALUES (?, ?::jsonb, ?::jsonb, now())
			ON CONFLICT (user_id) DO UPDATE
			SET tag_weights = EXCLUDED.tag_weights,
			    category_weights = EXCLUDED.category_weights,
			    updated_at = now()`,
			uid, string(tagJSON), string(catJSON)).Error
	})
}

// decodeWeights 解析 JSONB 权重对象；空值或损坏数据返回空 map。
func decodeWeights(raw []byte) map[string]int64 {
	out := map[string]int64{}
	if len(raw) == 0 {
		return out
	}
	var obj map[string]int64
	if err := json.Unmarshal(raw, &obj); err != nil {
		return out
	}
	return obj
}

// TasteVector 返回用户画像的标签权重（供后台展示与调试）。
func (s *Service) TasteVector(ctx context.Context, userID int64) (map[string]int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return map[string]int64{}, nil
	}
	var row struct {
		TagWeights []byte `gorm:"column:tag_weights"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT tag_weights FROM user_taste_profiles WHERE user_id = ?`, userID).Scan(&row).Error; err != nil {
		return nil, err
	}
	return decodeWeights(row.TagWeights), nil
}

// topWeights 返回权重最高的 N 个键（稳定排序，便于断言与展示）。
func topWeights(weights map[string]int64, n int) []string {
	type kv struct {
		k string
		v int64
	}
	list := make([]kv, 0, len(weights))
	for k, v := range weights {
		list = append(list, kv{k: k, v: v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	if n > 0 && len(list) > n {
		list = list[:n]
	}
	out := make([]string, 0, len(list))
	for _, it := range list {
		out = append(out, it.k)
	}
	return out
}
