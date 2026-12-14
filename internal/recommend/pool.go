package recommend

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// onEpisodePublished 在章节发布事件里尝试自动入池。
//
// 事件载荷来自 contract.EpisodePublished（novel/comic/drama 共用）。
// 本阶段只处理小说：漫画与短剧的池配额运营口径尚未确定。
func (s *Service) onEpisodePublished(ctx context.Context, payload any) {
	ep, ok := payload.(contract.EpisodePublished)
	if !ok {
		return
	}
	if ep.ContentType != "novel" || ep.SeriesID <= 0 {
		return
	}
	if _, err := s.TryEnterPool(ctx, ep.SeriesID); err != nil {
		s.log.Warn("自动入池失败", "book_id", ep.SeriesID, "err", err)
	}
}

// TryEnterPool 尝试把作品放入 L1 试水池，返回是否真正插入了新行。
//
// 条件全部下推到 SQL（而不是先 SELECT 再 INSERT）：并发发布两章时
// ON CONFLICT 保证只有一次生效；字数/状态校验也在同一语句内完成，
// 不存在「校验通过后被下架」的窗口。
func (s *Service) TryEnterPool(ctx context.Context, bookID int64) (bool, error) {
	if s == nil || s.db == nil || bookID <= 0 {
		return false, nil
	}
	res := s.db.WithContext(ctx).Exec(`
		INSERT INTO content_recommend_pools
			(content_type, target_id, pool_level, quota_total, quota_remaining,
			 entered_pool_at, last_evaluated_at)
		SELECT 'novel', b.id, ?, ?, ?, now(), now()
		FROM novel_books b
		WHERE b.id = ?
		  AND b.deleted_at IS NULL
		  AND b.audit_status = 'approved'
		  AND b.visibility = 'public' AND b.delete_requested_at IS NULL
		  AND b.status IN ('serializing', 'completed')
		  AND b.total_words >= ?
		ON CONFLICT (content_type, target_id) DO NOTHING`,
		PoolL1, QuotaL1, QuotaL1, bookID, MinPoolWords)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// SnapshotCandidates 取当前可投放的候选书（按池等级 + 赛马分倒序），
// 并回填 Redis 快照。
//
// 只返回 quota_remaining > 0 的行——配额耗尽的池成员不参与分发，
// 直到评估任务晋级并重新注满配额。
func (s *Service) SnapshotCandidates(ctx context.Context, limit int) ([]Candidate, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}
	var rows []struct {
		TargetID int64  `gorm:"column:target_id"`
		Level    int16  `gorm:"column:pool_level"`
		ScoreTxt string `gorm:"column:horse_score"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT target_id, pool_level, horse_score::text AS horse_score
		FROM content_recommend_pools
		WHERE content_type = 'novel' AND quota_remaining > 0
		ORDER BY pool_level DESC, horse_score DESC, target_id ASC
		LIMIT ?`, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, Candidate{
			BookID: r.TargetID, Level: r.Level, ScoreBP: scoreToBP(r.ScoreTxt),
		})
	}
	s.cacheCandidates(ctx, out)
	return out, nil
}

// cacheCandidates 把候选池按等级写入 ZSET 快照。失败只记日志：
// 快照是纯优化，Redis 不可用时下一次仍会回落到数据库。
func (s *Service) cacheCandidates(ctx context.Context, list []Candidate) {
	if s.rdb == nil || len(list) == 0 {
		return
	}
	byLevel := map[int16][]Candidate{}
	for _, c := range list {
		byLevel[c.Level] = append(byLevel[c.Level], c)
	}
	pipe := s.rdb.TxPipeline()
	for level, items := range byLevel {
		key := candKeyPrefix + strconv.Itoa(int(level))
		pipe.Del(ctx, key)
		zs := make([]redis.Z, 0, len(items))
		for _, c := range items {
			// ZSET 的 score 是 float64，这里传的是整数分值（远小于 2^53，精确无损）。
			// 它只用于排序、从不落库，因此不违反「金额禁止 float」的铁律。
			zs = append(zs, redis.Z{Score: float64(c.ScoreBP), Member: strconv.FormatInt(c.BookID, 10)})
		}
		pipe.ZAdd(ctx, key, zs...)
		pipe.Expire(ctx, key, candTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写候选池快照失败", "err", err)
	}
}

// PickCandidates 为一次区块渲染抽取候选书。
//
// 两种来源：
//   - 匿名/无画像：按池等级 + 赛马分取全局前 N；
//   - 有画像：用标签权重与共读关系为每个候选加权重排。
//
// 返回顺序即渲染顺序；调用方渲染完成后必须调 RecordImpressions。
func (s *Service) PickCandidates(ctx context.Context, userID int64, limit int) ([]Candidate, error) {
	if limit <= 0 {
		limit = 8
	}
	base, err := s.snapshotFromRedisOrDB(ctx, limit*4)
	if err != nil {
		return nil, err
	}
	if len(base) == 0 {
		return nil, nil
	}
	if userID <= 0 {
		return base[:minInt(len(base), limit)], nil
	}
	ranked, err := s.personalize(ctx, userID, base)
	if err != nil {
		// 个性化失败不影响投放：回落全局排序，并记 Warn 便于观测。
		s.log.Warn("个性化排序失败，回落全局排序", "user_id", userID, "err", err)
		return base[:minInt(len(base), limit)], nil
	}
	return ranked[:minInt(len(ranked), limit)], nil
}

// snapshotFromRedisOrDB 先读 Redis 快照，未命中再查库。
func (s *Service) snapshotFromRedisOrDB(ctx context.Context, limit int) ([]Candidate, error) {
	if s.rdb != nil {
		if list, ok := s.readSnapshot(ctx, limit); ok && len(list) > 0 {
			return list, nil
		}
	}
	return s.SnapshotCandidates(ctx, limit)
}

// readSnapshot 按等级从高到低合并 ZSET 快照。
//
// 任一级键读取失败或四级全空都视为「快照失效」，由调用方回落到数据库；
// 注意不能把空快照当成有效结果，否则池刚初始化时会永远推荐不出东西。
func (s *Service) readSnapshot(ctx context.Context, limit int) ([]Candidate, bool) {
	pipe := s.rdb.Pipeline()
	levels := []int16{PoolL4, PoolL3, PoolL2, PoolL1}
	cmds := make([]*redis.ZSliceCmd, 0, len(levels))
	for _, lv := range levels {
		cmds = append(cmds, pipe.ZRevRangeWithScores(ctx, candKeyPrefix+strconv.Itoa(int(lv)), 0, -1))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, false
	}
	out := make([]Candidate, 0, limit)
	seen := map[int64]bool{}
	for i, cmd := range cmds {
		items, err := cmd.Result()
		if err != nil {
			return nil, false
		}
		for _, z := range items {
			member, _ := z.Member.(string)
			id, convErr := strconv.ParseInt(member, 10, 64)
			if convErr != nil || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, Candidate{BookID: id, Level: levels[i], ScoreBP: int64(z.Score)})
			if len(out) >= limit {
				return out, true
			}
		}
	}
	// 四级全空 → 快照无效（池为空或键已过期）。
	return out, len(out) > 0
}

// personalize 按画像与共读关系重排候选。
//
// 分数 = 赛马分 + 标签亲和 * 5000 + 共读人数 * 2000
// 单位都是「万分位分值」，整数累加；标签权重本身是行为计数。
func (s *Service) personalize(ctx context.Context, userID int64, base []Candidate) ([]Candidate, error) {
	ids := make([]int64, 0, len(base))
	for _, c := range base {
		ids = append(ids, c.BookID)
	}
	affinity, err := s.tagAffinity(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	coRead, err := s.coReadScoresFor(ctx, userID, ids)
	if err != nil {
		// 共读缓存是可选项：失败不阻断。
		s.log.Debug("读取共读缓存失败", "err", err)
		coRead = nil
	}
	type scored struct {
		c     Candidate
		total int64
	}
	list := make([]scored, 0, len(base))
	for _, c := range base {
		total := c.ScoreBP + affinity[c.BookID]*5000 + coRead[c.BookID]*2000
		list = append(list, scored{c: c, total: total})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].total != list[j].total {
			return list[i].total > list[j].total
		}
		return list[i].c.BookID < list[j].c.BookID
	})
	out := make([]Candidate, 0, len(list))
	for i := range list {
		out = append(out, list[i].c)
	}
	return out, nil
}

// tagAffinity 返回候选书与用户画像的标签亲和分。
//
// 单条 SQL 完成「候选书 → 标签 → 用户权重」的聚合；画像 JSONB 直接
// 以 ::bigint 取值，避免把整条 JSONB 拉回 Go 再解析。
func (s *Service) tagAffinity(ctx context.Context, userID int64, bookIDs []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(bookIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		BookID   int64 `gorm:"column:book_id"`
		Affinity int64 `gorm:"column:affinity"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT r.target_id AS book_id,
		       COALESCE(SUM(COALESCE((p.tag_weights->>r.tag_id::text)::bigint, 0)), 0) AS affinity
		FROM content_tag_relations r
		JOIN user_taste_profiles p ON p.user_id = $1
		WHERE r.content_type = 'novel' AND r.target_id = ANY($2::bigint[])
		GROUP BY r.target_id`, userID, bookIDs).Scan(&rows).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return out, nil
		}
		return nil, err
	}
	for _, r := range rows {
		out[r.BookID] = r.Affinity
	}
	return out, nil
}

// ListPools 是后台流量池监控的查询。
func (s *Service) ListPools(ctx context.Context, level int16, page, size int) ([]PoolListItem, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, nil
	}
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	q := s.db.WithContext(ctx).Table("content_recommend_pools AS p").
		Joins("LEFT JOIN novel_books b ON b.id = p.target_id AND p.content_type = 'novel'").
		Where("p.content_type = 'novel'")
	if level > 0 {
		q = q.Where("p.pool_level = ?", level)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []PoolListItem
	err := q.Select(`
			p.content_type, p.target_id,
			COALESCE(b.title, '') AS title,
			COALESCE(b.author_id, 0) AS author_id,
			COALESCE(b.cover_url, '') AS cover_url,
			COALESCE(b.total_words, 0) AS total_words,
			b.latest_published_at,
			p.pool_level, p.quota_total, p.quota_remaining,
			p.impressions_count, p.clicks_count,
			p.ctr_rate::text AS ctr_rate,
			p.read_through_rate::text AS read_through_rate,
			p.completion_10ch_rate::text AS completion_10ch_rate,
			p.bookmark_conv_rate::text AS bookmark_conv_rate,
			p.pay_conv_rate::text AS pay_conv_rate,
			p.horse_score::text AS horse_score,
			ROUND(p.manual_boost_weight * 100)::bigint AS boost_bp,
			p.entered_pool_at, p.last_evaluated_at`).
		Order("p.pool_level DESC, p.horse_score DESC, p.target_id ASC").
		Offset((page - 1) * size).Limit(size).Scan(&items).Error
	return items, total, err
}

// SetLevel 人工强制调整池等级与配额（后台运营干预）。
//
// 入池时把配额按新等级重新注满；离池（level=0）则清零配额，
// 但保留整行以便后台仍能看到历史指标。
func (s *Service) SetLevel(ctx context.Context, contentType string, targetID int64, level int16) error {
	if s == nil || s.db == nil {
		return httpx.NotFound("流量池不可用")
	}
	if contentType == "" {
		contentType = "novel"
	}
	if level < PoolNone || level > PoolL4 {
		return httpx.BadRequest("invalid_level", "流量池等级无效")
	}
	quota := QuotaForLevel(level)
	res := s.db.WithContext(ctx).Exec(`
		UPDATE content_recommend_pools
		SET pool_level = ?, quota_total = ?, quota_remaining = ?
		WHERE content_type = ? AND target_id = ?`,
		level, quota, quota, contentType, targetID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return httpx.NotFound("作品不在流量池")
	}
	return nil
}

// SetBoostBP 设置人工保底加权系数（万分位，150 = 1.50）。
func (s *Service) SetBoostBP(ctx context.Context, contentType string, targetID int64, boostBP int64) error {
	if s == nil || s.db == nil {
		return httpx.NotFound("流量池不可用")
	}
	if contentType == "" {
		contentType = "novel"
	}
	// NUMERIC(5,2) 上限 999.99；人工加权只开放 0.00–9.99 的合理区间。
	if boostBP < 0 || boostBP > 999 {
		return httpx.BadRequest("invalid_boost", "加权系数需在 0.00 到 9.99 之间")
	}
	res := s.db.WithContext(ctx).Exec(`
		UPDATE content_recommend_pools
		SET manual_boost_weight = ?::numeric / 100
		WHERE content_type = ? AND target_id = ? AND manual_boost_weight <> ?::numeric / 100`,
		boostBP, contentType, targetID, boostBP)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// 值未变（幂等）或行不存在：区分对待，避免把幂等误报成 404。
		var exists int64
		if err := s.db.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM content_recommend_pools WHERE content_type = ? AND target_id = ?`,
			contentType, targetID).Scan(&exists).Error; err != nil {
			return err
		}
		if exists == 0 {
			return httpx.NotFound("作品不在流量池")
		}
	}
	return nil
}

// scoreToBP 把 NUMERIC(8,2) 的文本分值转成万分位整数（"123.45" → 12345）。
//
// 手写定点解析而不是 ParseFloat：绝不引入浮点参与分值计算。
func scoreToBP(text string) int64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	neg := false
	if strings.HasPrefix(text, "-") {
		neg = true
		text = text[1:]
	}
	intPart, fracPart := text, ""
	if idx := strings.IndexByte(text, '.'); idx >= 0 {
		intPart, fracPart = text[:idx], text[idx+1:]
	}
	var v int64
	for i := 0; i < len(intPart); i++ {
		c := intPart[i]
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + int64(c-'0')
	}
	// 补足两位小数：".5" 是 50 分，"0.05" 是 5 分。
	for i := 0; i < 2; i++ {
		c := byte('0')
		if i < len(fracPart) {
			c = fracPart[i]
		}
		if c < '0' || c > '9' {
			c = '0'
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		return -v
	}
	return v
}

// minInt 返回较小值。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// MaxQuotaGrant 是单次活动赠额的曝光上限（5 万，与 L4 配额同量级）。
const MaxQuotaGrant = 50000

// GrantQuotaBoost 给已经在流量池里的作品追加曝光配额。
//
// 用途：阶段 9 的征文全勤奖发放「赛马池曝光流量券」。语义是「在原配额上
// 加量」，因此 quota_total 与 quota_remaining 必须同步 +N；不触碰 pool_level，
// 避免奖金直接改变赛马等级（等级只由赛马评估决定）。
//
// 作品不在池里不是错误：活动可能发给一本还没到 3 万字门槛的新书，
// 此时返回 (false, nil)，调用方记 skipped 而不是失败。
func (s *Service) GrantQuotaBoost(ctx context.Context, contentType string, targetID int64, quota int) (bool, error) {
	if s == nil || s.db == nil {
		return false, httpx.NotFound("流量池不可用")
	}
	if contentType == "" {
		contentType = "novel"
	}
	if targetID <= 0 {
		return false, httpx.BadRequest("invalid_target", "作品无效")
	}
	if quota <= 0 || quota > MaxQuotaGrant {
		return false, httpx.BadRequest("invalid_quota", "曝光赠额需在 1 到 50000 之间")
	}
	res := s.db.WithContext(ctx).Exec(`
		UPDATE content_recommend_pools
		SET quota_total = quota_total + ?, quota_remaining = quota_remaining + ?
		WHERE content_type = ? AND target_id = ?`,
		quota, quota, contentType, targetID)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
