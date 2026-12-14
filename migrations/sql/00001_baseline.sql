-- +goose Up
-- +goose StatementBegin

-- Jio 当前安装基线。
-- 项目尚未上线，旧迁移历史已合并为一份可重建的初始 schema。
-- 本文件按原迁移的最终执行顺序保留当前运行时所需结构与种子数据。

-- 来源: 00001_extensions.sql
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;

-- 所有业务表统一维护 updated_at；由触发器兜底，避免每个 UPDATE 都手写。
CREATE OR REPLACE FUNCTION set_updated_at() RETURNS trigger AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- 来源: 00002_settings_modules.sql
-- 设置按 domain 分行存储，section 作为 JSONB 内键。
CREATE TABLE settings (
    domain      varchar(64) PRIMARY KEY,
    value       jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_by  bigint NOT NULL DEFAULT 0,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- 模块安装状态与授权。
CREATE TABLE modules (
    key          varchar(64) PRIMARY KEY,
    version      varchar(32) NOT NULL DEFAULT '',
    enabled      boolean NOT NULL DEFAULT false,
    licensed     boolean NOT NULL DEFAULT false,
    installed_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE module_settings (
    module_key varchar(64) NOT NULL,
    key        varchar(64) NOT NULL,
    value      jsonb NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (module_key, key)
);

-- 安装标识：存在一行即视为已安装。license_payload 保存签名后的授权响应。
CREATE TABLE installs (
    id              bigserial PRIMARY KEY,
    site_id         uuid NOT NULL DEFAULT gen_random_uuid(),
    domain          varchar(255) NOT NULL DEFAULT '',
    license_key     varchar(255) NOT NULL DEFAULT '',
    version         varchar(32) NOT NULL DEFAULT '',
    license_payload jsonb,
    checked_at      timestamptz,
    installed_at    timestamptz NOT NULL DEFAULT now()
);

-- 来源: 00003_users_auth.sql
CREATE TABLE users (
    id                bigserial PRIMARY KEY,
    username          citext NOT NULL UNIQUE,
    email             citext NOT NULL UNIQUE,
    password_hash     text NOT NULL DEFAULT '',
    display_name      varchar(120) NOT NULL DEFAULT '',
    avatar_attachment bigint NOT NULL DEFAULT 0,
    bio               text NOT NULL DEFAULT '',
    website           varchar(255) NOT NULL DEFAULT '',
    status            varchar(20) NOT NULL DEFAULT 'active',
    email_verified_at timestamptz,
    last_login_at     timestamptz,
    register_ip       inet,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    deleted_at        timestamptz
);
CREATE INDEX idx_users_status ON users (status);
CREATE TRIGGER trg_users_updated BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE user_profiles (
    user_id          bigint PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    gender           varchar(16) NOT NULL DEFAULT '',
    birthday         date,
    location         varchar(120) NOT NULL DEFAULT '',
    signature        varchar(255) NOT NULL DEFAULT '',
    cover_attachment bigint NOT NULL DEFAULT 0,
    prefs            jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE roles (
    id   bigserial PRIMARY KEY,
    key  varchar(64) NOT NULL UNIQUE,
    name varchar(120) NOT NULL DEFAULT ''
);

CREATE TABLE permissions (
    id   bigserial PRIMARY KEY,
    key  varchar(120) NOT NULL UNIQUE,
    name varchar(160) NOT NULL DEFAULT '',
    grp  varchar(64) NOT NULL DEFAULT ''
);

CREATE TABLE role_permissions (
    role_id       bigint NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    permission_id bigint NOT NULL REFERENCES permissions(id) ON DELETE CASCADE,
    PRIMARY KEY (role_id, permission_id)
);

CREATE TABLE user_roles (
    user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role_id bigint NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, role_id)
);

-- 后台刷新令牌：只存哈希，泄露数据库也无法冒用。
CREATE TABLE api_tokens (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind       varchar(16) NOT NULL DEFAULT 'refresh',
    token_hash char(64) NOT NULL UNIQUE,
    family     uuid NOT NULL DEFAULT gen_random_uuid(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    ua         varchar(255) NOT NULL DEFAULT '',
    ip         varchar(64) NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_api_tokens_user ON api_tokens (user_id);

-- 前台会话。
CREATE TABLE sessions (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash char(64) NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    ip         varchar(64) NOT NULL DEFAULT '',
    ua         varchar(255) NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_sessions_user ON sessions (user_id);

CREATE TABLE audit_logs (
    id          bigserial PRIMARY KEY,
    actor_id    bigint NOT NULL DEFAULT 0,
    action      varchar(120) NOT NULL,
    target_type varchar(64) NOT NULL DEFAULT '',
    target_id   varchar(64) NOT NULL DEFAULT '',
    ip          varchar(64) NOT NULL DEFAULT '',
    ua          varchar(255) NOT NULL DEFAULT '',
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_audit_created ON audit_logs (created_at DESC);
CREATE INDEX idx_audit_actor ON audit_logs (actor_id, created_at DESC);

-- 来源: 00004_ledger.sql
-- A2 core finance ownership.  The unified migration stream keeps the
-- application tables; all financial state is created here so a fresh install
-- and an upgraded install have the same ledger/wallet contract.

CREATE TABLE ledger_accounts (
    user_id       BIGINT NOT NULL,
    asset         VARCHAR(16) NOT NULL,
    balance_minor BIGINT NOT NULL DEFAULT 0 CHECK (balance_minor >= 0),
    version       BIGINT NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, asset)
);
CREATE INDEX idx_ledger_accounts_asset ON ledger_accounts (asset, balance_minor);

CREATE TABLE ledger_transactions (
    id            BIGSERIAL PRIMARY KEY,
    operation_key VARCHAR(191) NOT NULL UNIQUE,
    payload_hash  CHAR(64) NOT NULL,
    reason        VARCHAR(64) NOT NULL,
    ref_type      VARCHAR(32) NOT NULL DEFAULT '',
    ref_key       VARCHAR(191) NOT NULL DEFAULT '',
    actor_user_id BIGINT NOT NULL DEFAULT 0,
    metadata      JSONB NOT NULL DEFAULT '{}'::JSONB,
    ip            VARCHAR(64) NOT NULL DEFAULT '',
    ua            VARCHAR(255) NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_ledger_tx_reason_time ON ledger_transactions (reason, created_at DESC);
CREATE INDEX idx_ledger_tx_reference ON ledger_transactions (ref_type, ref_key);

CREATE TABLE ledger_entries (
    id                   BIGSERIAL PRIMARY KEY,
    transaction_id       BIGINT NOT NULL REFERENCES ledger_transactions(id) ON DELETE RESTRICT,
    line_no              SMALLINT NOT NULL,
    user_id              BIGINT NOT NULL,
    asset                VARCHAR(16) NOT NULL,
    entry_type           VARCHAR(32) NOT NULL,
    delta_minor          BIGINT NOT NULL CHECK (delta_minor <> 0),
    balance_after_minor  BIGINT NOT NULL CHECK (balance_after_minor >= 0),
    counterparty_user_id BIGINT,
    remark               VARCHAR(255) NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (transaction_id, line_no)
);
CREATE INDEX idx_ledger_entries_user_asset_time ON ledger_entries (user_id, asset, created_at, id);
CREATE INDEX idx_ledger_entries_tx ON ledger_entries (transaction_id);

CREATE TABLE financial_flows (
    id                    BIGSERIAL PRIMARY KEY,
    flow_number           VARCHAR(32) NOT NULL UNIQUE,
    operation_key         VARCHAR(191) NOT NULL UNIQUE,
    event_type            VARCHAR(64) NOT NULL,
    ref_type              VARCHAR(32) NOT NULL DEFAULT '',
    ref_key               VARCHAR(191) NOT NULL DEFAULT '',
    order_number          VARCHAR(32) NOT NULL DEFAULT '',
    withdrawal_number     VARCHAR(32) NOT NULL DEFAULT '',
    ledger_transaction_id BIGINT UNIQUE REFERENCES ledger_transactions(id) ON DELETE RESTRICT,
    metadata              JSONB NOT NULL DEFAULT '{}'::JSONB,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_flows_created ON financial_flows (created_at DESC);
CREATE INDEX idx_flows_event_time ON financial_flows (event_type, created_at DESC);
CREATE INDEX idx_flows_order ON financial_flows (order_number);

CREATE VIEW financial_flow_entries AS
SELECT
    e.id AS id,
    f.id AS flow_id,
    e.line_no AS line_no,
    e.user_id AS user_id,
    e.asset AS asset,
    CASE WHEN e.delta_minor > 0 THEN 'in' ELSE 'out' END AS direction,
    e.entry_type AS entry_type,
    e.delta_minor AS delta_minor,
    e.balance_after_minor AS balance_after_minor,
    e.counterparty_user_id AS counterparty_user_id,
    e.remark AS remark
FROM ledger_entries e
JOIN financial_flows f ON f.ledger_transaction_id = e.transaction_id;

CREATE TABLE commission_debts (
    user_id    BIGINT PRIMARY KEY,
    debt_minor BIGINT NOT NULL DEFAULT 0 CHECK (debt_minor >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Generic request registry used by wallet operations which have a resource
-- in addition to the immutable ledger transaction.
CREATE TABLE idempotency_keys (
    operation_key VARCHAR(191) PRIMARY KEY,
    payload_hash  CHAR(64) NOT NULL,
    resource_type VARCHAR(64) NOT NULL,
    resource_id   VARCHAR(191) NOT NULL DEFAULT '',
    result_json   JSONB NOT NULL DEFAULT '{}'::JSONB,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_idempotency_resource ON idempotency_keys (resource_type, resource_id);

CREATE TABLE user_bonus_coin_lots (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL,
    source_campaign_id BIGINT NOT NULL DEFAULT 0,
    source_op_key      VARCHAR(128) NOT NULL UNIQUE,
    initial_coins      BIGINT NOT NULL CHECK (initial_coins > 0),
    remaining_coins    BIGINT NOT NULL CHECK (remaining_coins >= 0),
    status             VARCHAR(16) NOT NULL DEFAULT 'active',
    expires_at         TIMESTAMPTZ NOT NULL,
    version            INT NOT NULL DEFAULT 1,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (status IN ('active', 'exhausted', 'expired'))
);
CREATE INDEX idx_bonus_lots_fifo
    ON user_bonus_coin_lots(user_id, expires_at ASC, id ASC)
    WHERE status = 'active' AND remaining_coins > 0;
CREATE INDEX idx_bonus_lots_expiry
    ON user_bonus_coin_lots (expires_at)
    WHERE status = 'active' AND remaining_coins > 0;

CREATE TABLE wallet_escrows (
    escrow_no       VARCHAR(64) PRIMARY KEY,
    operation_key   VARCHAR(191) NOT NULL UNIQUE,
    payer_id        BIGINT NOT NULL,
    receiver_id     BIGINT NOT NULL,
    amount_minor    BIGINT NOT NULL CHECK (amount_minor > 0),
    currency_type   VARCHAR(16) NOT NULL,
    biz_order_no    VARCHAR(191) NOT NULL DEFAULT '',
    status          VARCHAR(16) NOT NULL DEFAULT 'held',
    platform_fee_minor BIGINT NOT NULL DEFAULT 0 CHECK (platform_fee_minor >= 0),
    version         INT NOT NULL DEFAULT 1,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    settled_at      TIMESTAMPTZ,
    CHECK (payer_id > 0 AND receiver_id > 0 AND payer_id <> receiver_id),
    CHECK (currency_type IN ('cny_minor', 'coins_paid')),
    CHECK (status IN ('held', 'settled', 'refunded'))
);
CREATE INDEX idx_wallet_escrows_payer_status ON wallet_escrows (payer_id, status);
CREATE INDEX idx_wallet_escrows_receiver_status ON wallet_escrows (receiver_id, status);
CREATE INDEX idx_wallet_escrows_biz_order ON wallet_escrows (biz_order_no);

CREATE TABLE service_instances (
    id                 BIGSERIAL PRIMARY KEY,
    instance_no        VARCHAR(64) NOT NULL UNIQUE,
    user_id            BIGINT NOT NULL,
    product_type       VARCHAR(32) NOT NULL,
    product_id         BIGINT NOT NULL,
    sku_id             BIGINT NOT NULL DEFAULT 0,
    source_order_id    BIGINT NOT NULL,
    provisioner_id     VARCHAR(64) NOT NULL DEFAULT 'internal',
    status             VARCHAR(32) NOT NULL DEFAULT 'pending',
    billing_cycle      VARCHAR(32) NOT NULL DEFAULT 'once',
    auto_renew         BOOLEAN NOT NULL DEFAULT FALSE,
    renew_price_minor  BIGINT NOT NULL DEFAULT 0,
    activated_at       TIMESTAMPTZ,
    expires_at         TIMESTAMPTZ,
    suspended_at       TIMESTAMPTZ,
    terminated_at      TIMESTAMPTZ,
    metadata           JSONB NOT NULL DEFAULT '{}'::JSONB,
    version            INT NOT NULL DEFAULT 1,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_service_instances_expire ON service_instances(status, expires_at)
    WHERE status IN ('active', 'suspended');
CREATE UNIQUE INDEX uniq_service_instances_source_order
    ON service_instances (source_order_id, product_type, product_id)
    WHERE source_order_id > 0;
CREATE TRIGGER trg_service_instances_updated
    BEFORE UPDATE ON service_instances
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER trg_idempotency_keys_updated
    BEFORE UPDATE ON idempotency_keys
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_wallet_escrows_updated
    BEFORE UPDATE ON wallet_escrows
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 来源: 00005_orders_payments.sql
CREATE TABLE orders (
    id                     bigserial PRIMARY KEY,
    order_number           varchar(32) NOT NULL UNIQUE,
    request_key            varchar(191) UNIQUE,
    user_id                bigint NOT NULL DEFAULT 0,
    product_type           varchar(32) NOT NULL,
    product_id             bigint NOT NULL DEFAULT 0,
    amount_minor           bigint NOT NULL CHECK (amount_minor >= 0),
    currency               varchar(8) NOT NULL DEFAULT 'CNY',
    status                 varchar(16) NOT NULL DEFAULT 'pending', -- pending|paid|refunded|closed
    payment_method         varchar(32) NOT NULL DEFAULT '',
    gateway                varchar(32) NOT NULL DEFAULT '',
    payment_transaction_id varchar(128) NOT NULL DEFAULT '',
    note                   jsonb NOT NULL DEFAULT '{}'::jsonb,
    expires_at             timestamptz,
    paid_at                timestamptz,
    cancelled_at           timestamptz,
    refunded_at            timestamptz,
    delivered_at           timestamptz,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_orders_user_status_time ON orders (user_id, status, created_at DESC);
CREATE INDEX idx_orders_status_expires ON orders (status, expires_at) WHERE status = 'pending';
CREATE INDEX idx_orders_product ON orders (product_type, product_id);
CREATE INDEX idx_orders_created ON orders (created_at DESC);
CREATE TRIGGER trg_orders_updated BEFORE UPDATE ON orders
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE order_items (
    id              bigserial PRIMARY KEY,
    order_number    varchar(32) NOT NULL,
    product_id      bigint NOT NULL DEFAULT 0,
    product_title   varchar(255) NOT NULL DEFAULT '',
    quantity        int NOT NULL DEFAULT 1,
    unit_price_minor bigint NOT NULL DEFAULT 0,
    total_price_minor bigint NOT NULL DEFAULT 0,
    discount_minor  bigint NOT NULL DEFAULT 0,
    pay_price_minor bigint NOT NULL DEFAULT 0
);
CREATE INDEX idx_order_items_order ON order_items (order_number);

-- 每次拉起支付网关都记一条尝试，out_trade_no 唯一。
CREATE TABLE payment_attempts (
    id              bigserial PRIMARY KEY,
    order_id        bigint NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    gateway         varchar(32) NOT NULL,
    out_trade_no    varchar(32) NOT NULL UNIQUE,
    amount_minor    bigint NOT NULL,
    mode            varchar(16) NOT NULL DEFAULT '',
    status          varchar(16) NOT NULL DEFAULT 'created',
    provider_txn_id varchar(128) NOT NULL DEFAULT '',
    raw             jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_payment_attempts_order ON payment_attempts (order_id);

CREATE TABLE coupons (
    id             bigserial PRIMARY KEY,
    code           varchar(60) NOT NULL UNIQUE,
    type           varchar(16) NOT NULL DEFAULT 'fixed', -- fixed|percent
    value          bigint NOT NULL DEFAULT 0,            -- fixed: minor; percent: 0-100
    min_amount_minor bigint NOT NULL DEFAULT 0,
    max_discount_minor bigint NOT NULL DEFAULT 0,
    usage_limit    int NOT NULL DEFAULT 0,
    used_count     int NOT NULL DEFAULT 0,
    per_user_limit int NOT NULL DEFAULT 0,
    product_scope  jsonb NOT NULL DEFAULT '{}'::jsonb,
    status         varchar(16) NOT NULL DEFAULT 'active',
    expires_at     timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE coupon_usages (
    id           bigserial PRIMARY KEY,
    coupon_id    bigint NOT NULL,
    user_id      bigint NOT NULL,
    order_number varchar(32) NOT NULL UNIQUE,
    discount_minor bigint NOT NULL DEFAULT 0,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_coupon_usages_coupon_user ON coupon_usages (coupon_id, user_id);

-- 充值卡：卡密只存哈希。
CREATE TABLE charge_cards (
    id           bigserial PRIMARY KEY,
    card_no      varchar(60) NOT NULL DEFAULT '',
    password_hash char(64) NOT NULL UNIQUE,
    type         varchar(20) NOT NULL DEFAULT 'balance', -- balance|points|vip
    amount_minor bigint NOT NULL DEFAULT 0,
    points       bigint NOT NULL DEFAULT 0,
    vip_level    smallint NOT NULL DEFAULT 0,
    vip_days     int NOT NULL DEFAULT 0,
    status       varchar(16) NOT NULL DEFAULT 'active',
    used_by      bigint NOT NULL DEFAULT 0,
    used_at      timestamptz,
    expires_at   timestamptz,
    note         varchar(255) NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE invite_codes (
    id         bigserial PRIMARY KEY,
    code       varchar(32) NOT NULL UNIQUE,
    batch_id   varchar(32) NOT NULL DEFAULT '',
    remark     varchar(191) NOT NULL DEFAULT '',
    rewards    jsonb NOT NULL DEFAULT '{}'::jsonb,
    max_uses   int NOT NULL DEFAULT 1,
    used_count int NOT NULL DEFAULT 0,
    status     varchar(16) NOT NULL DEFAULT 'active',
    expires_at timestamptz,
    created_by bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE invite_usages (
    id      bigserial PRIMARY KEY,
    code_id bigint NOT NULL,
    user_id bigint NOT NULL,
    used_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (code_id, user_id)
);

-- 退款记录：本地冲正与网关退款状态分开记录。
CREATE TABLE refunds (
    id                 bigserial PRIMARY KEY,
    order_number       varchar(32) NOT NULL,
    amount_minor       bigint NOT NULL,
    reason             varchar(255) NOT NULL DEFAULT '',
    operator_id        bigint NOT NULL DEFAULT 0,
    provider_refund_id varchar(128) NOT NULL DEFAULT '',
    status             varchar(16) NOT NULL DEFAULT 'done',
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_refunds_order ON refunds (order_number);

-- 内容购买权益：订单支付成功后写入，退款收回。访问态优先读此表。
CREATE TABLE entitlements (
    id           bigserial PRIMARY KEY,
    user_id      bigint NOT NULL,
    product_type varchar(32) NOT NULL,
    product_id   bigint NOT NULL,
    order_number varchar(32) NOT NULL,
    granted_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz,
    UNIQUE (user_id, product_type, product_id, order_number)
);
CREATE INDEX idx_entitlements_lookup ON entitlements (user_id, product_type, product_id) WHERE revoked_at IS NULL;

-- 来源: 00006_content.sql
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

CREATE TABLE tags (
    id   bigserial PRIMARY KEY,
    name varchar(80) NOT NULL,
    slug varchar(120) NOT NULL UNIQUE
);

-- 文章与资源共用一张表；资源 = kind='resource' 且有 content_pay.pay_type='download'。
-- 搜索/列表/评论/分类关联只处理一张表，避免 UNION 与关联重复。
CREATE TABLE articles (
    id                    bigserial PRIMARY KEY,
    author_id             bigint NOT NULL DEFAULT 0,
    category_id           bigint NOT NULL DEFAULT 0,
    kind                  varchar(16) NOT NULL DEFAULT 'article', -- article | resource
    title                 varchar(255) NOT NULL,
    slug                  varchar(200) NOT NULL UNIQUE,
    excerpt               text NOT NULL DEFAULT '',
    content               text NOT NULL DEFAULT '',
    cover_attachment      bigint NOT NULL DEFAULT 0,
    status                varchar(16) NOT NULL DEFAULT 'draft', -- draft | published | private
    published_at          timestamptz,
    view_count            bigint NOT NULL DEFAULT 0,
    download_count        bigint NOT NULL DEFAULT 0,
    sales_count           bigint NOT NULL DEFAULT 0,
    comment_count         bigint NOT NULL DEFAULT 0,
    allow_comments        boolean NOT NULL DEFAULT true,
    seo_title             varchar(191) NOT NULL DEFAULT '',
    seo_description       varchar(500) NOT NULL DEFAULT '',
    seo_keywords          varchar(500) NOT NULL DEFAULT '',
    search_tsv            tsvector GENERATED ALWAYS AS (
                              to_tsvector('simple', coalesce(title, '') || ' ' || coalesce(excerpt, '') || ' ' || coalesce(content, ''))
                          ) STORED,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    deleted_at            timestamptz
);
CREATE INDEX idx_articles_kind_status_time ON articles (kind, status, published_at DESC NULLS LAST);
CREATE INDEX idx_articles_category ON articles (category_id);
CREATE INDEX idx_articles_author ON articles (author_id);
CREATE INDEX idx_articles_search ON articles USING gin (search_tsv);
CREATE TRIGGER trg_articles_updated BEFORE UPDATE ON articles
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE article_tags (
    article_id bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    tag_id     bigint NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (article_id, tag_id)
);

CREATE TABLE comments (
    id          bigserial PRIMARY KEY,
    article_id  bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    user_id     bigint NOT NULL DEFAULT 0,
    parent_id   bigint NOT NULL DEFAULT 0,
    guest_name  varchar(80) NOT NULL DEFAULT '',
    content     text NOT NULL,
    status      varchar(16) NOT NULL DEFAULT 'pending', -- pending | approved | rejected
    ip          varchar(64) NOT NULL DEFAULT '',
    ua          varchar(255) NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    approved_at timestamptz
);
CREATE INDEX idx_comments_article_status ON comments (article_id, status, created_at DESC);
CREATE INDEX idx_comments_user ON comments (user_id);

CREATE TABLE pages (
    id             bigserial PRIMARY KEY,
    slug           varchar(160) NOT NULL UNIQUE,
    title          varchar(255) NOT NULL,
    content        text NOT NULL DEFAULT '',
    status         varchar(16) NOT NULL DEFAULT 'published',
    seo_title      varchar(191) NOT NULL DEFAULT '',
    seo_description varchar(500) NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE follows (
    follower_id  bigint NOT NULL,
    following_id bigint NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (follower_id, following_id)
);
CREATE INDEX idx_follows_following ON follows (following_id);

CREATE TABLE signin_logs (
    id          bigserial PRIMARY KEY,
    user_id     bigint NOT NULL,
    signin_date date NOT NULL,
    streak      int NOT NULL DEFAULT 1,
    reward      int NOT NULL DEFAULT 0,
    UNIQUE (user_id, signin_date)
);

-- 来源: 00007_content_pay_download.sql
-- 付费与资源特性：与 articles 1:1。
-- 金额虚构列原则：一律存 minor（分/积分），对外由 API 格式化。
CREATE TABLE content_pay (
    article_id                   bigint PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
    pay_type                     varchar(16) NOT NULL DEFAULT 'no',      -- no|reading|download|gallery|video|vip
    pay_modo                     varchar(8) NOT NULL DEFAULT 'cash',     -- cash|points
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
    download_limit_over_price_minor bigint NOT NULL DEFAULT 0 CHECK (download_limit_over_price_minor >= 0),
    coupon_enabled               boolean NOT NULL DEFAULT false,
    coupon_desc                  varchar(500) NOT NULL DEFAULT '',
    rebate_discount_minor        bigint NOT NULL DEFAULT 0 CHECK (rebate_discount_minor >= 0),
    video                        jsonb NOT NULL DEFAULT '{}'::jsonb,
    attributes                   jsonb NOT NULL DEFAULT '[]'::jsonb,
    gallery                      jsonb NOT NULL DEFAULT '[]'::jsonb,
    extra                        jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at                   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_content_pay_type ON content_pay (pay_type, pay_modo);
CREATE INDEX idx_content_pay_price ON content_pay (price_minor);

-- 下载行：一条内容可以有多个下载地址/附件。
CREATE TABLE content_downloads (
    id               bigserial PRIMARY KEY,
    article_id       bigint NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    sort             int NOT NULL DEFAULT 0,
    label            varchar(191) NOT NULL DEFAULT '',
    type             varchar(16) NOT NULL DEFAULT 'direct', -- direct|net_disk|external|protected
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

-- 私有附件：文件本体在私有存储中，绝不暴露公网直链。
CREATE TABLE private_assets (
    id             bigserial PRIMARY KEY,
    asset_key      char(48) NOT NULL UNIQUE,
    owner_id       bigint NOT NULL DEFAULT 0,
    article_id     bigint NOT NULL DEFAULT 0,
    storage_driver varchar(16) NOT NULL DEFAULT 'local',
    storage_key    varchar(255) NOT NULL DEFAULT '',
    file_name      varchar(255) NOT NULL DEFAULT '',
    mime           varchar(120) NOT NULL DEFAULT '',
    size_bytes     bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_private_assets_owner ON private_assets (owner_id);
CREATE INDEX idx_private_assets_article ON private_assets (article_id);

-- 下载令牌：token 即主键；访客绑定 ip/ua 指纹。
CREATE TABLE download_tokens (
    token        char(48) PRIMARY KEY,
    user_id      bigint NOT NULL DEFAULT 0,
    article_id   bigint NOT NULL,
    download_id  bigint NOT NULL DEFAULT 0,
    asset_key    char(48) NOT NULL DEFAULT '',
    source_index int NOT NULL DEFAULT 0,
    cost         bigint NOT NULL DEFAULT 0,
    ip_bind      char(64),
    ua_hash      char(40),
    used_count   int NOT NULL DEFAULT 0,
    max_uses     int NOT NULL DEFAULT 1,
    expires_at   timestamptz NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_download_tokens_expires ON download_tokens (expires_at);
CREATE INDEX idx_download_tokens_user ON download_tokens (user_id);
CREATE INDEX idx_download_tokens_article ON download_tokens (article_id);

-- 会员套餐与用户会员。
CREATE TABLE membership_plans (
    id                   bigserial PRIMARY KEY,
    level                smallint NOT NULL CHECK (level IN (1, 2)),
    name                 varchar(80) NOT NULL,
    price_minor          bigint NOT NULL CHECK (price_minor >= 0),
    original_price_minor bigint NOT NULL DEFAULT 0 CHECK (original_price_minor >= 0),
    duration_days        int NOT NULL DEFAULT 0 CHECK (duration_days >= 0),
    permanent            boolean NOT NULL DEFAULT false,
    tag                  varchar(80) NOT NULL DEFAULT '',
    tag_class            varchar(40) NOT NULL DEFAULT '',
    equity_html          text NOT NULL DEFAULT '',
    icon                 varchar(255) NOT NULL DEFAULT '',
    sort                 int NOT NULL DEFAULT 0,
    status               varchar(16) NOT NULL DEFAULT 'active',
    created_at           timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE user_memberships (
    user_id          bigint PRIMARY KEY,
    level            smallint NOT NULL DEFAULT 0,
    started_at       timestamptz,
    expires_at       timestamptz,
    base_level       smallint NOT NULL DEFAULT 0,
    base_expires_at  timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_user_memberships_expires ON user_memberships (expires_at) WHERE level > 0;

CREATE TABLE membership_events (
    id            bigserial PRIMARY KEY,
    event_uuid    uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    batch_uuid    uuid,
    user_id       bigint NOT NULL,
    actor_id      bigint NOT NULL DEFAULT 0,
    operation     varchar(32) NOT NULL,
    source        varchar(20) NOT NULL DEFAULT 'admin',
    reason        varchar(255) NOT NULL DEFAULT '',
    request_json  jsonb NOT NULL DEFAULT '{}'::jsonb,
    before_json   jsonb NOT NULL DEFAULT '{}'::jsonb,
    after_json    jsonb NOT NULL DEFAULT '{}'::jsonb,
    status        varchar(16) NOT NULL DEFAULT 'pending',
    error         varchar(255) NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    completed_at  timestamptz
);
CREATE INDEX idx_membership_events_user ON membership_events (user_id, created_at DESC);

-- 来源: 00009_affiliate_revenue_withdraw.sql
CREATE TABLE affiliate_relations (
    id               bigserial PRIMARY KEY,
    referral_code    varchar(32) NOT NULL,
    promoter_id      bigint NOT NULL,
    invitee_id       bigint UNIQUE,
    first_touch_at   timestamptz NOT NULL DEFAULT now(),
    bound_at         timestamptz,
    status           varchar(20) NOT NULL DEFAULT 'captured', -- captured|bound|disabled
    reward_status    varchar(20) NOT NULL DEFAULT 'skipped',  -- skipped|pending|rewarded
    rewarded_at      timestamptz,
    registration_ip  varchar(64) NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_affiliate_promoter ON affiliate_relations (promoter_id);
CREATE INDEX idx_affiliate_code ON affiliate_relations (referral_code);

-- 佣金即时入账：本表是明细账与退款溯源，池子余额在账本 commission 资产里。
CREATE TABLE commissions (
    id                    bigserial PRIMARY KEY,
    promoter_id           bigint NOT NULL,
    source_user_id        bigint NOT NULL DEFAULT 0,
    order_number          varchar(64) NOT NULL,
    order_type            varchar(32) NOT NULL,
    eligible_base_minor   bigint NOT NULL DEFAULT 0,
    ratio_bp              int NOT NULL DEFAULT 0 CHECK (ratio_bp BETWEEN 0 AND 10000),
    original_amount_minor bigint NOT NULL DEFAULT 0,
    adjustment_total_minor bigint NOT NULL DEFAULT 0,
    status                varchar(16) NOT NULL DEFAULT 'credited', -- credited|cancelled
    idempotency_key       varchar(128) NOT NULL UNIQUE,
    cancel_operation_key  varchar(191) UNIQUE,
    cancel_payload_hash   char(64),
    note                  text NOT NULL DEFAULT '',
    created_at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_commissions_promoter_status ON commissions (promoter_id, status);
CREATE INDEX idx_commissions_order ON commissions (order_number, order_type);

CREATE TABLE commission_adjustments (
    id          bigserial PRIMARY KEY,
    ledger_id   bigint NOT NULL,
    promoter_id bigint NOT NULL,
    amount_minor bigint NOT NULL,
    reason      varchar(32) NOT NULL,
    source_key  varchar(128) NOT NULL UNIQUE,
    operator_id bigint NOT NULL DEFAULT 0,
    note        text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 作者收益。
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
    status                varchar(16) NOT NULL DEFAULT 'pending', -- pending|settled|reversed
    reversal_amount_minor bigint NOT NULL DEFAULT 0,
    audit                 jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at            timestamptz NOT NULL DEFAULT now(),
    settled_at            timestamptz,
    reversed_at           timestamptz,
    UNIQUE (author_id, order_number)
);
CREATE INDEX idx_revenues_status ON revenues (status, created_at);
CREATE INDEX idx_revenues_author ON revenues (author_id, status);

CREATE TABLE payout_accounts (
    id           bigserial PRIMARY KEY,
    user_id      bigint NOT NULL,
    channel      varchar(20) NOT NULL, -- alipay|wechat|bank
    account_name varchar(120) NOT NULL DEFAULT '',
    account_no_encrypted text NOT NULL DEFAULT '',
    account_hash char(64) NOT NULL DEFAULT '',
    status       varchar(16) NOT NULL DEFAULT 'active',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, channel)
);

CREATE TABLE withdrawals (
    id                    bigserial PRIMARY KEY,
    withdrawal_number     varchar(32) NOT NULL UNIQUE,
    user_id               bigint NOT NULL,
    source                varchar(16) NOT NULL DEFAULT 'balance', -- balance|commission
    gross_minor           bigint NOT NULL CHECK (gross_minor > 0),
    fee_minor             bigint NOT NULL DEFAULT 0,
    net_minor             bigint NOT NULL CHECK (net_minor > 0),
    method                varchar(32) NOT NULL DEFAULT '',
    account_info          jsonb NOT NULL DEFAULT '{}'::jsonb,
    status                varchar(16) NOT NULL DEFAULT 'pending', -- pending|processing|completed|rejected
    operation_key         varchar(191) UNIQUE,
    status_operations     jsonb NOT NULL DEFAULT '{}'::jsonb,
    ledger_transaction_id bigint UNIQUE,
    note                  text NOT NULL DEFAULT '',
    created_at            timestamptz NOT NULL DEFAULT now(),
    processed_at          timestamptz
);
CREATE INDEX idx_withdrawals_user_source_time ON withdrawals (user_id, source, created_at DESC);
CREATE INDEX idx_withdrawals_status ON withdrawals (status, created_at);

-- 推广码：每个用户一个，可停用。
CREATE TABLE referral_codes (
    user_id    bigint PRIMARY KEY,
    code       varchar(32) NOT NULL UNIQUE,
    status     varchar(16) NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT now()
);

-- 来源: 00011_support.sql
CREATE TABLE tickets (
    id                    bigserial PRIMARY KEY,
    ticket_number         varchar(32) NOT NULL UNIQUE,
    user_id               bigint NOT NULL,
    title                 varchar(200) NOT NULL,
    ticket_type_id        bigint NOT NULL DEFAULT 0,
    content               text NOT NULL,
    status                varchar(24) NOT NULL DEFAULT 'pending',
    order_number          varchar(32) NOT NULL DEFAULT '',
    attachment            jsonb NOT NULL DEFAULT '[]'::jsonb,
    admin_id              bigint NOT NULL DEFAULT 0,
    last_reply_admin_id   bigint NOT NULL DEFAULT 0,
    urge_count            int NOT NULL DEFAULT 0,
    last_urge_at          timestamptz,
    last_reply_at         timestamptz,
    post_time             timestamptz NOT NULL DEFAULT now(),
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_tickets_user ON tickets (user_id, created_at DESC);
CREATE INDEX idx_tickets_status ON tickets (status, created_at DESC);

CREATE TABLE ticket_replies (
    id             bigserial PRIMARY KEY,
    ticket_id      bigint NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    author_type    varchar(16) NOT NULL DEFAULT 'user', -- user|admin|system
    author_id      bigint NOT NULL DEFAULT 0,
    content        text NOT NULL,
    attachment     jsonb NOT NULL DEFAULT '[]'::jsonb,
    quote_reply_id bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_ticket_replies_ticket ON ticket_replies (ticket_id, created_at);

CREATE TABLE ticket_notes (
    id         bigserial PRIMARY KEY,
    ticket_id  bigint NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    admin_id   bigint NOT NULL DEFAULT 0,
    content    text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ticket_types (
    id          bigserial PRIMARY KEY,
    name        varchar(120) NOT NULL,
    description text NOT NULL DEFAULT '',
    admin_ids   jsonb NOT NULL DEFAULT '[]'::jsonb,
    sort_order  int NOT NULL DEFAULT 0,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ticket_statuses (
    id         bigserial PRIMARY KEY,
    status_key varchar(24) NOT NULL UNIQUE,
    name       varchar(60) NOT NULL,
    color      varchar(20) NOT NULL DEFAULT '#6b7280',
    is_closed  boolean NOT NULL DEFAULT false,
    is_default boolean NOT NULL DEFAULT false,
    sort_order int NOT NULL DEFAULT 0
);

CREATE TABLE ticket_prereplies (
    id         bigserial PRIMARY KEY,
    content    text NOT NULL,
    sort_order int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE reports (
    id          bigserial PRIMARY KEY,
    reporter_id bigint NOT NULL,
    target_type varchar(20) NOT NULL, -- article|comment|user
    target_id   bigint NOT NULL,
    category    varchar(40) NOT NULL DEFAULT '',
    reason      text NOT NULL,
    status      varchar(16) NOT NULL DEFAULT 'pending', -- pending|processing|resolved|rejected
    notes_json  jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_reports_status ON reports (status, created_at DESC);
CREATE INDEX idx_reports_target ON reports (target_type, target_id);

CREATE TABLE user_restrictions (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL,
    type       varchar(20) NOT NULL DEFAULT 'warn', -- warn|mute|suspend|ban
    reason     text NOT NULL,
    scope      varchar(20) NOT NULL DEFAULT 'global',
    created_by bigint NOT NULL DEFAULT 0,
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_restrictions_user ON user_restrictions (user_id, expires_at);

CREATE TABLE identity_applications (
    id                   bigserial PRIMARY KEY,
    application_uuid     uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    client_request_id    uuid,
    request_payload_hash char(64) NOT NULL DEFAULT '',
    user_id              bigint NOT NULL,
    type                 varchar(20) NOT NULL DEFAULT 'general',
    channel              varchar(20) NOT NULL DEFAULT 'manual',
    status               varchar(20) NOT NULL DEFAULT 'manual_pending',
    public_name          varchar(64) NOT NULL DEFAULT '',
    manual_reason        text NOT NULL DEFAULT '',
    review_note          text NOT NULL DEFAULT '',
    reviewer_id          bigint NOT NULL DEFAULT 0,
    evidence_ids         jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at           timestamptz NOT NULL DEFAULT now(),
    completed_at         timestamptz,
    updated_at           timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, client_request_id)
);
CREATE INDEX idx_identity_status ON identity_applications (status, created_at);

CREATE TABLE identity_events (
    id             bigserial PRIMARY KEY,
    application_id bigint NOT NULL REFERENCES identity_applications(id) ON DELETE CASCADE,
    event_uuid     uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    source         varchar(20) NOT NULL DEFAULT 'admin',
    event_type     varchar(64) NOT NULL,
    dedupe_key     char(64) UNIQUE,
    from_status    varchar(20) NOT NULL DEFAULT '',
    to_status      varchar(20) NOT NULL DEFAULT '',
    result_code    varchar(40) NOT NULL DEFAULT '',
    summary_json   jsonb NOT NULL DEFAULT '{}'::jsonb,
    actor_user_id  bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now()
);

-- 内置工单字典（幂等）。
INSERT INTO ticket_statuses (status_key, name, color, is_closed, is_default, sort_order) VALUES
    ('pending', '待接单', '#f59e0b', false, true, 10),
    ('handling', '处理中', '#3b82f6', false, false, 20),
    ('user_replied', '待回复', '#8b5cf6', false, false, 30),
    ('admin_replied', '已回复', '#10b981', false, false, 40),
    ('closed', '已关闭', '#6b7280', true, false, 50)
ON CONFLICT (status_key) DO NOTHING;

INSERT INTO ticket_types (name, description, sort_order) VALUES
    ('技术支持', '功能异常与使用问题', 10),
    ('账号问题', '登录、封禁与资料问题', 20),
    ('财务问题', '订单、退款与提现', 30),
    ('产品建议', '功能建议与反馈', 40),
    ('其他', '其他问题', 50);

-- 来源: 00012_notifications_media.sql
-- 通知收件箱。
CREATE TABLE notifications (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL DEFAULT 0,
    type       varchar(64) NOT NULL,
    title      varchar(191) NOT NULL,
    body       text NOT NULL DEFAULT '',
    target_url text NOT NULL DEFAULT '',
    is_read    boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    read_at    timestamptz
);
CREATE INDEX idx_notifications_user_time ON notifications (user_id, created_at DESC);
CREATE INDEX idx_notifications_user_read ON notifications (user_id, is_read);

-- 媒体附件（公开与私有统一登记；visibility=private 的文件只走令牌下载）。
CREATE TABLE media_attachments (
    id             bigserial PRIMARY KEY,
    owner_id       bigint NOT NULL DEFAULT 0,
    storage_driver varchar(16) NOT NULL DEFAULT 'local',
    storage_key    varchar(255) NOT NULL DEFAULT '',
    file_name      varchar(255) NOT NULL DEFAULT '',
    mime           varchar(120) NOT NULL DEFAULT '',
    size_bytes     bigint NOT NULL DEFAULT 0,
    width          int NOT NULL DEFAULT 0,
    height         int NOT NULL DEFAULT 0,
    visibility     varchar(16) NOT NULL DEFAULT 'public',
    status         varchar(16) NOT NULL DEFAULT 'ready',
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_media_owner ON media_attachments (owner_id, created_at DESC);
CREATE INDEX idx_media_visibility ON media_attachments (visibility, status);

-- 来源: 00013_seed_rbac.sql
-- 内置角色
INSERT INTO roles (key, name) VALUES
    ('admin', '管理员'),
    ('editor', '编辑'),
    ('user', '普通用户')
ON CONFLICT (key) DO NOTHING;

-- 后台权限点。前缀决定分组：orders/revenues/withdrawals/... 按业务域。
INSERT INTO permissions (key, name, grp) VALUES
    ('dashboard.view', '查看仪表盘', 'dashboard'),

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

    ('users.view', '查看用户', 'users'),
    ('users.edit', '编辑用户', 'users'),
    ('users.restrict', '限制/封禁用户', 'users'),
    ('users.identity', '审核实名认证', 'users'),

    ('orders.view', '查看订单', 'orders'),
    ('orders.refund', '订单退款', 'orders'),
    ('payments.view', '查看支付记录', 'orders'),
    ('coupons.manage', '管理优惠券', 'orders'),
    ('charge_cards.manage', '管理充值卡', 'orders'),
    ('invite_codes.manage', '管理邀请码', 'orders'),

    ('ledger.view', '查看账本流水', 'finance'),
    ('assets.adjust', '调整用户资产', 'finance'),
    ('membership.manage', '管理会员套餐', 'finance'),
    ('revenues.view', '查看作者收益', 'finance'),
    ('revenues.settle', '结算作者收益', 'finance'),
    ('commissions.view', '查看佣金', 'finance'),
    ('withdrawals.view', '查看提现', 'finance'),
    ('withdrawals.process', '处理提现', 'finance'),

    ('tickets.view', '查看工单', 'support'),
    ('tickets.reply', '回复工单', 'support'),
    ('reports.manage', '处理举报', 'support'),
    ('notifications.broadcast', '发送通知', 'support'),

    ('settings.view', '查看设置', 'system'),
    ('settings.edit', '修改设置', 'system'),
    ('permissions.manage', '管理权限', 'system'),
    ('audit.view', '查看审计日志', 'system'),
    ('tools.backup', '设置备份', 'system')
ON CONFLICT (key) DO NOTHING;

-- 管理员拥有全部权限
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p WHERE r.key = 'admin'
ON CONFLICT DO NOTHING;

-- 编辑：内容与会话相关
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key IN ('dashboard.view','articles.view','articles.edit','articles.publish',
                 'categories.manage','comments.manage','media.upload','resources.view',
                 'resources.edit','orders.view','tickets.view','tickets.reply')
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00014_license.sql
-- 授权状态机：与 installs 分开存放，因为一次安装可以换绑/续期多次。
-- 数据库只存“最近一次有效快照”，真正的判定材料在 $JIO_DATA_DIR/license/state.json
-- （HMAC 签名），这样即使有人改库也不能伪造授权。
CREATE TABLE license_states (
    id            bigserial PRIMARY KEY,
    license_key   varchar(255) NOT NULL DEFAULT '',
    domain        varchar(255) NOT NULL DEFAULT '',
    product_code  varchar(64) NOT NULL DEFAULT '',
    status        int NOT NULL DEFAULT 0,
    status_text   varchar(16) NOT NULL DEFAULT 'unlicensed',
    expire_at     timestamptz,
    grace_days    int NOT NULL DEFAULT 7,
    last_ok_at    timestamptz,
    last_error    varchar(500) NOT NULL DEFAULT '',
    last_error_at timestamptz,
    raw           jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_license_states_created ON license_states (created_at DESC);

-- 授权事件流水：激活、心跳、失败、换绑、吊销，全部留痕便于售后排查。
CREATE TABLE license_events (
    id          bigserial PRIMARY KEY,
    event_type  varchar(32) NOT NULL, -- activate|heartbeat|heartbeat_fail|rebind|deactivate
    status      varchar(16) NOT NULL DEFAULT '',
    message     varchar(500) NOT NULL DEFAULT '',
    actor_id    bigint NOT NULL DEFAULT 0,
    ip          varchar(64) NOT NULL DEFAULT '',
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_license_events_time ON license_events (created_at DESC);

-- 来源: 00015_backups.sql
-- 备份记录：文件本体在数据卷里，这里只存元信息供后台列示与删除校验。
CREATE TABLE backups (
    id           bigserial PRIMARY KEY,
    file_name    varchar(255) NOT NULL,
    path         varchar(500) NOT NULL DEFAULT '',
    size_bytes   bigint NOT NULL DEFAULT 0,
    sha256       char(64) NOT NULL DEFAULT '',
    version      varchar(32) NOT NULL DEFAULT '',
    schema_ver   bigint NOT NULL DEFAULT 0,
    trigger_type varchar(16) NOT NULL DEFAULT 'manual', -- manual|schedule|upgrade
    status       varchar(16) NOT NULL DEFAULT 'completed',
    manifest     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_backups_created ON backups (created_at DESC);

-- 来源: 00016_drop_license.sql
-- 授权功能已移除（项目改为 MIT 许可，不再校验商业授权）。
-- 保留 installs 表本身用于记录安装与版本，只去掉授权码列。
DROP TABLE IF EXISTS license_events;
DROP TABLE IF EXISTS license_states;
ALTER TABLE installs DROP COLUMN IF EXISTS license_key;
ALTER TABLE installs DROP COLUMN IF EXISTS license_payload;
ALTER TABLE installs DROP COLUMN IF EXISTS checked_at;

-- 来源: 00017_levels_badges.sql
-- 中文站搜索需要子串匹配；articles 已用 tsvector 处理英文/数字。
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 用户等级：经验值、等级与勋章检查节流。
CREATE TABLE user_levels (
    user_id          bigint PRIMARY KEY,
    exp              bigint NOT NULL DEFAULT 0 CHECK (exp >= 0),
    level            smallint NOT NULL DEFAULT 1 CHECK (level >= 1),
    badge_checked_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_user_levels_level ON user_levels (level DESC, exp DESC);

-- 经验流水：ref_key 唯一，作为奖励发放的幂等主键。
CREATE TABLE user_exp_events (
    id            bigserial PRIMARY KEY,
    user_id       bigint NOT NULL,
    delta_exp     int NOT NULL DEFAULT 0,
    delta_points  bigint NOT NULL DEFAULT 0,
    reason        varchar(64) NOT NULL,
    ref_type      varchar(32) NOT NULL DEFAULT '',
    ref_id        bigint NOT NULL DEFAULT 0,
    ref_key       varchar(191) NOT NULL UNIQUE,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_user_exp_events_user_time ON user_exp_events (user_id, created_at DESC);

-- 勋章：metric 决定统计口径，threshold 决定授予阈值。
CREATE TABLE badges (
    id          bigserial PRIMARY KEY,
    key         varchar(64) NOT NULL UNIQUE,
    name        varchar(120) NOT NULL,
    description text NOT NULL DEFAULT '',
    icon        varchar(120) NOT NULL DEFAULT '',
    metric      varchar(32) NOT NULL DEFAULT 'manual', -- topics|replies|likes_received|adopted|favorites_received|manual
    threshold   int NOT NULL DEFAULT 0,
    sort        int NOT NULL DEFAULT 0,
    enabled     boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_badges_updated BEFORE UPDATE ON badges
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE user_badges (
    user_id    bigint NOT NULL,
    badge_id   bigint NOT NULL REFERENCES badges(id) ON DELETE CASCADE,
    source     varchar(20) NOT NULL DEFAULT 'auto', -- auto|manual
    awarded_by bigint NOT NULL DEFAULT 0,
    awarded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, badge_id)
);
CREATE INDEX idx_user_badges_badge ON user_badges (badge_id);

-- 默认勋章（幂等：按 key 判重）。
INSERT INTO badges (key, name, description, icon, metric, threshold, sort) VALUES
    ('first_topic',  '初来乍到', '发布第一个主题',       'fa-comment',   'topics',             1, 10),
    ('topics_10',    '活跃作者', '累计发布 10 个主题',   'fa-pen',       'topics',            10, 20),
    ('replies_50',   '热心助人', '累计回复 50 次',       'fa-reply',     'replies',           50, 30),
    ('likes_100',    '广受认可', '回复累计获得 100 个赞', 'fa-thumbs-up', 'likes_received',   100, 40),
    ('adopted_5',    '最佳答案', '回答被采纳 5 次',       'fa-check',     'adopted',            5, 50)
ON CONFLICT (key) DO NOTHING;

-- 后台权限点。
INSERT INTO permissions (key, name, grp) VALUES
    ('levels.view',   '查看用户等级', 'users'),
    ('levels.manage', '管理用户等级', 'users'),
    ('badges.manage', '管理勋章',     'users')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin' AND p.key IN ('levels.view','levels.manage','badges.manage')
ON CONFLICT DO NOTHING;

-- 来源: 00110_forum_plates.sql
-- 分区：版块的上级分组（旧版 jio_forum_plate_cat）。
CREATE TABLE forum_categories (
    id          bigserial PRIMARY KEY,
    name        varchar(120) NOT NULL,
    slug        varchar(160) NOT NULL UNIQUE,
    description text NOT NULL DEFAULT '',
    sort        int NOT NULL DEFAULT 0,
    status      varchar(16) NOT NULL DEFAULT 'published', -- published|hidden
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_forum_categories_updated BEFORE UPDATE ON forum_categories
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 版块：查看/发帖策略、关注门槛、计数器。
CREATE TABLE forum_plates (
    id                 bigserial PRIMARY KEY,
    category_id        bigint NOT NULL DEFAULT 0,
    owner_id           bigint NOT NULL DEFAULT 0,
    name               varchar(120) NOT NULL,
    slug               varchar(160) NOT NULL UNIQUE,
    description        text NOT NULL DEFAULT '',
    cover_attachment   bigint NOT NULL DEFAULT 0,
    sort               int NOT NULL DEFAULT 0,
    status             varchar(16) NOT NULL DEFAULT 'published', -- draft|published|hidden|archived
    view_policy        varchar(20) NOT NULL DEFAULT 'all'
                       CHECK (view_policy IN ('all','login','vip','levels','subscription','follow','pay')),
    view_min_vip       smallint NOT NULL DEFAULT 0 CHECK (view_min_vip BETWEEN 0 AND 2),
    view_min_level     smallint NOT NULL DEFAULT 0 CHECK (view_min_level >= 0),
    view_plan_id       bigint NOT NULL DEFAULT 0,
    view_price_minor   bigint NOT NULL DEFAULT 0 CHECK (view_price_minor >= 0),
    post_policy        varchar(20) NOT NULL DEFAULT 'login'
                       CHECK (post_policy IN ('all','login','vip','levels','subscription','follow')),
    post_min_vip       smallint NOT NULL DEFAULT 0 CHECK (post_min_vip BETWEEN 0 AND 2),
    post_min_level     smallint NOT NULL DEFAULT 0 CHECK (post_min_level >= 0),
    post_plan_id       bigint NOT NULL DEFAULT 0,
    follow_mode        varchar(16) NOT NULL DEFAULT 'free' CHECK (follow_mode IN ('free','points','pay')),
    follow_price_minor bigint NOT NULL DEFAULT 0 CHECK (follow_price_minor >= 0),
    follow_points      bigint NOT NULL DEFAULT 0 CHECK (follow_points >= 0),
    allow_guest_read   boolean NOT NULL DEFAULT true,
    is_featured        boolean NOT NULL DEFAULT false,
    topic_count        int NOT NULL DEFAULT 0,
    follower_count     int NOT NULL DEFAULT 0,
    last_topic_id      bigint NOT NULL DEFAULT 0,
    last_topic_at      timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_forum_plates_category ON forum_plates (category_id, sort);
CREATE INDEX idx_forum_plates_status ON forum_plates (status, sort);
CREATE TRIGGER trg_forum_plates_updated BEFORE UPDATE ON forum_plates
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE forum_plate_moderators (
    plate_id   bigint NOT NULL REFERENCES forum_plates(id) ON DELETE CASCADE,
    user_id    bigint NOT NULL,
    granted_by bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plate_id, user_id)
);
CREATE INDEX idx_forum_plate_mods_user ON forum_plate_moderators (user_id);

CREATE TABLE forum_plate_follows (
    plate_id     bigint NOT NULL REFERENCES forum_plates(id) ON DELETE CASCADE,
    user_id      bigint NOT NULL,
    source       varchar(16) NOT NULL DEFAULT 'free', -- free|points|pay
    order_number varchar(32) NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plate_id, user_id)
);
CREATE INDEX idx_forum_plate_follows_user ON forum_plate_follows (user_id);

-- 付费关注/加入权益：与 entitlements 双写，退款按 order_number 撤销。
CREATE TABLE forum_plate_entitlements (
    plate_id     bigint NOT NULL REFERENCES forum_plates(id) ON DELETE CASCADE,
    user_id      bigint NOT NULL,
    order_number varchar(32) NOT NULL DEFAULT '',
    granted_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz,
    PRIMARY KEY (plate_id, user_id)
);
CREATE INDEX idx_forum_plate_ent_order ON forum_plate_entitlements (order_number);

CREATE TABLE forum_moderator_applications (
    id           bigserial PRIMARY KEY,
    plate_id     bigint NOT NULL REFERENCES forum_plates(id) ON DELETE CASCADE,
    user_id      bigint NOT NULL,
    reason       text NOT NULL DEFAULT '',
    status       varchar(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected')),
    processed_by bigint NOT NULL DEFAULT 0,
    processed_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_forum_apps_plate ON forum_moderator_applications (plate_id, status);
CREATE INDEX idx_forum_apps_user ON forum_moderator_applications (user_id, status);

-- 来源: 00111_forum_topics.sql
CREATE TABLE forum_topics (
    id                bigserial PRIMARY KEY,
    plate_id          bigint NOT NULL REFERENCES forum_plates(id) ON DELETE CASCADE,
    user_id           bigint NOT NULL,
    type              varchar(16) NOT NULL DEFAULT 'normal' CHECK (type IN ('normal','question','vote')),
    title             varchar(255) NOT NULL,
    excerpt           text NOT NULL DEFAULT '',
    content           text NOT NULL DEFAULT '',
    cover_attachment  bigint NOT NULL DEFAULT 0,
    status            varchar(16) NOT NULL DEFAULT 'published', -- draft|pending|published|hidden|deleted
    is_pinned         boolean NOT NULL DEFAULT false,
    is_essence        boolean NOT NULL DEFAULT false,
    is_hot            boolean NOT NULL DEFAULT false,
    is_locked         boolean NOT NULL DEFAULT false,
    view_count        bigint NOT NULL DEFAULT 0,
    reply_count       bigint NOT NULL DEFAULT 0,
    score             bigint NOT NULL DEFAULT 0,
    up_count          bigint NOT NULL DEFAULT 0,
    down_count        bigint NOT NULL DEFAULT 0,
    favorite_count    bigint NOT NULL DEFAULT 0,
    last_reply_at     timestamptz,
    last_reply_user_id bigint NOT NULL DEFAULT 0,
    adopted_reply_id  bigint NOT NULL DEFAULT 0,
    vote_question     varchar(120) NOT NULL DEFAULT '',
    vote_type         varchar(16) NOT NULL DEFAULT '',
    vote_options      jsonb NOT NULL DEFAULT '[]'::jsonb,
    vote_ends_at      timestamptz,
    vote_total        int NOT NULL DEFAULT 0,
    vote_counts       jsonb NOT NULL DEFAULT '{}'::jsonb,
    view_policy       varchar(20) NOT NULL DEFAULT 'inherit'
                      CHECK (view_policy IN ('inherit','all','login','vip','levels','subscription','follow','pay')),
    view_min_vip      smallint NOT NULL DEFAULT 0 CHECK (view_min_vip BETWEEN 0 AND 2),
    view_min_level    smallint NOT NULL DEFAULT 0 CHECK (view_min_level >= 0),
    view_plan_id      bigint NOT NULL DEFAULT 0,
    price_minor       bigint NOT NULL DEFAULT 0 CHECK (price_minor >= 0),
    price_points      bigint NOT NULL DEFAULT 0 CHECK (price_points >= 0),
    vip1_price_minor  bigint NOT NULL DEFAULT 0 CHECK (vip1_price_minor >= 0),
    vip2_price_minor  bigint NOT NULL DEFAULT 0 CHECK (vip2_price_minor >= 0),
    free_preview      text NOT NULL DEFAULT '',
    hidden_blocks     jsonb NOT NULL DEFAULT '[]'::jsonb,
    article_id        bigint NOT NULL DEFAULT 0,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    deleted_at        timestamptz,
    search_tsv        tsvector GENERATED ALWAYS AS (
                          to_tsvector('simple', coalesce(title, '') || ' ' || coalesce(excerpt, '') || ' ' || coalesce(content, ''))
                      ) STORED
);
-- 列表主查询：版块内按「置顶优先 + 最后回复时间」。
CREATE INDEX idx_forum_topics_list ON forum_topics (plate_id, status, is_pinned DESC, last_reply_at DESC NULLS LAST);
CREATE INDEX idx_forum_topics_user ON forum_topics (user_id, created_at DESC);
CREATE INDEX idx_forum_topics_review ON forum_topics (status, created_at DESC);
CREATE INDEX idx_forum_topics_search ON forum_topics USING gin (search_tsv);
CREATE INDEX idx_forum_topics_title_trgm ON forum_topics USING gin (title gin_trgm_ops);
CREATE UNIQUE INDEX uq_forum_topics_article ON forum_topics (article_id) WHERE article_id > 0;
CREATE TRIGGER trg_forum_topics_updated BEFORE UPDATE ON forum_topics
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE forum_tags (
    id         bigserial PRIMARY KEY,
    name       varchar(80) NOT NULL,
    slug       varchar(120) NOT NULL UNIQUE,
    kind       varchar(16) NOT NULL DEFAULT 'topic' CHECK (kind IN ('topic','tag')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE forum_topic_tags (
    topic_id bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    tag_id   bigint NOT NULL REFERENCES forum_tags(id) ON DELETE CASCADE,
    PRIMARY KEY (topic_id, tag_id)
);
CREATE INDEX idx_forum_topic_tags_tag ON forum_topic_tags (tag_id);

CREATE TABLE forum_topic_ballots (
    topic_id     bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id      bigint NOT NULL,
    option_index int NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, user_id, option_index)
);

CREATE TABLE forum_topic_favorites (
    topic_id   bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id    bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, user_id)
);
CREATE INDEX idx_forum_favorites_user ON forum_topic_favorites (user_id, created_at DESC);

CREATE TABLE forum_topic_votes (
    topic_id   bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id    bigint NOT NULL,
    value      smallint NOT NULL CHECK (value IN (-1, 1)),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, user_id)
);

CREATE TABLE forum_topic_subscriptions (
    topic_id   bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id    bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, user_id)
);
CREATE INDEX idx_forum_topic_subs_user ON forum_topic_subscriptions (user_id);

-- 主题挂载的下载资源：只存引用，购买与下载仍走下载模块。
CREATE TABLE forum_topic_attachments (
    topic_id   bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    article_id bigint NOT NULL,
    sort       int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic_id, article_id)
);
CREATE INDEX idx_forum_topic_attachments_article ON forum_topic_attachments (article_id);

-- 付费主题解锁权益。
CREATE TABLE forum_topic_entitlements (
    topic_id     bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id      bigint NOT NULL,
    order_number varchar(32) NOT NULL DEFAULT '',
    granted_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz,
    PRIMARY KEY (topic_id, user_id)
);
CREATE INDEX idx_forum_topic_ent_order ON forum_topic_entitlements (order_number);

-- 来源: 00112_forum_replies.sql
-- 楼层：floor_no 在版块内唯一，删除不重排（避免历史引用错位）。
CREATE TABLE forum_replies (
    id             bigserial PRIMARY KEY,
    topic_id       bigint NOT NULL REFERENCES forum_topics(id) ON DELETE CASCADE,
    user_id        bigint NOT NULL,
    parent_id      bigint NOT NULL DEFAULT 0,
    floor_no       int NOT NULL,
    content        text NOT NULL,
    quote_reply_id bigint NOT NULL DEFAULT 0,
    status         varchar(16) NOT NULL DEFAULT 'published', -- pending|published|hidden|deleted
    is_hot         boolean NOT NULL DEFAULT false,
    like_count     bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    deleted_at     timestamptz
);
CREATE UNIQUE INDEX uq_forum_replies_floor ON forum_replies (topic_id, floor_no);
CREATE INDEX idx_forum_replies_list ON forum_replies (topic_id, status, floor_no);
CREATE INDEX idx_forum_replies_user ON forum_replies (user_id, created_at DESC);
CREATE INDEX idx_forum_replies_review ON forum_replies (status, created_at DESC);
CREATE TRIGGER trg_forum_replies_updated BEFORE UPDATE ON forum_replies
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE forum_reply_likes (
    reply_id   bigint NOT NULL REFERENCES forum_replies(id) ON DELETE CASCADE,
    user_id    bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (reply_id, user_id)
);
CREATE INDEX idx_forum_reply_likes_user ON forum_reply_likes (user_id);

-- 来源: 00113_forum_rbac.sql
-- forum 模块的后台权限点。
INSERT INTO permissions (key, name, grp) VALUES
    ('forum.plates.manage',       '管理论坛版块', 'forum'),
    ('forum.topics.moderate',     '管理论坛主题', 'forum'),
    ('forum.replies.moderate',    '管理论坛回复', 'forum'),
    ('forum.applications.manage', '处理版主申请', 'forum'),
    ('forum.settings.manage',     '管理论坛设置', 'forum')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('forum.plates.manage','forum.topics.moderate','forum.replies.moderate',
                'forum.applications.manage','forum.settings.manage')
ON CONFLICT DO NOTHING;

-- 编辑角色获得内容管理权限（与 V2 一致：可管版块与主题，不可处理申请）。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key IN ('forum.plates.manage','forum.topics.moderate','forum.replies.moderate')
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00200_v5_master_schema.sql
-- ============================================================================
-- V5 全量主 schema（阶段 1 基线）
--
-- 本迁移只建「表 + 索引 + updated_at 触发器 + 本阶段需要的种子数据」，
-- 不含任何业务代码或说明性散文。所有金额/代币/配额列一律 bigint（分 / 最小整数）。
--
-- 命名分层说明：
--   service_providers / service_gigs / service_orders 是 V5 新建的服务交易模型；
--   既有 V4 的 svc_*（svc_providers / svc_services / svc_orders …）是另一套实现。
--   两套在阶段 1 内互不映射、互不交叉写入，后续阶段再统一。
--
-- 注意：这里刻意不用 CREATE TABLE IF NOT EXISTS —— 表已存在即代表结构漂移，
-- 应该响亮失败而不是静默跳过。Down 用 DROP TABLE IF EXISTS 保证可重入。
-- ============================================================================

-- ============================================================================
-- 1. 扩展中心、主题引擎与 FSE 页面区块布局树
-- ============================================================================
CREATE TABLE extensions (
    id               VARCHAR(64) PRIMARY KEY,                -- 如 'novel', 'alipay_driver', 'weekend_promo_lua'
    name             VARCHAR(128) NOT NULL,
    version          VARCHAR(32) NOT NULL,
    ext_type         VARCHAR(32) NOT NULL DEFAULT 'module',  -- 'module' | 'plugin' | 'payment_driver' | 'storage_driver' | 'moderation_driver' | 'tts_driver'
    runtime          VARCHAR(16) NOT NULL DEFAULT 'native',  -- 'native' (Go) | 'lua' (Gopher-Lua)
    enabled          BOOLEAN NOT NULL DEFAULT FALSE,
    manifest_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    config_schema    JSONB NOT NULL DEFAULT '[]'::jsonb,     -- 驱动后台 Naive UI 动态抽屉表单的 Schema
    config_values    JSONB NOT NULL DEFAULT '{}'::jsonb,     -- 实际配置值 (secret 字段经 AES-256-GCM 加密存储)
    installed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE themes (
    id               VARCHAR(64) PRIMARY KEY,                -- 如 'tomato-linear', 'cyber-reader'
    name             VARCHAR(128) NOT NULL,
    version          VARCHAR(32) NOT NULL,
    is_active        BOOLEAN NOT NULL DEFAULT FALSE,
    manifest_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    config_schema    JSONB NOT NULL DEFAULT '[]'::jsonb,
    config_values    JSONB NOT NULL DEFAULT '{}'::jsonb,     -- CSS Design Tokens 及主题个性化配置
    installed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE page_layouts (
    id               BIGSERIAL PRIMARY KEY,
    theme_id         VARCHAR(64) NOT NULL REFERENCES themes(id) ON DELETE CASCADE,
    route_key        VARCHAR(64) NOT NULL,                   -- 'home' | 'novel_home' | 'comic_home' | 'drama_home' | 'campaign_landing'
    title            VARCHAR(128) NOT NULL,
    layout_tree      JSONB NOT NULL DEFAULT '[]'::jsonb,     -- UniversalBlock 嵌套树 JSON
    version          INT NOT NULL DEFAULT 1,
    is_published     BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(theme_id, route_key)
);

-- ============================================================================
-- 3. 多维分类树 (Materialized Path) 与标签矩阵 (Taxonomy)
-- ============================================================================
CREATE TABLE content_categories (
    id                 BIGSERIAL PRIMARY KEY,
    parent_id          BIGINT NOT NULL DEFAULT 0,
    content_type       VARCHAR(32) NOT NULL DEFAULT 'novel', -- 'novel' | 'comic' | 'drama' | 'service'
    channel            VARCHAR(32) NOT NULL DEFAULT 'male',  -- 'male' (男频) | 'female' (女频) | 'publish' (出版) | 'general'
    name               VARCHAR(64) NOT NULL,
    slug               VARCHAR(64) NOT NULL UNIQUE,
    path               VARCHAR(256) NOT NULL DEFAULT '/',    -- 物化路径，如 '/1/5/12/'
    sort_order         INT NOT NULL DEFAULT 0,
    icon_url           VARCHAR(512) NOT NULL DEFAULT '',
    item_count         INT NOT NULL DEFAULT 0,
    is_visible         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_content_categories_path ON content_categories(content_type, path);
CREATE INDEX idx_content_categories_channel ON content_categories(content_type, channel, sort_order);

CREATE TABLE content_tags (
    id                 BIGSERIAL PRIMARY KEY,
    content_type       VARCHAR(32) NOT NULL DEFAULT 'novel',
    name               VARCHAR(64) NOT NULL,
    slug               VARCHAR(64) NOT NULL UNIQUE,
    tag_group          VARCHAR(32) NOT NULL DEFAULT 'style', -- 'style' (流派) | 'tone' (基调) | 'character' (人设)
    usage_count        INT NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(content_type, name)
);

CREATE TABLE content_tag_relations (
    content_type       VARCHAR(32) NOT NULL,
    target_id          BIGINT NOT NULL,                      -- book_id / comic_id / drama_id
    tag_id             BIGINT NOT NULL REFERENCES content_tags(id) ON DELETE CASCADE,
    PRIMARY KEY (content_type, target_id, tag_id)
);
CREATE INDEX idx_tag_relations_reverse ON content_tag_relations(tag_id, content_type, target_id);

-- ============================================================================
-- 4. 小说核心模块 (书籍、分卷、双版本章节、书架、段评、圈子、催更、加权书评、TTS听书)
-- ============================================================================
CREATE TABLE novel_books (
    id                  BIGSERIAL PRIMARY KEY,
    author_id           BIGINT NOT NULL,
    category_id         BIGINT NOT NULL REFERENCES content_categories(id),
    channel             VARCHAR(32) NOT NULL DEFAULT 'male',
    title               VARCHAR(128) NOT NULL,
    synopsis            TEXT NOT NULL DEFAULT '',
    cover_url           VARCHAR(512) NOT NULL DEFAULT '',
    status              VARCHAR(32) NOT NULL DEFAULT 'serializing', -- 'serializing' | 'completed' | 'paused'
    audit_status        VARCHAR(16) NOT NULL DEFAULT 'approved',
    -- 五种付费墙模式与折扣控制
    is_vip_contract     BOOLEAN NOT NULL DEFAULT FALSE,             -- 是否签约允许开启收费
    paywall_mode        VARCHAR(32) NOT NULL DEFAULT 'free_n_then_paid', -- 'free_all' | 'free_n_then_paid' | 'free_n_then_vip' | 'buyout' | 'manual'
    free_chapter_count  INT NOT NULL DEFAULT 20,                    -- 前 N 章免费
    price_per_thousand  INT NOT NULL DEFAULT 5,                     -- 千字价格（书币）
    vip_discount_bp     INT NOT NULL DEFAULT 8000,                  -- VIP 折扣基点：10000=原价, 8000=8折, 0=VIP免费读
    buyout_price_coins  INT NOT NULL DEFAULT 0,                     -- 全本一口价买断书币（0代表不支持买断）
    batch_discount_json JSONB NOT NULL DEFAULT '{"10":9000,"50":8500,"all":7500}'::jsonb, -- 批量解锁折扣基点
    -- 统计指标
    total_words         INT NOT NULL DEFAULT 0,
    total_chapters      INT NOT NULL DEFAULT 0,
    latest_chapter_id   BIGINT NOT NULL DEFAULT 0,
    latest_chapter_no   INT NOT NULL DEFAULT 0,
    latest_published_at TIMESTAMPTZ,
    total_views         BIGINT NOT NULL DEFAULT 0,
    bookmark_count      INT NOT NULL DEFAULT 0,
    bayesian_rating     NUMERIC(4,2) NOT NULL DEFAULT 8.00,         -- 贝叶斯加权评分 (10分制展示)
    rating_count        INT NOT NULL DEFAULT 0,
    urge_pool_coins     BIGINT NOT NULL DEFAULT 0,                  -- 当前催更悬赏奖金池累计代币
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_novel_books_filter ON novel_books(category_id, status, total_words, bayesian_rating DESC);
CREATE INDEX idx_novel_books_author ON novel_books(author_id);

CREATE TABLE novel_volumes (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    title              VARCHAR(128) NOT NULL,
    sort_order         INT NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE novel_chapters (
    id                   BIGSERIAL PRIMARY KEY,
    book_id              BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    volume_id            BIGINT NOT NULL REFERENCES novel_volumes(id) ON DELETE CASCADE,
    chapter_no           INT NOT NULL,
    title                VARCHAR(256) NOT NULL,
    word_count           INT NOT NULL DEFAULT 0,
    access_type          VARCHAR(16) NOT NULL DEFAULT 'free',  -- 'free' | 'vip' | 'paid'
    price_coins          INT NOT NULL DEFAULT 0,
    is_access_override   BOOLEAN NOT NULL DEFAULT FALSE,       -- TRUE=单章手动特例锁定（如第80章发免费请假条/番外），不受全书批量重算影响
    content_text         TEXT NOT NULL DEFAULT '',             -- 线上正式展示的已过审正文
    paragraphs_json      JSONB NOT NULL DEFAULT '[]'::jsonb,   -- 预处理切分好的 [{hash:"a8f9c201", text:"..."}] 数组
    author_note          TEXT NOT NULL DEFAULT '',             -- 作家有话说
    status               VARCHAR(16) NOT NULL DEFAULT 'draft', -- 'draft' | 'scheduled' | 'published'
    -- AB 双版本修文不断更机制
    audit_status         VARCHAR(16) NOT NULL DEFAULT 'approved', -- 'approved' | 'pending_audit' | 'rejected'
    pending_title        VARCHAR(256) NOT NULL DEFAULT '',
    pending_content_text TEXT NOT NULL DEFAULT '',             -- 作者修文待审副本，过审后原子覆盖 content_text
    audit_reject_reason  TEXT NOT NULL DEFAULT '',
    -- TTS 听书音频缓存
    tts_audio_url        VARCHAR(512) NOT NULL DEFAULT '',
    tts_duration_secs    INT NOT NULL DEFAULT 0,
    tts_status           VARCHAR(16) NOT NULL DEFAULT 'none',  -- 'none' | 'generating' | 'ready' | 'failed'
    published_at         TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(book_id, chapter_no)
);
CREATE INDEX idx_novel_chapters_toc ON novel_chapters(book_id, status, chapter_no ASC);

-- 深度书架表 (含自动订阅下一章开关、段落级进度与粉丝贡献值)
CREATE TABLE novel_bookshelves (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL,
    book_id            BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    group_name         VARCHAR(32) NOT NULL DEFAULT 'default', -- 'default' | 'waiting' (养肥区) | 'finished'
    is_pinned          BOOLEAN NOT NULL DEFAULT FALSE,
    auto_subscribe     BOOLEAN NOT NULL DEFAULT FALSE,       -- 自动扣币解锁下一章开关
    last_chapter_id    BIGINT NOT NULL DEFAULT 0,
    last_chapter_no    INT NOT NULL DEFAULT 0,
    last_para_hash     VARCHAR(16) NOT NULL DEFAULT '',
    has_unread_update  BOOLEAN NOT NULL DEFAULT FALSE,
    total_read_seconds INT NOT NULL DEFAULT 0,               -- 累计有效阅读秒数
    fan_exp_points     BIGINT NOT NULL DEFAULT 0,            -- 本书专属粉丝贡献值 (决定学徒/执事/舵主/盟主头衔)
    last_read_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id, book_id)
);
CREATE INDEX idx_bookshelves_user_sort ON novel_bookshelves(user_id, is_pinned DESC, last_read_at DESC);
CREATE INDEX idx_bookshelves_book_active ON novel_bookshelves(book_id, last_read_at DESC, last_chapter_no);

-- 段评与章评表 (基于 para_hash 防改文错位)
CREATE TABLE novel_paragraph_comments (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL,
    chapter_id         BIGINT NOT NULL REFERENCES novel_chapters(id) ON DELETE CASCADE,
    para_hash          VARCHAR(16) NOT NULL DEFAULT '',      -- 空代表整章章评，8位哈希代表具体段落段评
    para_snippet       VARCHAR(128) NOT NULL DEFAULT '',
    user_id            BIGINT NOT NULL,
    parent_id          BIGINT NOT NULL DEFAULT 0,
    content            TEXT NOT NULL,
    image_url          VARCHAR(512) NOT NULL DEFAULT '',
    visibility_mode    VARCHAR(16) NOT NULL DEFAULT 'public', -- 'public' | 'shadow_hidden' (仅发评人自己可见) | 'blocked'
    like_count         INT NOT NULL DEFAULT 0,
    reply_count        INT NOT NULL DEFAULT 0,
    is_author_liked    BOOLEAN NOT NULL DEFAULT FALSE,
    is_pinned          BOOLEAN NOT NULL DEFAULT FALSE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_para_comments_query ON novel_paragraph_comments(chapter_id, para_hash, visibility_mode, like_count DESC);

CREATE TABLE novel_paragraph_stats (
    chapter_id         BIGINT NOT NULL REFERENCES novel_chapters(id) ON DELETE CASCADE,
    para_hash          VARCHAR(16) NOT NULL,
    comment_count      INT NOT NULL DEFAULT 0,
    PRIMARY KEY (chapter_id, para_hash)
);

-- 1:1 书友圈表 (复用 forum_topics，在 forum_topics 增加 circle_id BIGINT DEFAULT 0)
CREATE TABLE novel_circles (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE UNIQUE,
    name               VARCHAR(128) NOT NULL,
    avatar_url         VARCHAR(512) NOT NULL DEFAULT '',
    post_count         INT NOT NULL DEFAULT 0,
    member_count       INT NOT NULL DEFAULT 0,
    is_locked          BOOLEAN NOT NULL DEFAULT FALSE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 催更悬赏合约表 (Urging & Stakes)
CREATE TABLE novel_urge_stakes (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    target_words       INT NOT NULL DEFAULT 10000,           -- 目标加更字数
    baseline_words     INT NOT NULL,                         -- 悬赏发起时的书籍总字数快照
    total_pool_coins   BIGINT NOT NULL DEFAULT 0,            -- 读者众筹投入的真金书币池
    backers_count      INT NOT NULL DEFAULT 0,
    deadline_at        TIMESTAMPTZ NOT NULL,                 -- 截止验收时间
    status             VARCHAR(16) NOT NULL DEFAULT 'active', -- 'active' | 'fulfilled' (达标分账给作者) | 'refunded' (未达标原路退回读者)
    version            INT NOT NULL DEFAULT 1,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE novel_urge_contributions (
    id                 BIGSERIAL PRIMARY KEY,
    stake_id           BIGINT NOT NULL REFERENCES novel_urge_stakes(id) ON DELETE CASCADE,
    user_id            BIGINT NOT NULL,
    coins_contributed  BIGINT NOT NULL CHECK (coins_contributed > 0), -- 仅限真金币参与对赌悬赏
    ledger_op_key      VARCHAR(128) NOT NULL UNIQUE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 加权真实读者书评表 (Read-Verified Reviews)
CREATE TABLE novel_reviews (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    user_id            BIGINT NOT NULL,
    rating             SMALLINT NOT NULL CHECK (rating BETWEEN 1 AND 5),
    attitude           VARCHAR(16) NOT NULL DEFAULT 'recommend', -- 'recommend' | 'neutral' | 'avoid'
    tags               JSONB NOT NULL DEFAULT '[]'::jsonb,
    title              VARCHAR(128) NOT NULL DEFAULT '',
    content            TEXT NOT NULL,
    read_chapters_snap INT NOT NULL DEFAULT 0,
    read_seconds_snap  INT NOT NULL DEFAULT 0,
    is_full_subscriber BOOLEAN NOT NULL DEFAULT FALSE,       -- 全订标记 (计分权重 3.0x)
    weight_score       NUMERIC(4,2) NOT NULL DEFAULT 1.00,
    like_count         INT NOT NULL DEFAULT 0,
    reply_count        INT NOT NULL DEFAULT 0,
    synced_topic_id    BIGINT NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(book_id, user_id)
);
CREATE INDEX idx_novel_reviews_book ON novel_reviews(book_id, like_count DESC);

-- ============================================================================
-- 5. 漫画条漫模块 (Comic)、短剧模块 (Short Drama) 与全品类买断凭证
-- ============================================================================
CREATE TABLE comic_books (
    id                    BIGSERIAL PRIMARY KEY,
    author_id             BIGINT NOT NULL,
    category_id           BIGINT NOT NULL REFERENCES content_categories(id),
    title                 VARCHAR(128) NOT NULL,
    synopsis              TEXT NOT NULL DEFAULT '',
    cover_url             VARCHAR(512) NOT NULL DEFAULT '',
    status                VARCHAR(32) NOT NULL DEFAULT 'serializing',
    is_vip_contract       BOOLEAN NOT NULL DEFAULT FALSE,
    paywall_mode          VARCHAR(32) NOT NULL DEFAULT 'free_n_then_paid',
    free_chapter_count    INT NOT NULL DEFAULT 10,           -- 默认前 10 话免费
    default_chapter_coins INT NOT NULL DEFAULT 15,           -- 默认单话价格（书币）
    vip_discount_bp       INT NOT NULL DEFAULT 8000,
    buyout_price_coins    INT NOT NULL DEFAULT 0,
    total_chapters        INT NOT NULL DEFAULT 0,
    total_views           BIGINT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE comic_chapters (
    id                 BIGSERIAL PRIMARY KEY,
    book_id            BIGINT NOT NULL REFERENCES comic_books(id) ON DELETE CASCADE,
    chapter_no         INT NOT NULL,
    title              VARCHAR(256) NOT NULL,
    access_type        VARCHAR(16) NOT NULL DEFAULT 'free',  -- 'free' | 'vip' | 'paid'
    price_coins        INT NOT NULL DEFAULT 0,
    is_access_override BOOLEAN NOT NULL DEFAULT FALSE,
    page_assets        JSONB NOT NULL DEFAULT '[]'::jsonb,   -- [{"seq":1, "storage_key":"...", "width":800, "height":1280}]
    status             VARCHAR(16) NOT NULL DEFAULT 'published',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(book_id, chapter_no)
);

CREATE TABLE drama_series (
    id                    BIGSERIAL PRIMARY KEY,
    author_id             BIGINT NOT NULL,
    category_id           BIGINT NOT NULL REFERENCES content_categories(id),
    title                 VARCHAR(128) NOT NULL,
    synopsis              TEXT NOT NULL DEFAULT '',
    cover_url             VARCHAR(512) NOT NULL DEFAULT '',
    total_episodes        INT NOT NULL DEFAULT 0,
    is_vip_contract       BOOLEAN NOT NULL DEFAULT TRUE,
    paywall_mode          VARCHAR(32) NOT NULL DEFAULT 'free_n_then_paid',
    free_episodes         INT NOT NULL DEFAULT 10,           -- 前 10 集免费，第 11 集触发 5 秒高潮卡点付费墙
    default_episode_coins INT NOT NULL DEFAULT 2,
    vip_discount_bp       INT NOT NULL DEFAULT 0,            -- 默认 VIP 免费看短剧 (0基点)
    buyout_price_coins    INT NOT NULL DEFAULT 99,           -- 默认支持 99 书币一键买断全集
    status                VARCHAR(32) NOT NULL DEFAULT 'serializing',
    total_views           BIGINT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE drama_episodes (
    id                 BIGSERIAL PRIMARY KEY,
    series_id          BIGINT NOT NULL REFERENCES drama_series(id) ON DELETE CASCADE,
    episode_no         INT NOT NULL,
    title              VARCHAR(256) NOT NULL,
    duration_secs      INT NOT NULL DEFAULT 60,
    video_storage_key  VARCHAR(512) NOT NULL,                -- 通过 StorageDriver.GetSignedURL 生成防盗链播放地址
    access_type        VARCHAR(16) NOT NULL DEFAULT 'paid',
    price_coins        INT NOT NULL DEFAULT 2,
    is_access_override BOOLEAN NOT NULL DEFAULT FALSE,
    preview_free_secs  INT NOT NULL DEFAULT 5,               -- 付费集允许免费试看前 5 秒高潮卡点
    status             VARCHAR(16) NOT NULL DEFAULT 'published',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(series_id, episode_no)
);

-- 漫画单话与短剧单集解锁凭证表
CREATE TABLE media_episode_purchases (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL,
    media_type         VARCHAR(16) NOT NULL,                 -- 'novel' | 'comic' | 'drama'
    series_id          BIGINT NOT NULL,
    episode_id         BIGINT NOT NULL,
    paid_coins_used    BIGINT NOT NULL DEFAULT 0,
    bonus_coins_used   BIGINT NOT NULL DEFAULT 0,
    ledger_entry_id    BIGINT NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id, media_type, episode_id)
);

-- 全本/全剧一口价买断凭证表 (通吃小说、漫画、短剧)
CREATE TABLE media_full_buyouts (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL,
    media_type         VARCHAR(16) NOT NULL,                 -- 'novel' | 'comic' | 'drama'
    series_id          BIGINT NOT NULL,
    paid_coins_used    BIGINT NOT NULL DEFAULT 0,
    bonus_coins_used   BIGINT NOT NULL DEFAULT 0,
    ledger_entry_id    BIGINT NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id, media_type, series_id)
);
CREATE INDEX idx_media_buyouts_lookup ON media_full_buyouts(user_id, media_type, series_id);

-- ============================================================================
-- 6. 创作者生产力服务交易市场 (Service Marketplace & Escrow)
-- ============================================================================
CREATE TABLE service_providers (
    id                  BIGSERIAL PRIMARY KEY,
    user_id             BIGINT NOT NULL UNIQUE,
    studio_name         VARCHAR(128) NOT NULL,
    bio                 TEXT NOT NULL DEFAULT '',
    skills_tags         JSONB NOT NULL DEFAULT '[]'::jsonb,  -- ["小说封面", "日系立绘", "短剧后期", "网文精修"]
    portfolio_urls      JSONB NOT NULL DEFAULT '[]'::jsonb,
    deposit_minor       BIGINT NOT NULL DEFAULT 0,           -- 保证金（分）
    rating              NUMERIC(3,2) NOT NULL DEFAULT 5.00,
    completed_orders    INT NOT NULL DEFAULT 0,
    status              VARCHAR(16) NOT NULL DEFAULT 'active',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE service_gigs (
    id                  BIGSERIAL PRIMARY KEY,
    provider_id         BIGINT NOT NULL REFERENCES service_providers(id) ON DELETE CASCADE,
    category            VARCHAR(32) NOT NULL,                -- 'cover_art' | 'comic_draft' | 'drama_edit' | 'proofread'
    title               VARCHAR(256) NOT NULL,
    cover_url           VARCHAR(512) NOT NULL DEFAULT '',
    price_minor         BIGINT NOT NULL CHECK (price_minor > 0),
    delivery_days       INT NOT NULL DEFAULT 3,
    description_html    TEXT NOT NULL DEFAULT '',
    sales_count         INT NOT NULL DEFAULT 0,
    is_on_shelf         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE service_orders (
    id                  BIGSERIAL PRIMARY KEY,
    order_no            VARCHAR(64) NOT NULL UNIQUE,
    gig_id              BIGINT NOT NULL REFERENCES service_gigs(id),
    buyer_id            BIGINT NOT NULL,
    provider_user_id    BIGINT NOT NULL,
    total_amount_minor  BIGINT NOT NULL,
    platform_fee_minor  BIGINT NOT NULL DEFAULT 0,
    status              VARCHAR(32) NOT NULL DEFAULT 'pending_payment',
                        -- 'pending_payment' | 'escrowed' | 'in_progress' | 'delivered' | 'completed' | 'disputed' | 'refunded'
    buyer_requirements  TEXT NOT NULL DEFAULT '',
    delivery_payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    ledger_escrow_id    BIGINT NOT NULL DEFAULT 0,
    ledger_settle_id    BIGINT NOT NULL DEFAULT 0,
    auto_complete_at    TIMESTAMPTZ,
    version             INT NOT NULL DEFAULT 1,              -- CAS 乐观锁
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- 7. 番茄式四级流量池赛马推荐、三级 AI 审核、活动熔断、排行榜与全品类足迹
-- ============================================================================
CREATE TABLE content_recommend_pools (
    content_type         VARCHAR(32) NOT NULL DEFAULT 'novel',
    target_id            BIGINT NOT NULL,
    pool_level           SMALLINT NOT NULL DEFAULT 0,        -- 0:未入池 | 1:试水池(1000曝光) | 2:潜力池(5000) | 3:频道主推(20000) | 4:全站封神
    quota_total          INT NOT NULL DEFAULT 0,
    quota_remaining      INT NOT NULL DEFAULT 0,
    impressions_count    INT NOT NULL DEFAULT 0,
    clicks_count         INT NOT NULL DEFAULT 0,
    ctr_rate             NUMERIC(6,4) NOT NULL DEFAULT 0,
    read_through_rate    NUMERIC(6,4) NOT NULL DEFAULT 0,    -- 24h 最新章追读率 (核心指标)
    completion_10ch_rate NUMERIC(6,4) NOT NULL DEFAULT 0,
    bookmark_conv_rate   NUMERIC(6,4) NOT NULL DEFAULT 0,
    pay_conv_rate        NUMERIC(6,4) NOT NULL DEFAULT 0,
    horse_score          NUMERIC(8,2) NOT NULL DEFAULT 0,
    manual_boost_weight  NUMERIC(5,2) NOT NULL DEFAULT 1.00, -- 站长人工保底加权系数
    entered_pool_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_evaluated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (content_type, target_id)
);
CREATE INDEX idx_recommend_active_pool ON content_recommend_pools(content_type, pool_level, horse_score DESC) WHERE quota_remaining > 0;

CREATE TABLE user_taste_profiles (
    user_id             BIGINT PRIMARY KEY,
    tag_weights         JSONB NOT NULL DEFAULT '{}'::jsonb,
    category_weights    JSONB NOT NULL DEFAULT '{}'::jsonb,
    disliked_items      JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE moderation_words (
    id                  BIGSERIAL PRIMARY KEY,
    word                VARCHAR(128) NOT NULL UNIQUE,
    category            VARCHAR(32) NOT NULL DEFAULT 'general', -- 'politics' | 'porn' | 'ad' | 'abuse'
    action_level        VARCHAR(16) NOT NULL DEFAULT 'review',  -- 'block' | 'review' | 'mask'
    is_enabled          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE moderation_tasks (
    id                  BIGSERIAL PRIMARY KEY,
    target_type         VARCHAR(32) NOT NULL,                -- 'novel_chapter' | 'para_comment' | 'novel_review' | 'forum_topic'
    target_id           BIGINT NOT NULL,
    author_id           BIGINT NOT NULL,
    title_snapshot      VARCHAR(256) NOT NULL DEFAULT '',
    content_snapshot    TEXT NOT NULL,
    diff_snapshot       TEXT NOT NULL DEFAULT '',
    l1_hit_words        JSONB NOT NULL DEFAULT '[]'::jsonb,
    ai_risk_level       VARCHAR(16) NOT NULL DEFAULT 'unknown', -- 'safe' | 'suspicious' | 'violation'
    ai_reason           TEXT NOT NULL DEFAULT '',
    risky_snippets      JSONB NOT NULL DEFAULT '[]'::jsonb,
    visibility_mode     VARCHAR(16) NOT NULL DEFAULT 'public',
    status              VARCHAR(16) NOT NULL DEFAULT 'pending', -- 'pending' | 'approved' | 'rejected'
    reviewer_id         BIGINT NOT NULL DEFAULT 0,
    reviewed_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_moderation_queue ON moderation_tasks(status, ai_risk_level, created_at ASC);

CREATE TABLE user_histories (
    id                  BIGSERIAL PRIMARY KEY,
    user_id             BIGINT NOT NULL,
    target_type         VARCHAR(32) NOT NULL,                -- 'novel' | 'comic' | 'drama' | 'article' | 'mall_product'
    target_id           BIGINT NOT NULL,
    sub_target_id       BIGINT NOT NULL DEFAULT 0,
    progress_label      VARCHAR(64) NOT NULL DEFAULT '',
    progress_percent    SMALLINT NOT NULL DEFAULT 0,
    metadata            JSONB NOT NULL DEFAULT '{}'::jsonb,
    last_viewed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id, target_type, target_id)
);
CREATE INDEX idx_user_histories_recent ON user_histories(user_id, last_viewed_at DESC);

CREATE TABLE user_bookmarks (
    id                  BIGSERIAL PRIMARY KEY,
    user_id             BIGINT NOT NULL,
    target_type         VARCHAR(32) NOT NULL,
    target_id           BIGINT NOT NULL,
    folder_name         VARCHAR(32) NOT NULL DEFAULT 'default',
    has_update          BOOLEAN NOT NULL DEFAULT FALSE,
    last_read_sub_id    BIGINT NOT NULL DEFAULT 0,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id, target_type, target_id)
);
CREATE INDEX idx_user_bookmarks_user ON user_bookmarks(user_id, has_update DESC, created_at DESC);

CREATE TABLE user_curated_lists (
    id                  BIGSERIAL PRIMARY KEY,
    creator_id          BIGINT NOT NULL,
    content_type        VARCHAR(32) NOT NULL DEFAULT 'novel',
    title               VARCHAR(128) NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    cover_url           VARCHAR(512) NOT NULL DEFAULT '',
    is_public           BOOLEAN NOT NULL DEFAULT TRUE,
    likes_count         INT NOT NULL DEFAULT 0,
    items_count         INT NOT NULL DEFAULT 0,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE curated_list_items (
    list_id             BIGINT NOT NULL REFERENCES user_curated_lists(id) ON DELETE CASCADE,
    target_type         VARCHAR(32) NOT NULL,
    target_id           BIGINT NOT NULL,
    recommend_comment   VARCHAR(256) NOT NULL DEFAULT '',
    sort_order          INT NOT NULL DEFAULT 0,
    PRIMARY KEY (list_id, target_type, target_id)
);

CREATE TABLE platform_leaderboards (
    id                  BIGSERIAL PRIMARY KEY,
    code                VARCHAR(64) NOT NULL UNIQUE,         -- 'novel_bestseller', 'novel_readthrough', 'novel_rising', 'novel_rating'
    title               VARCHAR(128) NOT NULL,
    content_type        VARCHAR(32) NOT NULL DEFAULT 'novel',
    sort_metric         VARCHAR(64) NOT NULL,
    display_limit       SMALLINT NOT NULL DEFAULT 50,
    is_active           BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- updated_at 触发器（与 00001_extensions.sql 的 set_updated_at() 保持一致）
-- ============================================================================
CREATE TRIGGER trg_extensions_updated BEFORE UPDATE ON extensions
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_themes_updated BEFORE UPDATE ON themes
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_page_layouts_updated BEFORE UPDATE ON page_layouts
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_novel_books_updated BEFORE UPDATE ON novel_books
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_novel_chapters_updated BEFORE UPDATE ON novel_chapters
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_novel_reviews_updated BEFORE UPDATE ON novel_reviews
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_comic_books_updated BEFORE UPDATE ON comic_books
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_drama_series_updated BEFORE UPDATE ON drama_series
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_service_orders_updated BEFORE UPDATE ON service_orders
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_user_taste_profiles_updated BEFORE UPDATE ON user_taste_profiles
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE TRIGGER trg_platform_leaderboards_updated BEFORE UPDATE ON platform_leaderboards
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ============================================================================
-- 种子：内置存储 / 审核 / TTS 驱动与内置主题（主题管理的数据源）
-- config_schema 与 internal/extension 的 ConfigSchema 同构（[]schema.Field）。
-- ============================================================================
INSERT INTO extensions (id, name, version, ext_type, runtime, enabled, manifest_json, config_schema)
VALUES
(
    'storage_local', '本地磁盘存储', '1.0.0', 'storage_driver', 'native', TRUE,
    '{"description":"写入本机私有目录，仅支持令牌下载，不提供防盗链签名 URL。"}'::jsonb,
    '[{"key":"root","label":"私有根目录","type":"input","default":"","help":"留空则使用 JIO_PRIVATE_STORAGE_ROOT。"}]'::jsonb
),
(
    'storage_s3', 'S3 / OSS / COS 存储', '1.0.0', 'storage_driver', 'native', FALSE,
    '{"description":"S3 兼容对象存储，支持短时预签名防盗链。"}'::jsonb,
    '[{"key":"endpoint","label":"Endpoint","type":"input","default":""},{"key":"bucket","label":"Bucket","type":"input","default":""},{"key":"region","label":"Region","type":"input","default":""},{"key":"access_key","label":"AccessKey","type":"input","default":""},{"key":"secret_key","label":"SecretKey","type":"input","secret":true,"default":""},{"key":"force_path_style","label":"强制 Path Style","type":"switch","default":false},{"key":"signed_ttl","label":"签名有效期（秒）","type":"number","default":3600,"min":60,"max":86400}]'::jsonb
),
(
    'moderation_builtin', '内置敏感词审核', '1.0.0', 'moderation_driver', 'native', TRUE,
    '{"description":"L1 AC 自动机敏感词命中，L2 规则由 Lua 扩展提供。"}'::jsonb,
    '[{"key":"enabled","label":"启用","type":"switch","default":true},{"key":"review_level","label":"命中处理","type":"select","default":"review","options":[{"label":"直接拦截","value":"block"},{"label":"转人工复核","value":"review"},{"label":"打码替换","value":"mask"}]}]'::jsonb
),
(
    'tts_none', '关闭听书语音', '1.0.0', 'tts_driver', 'native', TRUE,
    '{"description":"不合成音频，章节仅提供文字阅读。"}'::jsonb,
    '[]'::jsonb
)
;

INSERT INTO themes (id, name, version, is_active, manifest_json, config_schema)
VALUES (
    'builtin', '内置主题', '1.0.0', TRUE,
    '{"description":"编译期 templ 强类型视图，无外部模板覆盖。"}'::jsonb,
    '[{"key":"primary","label":"品牌主色","type":"color","default":"#18A058"},{"key":"radius","label":"圆角（px）","type":"number","default":12,"min":0,"max":32}]'::jsonb
)
;

-- 站点扩展设置权限点。
INSERT INTO permissions (key, name, grp) VALUES
    ('extensions.manage', '管理扩展与驱动', 'system')
;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p ON p.key = 'extensions.manage'
WHERE r.key = 'admin'
;

-- 来源: 00201_bonus_lots_lifecycle_indexes.sql
SELECT 1;

-- 来源: 00202_engagement_interactions.sql
-- 公开书单点赞（阶段 4）。user_curated_lists.likes_count 是计数缓存，
-- 真实点赞关系落在这里，保证重复点赞幂等、取消点赞可对称回退。
CREATE TABLE curated_list_likes (
    list_id     BIGINT NOT NULL REFERENCES user_curated_lists(id) ON DELETE CASCADE,
    user_id     BIGINT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (list_id, user_id)
);
CREATE INDEX idx_curated_list_likes_user ON curated_list_likes(user_id);

-- 书籍软删除。章节购买凭证由统一 media_episode_purchases 管理，
-- 物理删书会连带删除已付费读者的购买凭证（审计与退款依据），因此统一软删。
ALTER TABLE novel_books ADD COLUMN deleted_at TIMESTAMPTZ;
CREATE INDEX idx_novel_books_live ON novel_books(status, updated_at DESC) WHERE deleted_at IS NULL;

-- 追更红点扇出：章节发布时一次性把该作品所有收藏者的 has_update 置 TRUE。
-- 现有唯一索引 (user_id, target_type, target_id) 无法服务这条按作品反查的 UPDATE。
CREATE INDEX idx_user_bookmarks_target ON user_bookmarks(target_type, target_id)
    WHERE has_update = FALSE;

-- 找书频道排序索引。
-- 注意 NULLS LAST 必须写在索引里：Postgres 中 DESC 索引默认 NULLS FIRST，
-- 与查询的 ORDER BY ... DESC NULLS LAST 不匹配时该索引不会被采用。
CREATE INDEX idx_novel_books_channel_latest ON novel_books(channel, status, latest_published_at DESC NULLS LAST)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_novel_books_words ON novel_books(channel, status, total_words DESC)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_novel_books_rating ON novel_books(channel, status, bayesian_rating DESC, rating_count DESC)
    WHERE deleted_at IS NULL;

-- 小说模块的后台权限点（与 internal/module/novel.Module.Spec 保持一致）。
INSERT INTO permissions (key, name, grp) VALUES
    ('novel.categories.manage', '管理小说分类树', 'novel'),
    ('novel.tags.manage',       '管理小说标签',   'novel'),
    ('novel.books.manage',      '管理小说作品',   'novel')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('novel.categories.manage','novel.tags.manage','novel.books.manage')
ON CONFLICT DO NOTHING;

-- 编辑角色可管分类与标签，作品上下架留给管理员。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key IN ('novel.categories.manage','novel.tags.manage')
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00203_novel_studio.sql
-- ============================================================================
-- 阶段 5：统一付费墙引擎、小说创作台与沉浸式阅读器
--
-- 本迁移只做「现有 schema 装不下」的三件事：
--   1. novel_chapters 新增 scheduled_publish_at —— published_at 的语义是「实际上线
--      时间」，拿它兼作「计划发布时间」会让 job 无法区分「已发布」与「等待发布」；
--   2. 为定时发布扫描与限免活动窗口各建一条部分索引；
--   3. 补两个权限点（章节管理 / 收费配置）。
-- ============================================================================

ALTER TABLE novel_chapters ADD COLUMN scheduled_publish_at TIMESTAMPTZ;
COMMENT ON COLUMN novel_chapters.scheduled_publish_at IS '准点定时发布目标时间；status=scheduled 时有效，发布后置 NULL';

-- 定时发布任务每 30 秒扫一次，条件固定为 status='scheduled' + 到期，
-- 部分索引只覆盖待发布行，表再大也保持常量级扫描。
CREATE INDEX idx_novel_chapters_scheduled
    ON novel_chapters (scheduled_publish_at)
    WHERE status = 'scheduled' AND scheduled_publish_at IS NOT NULL;

-- 付费墙重算按书读全部章节，且只处理非手动特例；这条索引同时服务
-- 「目录按 chapter_no 排序」与「重算扫描」。
CREATE INDEX idx_novel_chapters_paywall
    ON novel_chapters (book_id, chapter_no)
    WHERE is_access_override = FALSE;

-- ---- 权限点（与 internal/module/novel.Module.Spec 保持一致） ----
INSERT INTO permissions (key, name, grp) VALUES
    ('novel.chapters.manage', '管理小说章节', 'novel'),
    ('novel.paywall.manage',  '配置小说收费', 'novel')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('novel.chapters.manage','novel.paywall.manage')
ON CONFLICT DO NOTHING;

-- 编辑角色可管章节，收费配置留给管理员。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key = 'novel.chapters.manage'
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00204_novel_phase6.sql
-- ============================================================================
-- 阶段 6：段评互动、1:1 书友圈、催更悬赏、粉丝榜、加权书评与 TTS 听书
--
-- 00200 已建好六张主线表（novel_paragraph_comments / novel_paragraph_stats /
-- novel_circles / novel_urge_stakes / novel_urge_contributions / novel_reviews），
-- 本迁移只补「现有 schema 装不下」的部分：
--   1. 书友圈与论坛主题的绑定（forum_topics.circle_id、novel_circles.plate_id）；
--   2. 段评点赞关系表 —— like_count 只是计数缓存，关系表才能保证重复点赞幂等；
--   3. 精确阅读记录表 —— 书评门槛「满 10 章或满 1800 秒」需要一个可累加的权威来源，
--      novel_bookshelves.total_read_seconds 在此之前从未被写入过；
--   4. 催更结算状态机所需的列与索引（贡献行状态、stake 结算时间）；
--   5. TTS 生成可恢复所需的 claim 时间戳与尝试次数（否则卡在 generating 无法重试）；
--   6. 平台托管保留账户与两个权限点。
-- ============================================================================

-- ---------- 1. 书友圈 <-> 论坛主题 ----------

-- 复用 forum_topics 作为书友圈主题流：circle_id = 0 表示普通论坛主题。
-- 部分索引只覆盖书友圈主题，普通论坛列表的查询计划完全不受影响。
ALTER TABLE forum_topics ADD COLUMN circle_id BIGINT NOT NULL DEFAULT 0;
CREATE INDEX idx_forum_topics_circle ON forum_topics
    (circle_id, status, is_pinned DESC, COALESCE(last_reply_at, created_at) DESC)
    WHERE circle_id > 0;

-- 每本书的圈与论坛版块的绑定。plate_id = 0 表示尚未建版块（站点层按需惰性创建）。
ALTER TABLE novel_circles ADD COLUMN plate_id BIGINT NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX uq_novel_circles_plate ON novel_circles (plate_id) WHERE plate_id > 0;

-- ---------- 2. 段评点赞 ----------

-- 复合主键保证「同一用户对同一评论只有一条点赞」，重复点赞不会把计数刷高。
CREATE TABLE novel_paragraph_comment_likes (
    comment_id BIGINT NOT NULL REFERENCES novel_paragraph_comments(id) ON DELETE CASCADE,
    user_id    BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (comment_id, user_id)
);
CREATE INDEX idx_para_comment_likes_user ON novel_paragraph_comment_likes (user_id);

-- ---------- 3. 精确阅读记录 ----------

-- 一章一行，read_seconds 由 Redis 心跳缓冲批量累加（铁律 6：高频写不直连 PostgreSQL）。
-- 书评门槛与后续完读率统计都读这张表，不再依赖「猜测」。
CREATE TABLE novel_chapter_reads (
    user_id       BIGINT NOT NULL,
    book_id       BIGINT NOT NULL,
    chapter_id    BIGINT NOT NULL REFERENCES novel_chapters(id) ON DELETE CASCADE,
    read_seconds  INT NOT NULL DEFAULT 0 CHECK (read_seconds >= 0),
    first_read_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, chapter_id)
);
CREATE INDEX idx_novel_chapter_reads_book ON novel_chapter_reads (user_id, book_id);
CREATE INDEX idx_novel_chapter_reads_chapter ON novel_chapter_reads (chapter_id);

-- ---------- 4. 催更结算状态机 ----------

-- held -> settled（达标，奖池转作者稿费）/ refunded（未达标，原路退回）。
-- 状态只由 stake 级结算事务改写，逐笔退款在同一个账本事务内完成。
ALTER TABLE novel_urge_contributions ADD COLUMN status VARCHAR(16) NOT NULL DEFAULT 'held';
COMMENT ON COLUMN novel_urge_contributions.status IS 'held | settled | refunded';
CREATE INDEX idx_urge_contrib_status ON novel_urge_contributions (stake_id, status);

ALTER TABLE novel_urge_stakes ADD COLUMN settled_at TIMESTAMPTZ;
-- 结算扫描：只关心到点且未完成的合约。settling 也要能被重扫（崩溃恢复）。
CREATE INDEX idx_urge_settle ON novel_urge_stakes (status, deadline_at)
    WHERE status IN ('active', 'settling');

-- ---------- 5. TTS 生成可恢复 ----------

-- 仅有 tts_status 不足以恢复：worker 崩溃后 generating 行会永远卡住。
-- tts_claimed_at 用于判定抢占超时，tts_attempts 用于熔断，tts_error 用于排查。
ALTER TABLE novel_chapters
    ADD COLUMN tts_requested_at TIMESTAMPTZ,
    ADD COLUMN tts_claimed_at   TIMESTAMPTZ,
    ADD COLUMN tts_attempts     INT NOT NULL DEFAULT 0,
    ADD COLUMN tts_error        TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_novel_chapters_tts ON novel_chapters (tts_status, tts_claimed_at)
    WHERE tts_status = 'generating';

-- ---------- 6. 平台托管保留账户 ----------

-- ledger 要求每条分录的 user_id > 0，因此托管科目必须挂在一个保留用户上。
-- status='disabled' + 空密码哈希：该账户无法登录，只作为账本主体存在。
INSERT INTO users (username, email, status, display_name, password_hash)
VALUES ('jio_platform', 'platform@localhost.invalid', 'disabled', '平台托管账户', '')
ON CONFLICT (username) DO NOTHING;

-- ---------- 7. 权限点（与 internal/module/novel.Module.Spec 保持一致） ----------

INSERT INTO permissions (key, name, grp) VALUES
    ('novel.comments.moderate', '管理小说段评', 'novel'),
    ('novel.reviews.moderate',  '管理小说书评', 'novel'),
    ('novel.urge.manage',       '管理催更悬赏', 'novel')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('novel.comments.moderate','novel.reviews.moderate','novel.urge.manage')
ON CONFLICT DO NOTHING;

-- 编辑角色可管段评与书评；悬赏涉及资金，只留给管理员。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key IN ('novel.comments.moderate','novel.reviews.moderate')
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00206_comic_drama.sql
-- ============================================================================
-- 阶段 7：漫画条漫与短剧沉浸流
--
-- 00200 已建好 comic_books / comic_chapters / drama_series / drama_episodes
-- 与两张全品类凭证表（media_episode_purchases / media_full_buyouts）。
-- 本迁移只补「现有 schema 装不下」的部分：
--   1. 作品软删与审核状态（后台建书 + 作者创作台两条录入路径都需要）；
--   2. 漫画/短剧共用的「自动订阅下一话/集」开关（小说用 novel_bookshelves.auto_subscribe，
--      那张表的 book_id 外键指向 novel_books，无法复用）；
--   3. 列表与重算所需的索引；
--   4. 两个模块的权限点与 modules 登记行。
-- ============================================================================

-- ---------- 1. 作品软删与审核 ----------

ALTER TABLE comic_books ADD COLUMN deleted_at TIMESTAMPTZ;
ALTER TABLE comic_books ADD COLUMN audit_status VARCHAR(16) NOT NULL DEFAULT 'approved';
COMMENT ON COLUMN comic_books.deleted_at IS '手写软删：NULL 表示未删除，查询一律带 deleted_at IS NULL';
COMMENT ON COLUMN comic_books.audit_status IS 'pending | approved | rejected，与 novel_books 同口径';

ALTER TABLE drama_series ADD COLUMN deleted_at TIMESTAMPTZ;
ALTER TABLE drama_series ADD COLUMN audit_status VARCHAR(16) NOT NULL DEFAULT 'approved';
COMMENT ON COLUMN drama_series.deleted_at IS '手写软删：NULL 表示未删除，查询一律带 deleted_at IS NULL';
COMMENT ON COLUMN drama_series.audit_status IS 'pending | approved | rejected，与 novel_books 同口径';

-- ---------- 2. 自动订阅开关 ----------

-- 读者打开后，读到收费话/集时静默扣费解锁下一话/集。
-- 幂等键由 paywall.AutoSubscribeOpKey 派生，重复触发只扣一次。
CREATE TABLE media_auto_subscriptions (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT NOT NULL,
    media_type VARCHAR(16) NOT NULL CHECK (media_type IN ('comic','drama')),
    series_id  BIGINT NOT NULL,
    enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, media_type, series_id)
);
CREATE INDEX idx_media_auto_subs_series ON media_auto_subscriptions (media_type, series_id)
    WHERE enabled;
CREATE TRIGGER trg_media_auto_subscriptions_updated BEFORE UPDATE ON media_auto_subscriptions
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------- 3. 索引 ----------

CREATE INDEX idx_comic_books_author ON comic_books (author_id, deleted_at);
CREATE INDEX idx_comic_books_list ON comic_books (status, total_views DESC, id DESC)
    WHERE deleted_at IS NULL;
-- 一键重算只需要扫非特例话；override 话由批量 UPDATE 的 WHERE 条件显式排除。
CREATE INDEX idx_comic_chapters_paywall ON comic_chapters (book_id, chapter_no)
    WHERE is_access_override = FALSE;

CREATE INDEX idx_drama_series_author ON drama_series (author_id, deleted_at);
CREATE INDEX idx_drama_series_list ON drama_series (status, total_views DESC, id DESC)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_drama_episodes_paywall ON drama_episodes (series_id, episode_no)
    WHERE is_access_override = FALSE;

-- ---------- 4. 权限点与模块行 ----------

INSERT INTO permissions (key, name, grp) VALUES
    ('comic.books.manage',    '管理漫画作品', 'comic'),
    ('comic.chapters.manage', '管理漫画话',   'comic'),
    ('comic.paywall.manage',  '配置漫画收费', 'comic'),
    ('drama.series.manage',   '管理短剧剧集', 'drama'),
    ('drama.episodes.manage', '管理短剧集',   'drama'),
    ('drama.paywall.manage',  '配置短剧收费', 'drama')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('comic.books.manage','comic.chapters.manage','comic.paywall.manage',
                'drama.series.manage','drama.episodes.manage','drama.paywall.manage')
ON CONFLICT DO NOTHING;

-- 编辑角色可管理内容与章节，但不改收费策略（定价事故的防线）。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p
    ON p.key IN ('comic.books.manage','comic.chapters.manage',
                 'drama.series.manage','drama.episodes.manage')
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

INSERT INTO modules (key, version, enabled, licensed) VALUES
    ('comic', '7.0.0', true, true),
    ('drama', '7.0.0', true, true)
ON CONFLICT (key) DO UPDATE SET version = EXCLUDED.version;

-- 来源: 00207_recommend_moderation.sql
-- ============================================================================
-- 阶段 8：番茄式四级赛马推荐与三级 AI 语义审核
--
-- 00200 已建好 content_recommend_pools / user_taste_profiles /
-- moderation_words / moderation_tasks 四张表，本迁移只补三样：
--   1. 审核队列与影子评论的定向索引（无索引时后台队列会走全表扫描）；
--   2. moderation_words.updated_at —— AC 自动机热加载据此判定词库是否变化；
--   3. L3 语义审核驱动注册行 + 两个后台权限点。
--
-- recommend / moderation 是核心包而不是 contract.Module，因此**不写 modules 表**：
-- Registry.LoadEnabled 只遍历已注册模块，多插一行无人读取，只会成为死数据。
-- ============================================================================

-- ---------- 1. 审核队列与影子评论索引 ----------

-- 人工复审的工作集永远是「pending」，按创建时间正序（先到先审）。
-- 部分索引把队列压到常数级，且不随历史任务增长。
CREATE INDEX idx_moderation_tasks_pending ON moderation_tasks(created_at ASC)
    WHERE status = 'pending';

-- 影子评论转公开的清理扫描（以及「低信誉用户近 24h 发言」的封禁清理）。
CREATE INDEX idx_para_comments_shadow ON novel_paragraph_comments(created_at)
    WHERE visibility_mode = 'shadow_hidden';

-- ---------- 2. 词库热加载代次 ----------

ALTER TABLE moderation_words
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
COMMENT ON COLUMN moderation_words.updated_at IS 'AC 自动机热加载判定依据：MAX(updated_at) 变化才重建';

-- 00200 的约定：任何带 updated_at 的表都必须挂 trg_<table>_updated。
CREATE TRIGGER trg_moderation_words_updated BEFORE UPDATE ON moderation_words
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------- 3. L3 语义审核驱动 ----------

-- runtime='native' 表示由 Go 内置的 OpenAI/DeepSeek 兼容驱动实现。
-- config_values 刻意留空：API Key 属于 secret 字段，只能经
-- extension.SettingsManager 写入（AES-256-GCM），迁移里写明文会绕过加密。
INSERT INTO extensions (id, name, version, ext_type, runtime, enabled, manifest_json, config_schema)
VALUES (
    'moderation_llm', 'OpenAI 兼容语义审核', '1.0.0', 'moderation_driver', 'native', FALSE,
    '{"description":"DeepSeek / OpenAI 兼容 chat/completions 语义审核。"}'::jsonb,
    '[{"key":"base_url","label":"Base URL","type":"input","default":"https://api.deepseek.com"},
      {"key":"api_key","label":"API Key","type":"input","secret":true,"default":""},
      {"key":"model","label":"模型","type":"input","default":"deepseek-chat"},
      {"key":"timeout_secs","label":"超时（秒）","type":"number","default":15,"min":3,"max":60},
      {"key":"enabled","label":"启用","type":"switch","default":false}]'::jsonb
)
ON CONFLICT (id) DO NOTHING;

-- ---------- 4. 权限点 ----------

INSERT INTO permissions (key, name, grp) VALUES
    ('recommend.pools.manage', '管理赛马流量池', 'recommend'),
    ('moderation.review',      'AI 审核台复审',   'moderation')
ON CONFLICT (key) DO NOTHING;

-- 管理员：流量池干预 + 审核台。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('recommend.pools.manage', 'moderation.review')
ON CONFLICT DO NOTHING;

-- 编辑：只给审核台。流量池的 boost/强制升降级直接影响分发公平性，
-- 不授予编辑角色（与 00206 中「编辑不得改收费策略」同一条防线）。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p ON p.key = 'moderation.review'
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00208_campaign_leaderboard.sql
-- ============================================================================
-- 阶段 9：预算熔断活动引擎与 Redis ZSET 多维排行榜
--
-- 活动表由 plugins/campaign 独立迁移创建；本迁移只保留榜单与媒体评分。
-- platform_leaderboards 四张表，但没有任何 Go 代码读写它们。本迁移只补
-- 「现有 schema 装不下」的部分，不重复建表：
--   1. 漫画/短剧的评分口径（全品类口碑榜所需）——小说继续用 novel_reviews，
--      新建 media_ratings 只服务 comic/drama，避免双写与口径分裂；
--   2. 离线榜单重算与活动跑批所需索引（当前会退化成全表扫描）；
--   3. 默认阅读宝箱活动、18 条榜单配置、两个后台权限点。
-- ============================================================================

-- ---------- 1. 漫画 / 短剧评分 ----------

ALTER TABLE comic_books
    ADD COLUMN bayesian_rating NUMERIC(4,2) NOT NULL DEFAULT 8.00,
    ADD COLUMN rating_count    INT NOT NULL DEFAULT 0;
COMMENT ON COLUMN comic_books.bayesian_rating IS '加权贝叶斯评分（10 分制），整数算法写入';

ALTER TABLE drama_series
    ADD COLUMN bayesian_rating NUMERIC(4,2) NOT NULL DEFAULT 8.00,
    ADD COLUMN rating_count    INT NOT NULL DEFAULT 0;
COMMENT ON COLUMN drama_series.bayesian_rating IS '加权贝叶斯评分（10 分制），整数算法写入';

-- 只服务漫画/短剧：小说有 novel_reviews（带阅读凭证门槛与全订权重）。
-- weight_score 与 novel_reviews 同口径：普通 1.00、全订 3.00。
CREATE TABLE media_ratings (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL,
    media_type         VARCHAR(16) NOT NULL CHECK (media_type IN ('comic','drama')),
    series_id          BIGINT NOT NULL,
    rating             SMALLINT NOT NULL CHECK (rating BETWEEN 1 AND 5),
    is_full_subscriber BOOLEAN NOT NULL DEFAULT FALSE,
    weight_score       NUMERIC(4,2) NOT NULL DEFAULT 1.00,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, media_type, series_id)
);
CREATE INDEX idx_media_ratings_series ON media_ratings (media_type, series_id);

CREATE TRIGGER trg_media_ratings_updated BEFORE UPDATE ON media_ratings
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------- 2. 榜单离线重算所需索引 ----------

-- 新书飙升榜：只看上架 30 天内的作品。
CREATE INDEX idx_novel_books_created ON novel_books (created_at)
    WHERE deleted_at IS NULL;

-- 书架增长加速度：24h / 前 24h 两次计数都按 (book_id, created_at) 扫描。
CREATE INDEX idx_bookshelves_book_created ON novel_bookshelves (book_id, created_at);
CREATE INDEX idx_bookmarks_target_created ON user_bookmarks (target_type, target_id, created_at);
CREATE INDEX idx_media_auto_subs_created ON media_auto_subscriptions (series_id, created_at);

-- 追读榜 / 征文全勤：按书取「最近发布且过审」的章节。
CREATE INDEX idx_novel_chapters_published ON novel_chapters (book_id, published_at)
    WHERE status = 'published' AND audit_status = 'approved';

-- 畅销榜回落与漫画/短剧实时口径核对。
CREATE INDEX idx_media_episode_purchases_series ON media_episode_purchases (series_id, created_at);
CREATE INDEX idx_media_buyouts_series_created ON media_full_buyouts (series_id, created_at);

-- ---------- 5. 种子：六大榜单 × 三品类 ----------

INSERT INTO platform_leaderboards (code, title, content_type, sort_metric, display_limit, is_active)
SELECT v.code, v.title, v.content_type, v.sort_metric, 50, TRUE
FROM (VALUES
    ('novel_bestseller',  '小说真金畅销榜', 'novel', 'paid_coins'),
    ('novel_readthrough', '小说大热追读榜', 'novel', 'unique_readers_24h'),
    ('novel_rising',      '小说新书飙升榜', 'novel', 'shelf_growth_accel'),
    ('novel_rating',      '小说硬核口碑榜', 'novel', 'bayesian_rating'),
    ('novel_creator',     '小说作家创作榜', 'novel', 'words_and_royalty'),
    ('novel_fan',         '小说粉丝应援榜', 'novel', 'fan_contribution')
) AS v(code, title, content_type, sort_metric)
ON CONFLICT (code) DO NOTHING;

-- ---------- 6. 权限点 ----------

INSERT INTO permissions (key, name, grp) VALUES
    ('campaign.manage',    '管理活动与预算', 'campaign'),
    ('leaderboard.manage', '管理榜单配置与重算', 'campaign')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin'
  AND p.key IN ('campaign.manage', 'leaderboard.manage')
ON CONFLICT DO NOTHING;

-- 编辑只管活动内容，不改榜单配置（榜单重算影响全站分发公平性）。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p ON p.key = 'campaign.manage'
WHERE r.key = 'editor'
ON CONFLICT DO NOTHING;

-- 来源: 00209_novel_review_status.sql
-- ============================================================================
-- 阶段 9 修正：书评审核状态列
--
-- internal/moderation/audit.go 自阶段 8 起就在写 novel_reviews.status
-- （approved / rejected），但 00200 建表时漏了这一列。任何一次书评审核动作
-- 都会因 column "status" does not exist 回滚整笔事务。
--
-- 本迁移补列并补索引；存量书评一律视为已通过（它们已经在线展示、
-- 也已经计入评分，回填成 pending 会让全站评分突然缩水）。
-- ============================================================================

ALTER TABLE novel_reviews
    ADD COLUMN status VARCHAR(16) NOT NULL DEFAULT 'approved';
COMMENT ON COLUMN novel_reviews.status IS 'pending | approved | rejected；只有 approved 计入评分与榜单';

-- 列表查询（book_id + 仅已通过 + 点赞排序）与重算评分的聚合都走这条索引。
CREATE INDEX idx_novel_reviews_book_status
    ON novel_reviews (book_id, status, like_count DESC);

-- 重算贝叶斯评分时的全表聚合（按 status 过滤）。
CREATE INDEX idx_novel_reviews_book_rated
    ON novel_reviews (book_id, rating, weight_score)
    WHERE status = 'approved';

-- 来源: 00210_campaigns.sql
CREATE TABLE IF NOT EXISTS campaigns (
    id BIGSERIAL PRIMARY KEY,
    code VARCHAR(64) NOT NULL UNIQUE,
    title VARCHAR(128) NOT NULL,
    campaign_type VARCHAR(32) NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'draft',
    start_at TIMESTAMPTZ NOT NULL,
    end_at TIMESTAMPTZ NOT NULL,
    max_budget_amount BIGINT NOT NULL DEFAULT 0,
    used_budget_amount BIGINT NOT NULL DEFAULT 0,
    trigger_event VARCHAR(64) NOT NULL DEFAULT '',
    rule_config JSONB NOT NULL DEFAULT '{}'::jsonb,
    lua_script_path VARCHAR(256) NOT NULL DEFAULT '',
    ui_config JSONB NOT NULL DEFAULT '{}'::jsonb,
    version INT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS user_campaign_claims (
    id BIGSERIAL PRIMARY KEY,
    campaign_id BIGINT NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL,
    tier_key VARCHAR(64) NOT NULL,
    cycle_key VARCHAR(32) NOT NULL,
    progress_val BIGINT NOT NULL DEFAULT 0,
    target_val BIGINT NOT NULL DEFAULT 0,
    status VARCHAR(16) NOT NULL DEFAULT 'in_progress',
    reward_snapshot JSONB NOT NULL DEFAULT '{}'::jsonb,
    ledger_op_key VARCHAR(128) NOT NULL DEFAULT '',
    claimed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(campaign_id,user_id,tier_key,cycle_key)
);
CREATE TABLE IF NOT EXISTS novel_contest_entries (
    id BIGSERIAL PRIMARY KEY,
    campaign_id BIGINT NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    book_id BIGINT NOT NULL REFERENCES novel_books(id) ON DELETE CASCADE,
    author_id BIGINT NOT NULL,
    contest_track VARCHAR(64) NOT NULL DEFAULT 'main',
    valid_words_added INT NOT NULL DEFAULT 0,
    streak_days INT NOT NULL DEFAULT 0,
    last_update_date VARCHAR(16) NOT NULL DEFAULT '',
    votes_received INT NOT NULL DEFAULT 0,
    contest_score NUMERIC(10,2) NOT NULL DEFAULT 0,
    enrolled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(campaign_id,book_id)
);
CREATE INDEX IF NOT EXISTS idx_campaigns_type_status ON campaigns(campaign_type,status);
CREATE INDEX IF NOT EXISTS idx_campaigns_flash_free_window ON campaigns(start_at,end_at) WHERE campaign_type='flash_free' AND status='active';
CREATE INDEX IF NOT EXISTS idx_campaign_claims_pending ON user_campaign_claims(updated_at ASC) WHERE status='grant_pending';
CREATE INDEX IF NOT EXISTS idx_campaign_claims_user_cycle ON user_campaign_claims(user_id,cycle_key);
CREATE INDEX IF NOT EXISTS idx_contest_entries_campaign ON novel_contest_entries(campaign_id,author_id);
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='trg_campaigns_updated') THEN
        CREATE TRIGGER trg_campaigns_updated BEFORE UPDATE ON campaigns FOR EACH ROW EXECUTE FUNCTION set_updated_at();
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='trg_user_campaign_claims_updated') THEN
        CREATE TRIGGER trg_user_campaign_claims_updated BEFORE UPDATE ON user_campaign_claims FOR EACH ROW EXECUTE FUNCTION set_updated_at();
    END IF;
END $$;
INSERT INTO campaigns(code,title,campaign_type,status,start_at,end_at,max_budget_amount,rule_config)
VALUES('daily_read_chest','每日阅读宝箱','reader_task','active',NOW()-INTERVAL '1 day',NOW()+INTERVAL '100 year',0,
       '{"tiers":[{"key":"read_5m","minutes":5,"coins":10,"expire_days":7},{"key":"read_30m","minutes":30,"coins":40,"expire_days":7},{"key":"read_60m","minutes":60,"coins":80,"expire_days":7},{"key":"read_120m","minutes":120,"coins":200,"expire_days":7}]}'::jsonb)
ON CONFLICT(code) DO NOTHING;
INSERT INTO permissions(key,name,grp) VALUES('campaign.manage','管理活动与预算','campaign') ON CONFLICT(key) DO NOTHING;
INSERT INTO role_permissions(role_id,permission_id)
SELECT r.id,p.id FROM roles r JOIN permissions p ON p.key='campaign.manage' WHERE r.key='admin' ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 开发阶段允许完整回滚当前基线。

-- 来源: 00210_campaigns.sql
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE key='campaign.manage');
DELETE FROM permissions WHERE key='campaign.manage';
DROP TABLE IF EXISTS novel_contest_entries;
DROP TABLE IF EXISTS user_campaign_claims;
DROP TABLE IF EXISTS campaigns;

-- 来源: 00209_novel_review_status.sql
DROP INDEX IF EXISTS idx_novel_reviews_book_rated;
DROP INDEX IF EXISTS idx_novel_reviews_book_status;
ALTER TABLE novel_reviews DROP COLUMN IF EXISTS status;

-- 来源: 00208_campaign_leaderboard.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('campaign.manage', 'leaderboard.manage'));
DELETE FROM permissions WHERE key IN ('campaign.manage', 'leaderboard.manage');

DELETE FROM platform_leaderboards
WHERE code IN (
    'novel_bestseller','novel_readthrough','novel_rising','novel_rating','novel_creator','novel_fan'
);

DROP INDEX IF EXISTS idx_media_buyouts_series_created;
DROP INDEX IF EXISTS idx_media_episode_purchases_series;
DROP INDEX IF EXISTS idx_novel_chapters_published;
DROP INDEX IF EXISTS idx_media_auto_subs_created;
DROP INDEX IF EXISTS idx_bookmarks_target_created;
DROP INDEX IF EXISTS idx_bookshelves_book_created;
DROP INDEX IF EXISTS idx_novel_books_created;

-- 删除 media_ratings 表时会一并删除触发器；不单独 DROP TRIGGER，
-- 以兼容后续迁移已经移除该表的情况。
DROP INDEX IF EXISTS idx_media_ratings_series;
DROP TABLE IF EXISTS media_ratings;

ALTER TABLE IF EXISTS drama_series
    DROP COLUMN IF EXISTS rating_count,
    DROP COLUMN IF EXISTS bayesian_rating;
ALTER TABLE IF EXISTS comic_books
    DROP COLUMN IF EXISTS rating_count,
    DROP COLUMN IF EXISTS bayesian_rating;

-- 来源: 00207_recommend_moderation.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('recommend.pools.manage', 'moderation.review'));
DELETE FROM permissions WHERE key IN ('recommend.pools.manage', 'moderation.review');

-- extensions 随单一渲染路径迁移移除；基线回滚时 DROP TABLE 会清理其数据。

DROP TRIGGER IF EXISTS trg_moderation_words_updated ON moderation_words;
ALTER TABLE moderation_words DROP COLUMN IF EXISTS updated_at;

DROP INDEX IF EXISTS idx_para_comments_shadow;
DROP INDEX IF EXISTS idx_moderation_tasks_pending;

-- 来源: 00206_comic_drama.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('comic.books.manage','comic.chapters.manage','comic.paywall.manage',
     'drama.series.manage','drama.episodes.manage','drama.paywall.manage'));
DELETE FROM permissions WHERE key IN
    ('comic.books.manage','comic.chapters.manage','comic.paywall.manage',
     'drama.series.manage','drama.episodes.manage','drama.paywall.manage');
DELETE FROM modules WHERE key IN ('comic','drama');

DROP INDEX IF EXISTS idx_drama_episodes_paywall;
DROP INDEX IF EXISTS idx_drama_series_list;
DROP INDEX IF EXISTS idx_drama_series_author;
DROP INDEX IF EXISTS idx_comic_chapters_paywall;
DROP INDEX IF EXISTS idx_comic_books_list;
DROP INDEX IF EXISTS idx_comic_books_author;

DROP INDEX IF EXISTS idx_media_auto_subs_series;
DROP TABLE IF EXISTS media_auto_subscriptions;

ALTER TABLE IF EXISTS drama_series
    DROP COLUMN IF EXISTS audit_status,
    DROP COLUMN IF EXISTS deleted_at;
ALTER TABLE IF EXISTS comic_books
    DROP COLUMN IF EXISTS audit_status,
    DROP COLUMN IF EXISTS deleted_at;

-- 来源: 00204_novel_phase6.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('novel.comments.moderate','novel.reviews.moderate','novel.urge.manage'));
DELETE FROM permissions WHERE key IN
    ('novel.comments.moderate','novel.reviews.moderate','novel.urge.manage');

-- jio_platform 刻意保留：它的账本分录是历史事实，删除用户会让分录失去主体。
-- 回滚后该账户只是不再被使用（托管功能已整体回退）。

DROP INDEX IF EXISTS idx_novel_chapters_tts;
ALTER TABLE novel_chapters
    DROP COLUMN IF EXISTS tts_error,
    DROP COLUMN IF EXISTS tts_attempts,
    DROP COLUMN IF EXISTS tts_claimed_at,
    DROP COLUMN IF EXISTS tts_requested_at;

DROP INDEX IF EXISTS idx_urge_settle;
ALTER TABLE novel_urge_stakes DROP COLUMN IF EXISTS settled_at;
DROP INDEX IF EXISTS idx_urge_contrib_status;
ALTER TABLE novel_urge_contributions DROP COLUMN IF EXISTS status;

DROP INDEX IF EXISTS idx_novel_chapter_reads_chapter;
DROP INDEX IF EXISTS idx_novel_chapter_reads_book;
DROP TABLE IF EXISTS novel_chapter_reads;

DROP INDEX IF EXISTS idx_para_comment_likes_user;
DROP TABLE IF EXISTS novel_paragraph_comment_likes;

DROP INDEX IF EXISTS uq_novel_circles_plate;
ALTER TABLE novel_circles DROP COLUMN IF EXISTS plate_id;
DROP INDEX IF EXISTS idx_forum_topics_circle;
ALTER TABLE forum_topics DROP COLUMN IF EXISTS circle_id;

-- 来源: 00203_novel_studio.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('novel.chapters.manage','novel.paywall.manage'));
DELETE FROM permissions WHERE key IN ('novel.chapters.manage','novel.paywall.manage');

DROP INDEX IF EXISTS idx_novel_chapters_paywall;
DROP INDEX IF EXISTS idx_novel_chapters_scheduled;
ALTER TABLE novel_chapters DROP COLUMN IF EXISTS scheduled_publish_at;

-- 来源: 00202_engagement_interactions.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('novel.categories.manage','novel.tags.manage','novel.books.manage'));
DELETE FROM permissions WHERE key IN
    ('novel.categories.manage','novel.tags.manage','novel.books.manage');

DROP INDEX IF EXISTS idx_novel_books_rating;
DROP INDEX IF EXISTS idx_novel_books_words;
DROP INDEX IF EXISTS idx_novel_books_channel_latest;
DROP INDEX IF EXISTS idx_user_bookmarks_target;
DROP INDEX IF EXISTS idx_novel_books_live;
ALTER TABLE novel_books DROP COLUMN IF EXISTS deleted_at;
DROP TABLE IF EXISTS curated_list_likes;

-- 来源: 00201_bonus_lots_lifecycle_indexes.sql
SELECT 1;

-- 来源: 00200_v5_master_schema.sql
-- 种子数据先删（表删除会连带，但显式删除让本迁移单独回滚也可重入）。
DELETE FROM role_permissions
 WHERE permission_id IN (SELECT id FROM permissions WHERE key = 'extensions.manage');
DELETE FROM permissions WHERE key = 'extensions.manage';

-- 严格按创建顺序反序删除；不使用 CASCADE，让外键错误显式暴露。
DROP TABLE IF EXISTS platform_leaderboards;
DROP TABLE IF EXISTS curated_list_items;
DROP TABLE IF EXISTS user_curated_lists;
DROP TABLE IF EXISTS user_bookmarks;
DROP TABLE IF EXISTS user_histories;
DROP TABLE IF EXISTS moderation_tasks;
DROP TABLE IF EXISTS moderation_words;
DROP TABLE IF EXISTS user_taste_profiles;
DROP TABLE IF EXISTS content_recommend_pools;
DROP TABLE IF EXISTS service_orders;
DROP TABLE IF EXISTS service_gigs;
DROP TABLE IF EXISTS service_providers;
DROP TABLE IF EXISTS media_full_buyouts;
DROP TABLE IF EXISTS media_episode_purchases;
DROP TABLE IF EXISTS drama_episodes;
DROP TABLE IF EXISTS drama_series;
DROP TABLE IF EXISTS comic_chapters;
DROP TABLE IF EXISTS comic_books;
DROP TABLE IF EXISTS novel_reviews;
DROP TABLE IF EXISTS novel_urge_contributions;
DROP TABLE IF EXISTS novel_urge_stakes;
DROP TABLE IF EXISTS novel_circles;
DROP TABLE IF EXISTS novel_paragraph_stats;
DROP TABLE IF EXISTS novel_paragraph_comments;
DROP TABLE IF EXISTS novel_bookshelves;
DROP TABLE IF EXISTS novel_chapters;
DROP TABLE IF EXISTS novel_volumes;
DROP TABLE IF EXISTS novel_books;
DROP TABLE IF EXISTS content_tag_relations;
DROP TABLE IF EXISTS content_tags;
DROP TABLE IF EXISTS content_categories;
DROP TABLE IF EXISTS page_layouts;
DROP TABLE IF EXISTS themes;
DROP TABLE IF EXISTS extensions;

-- 来源: 00113_forum_rbac.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN
    ('forum.plates.manage','forum.topics.moderate','forum.replies.moderate',
     'forum.applications.manage','forum.settings.manage'));
DELETE FROM permissions WHERE key IN
    ('forum.plates.manage','forum.topics.moderate','forum.replies.moderate',
     'forum.applications.manage','forum.settings.manage');

-- 来源: 00112_forum_replies.sql
DROP TABLE IF EXISTS forum_reply_likes;
DROP TRIGGER IF EXISTS trg_forum_replies_updated ON forum_replies;
DROP TABLE IF EXISTS forum_replies;

-- 来源: 00111_forum_topics.sql
DROP TABLE IF EXISTS forum_topic_entitlements;
DROP TABLE IF EXISTS forum_topic_attachments;
DROP TABLE IF EXISTS forum_topic_subscriptions;
DROP TABLE IF EXISTS forum_topic_votes;
DROP TABLE IF EXISTS forum_topic_favorites;
DROP TABLE IF EXISTS forum_topic_ballots;
DROP TABLE IF EXISTS forum_topic_tags;
DROP TABLE IF EXISTS forum_tags;
DROP TRIGGER IF EXISTS trg_forum_topics_updated ON forum_topics;
DROP TABLE IF EXISTS forum_topics;

-- 来源: 00110_forum_plates.sql
DROP TABLE IF EXISTS forum_moderator_applications;
DROP TABLE IF EXISTS forum_plate_entitlements;
DROP TABLE IF EXISTS forum_plate_follows;
DROP TABLE IF EXISTS forum_plate_moderators;
DROP TRIGGER IF EXISTS trg_forum_plates_updated ON forum_plates;
DROP TABLE IF EXISTS forum_plates;
DROP TRIGGER IF EXISTS trg_forum_categories_updated ON forum_categories;
DROP TABLE IF EXISTS forum_categories;

-- 来源: 00017_levels_badges.sql
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN ('levels.view','levels.manage','badges.manage'));
DELETE FROM permissions WHERE key IN ('levels.view','levels.manage','badges.manage');
DROP TABLE IF EXISTS user_badges;
DROP TRIGGER IF EXISTS trg_badges_updated ON badges;
DROP TABLE IF EXISTS badges;
DROP TABLE IF EXISTS user_exp_events;
DROP TABLE IF EXISTS user_levels;

-- 来源: 00016_drop_license.sql
ALTER TABLE installs ADD COLUMN IF NOT EXISTS license_key varchar(255) NOT NULL DEFAULT '';
ALTER TABLE installs ADD COLUMN IF NOT EXISTS license_payload jsonb;
ALTER TABLE installs ADD COLUMN IF NOT EXISTS checked_at timestamptz;
CREATE TABLE IF NOT EXISTS license_states (
    id            bigserial PRIMARY KEY,
    license_key   varchar(255) NOT NULL DEFAULT '',
    domain        varchar(255) NOT NULL DEFAULT '',
    product_code  varchar(64) NOT NULL DEFAULT '',
    status        int NOT NULL DEFAULT 0,
    status_text   varchar(16) NOT NULL DEFAULT 'unlicensed',
    expire_at     timestamptz,
    grace_days    int NOT NULL DEFAULT 7,
    last_ok_at    timestamptz,
    last_error    varchar(500) NOT NULL DEFAULT '',
    last_error_at timestamptz,
    raw           jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS license_events (
    id          bigserial PRIMARY KEY,
    event_type  varchar(32) NOT NULL,
    status      varchar(16) NOT NULL DEFAULT '',
    message     varchar(500) NOT NULL DEFAULT '',
    actor_id    bigint NOT NULL DEFAULT 0,
    ip          varchar(64) NOT NULL DEFAULT '',
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 来源: 00015_backups.sql
DROP TABLE IF EXISTS backups;

-- 来源: 00014_license.sql
DROP TABLE IF EXISTS license_events;
DROP TABLE IF EXISTS license_states;

-- 来源: 00013_seed_rbac.sql
DELETE FROM role_permissions;
DELETE FROM permissions;
DELETE FROM roles;

-- 来源: 00012_notifications_media.sql
DROP TABLE IF EXISTS media_attachments;
DROP TABLE IF EXISTS notifications;

-- 来源: 00011_support.sql
DROP TABLE IF EXISTS identity_events;
DROP TABLE IF EXISTS identity_applications;
DROP TABLE IF EXISTS user_restrictions;
DROP TABLE IF EXISTS reports;
DROP TABLE IF EXISTS ticket_prereplies;
DROP TABLE IF EXISTS ticket_statuses;
DROP TABLE IF EXISTS ticket_types;
DROP TABLE IF EXISTS ticket_notes;
DROP TABLE IF EXISTS ticket_replies;
DROP TABLE IF EXISTS tickets;

-- 来源: 00009_affiliate_revenue_withdraw.sql
DROP TABLE IF EXISTS referral_codes;
DROP TABLE IF EXISTS withdrawals;
DROP TABLE IF EXISTS payout_accounts;
DROP TABLE IF EXISTS revenues;
DROP TABLE IF EXISTS commission_adjustments;
DROP TABLE IF EXISTS commissions;
DROP TABLE IF EXISTS affiliate_relations;

-- 来源: 00007_content_pay_download.sql
DROP TABLE IF EXISTS membership_events;
DROP TABLE IF EXISTS user_memberships;
DROP TABLE IF EXISTS membership_plans;
DROP TABLE IF EXISTS download_tokens;
DROP TABLE IF EXISTS private_assets;
DROP TABLE IF EXISTS content_downloads;
DROP TABLE IF EXISTS content_pay;

-- 来源: 00006_content.sql
DROP TABLE IF EXISTS signin_logs;
DROP TABLE IF EXISTS follows;
DROP TABLE IF EXISTS pages;
DROP TABLE IF EXISTS comments;
DROP TABLE IF EXISTS article_tags;
DROP TRIGGER IF EXISTS trg_articles_updated ON articles;
DROP TABLE IF EXISTS articles;
DROP TABLE IF EXISTS tags;
DROP TRIGGER IF EXISTS trg_categories_updated ON categories;
DROP TABLE IF EXISTS categories;

-- 来源: 00005_orders_payments.sql
DROP TABLE IF EXISTS entitlements;
DROP TABLE IF EXISTS refunds;
DROP TABLE IF EXISTS invite_usages;
DROP TABLE IF EXISTS invite_codes;
DROP TABLE IF EXISTS charge_cards;
DROP TABLE IF EXISTS coupon_usages;
DROP TABLE IF EXISTS coupons;
DROP TABLE IF EXISTS payment_attempts;
DROP TABLE IF EXISTS order_items;
DROP TRIGGER IF EXISTS trg_orders_updated ON orders;
DROP TABLE IF EXISTS orders;

-- 来源: 00004_ledger.sql
DROP TRIGGER IF EXISTS trg_wallet_escrows_updated ON wallet_escrows;
DROP TRIGGER IF EXISTS trg_idempotency_keys_updated ON idempotency_keys;
DROP TRIGGER IF EXISTS trg_service_instances_updated ON service_instances;
DROP INDEX IF EXISTS uniq_service_instances_source_order;
DROP TABLE IF EXISTS service_instances;
DROP TABLE IF EXISTS wallet_escrows;
DROP TABLE IF EXISTS user_bonus_coin_lots;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS commission_debts;
DROP VIEW IF EXISTS financial_flow_entries;
DROP TABLE IF EXISTS financial_flows;
DROP TABLE IF EXISTS ledger_entries;
DROP TABLE IF EXISTS ledger_transactions;
DROP TABLE IF EXISTS ledger_accounts;

-- 来源: 00003_users_auth.sql
DROP TABLE IF EXISTS audit_logs;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS api_tokens;
DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS role_permissions;
DROP TABLE IF EXISTS permissions;
DROP TABLE IF EXISTS roles;
DROP TABLE IF EXISTS user_profiles;
DROP TRIGGER IF EXISTS trg_users_updated ON users;
DROP TABLE IF EXISTS users;

-- 来源: 00002_settings_modules.sql
DROP TABLE IF EXISTS installs;
DROP TABLE IF EXISTS module_settings;
DROP TABLE IF EXISTS modules;
DROP TABLE IF EXISTS settings;

-- 来源: 00001_extensions.sql
DROP FUNCTION IF EXISTS set_updated_at();

-- +goose StatementEnd
