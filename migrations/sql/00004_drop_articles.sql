-- +goose Up
-- +goose StatementBegin

-- 文章与资源产品线下线：文章、资源、下载、文章评论、文章分类/标签，以及只服务
-- 文章订单的作者收益表。
--
-- 保留：小说使用独立的小说表（novel_*），分类标签走共用的 content_categories /
-- content_tags / content_tag_relations；论坛付费主题/版块仍用 entitlements。
-- content_categories 等三张表名字带 content_，但与文章表无关，**不要删除**。

-- 论坛「主题挂载资源」：随资源互通一起移除。
DROP INDEX IF EXISTS idx_forum_topic_attachments_article;
DROP TABLE IF EXISTS forum_topic_attachments;
DROP INDEX IF EXISTS uq_forum_topics_article;
ALTER TABLE forum_topics DROP COLUMN IF EXISTS article_id;

-- 文章本体与它的附属表。先删引用方，再删被引用方。
DROP TABLE IF EXISTS content_downloads;
DROP TABLE IF EXISTS content_pay;
DROP TABLE IF EXISTS comments;
DROP TABLE IF EXISTS article_tags;
DROP TRIGGER IF EXISTS trg_articles_updated ON articles;
DROP TABLE IF EXISTS articles;

-- 只服务文章分类的旧表；小说的分类标签在 content_categories 系列。
DROP TRIGGER IF EXISTS trg_categories_updated ON categories;
DROP TABLE IF EXISTS categories;
DROP TABLE IF EXISTS tags;

-- 文章/资源订单产生的作者收益；小说稿费记在账本 royalty_cash，不经此表。
DROP TABLE IF EXISTS revenues;

-- 随功能下线回收后台权限点（role_permissions 级联清理）。
DELETE FROM permissions WHERE key IN (
    'articles.view', 'articles.edit', 'articles.publish', 'articles.delete',
    'categories.manage', 'comments.manage', 'media.upload',
    'resources.view', 'resources.edit', 'resources.private',
    'revenues.view', 'revenues.settle'
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 结构恢复到此前的基线形状；数据无法恢复。

CREATE TABLE tags (
    id   bigserial PRIMARY KEY,
    name varchar(80) NOT NULL,
    slug varchar(120) NOT NULL UNIQUE
);

CREATE TABLE categories (
    id               bigserial PRIMARY KEY,
    parent_id        bigint NOT NULL DEFAULT 0,
    name             varchar(120) NOT NULL,
    slug             varchar(160) NOT NULL UNIQUE,
    description      text NOT NULL DEFAULT '',
    cover_attachment bigint NOT NULL DEFAULT 0,
    sort             int NOT NULL DEFAULT 0,
    seo_title        varchar(191) NOT NULL DEFAULT '',
    seo_description  varchar(500) NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_categories_parent ON categories (parent_id);
CREATE TRIGGER trg_categories_updated BEFORE UPDATE ON categories
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE articles (
    id               bigserial PRIMARY KEY,
    author_id        bigint NOT NULL DEFAULT 0,
    category_id      bigint NOT NULL DEFAULT 0,
    kind             varchar(16) NOT NULL DEFAULT 'article',
    title            varchar(255) NOT NULL,
    slug             varchar(200) NOT NULL UNIQUE,
    excerpt          text NOT NULL DEFAULT '',
    content          text NOT NULL DEFAULT '',
    cover_attachment bigint NOT NULL DEFAULT 0,
    status           varchar(16) NOT NULL DEFAULT 'draft',
    published_at     timestamptz,
    view_count       bigint NOT NULL DEFAULT 0,
    download_count   bigint NOT NULL DEFAULT 0,
    sales_count      bigint NOT NULL DEFAULT 0,
    comment_count    bigint NOT NULL DEFAULT 0,
    allow_comments   boolean NOT NULL DEFAULT true,
    seo_title        varchar(191) NOT NULL DEFAULT '',
    seo_description  varchar(500) NOT NULL DEFAULT '',
    seo_keywords     varchar(500) NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    deleted_at       timestamptz
);
CREATE INDEX idx_articles_kind_status_time ON articles (kind, status, published_at DESC NULLS LAST);
CREATE INDEX idx_articles_category ON articles (category_id);
CREATE INDEX idx_articles_author ON articles (author_id);
CREATE TRIGGER trg_articles_updated BEFORE UPDATE ON articles
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE article_tags (
    article_id bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    tag_id     bigint NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (article_id, tag_id)
);

CREATE TABLE content_pay (
    article_id                   bigint PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
    pay_type                     varchar(16) NOT NULL DEFAULT 'no',
    pay_modo                     varchar(8) NOT NULL DEFAULT 'cash',
    price_minor                  bigint NOT NULL DEFAULT 0 CHECK (price_minor >= 0),
    points_price                 bigint NOT NULL DEFAULT 0 CHECK (points_price >= 0),
    vip1_price_minor             bigint NOT NULL DEFAULT 0 CHECK (vip1_price_minor >= 0),
    vip2_price_minor             bigint NOT NULL DEFAULT 0 CHECK (vip2_price_minor >= 0),
    vip1_points                  bigint NOT NULL DEFAULT 0 CHECK (vip1_points >= 0),
    vip2_points                  bigint NOT NULL DEFAULT 0 CHECK (vip2_points >= 0),
    original_price_minor         bigint NOT NULL DEFAULT 0 CHECK (original_price_minor >= 0),
    promotion_tag                varchar(191) NOT NULL DEFAULT '',
    pay_limit                    smallint NOT NULL DEFAULT 0 CHECK (pay_limit BETWEEN 0 AND 2),
    require_login                boolean NOT NULL DEFAULT false,
    require_captcha              boolean NOT NULL DEFAULT false,
    version                      varchar(64) NOT NULL DEFAULT '',
    size                         varchar(64) NOT NULL DEFAULT '',
    license                      varchar(191) NOT NULL DEFAULT '',
    compat                       varchar(191) NOT NULL DEFAULT '',
    demo_url                     varchar(500) NOT NULL DEFAULT '',
    gallery_show                 int NOT NULL DEFAULT 1,
    pay_title                    varchar(191) NOT NULL DEFAULT '',
    pay_doc                      text NOT NULL DEFAULT '',
    pay_details                  text NOT NULL DEFAULT '',
    pay_extra_hide               text NOT NULL DEFAULT '',
    free_preview                 text NOT NULL DEFAULT '',
    virtual_sales                int NOT NULL DEFAULT 0,
    show_sales                   boolean NOT NULL DEFAULT true,
    download_limit_over_price_minor bigint NOT NULL DEFAULT 0,
    coupon_enabled               boolean NOT NULL DEFAULT false,
    coupon_desc                  varchar(500) NOT NULL DEFAULT ''
);

CREATE TABLE content_downloads (
    id               bigserial PRIMARY KEY,
    article_id       bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    sort             int NOT NULL DEFAULT 0,
    label            varchar(191) NOT NULL DEFAULT '',
    type             varchar(16) NOT NULL DEFAULT 'direct',
    url              varchar(1000) NOT NULL DEFAULT '',
    asset_key        char(48) NOT NULL DEFAULT '',
    private_asset_id bigint NOT NULL DEFAULT 0,
    file_name        varchar(255) NOT NULL DEFAULT '',
    size_bytes       bigint NOT NULL DEFAULT 0,
    extract_code     varchar(191) NOT NULL DEFAULT '',
    copy_key         varchar(191) NOT NULL DEFAULT '',
    copy_val         varchar(191) NOT NULL DEFAULT '',
    icon             varchar(191) NOT NULL DEFAULT '',
    class            varchar(40) NOT NULL DEFAULT ''
);
CREATE INDEX idx_content_downloads_article ON content_downloads (article_id, sort);
CREATE INDEX idx_content_downloads_asset ON content_downloads (asset_key);

CREATE TABLE comments (
    id          bigserial PRIMARY KEY,
    article_id  bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    user_id     bigint NOT NULL DEFAULT 0,
    parent_id   bigint NOT NULL DEFAULT 0,
    guest_name  varchar(80) NOT NULL DEFAULT '',
    content     text NOT NULL,
    status      varchar(16) NOT NULL DEFAULT 'pending',
    ip          varchar(64) NOT NULL DEFAULT '',
    ua          varchar(255) NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    approved_at timestamptz
);
CREATE INDEX idx_comments_article_status ON comments (article_id, status, created_at DESC);
CREATE INDEX idx_comments_user ON comments (user_id);

CREATE TABLE forum_topic_attachments (
    topic_id   bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    article_id bigint NOT NULL,
    sort       int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, article_id)
);
CREATE INDEX idx_forum_topic_attachments_article ON forum_topic_attachments (article_id);
ALTER TABLE forum_topics ADD COLUMN IF NOT EXISTS article_id bigint NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX uq_forum_topics_article ON forum_topics (article_id) WHERE article_id > 0;

CREATE TABLE revenues (
    id                    bigserial PRIMARY KEY,
    author_id             bigint NOT NULL,
    order_number          varchar(32) NOT NULL,
    article_id            bigint NOT NULL DEFAULT 0,
    buyer_id              bigint NOT NULL DEFAULT 0,
    currency              varchar(8) NOT NULL DEFAULT 'CNY',
    original_amount_minor bigint NOT NULL DEFAULT 0,
    share_ratio_bp        int NOT NULL DEFAULT 0 CHECK (share_ratio_bp BETWEEN 0 AND 10000),
    author_level          smallint NOT NULL DEFAULT 0,
    amount_minor          bigint NOT NULL DEFAULT 0,
    type                  varchar(16) NOT NULL DEFAULT 'order',
    status                varchar(16) NOT NULL DEFAULT 'pending',
    reversal_amount_minor bigint NOT NULL DEFAULT 0,
    audit                 jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at            timestamptz NOT NULL DEFAULT now(),
    settled_at            timestamptz,
    reversed_at           timestamptz,
    UNIQUE (author_id, order_number)
);
CREATE INDEX idx_revenues_status ON revenues (status, created_at);
CREATE INDEX idx_revenues_author ON revenues (author_id, status);

INSERT INTO permissions (key, name, grp) VALUES
    ('articles.view', '查看文章', 'content'),
    ('articles.edit', '编辑文章', 'content'),
    ('articles.publish', '发布文章', 'content'),
    ('articles.delete', '删除文章', 'content'),
    ('categories.manage', '管理分类', 'content'),
    ('comments.manage', '管理评论', 'content'),
    ('media.upload', '上传媒体', 'content'),
    ('resources.view', '查看资源', 'download'),
    ('resources.edit', '编辑资源', 'download'),
    ('resources.private', '管理私有附件', 'download'),
    ('revenues.view', '查看作者收益', 'finance'),
    ('revenues.settle', '结算作者收益', 'finance')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin' AND p.key IN (
    'articles.view', 'articles.edit', 'articles.publish', 'articles.delete',
    'categories.manage', 'comments.manage', 'media.upload',
    'resources.view', 'resources.edit', 'resources.private',
    'revenues.view', 'revenues.settle'
)
ON CONFLICT DO NOTHING;

-- +goose StatementEnd
