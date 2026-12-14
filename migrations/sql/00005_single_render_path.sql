-- +goose Up
-- +goose StatementBegin

-- 单一渲染路径：主题引擎与区块画布下线后，三张只服务它们的表不再有任何读者。
-- 首页、内页全部由编译期 templ 渲染，站点外观改由 CSS 令牌与组件层控制。

DROP TABLE IF EXISTS page_layouts;
DROP TABLE IF EXISTS themes;
DROP TABLE IF EXISTS extensions;
DROP TABLE IF EXISTS module_settings;

-- 回收随主题/区块一起消失的死权限。
DELETE FROM permissions WHERE key IN (
    'extensions.manage',
    'modules.manage'
);

-- 已下线产品线的残留表。它们从基线起就没有代码引用，删掉以让「全新安装」
-- 与文档描述一致。
DROP TABLE IF EXISTS private_assets;
DROP TABLE IF EXISTS download_tokens;
DROP TABLE IF EXISTS comic_chapters;
DROP TABLE IF EXISTS comic_books;
DROP TABLE IF EXISTS drama_episodes;
DROP TABLE IF EXISTS drama_series;
DROP TABLE IF EXISTS service_orders;
DROP TABLE IF EXISTS service_gigs;
DROP TABLE IF EXISTS service_providers;
DROP TABLE IF EXISTS media_auto_subscriptions;
DROP TABLE IF EXISTS media_ratings;

-- 漫画/短剧/服务市场/优惠券/充值卡/邀请码等从未接线的权限点。
DELETE FROM permissions WHERE key IN (
    'comic.books.manage', 'comic.chapters.manage', 'comic.paywall.manage',
    'drama.series.manage', 'drama.episodes.manage', 'drama.paywall.manage',
    'payments.view', 'dashboard.view',
    'charge_cards.manage', 'coupons.manage',
    'invite_codes.manage', 'tools.backup', 'users.edit'
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Down 只重建空结构，不恢复数据：这些表在 Up 之前就已经没有业务写入。
-- 主题/区块相关表刻意不重建——它们对应的代码已经删除，重建只会留下新的死表。

CREATE TABLE IF NOT EXISTS private_assets (
    id         bigserial PRIMARY KEY,
    owner_id   bigint NOT NULL DEFAULT 0,
    storage_key varchar(255) NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS download_tokens (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL DEFAULT 0,
    target_key varchar(255) NOT NULL DEFAULT '',
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO permissions (key, name, grp) VALUES
    ('extensions.manage', '管理扩展', 'system'),
    ('modules.manage', '管理模块', 'system'),
    ('comic.books.manage', '管理漫画作品', 'comic'),
    ('comic.chapters.manage', '管理漫画章节', 'comic'),
    ('comic.paywall.manage', '管理漫画付费', 'comic'),
    ('drama.series.manage', '管理短剧', 'drama'),
    ('drama.episodes.manage', '管理短剧剧集', 'drama'),
    ('drama.paywall.manage', '管理短剧付费', 'drama')
ON CONFLICT (key) DO NOTHING;

-- +goose StatementEnd
