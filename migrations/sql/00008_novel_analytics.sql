-- +goose Up
-- +goose StatementBegin

-- 创作台统计的埋点补全。
--
-- 现状：统计页只能看到「结果数字」，看不出人从哪来、在哪流失、哪一章崩了；
-- 而且书架行是「打开章节即创建」，所以「新增收藏」其实等于「首次阅读」。
-- 这次补四类数据，全部只做增量采集，不改写历史：
--   1. 阅读进度：心跳上报章节阅读位置，达到 90% 记一次完读；
--   2. 每日阅读时长：按「章 × 天」聚合，不落个人；
--   3. 曝光/点击/来源：按「访客/天/书/渠道」去重；
--   4. 书架增删事件：区分「阅读进度行」与「主动收藏」。

ALTER TABLE novel_chapter_reads ADD COLUMN IF NOT EXISTS max_progress_bp INTEGER NOT NULL DEFAULT 0;
ALTER TABLE novel_chapter_reads ADD COLUMN IF NOT EXISTS completed_at    TIMESTAMPTZ;

COMMENT ON COLUMN novel_chapter_reads.max_progress_bp IS '心跳上报的最大阅读位置，万分位（0–10000）';
COMMENT ON COLUMN novel_chapter_reads.completed_at IS '首次读到 90% 的时刻；历史行无法推断，保持 NULL';

-- 原有索引是 (user_id, book_id)，作者侧按书聚合会全表扫。补三条按书打头的索引：
-- 区间读者、最近活动、完读人数各走一条。
CREATE INDEX IF NOT EXISTS idx_ncr_book_first   ON novel_chapter_reads (book_id, first_read_at);
CREATE INDEX IF NOT EXISTS idx_ncr_book_updated ON novel_chapter_reads (book_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_ncr_book_done    ON novel_chapter_reads (book_id, completed_at)
    WHERE completed_at IS NOT NULL;

-- 每日阅读时长。只到「章 × 天」，不记录是谁读的：
-- 练习时长是作者看的聚合指标，落个人既无必要又是隐私负担。
CREATE TABLE IF NOT EXISTS novel_read_daily (
    chapter_id BIGINT NOT NULL,
    day        DATE   NOT NULL,
    book_id    BIGINT NOT NULL,
    seconds    BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (chapter_id, day)
);
CREATE INDEX IF NOT EXISTS idx_novel_read_daily_book ON novel_read_daily (book_id, day);

-- 曝光、点击与来源。三个数都是「去重访客数」：同一个人同一天在同一渠道
-- 反复刷到同一本书只算一次，否则推荐位会把 CTR 算成「谁刷得多」。
CREATE TABLE IF NOT EXISTS novel_book_traffic_daily (
    book_id     BIGINT      NOT NULL,
    day         DATE        NOT NULL,
    channel     VARCHAR(24) NOT NULL,
    impressions BIGINT      NOT NULL DEFAULT 0,
    clicks      BIGINT      NOT NULL DEFAULT 0,
    PRIMARY KEY (book_id, day, channel)
);
COMMENT ON COLUMN novel_book_traffic_daily.channel IS
    'home|library|search|leaderboard|shelf|circle|external|direct';

-- 书架增删事件。net = adds - removes 才是「净收藏」，
-- 单看 bookshelves.created_at 会把「打开过一章就自动建行」也算成收藏。
CREATE TABLE IF NOT EXISTS novel_shelf_events (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT      NOT NULL,
    book_id    BIGINT      NOT NULL,
    chapter_id BIGINT      NOT NULL DEFAULT 0,
    action     VARCHAR(8)  NOT NULL,
    channel    VARCHAR(24) NOT NULL DEFAULT 'detail',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_shelf_events_book ON novel_shelf_events (book_id, created_at);
CREATE INDEX IF NOT EXISTS idx_shelf_events_chapter ON novel_shelf_events (chapter_id)
    WHERE action = 'add';
COMMENT ON COLUMN novel_shelf_events.action IS 'add | remove';

-- 主动收藏与阅读进度行分开。bookmarked=false 的行仍然承担「记录进度」职责，
-- 只是不再计入收藏数与转化率。
ALTER TABLE novel_bookshelves ADD COLUMN IF NOT EXISTS bookmarked    BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE novel_bookshelves ADD COLUMN IF NOT EXISTS bookmarked_at TIMESTAMPTZ;

-- 回填：迁移前所有书架行都曾被当作「收藏」展示给作者，
-- 为了不让面板上的数字凭空掉到 0，一次性标记为已收藏并补一条 legacy 事件。
UPDATE novel_bookshelves
SET bookmarked = TRUE, bookmarked_at = created_at
WHERE bookmarked = FALSE;

INSERT INTO novel_shelf_events (user_id, book_id, action, channel, created_at)
SELECT user_id, book_id, 'add', 'legacy', created_at FROM novel_bookshelves
WHERE bookmarked = TRUE;

-- 评论按书聚合（概览的互动指标、章节明细都要用）。
CREATE INDEX IF NOT EXISTS idx_para_comments_book ON novel_paragraph_comments (book_id, created_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_para_comments_book;
DROP INDEX IF EXISTS idx_shelf_events_chapter;
DROP INDEX IF EXISTS idx_shelf_events_book;
DROP TABLE IF EXISTS novel_shelf_events;
DROP TABLE IF EXISTS novel_book_traffic_daily;
DROP INDEX IF EXISTS idx_novel_read_daily_book;
DROP TABLE IF EXISTS novel_read_daily;
ALTER TABLE novel_bookshelves DROP COLUMN IF EXISTS bookmarked_at;
ALTER TABLE novel_bookshelves DROP COLUMN IF EXISTS bookmarked;
DROP INDEX IF EXISTS idx_ncr_book_done;
DROP INDEX IF EXISTS idx_ncr_book_updated;
DROP INDEX IF EXISTS idx_ncr_book_first;
ALTER TABLE novel_chapter_reads DROP COLUMN IF EXISTS completed_at;
ALTER TABLE novel_chapter_reads DROP COLUMN IF EXISTS max_progress_bp;
-- +goose StatementEnd
