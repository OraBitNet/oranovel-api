-- +goose Up
-- +goose StatementBegin

-- 作者签约与作品授权。
--
-- 六张表的分工沿用内容页模块的「编辑态 / 快照 / 留痕」三段式：
--   contract_templates           合同模板的编辑态，管理员改的永远是草稿
--   contract_template_revisions  不可变发布快照，合同实例只引用快照
--   author_contracts             账号级主合同实例（签约主体是作者，不是某一本书）
--   book_grants                  作品级授权单，渠道/分成/买断落在这一层
--   contract_signatures          双方签署留痕，不可覆盖
--   contract_events              审计事件流，只追加
--
-- 合同一旦签署，条款就以 template_revision_id + body_hash 固化：
-- 后台改模板正文不会篡改已生效合同，新签的合同才用新快照。

CREATE TABLE IF NOT EXISTS contract_templates (
    id                    bigserial PRIMARY KEY,
    template_key          varchar(64)  NOT NULL,
    -- author_main=账号主合同；book_grant=单本作品授权单。两类条款结构不同，
    -- 用同一张表但不同 kind，避免两套几乎一样的模板管理后台。
    kind                  varchar(20)  NOT NULL,
    title                 varchar(191) NOT NULL,
    body_md               text         NOT NULL DEFAULT '',
    status                varchar(16)  NOT NULL DEFAULT 'draft',
    effective_at          timestamptz,
    published_revision_id bigint,
    created_by            bigint,
    created_at            timestamptz  NOT NULL DEFAULT now(),
    updated_at            timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT ck_contract_templates_kind   CHECK (kind IN ('author_main','book_grant')),
    CONSTRAINT ck_contract_templates_status CHECK (status IN ('draft','published','archived')),
    -- 同一模板键在一个 kind 下只有一条；主合同与授权单允许同名各一份。
    CONSTRAINT uq_contract_templates_key_kind UNIQUE (template_key, kind)
);

-- 注意：本表先于 revisions 建表，反向外键在 revisions 之后就补（见下方 ALTER TABLE）。

CREATE TRIGGER trg_contract_templates_updated BEFORE UPDATE ON contract_templates
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 发布快照：只插入、不更新。合同实例引用这里，不再回看草稿表。
CREATE TABLE IF NOT EXISTS contract_template_revisions (
    id            bigserial PRIMARY KEY,
    template_id   bigint       NOT NULL REFERENCES contract_templates(id) ON DELETE RESTRICT,
    revision_no   int          NOT NULL,
    body_md       text         NOT NULL,
    content_hash  char(64)     NOT NULL,
    hash_schema   varchar(32)  NOT NULL DEFAULT 'sha256',
    published_at  timestamptz  NOT NULL DEFAULT now(),
    published_by  bigint,
    CONSTRAINT uq_contract_template_revisions_no UNIQUE (template_id, revision_no)
);

-- 供复合外键使用：保证 published_revision_id 指向的快照属于同一个模板。
CREATE UNIQUE INDEX IF NOT EXISTS uq_contract_template_revisions_id_template
    ON contract_template_revisions (id, template_id);

-- 两表建好后再补反向外键（存在循环引用，无法在 CREATE TABLE 内声明）。
-- 复合外键 (published_revision_id, id) → (id, template_id) 同时约束两件事：
--   1. 指针指向的快照真实存在；
--   2. 该快照属于当前模板，杜绝「A 模板指向 B 模板的快照」。
-- MATCH SIMPLE（默认）：published_revision_id 为 NULL 时不校验，正是未发布态所需。
ALTER TABLE contract_templates
    ADD CONSTRAINT fk_contract_templates_published_revision
    FOREIGN KEY (published_revision_id, id)
    REFERENCES contract_template_revisions (id, template_id)
    ON DELETE RESTRICT;

-- 账号级主合同实例。author_id 与 novel_books.author_id 一样不建外键：
-- 作者账号注销走软删，历史合同必须仍能独立举证，不能被级联删除带走。
CREATE TABLE IF NOT EXISTS author_contracts (
    id                   bigserial PRIMARY KEY,
    contract_uuid        uuid         NOT NULL DEFAULT gen_random_uuid(),
    author_id            bigint       NOT NULL,
    template_revision_id bigint       NOT NULL REFERENCES contract_template_revisions(id) ON DELETE RESTRICT,
    -- 冗余存快照的 revision_no：列表页展示「第几版条款」不必 JOIN 快照表。
    template_version     int          NOT NULL,
    body_hash            char(64)     NOT NULL,
    status               varchar(24)  NOT NULL DEFAULT 'draft',
    exclusive            boolean      NOT NULL DEFAULT false,
    -- 0 = 未约定（例如纯买断合同），0..10000 为分成基点。
    revenue_share_bp     int          NOT NULL DEFAULT 0,
    settlement_cycle     varchar(16)  NOT NULL DEFAULT 'monthly',
    min_guarantee_minor  bigint       NOT NULL DEFAULT 0,
    -- 作者提交的结算账户、笔名等结构化材料，字段随合同类型演进，故不进列。
    terms_json           jsonb,
    applied_at           timestamptz,
    sign_deadline        timestamptz,
    reviewed_by          bigint,
    reviewed_at          timestamptz,
    review_note          text,
    effective_at         timestamptz,
    expires_at           timestamptz,
    terminated_at        timestamptz,
    terminate_reason     text,
    created_at           timestamptz  NOT NULL DEFAULT now(),
    updated_at           timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT uq_author_contracts_uuid UNIQUE (contract_uuid),
    CONSTRAINT ck_author_contracts_status CHECK (status IN (
        'draft','pending_review','rejected','pending_sign','pending_platform_sign',
        'active','terminating','terminated','expired'
    )),
    CONSTRAINT ck_author_contracts_share CHECK (revenue_share_bp >= 0 AND revenue_share_bp <= 10000)
);

-- 一个作者同时只能有一份「在途或生效」的主合同。
-- 部分唯一索引把这条业务规则交给数据库：并发提交两份申请也只有一份能落库。
CREATE UNIQUE INDEX IF NOT EXISTS uq_author_contracts_blocking
    ON author_contracts (author_id)
    WHERE status IN ('pending_review','pending_sign','pending_platform_sign','active','terminating');

CREATE INDEX IF NOT EXISTS idx_author_contracts_author  ON author_contracts (author_id);
CREATE INDEX IF NOT EXISTS idx_author_contracts_status  ON author_contracts (status);
-- 到期扫描：只要 active/terminating 且到期时刻已到。
CREATE INDEX IF NOT EXISTS idx_author_contracts_expires ON author_contracts (expires_at);

CREATE TRIGGER trg_author_contracts_updated BEFORE UPDATE ON author_contracts
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 作品级授权单。book_id 同样不建外键，理由与 author_id 一致：
-- 作品物理删除会让授权举证链断裂，作品侧统一软删。
CREATE TABLE IF NOT EXISTS book_grants (
    id               bigserial PRIMARY KEY,
    -- legacy 回填的存量签约没有合同实例，因此允许为空。
    contract_id      bigint       REFERENCES author_contracts(id) ON DELETE SET NULL,
    book_id          bigint       NOT NULL,
    origin           varchar(16)  NOT NULL DEFAULT 'contract',
    -- legacy 存量只知道「签过约」，不知道独家与否，故允许为空。
    scope            varchar(20),
    channels         jsonb,
    -- 为空表示继承上级主合同的分成比例。
    revenue_share_bp int,
    buyout_minor     bigint       NOT NULL DEFAULT 0,
    status           varchar(16)  NOT NULL DEFAULT 'pending',
    effective_at     timestamptz,
    expires_at       timestamptz,
    revoked_at       timestamptz,
    reviewed_by      bigint,
    reviewed_at      timestamptz,
    review_note      text,
    created_at       timestamptz  NOT NULL DEFAULT now(),
    updated_at       timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT ck_book_grants_origin CHECK (origin IN ('contract','legacy')),
    CONSTRAINT ck_book_grants_scope  CHECK (scope IS NULL OR scope IN ('exclusive','non_exclusive')),
    CONSTRAINT ck_book_grants_share  CHECK (revenue_share_bp IS NULL
                                             OR (revenue_share_bp >= 0 AND revenue_share_bp <= 10000)),
    CONSTRAINT ck_book_grants_status CHECK (status IN ('pending','active','revoked','expired'))
);

-- 一本书同时只能有一份生效授权：换签必须先把旧的置 revoked/expired。
CREATE UNIQUE INDEX IF NOT EXISTS uq_book_grants_active
    ON book_grants (book_id)
    WHERE status = 'active';

CREATE INDEX IF NOT EXISTS idx_book_grants_contract ON book_grants (contract_id);
CREATE INDEX IF NOT EXISTS idx_book_grants_book     ON book_grants (book_id);
CREATE INDEX IF NOT EXISTS idx_book_grants_status   ON book_grants (status);

CREATE TRIGGER trg_book_grants_updated BEFORE UPDATE ON book_grants
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 签署留痕：不可变。body_hash 记录签署当时看到的正文哈希，
-- 与 author_contracts.body_hash 对不上就说明合同被篡改过。
CREATE TABLE IF NOT EXISTS contract_signatures (
    id          bigserial PRIMARY KEY,
    contract_id bigint       NOT NULL REFERENCES author_contracts(id) ON DELETE RESTRICT,
    signer_id   bigint       NOT NULL,
    signer_role varchar(16)  NOT NULL,
    method      varchar(20)  NOT NULL,
    body_hash   char(64)     NOT NULL,
    ip          inet,
    ua          text,
    evidence    jsonb,
    signed_at   timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT ck_contract_signatures_role   CHECK (signer_role IN ('author','platform')),
    CONSTRAINT ck_contract_signatures_method CHECK (method IN ('sms_otp','email_otp','password','upload')),
    -- 一份合同的每一方只签一次；重复签署不产生第二条举证。
    CONSTRAINT uq_contract_signatures_role   UNIQUE (contract_id, signer_role)
);

CREATE INDEX IF NOT EXISTS idx_contract_signatures_contract ON contract_signatures (contract_id);

-- 审计事件流：只追加，作者与管理员共用同一条时间线。
CREATE TABLE IF NOT EXISTS contract_events (
    id          bigserial PRIMARY KEY,
    contract_id bigint       NOT NULL REFERENCES author_contracts(id) ON DELETE CASCADE,
    event       varchar(32)  NOT NULL,
    actor_id    bigint,
    actor_role  varchar(16),
    note        text,
    payload     jsonb,
    created_at  timestamptz  NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_contract_events_contract ON contract_events (contract_id, created_at DESC);

-- 权限点：模板管理归管理员，审核与查看下放编辑，平台侧签署只给管理员。
INSERT INTO permissions (key, name, grp) VALUES
    ('contract.templates.manage', '管理合同模板', 'contract'),
    ('contract.review',           '审核签约与授权', 'contract'),
    ('contract.sign',             '平台侧签署合同', 'contract'),
    ('contract.view',             '查看合同与授权', 'contract')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key LIKE 'contract.%'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'editor' AND p.key IN ('contract.review','contract.view')
ON CONFLICT DO NOTHING;

-- 存量回填：历史上已签约（is_vip_contract = TRUE）的作品补一条 legacy 授权单，
-- 否则新授权体系上线当天这些书会因为「找不到生效授权」而无法继续收费。
-- NOT EXISTS 保证可重复执行：已有生效授权（含本迁回填的）不重复插入。
INSERT INTO book_grants (contract_id, book_id, origin, scope, status, effective_at, expires_at)
SELECT NULL, b.id, 'legacy', NULL, 'active',
       COALESCE(b.latest_published_at, b.created_at, now()), NULL
FROM novel_books b
WHERE b.is_vip_contract = true
  AND b.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM book_grants g WHERE g.book_id = b.id AND g.status = 'active'
  );

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 严格反向：先撤权限，再删索引与表。
-- 表删除顺序必须先子后父：contract_events / contract_signatures / book_grants
-- 都引用 author_contracts，author_contracts 引用 revisions，revisions 引用 templates。
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key LIKE 'contract.%');
DELETE FROM permissions WHERE key LIKE 'contract.%';

DROP INDEX IF EXISTS idx_contract_events_contract;
DROP TABLE IF EXISTS contract_events;

DROP INDEX IF EXISTS idx_contract_signatures_contract;
DROP TABLE IF EXISTS contract_signatures;

-- 触发器必须在其表还存在时撤除，故先于 DROP TABLE。
DROP TRIGGER IF EXISTS trg_book_grants_updated ON book_grants;
DROP INDEX IF EXISTS idx_book_grants_status;
DROP INDEX IF EXISTS idx_book_grants_book;
DROP INDEX IF EXISTS idx_book_grants_contract;
DROP INDEX IF EXISTS uq_book_grants_active;
DROP TABLE IF EXISTS book_grants;

DROP TRIGGER IF EXISTS trg_author_contracts_updated ON author_contracts;
DROP INDEX IF EXISTS idx_author_contracts_expires;
DROP INDEX IF EXISTS idx_author_contracts_status;
DROP INDEX IF EXISTS idx_author_contracts_author;
DROP INDEX IF EXISTS uq_author_contracts_blocking;
DROP TABLE IF EXISTS author_contracts;

-- 反向外键必须先撤，否则 contract_templates 仍指向 revisions，删表会被拒绝。
ALTER TABLE contract_templates DROP CONSTRAINT IF EXISTS fk_contract_templates_published_revision;
DROP INDEX IF EXISTS uq_contract_template_revisions_id_template;
DROP TABLE IF EXISTS contract_template_revisions;

DROP TRIGGER IF EXISTS trg_contract_templates_updated ON contract_templates;
DROP TABLE IF EXISTS contract_templates;

-- +goose StatementEnd