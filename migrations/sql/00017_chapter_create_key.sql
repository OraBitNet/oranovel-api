-- +goose Up
-- +goose StatementBegin

-- 建章幂等：客户端 Idempotency-Key 直接落在章节行上。
--
-- 码字台在正文超过 30 字时自动建章。如果建章请求已经成功、响应却丢在路上
-- （超时、断网、切后台），客户端只能重发；没有这层去重就会多出一章。
-- 幂等键按 (book_id, key) 唯一，天然按书隔离；章节删除时键随行消失，
-- 不需要额外的清理任务。
--
-- 宽度与 ident.MaxOperationKeyLength 对齐；空串表示「这一章不是幂等建的」，
-- 走局部索引把它排除在外，老客户端与历史数据都不受影响。
ALTER TABLE novel_chapters ADD COLUMN IF NOT EXISTS create_key VARCHAR(191) NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS novel_chapters_book_create_key_uniq
    ON novel_chapters (book_id, create_key)
    WHERE create_key <> '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS novel_chapters_book_create_key_uniq;
ALTER TABLE novel_chapters DROP COLUMN IF EXISTS create_key;

-- +goose StatementEnd
