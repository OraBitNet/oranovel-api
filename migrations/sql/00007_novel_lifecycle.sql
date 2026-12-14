-- +goose Up
-- +goose StatementBegin

-- 作品生命周期：隐藏（私密）、下架（停更）、申请删除（冷却冻结）。
--
-- 状态用「单字段派生」而不是三个布尔：
--   delete_requested_at IS NOT NULL  -> 待删除（优先级最高）
--   否则 visibility = public | hidden | off_shelf
-- 这样不可能出现 hidden + deleting 同时成立的脏状态。
--
-- 到期时刻在申请当时按后台冷却天数固化成 delete_locked_at：之后管理员调整
-- 冷却天数只影响新申请，不会让「昨天申请的书因为今天改了配置立刻被删」。

ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS visibility          varchar(16) NOT NULL DEFAULT 'public';
ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS delete_requested_at timestamptz;
ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS delete_locked_at    timestamptz;
ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS delete_reason       varchar(200) NOT NULL DEFAULT '';
ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS delete_review_state varchar(16) NOT NULL DEFAULT '';
ALTER TABLE novel_books ADD COLUMN IF NOT EXISTS deleted_by          bigint NOT NULL DEFAULT 0;

COMMENT ON COLUMN novel_books.visibility IS 'public | hidden | off_shelf';
COMMENT ON COLUMN novel_books.delete_review_state IS '空=不在审核；pending_review=冷却到期待人工审核';

-- 读者目录的主查询条件收敛成一条部分索引。
CREATE INDEX IF NOT EXISTS idx_novel_books_visible
    ON novel_books (status, updated_at DESC)
    WHERE deleted_at IS NULL AND delete_requested_at IS NULL AND visibility = 'public';

-- 冷却到期扫描：只关心冷却中、到期、未审核的行。
CREATE INDEX IF NOT EXISTS idx_novel_books_delete_due
    ON novel_books (delete_locked_at)
    WHERE deleted_at IS NULL AND delete_requested_at IS NOT NULL;

-- 后台审核列表。
CREATE INDEX IF NOT EXISTS idx_novel_books_review
    ON novel_books (delete_review_state, delete_locked_at)
    WHERE delete_review_state <> '';

-- 作者可见的作品操作日志。刻意与全局 audit_logs 分开：这份只记作品生命周期，
-- 作者能在配置页看到自己的记录，管理员能看到全部。
CREATE TABLE IF NOT EXISTS novel_book_events (
    id         BIGSERIAL PRIMARY KEY,
    book_id    BIGINT NOT NULL,
    actor_id   BIGINT NOT NULL DEFAULT 0,
    action     VARCHAR(64) NOT NULL,
    note       VARCHAR(500) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_novel_book_events_book ON novel_book_events (book_id, created_at DESC);

-- 审核删除申请的权限点。admin 默认授予；editor 可另行授予。
INSERT INTO permissions (key, name, grp) VALUES
    ('novel.delete.review', '审核作品删除申请', 'novel')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key = 'novel.delete.review'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_novel_book_events_book;
DROP TABLE IF EXISTS novel_book_events;
DROP INDEX IF EXISTS idx_novel_books_review;
DROP INDEX IF EXISTS idx_novel_books_delete_due;
DROP INDEX IF EXISTS idx_novel_books_visible;
ALTER TABLE novel_books DROP COLUMN IF EXISTS deleted_by;
ALTER TABLE novel_books DROP COLUMN IF EXISTS delete_review_state;
ALTER TABLE novel_books DROP COLUMN IF EXISTS delete_reason;
ALTER TABLE novel_books DROP COLUMN IF EXISTS delete_locked_at;
ALTER TABLE novel_books DROP COLUMN IF EXISTS delete_requested_at;
ALTER TABLE novel_books DROP COLUMN IF EXISTS visibility;
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE key = 'novel.delete.review');
DELETE FROM permissions WHERE key = 'novel.delete.review';
-- +goose StatementEnd
