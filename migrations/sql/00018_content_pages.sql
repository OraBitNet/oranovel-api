-- +goose Up
-- +goose StatementBegin

-- 站点内容页（协议 / 公告）与协议同意留痕。
--
-- 三张表的分工是本模块最重要的结构约束：
--   content_pages          只存「编辑态」，管理员改的永远是草稿
--   content_page_revisions 存「完整发布快照」，前台唯一数据源
--   user_consents          协议同意留痕，举证材料，不可覆盖
--
-- 前台三个公开接口只读 content_page_revisions，不读 content_pages 的正文与标题。
-- 这是「草稿不影响线上」的结构性保证，不是靠代码自觉。

CREATE TABLE IF NOT EXISTS content_pages (
    id                    bigserial PRIMARY KEY,
    slug                  varchar(120) NOT NULL,
    kind                  varchar(16)  NOT NULL DEFAULT 'announcement',
    title                 varchar(200) NOT NULL,
    excerpt               varchar(500) NOT NULL DEFAULT '',
    body                  text         NOT NULL DEFAULT '',
    status                varchar(16)  NOT NULL DEFAULT 'draft',
    is_pinned             boolean      NOT NULL DEFAULT false,
    sort_order            int          NOT NULL DEFAULT 0,
    version               varchar(32)  NOT NULL DEFAULT '1.0',
    effective_at          timestamptz,
    seo_title             varchar(191) NOT NULL DEFAULT '',
    seo_description       varchar(500) NOT NULL DEFAULT '',
    published_revision_id bigint,
    created_by            bigint       NOT NULL DEFAULT 0,
    updated_by            bigint       NOT NULL DEFAULT 0,
    created_at            timestamptz  NOT NULL DEFAULT now(),
    updated_at            timestamptz  NOT NULL DEFAULT now(),
    deleted_at            timestamptz,
    CONSTRAINT ck_content_pages_kind   CHECK (kind IN ('page','announcement')),
    CONSTRAINT ck_content_pages_status CHECK (status IN ('draft','published','archived')),
    -- 已发布必须有线上快照；未发布必须没有。
    -- 这条约束让「status='published' 却找不到快照」的悬挂状态在数据库层就不可能存在。
    CONSTRAINT ck_content_pages_live CHECK (
        (status = 'published' AND published_revision_id IS NOT NULL AND deleted_at IS NULL)
     OR (status <> 'published' AND published_revision_id IS NULL)
    )
);

-- slug 全局唯一，含已软删记录：删除不释放 slug。
-- 否则指向旧公告的链接会静默跳到另一篇公告，对处罚公示这类内容不可接受。
CREATE UNIQUE INDEX IF NOT EXISTS uq_content_pages_slug ON content_pages (slug);

-- 说明：不为「列表排序」建索引。置顶与排序取自快照（用户看到的才是排序依据），
-- 查询需 JOIN content_page_revisions，无法用 content_pages 上的部分索引覆盖。
-- 内容页总量 < 200，JOIN + 排序成本可忽略。

CREATE TRIGGER trg_content_pages_updated BEFORE UPDATE ON content_pages
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE IF NOT EXISTS content_page_revisions (
    id              bigserial PRIMARY KEY,
    page_id         bigint NOT NULL REFERENCES content_pages(id) ON DELETE RESTRICT,
    revision_no     int          NOT NULL,
    version         varchar(32)  NOT NULL,
    slug            varchar(120) NOT NULL,
    kind            varchar(16)  NOT NULL,
    title           varchar(200) NOT NULL,
    excerpt         varchar(500) NOT NULL DEFAULT '',
    body            text         NOT NULL,
    is_pinned       boolean      NOT NULL DEFAULT false,
    sort_order      int          NOT NULL DEFAULT 0,
    effective_at    timestamptz,
    seo_title       varchar(191) NOT NULL DEFAULT '',
    seo_description varchar(500) NOT NULL DEFAULT '',
    content_hash    char(64)     NOT NULL,
    hash_schema     smallint     NOT NULL DEFAULT 1,
    created_by      bigint       NOT NULL DEFAULT 0,
    published_at    timestamptz  NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_content_page_revisions_no
    ON content_page_revisions (page_id, revision_no);
-- 供复合外键使用：保证 published_revision_id 指向的快照属于同一个 page。
CREATE UNIQUE INDEX IF NOT EXISTS uq_content_page_revisions_id_page
    ON content_page_revisions (id, page_id);
CREATE INDEX IF NOT EXISTS idx_content_page_revisions_page
    ON content_page_revisions (page_id, published_at DESC);

-- 两表建好后再补反向外键（存在循环引用，无法在 CREATE TABLE 内声明）。
-- 复合外键 (published_revision_id, id) → (id, page_id) 同时约束两件事：
--   1. 指针指向的快照真实存在；
--   2. 该快照属于当前页面，杜绝「A 页指向 B 页的快照」。
-- MATCH SIMPLE（默认）：published_revision_id 为 NULL 时不校验，正是未发布态所需。
ALTER TABLE content_pages
    ADD CONSTRAINT fk_content_pages_published_revision
    FOREIGN KEY (published_revision_id, id)
    REFERENCES content_page_revisions (id, page_id)
    ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS user_consents (
    id            bigserial PRIMARY KEY,
    user_id       bigint NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    doc_key       varchar(32)  NOT NULL,
    doc_version   varchar(32)  NOT NULL,
    document_hash char(64)     NOT NULL,
    source        varchar(32)  NOT NULL,
    ip            inet,
    ua            varchar(255) NOT NULL DEFAULT '',
    agreed_at     timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT ck_user_consents_doc    CHECK (doc_key IN ('terms','privacy')),
    CONSTRAINT ck_user_consents_source CHECK (source IN ('signup','oauth','reconsent'))
);

-- 同一用户对同一文档的同一版本只留一条：重复提交不产生重复举证。
CREATE UNIQUE INDEX IF NOT EXISTS uq_user_consents
    ON user_consents (user_id, doc_key, doc_version);
CREATE INDEX IF NOT EXISTS idx_user_consents_user
    ON user_consents (user_id, agreed_at DESC);

-- 权限点：沿用「编辑可改、上架归管理员」惯例。
INSERT INTO permissions (key, name, grp) VALUES
    ('pages.view',    '查看站点内容页', 'content'),
    ('pages.edit',    '编辑站点内容页', 'content'),
    ('pages.publish', '发布站点内容页', 'content')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key IN ('admin','editor') AND p.key IN ('pages.view','pages.edit')
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key = 'pages.publish'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 顺序与 Up 相反：先撤权限，再撤表（user_consents 引用 users，revisions 引用 pages）。
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key LIKE 'pages.%');
DELETE FROM permissions WHERE key LIKE 'pages.%';

DROP TABLE IF EXISTS user_consents;

ALTER TABLE content_pages DROP CONSTRAINT IF EXISTS fk_content_pages_published_revision;
DROP TABLE IF EXISTS content_page_revisions;
DROP TRIGGER IF EXISTS trg_content_pages_updated ON content_pages;
DROP TABLE IF EXISTS content_pages;

-- +goose StatementEnd
