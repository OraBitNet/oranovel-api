-- +goose Up
-- +goose StatementBegin

-- 稿酬月度对账单。
--
-- 对账单是「合同 → 期间」的聚合快照：每月由 royalty:statement_build 任务按
-- 生效合同与其名下生效授权作品的 royalty_cash 入账汇总生成，同一合同同一期间
-- 只有一张（uq_royalty_statements_period），重复跑任务不会产生重复单据。
--
-- 状态机：draft（生成后待运营确认）→ confirmed（确认可结算，作者可见）→ void。
-- 作者侧只展示 confirmed 的单据；draft 与 void 仅在后台可见。

CREATE TABLE IF NOT EXISTS royalty_statements (
    id                bigserial   PRIMARY KEY,
    contract_id       bigint      NOT NULL REFERENCES author_contracts(id) ON DELETE RESTRICT,
    author_id         bigint      NOT NULL,
    period_start      date        NOT NULL,
    period_end        date        NOT NULL,
    status            varchar(16) NOT NULL DEFAULT 'draft',
    -- 出账时合同上约定的分成基点：单据落库后不再跟随合同改动。
    revenue_share_bp  int         NOT NULL DEFAULT 0,
    gross_minor       bigint      NOT NULL DEFAULT 0,
    income_minor      bigint      NOT NULL DEFAULT 0,
    payable_minor     bigint      NOT NULL DEFAULT 0,
    currency          char(3)     NOT NULL DEFAULT 'CNY',
    item_count        int         NOT NULL DEFAULT 0,
    settled_by        bigint,
    settled_at        timestamptz,
    note              text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ck_royalty_statements_status CHECK (status IN ('draft','confirmed','void')),
    CONSTRAINT ck_royalty_statements_period CHECK (period_end >= period_start),
    CONSTRAINT uq_royalty_statements_period UNIQUE (contract_id, period_start, period_end)
);

CREATE INDEX IF NOT EXISTS idx_royalty_statements_author
    ON royalty_statements (author_id, period_start DESC);
CREATE INDEX IF NOT EXISTS idx_royalty_statements_status
    ON royalty_statements (status, period_start DESC);

CREATE TRIGGER trg_royalty_statements_updated BEFORE UPDATE ON royalty_statements
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- 对账明细：每条对应一笔 royalty_cash 入账（entry_id 唯一），
-- 因此同一笔入账不可能被两个月度单据重复计入。
CREATE TABLE IF NOT EXISTS royalty_statement_items (
    id             bigserial    PRIMARY KEY,
    statement_id   bigint       NOT NULL REFERENCES royalty_statements(id) ON DELETE CASCADE,
    entry_id       bigint       NOT NULL,
    book_id        bigint       NOT NULL,
    book_title     varchar(191) NOT NULL DEFAULT '',
    occurred_at    timestamptz  NOT NULL,
    ref_type       varchar(32)  NOT NULL DEFAULT '',
    ref_key        varchar(191) NOT NULL DEFAULT '',
    gross_minor    bigint       NOT NULL DEFAULT 0,
    income_minor   bigint       NOT NULL DEFAULT 0,
    remark         varchar(255) NOT NULL DEFAULT '',
    created_at     timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT uq_royalty_statement_items_entry UNIQUE (entry_id)
);

CREATE INDEX IF NOT EXISTS idx_royalty_statement_items_statement
    ON royalty_statement_items (statement_id, id);

-- 权限：查看看稿酬对账单（运营）/ 确认并结算稿酬对账单（管理员）。
-- 与 00022 的写法一致：先插权限，再按角色分发，ON CONFLICT 保证可重复执行。
INSERT INTO permissions (key, name, grp) VALUES
    ('royalty.statements.view',   '查看稿酬对账单',     'royalty'),
    ('royalty.statements.settle', '确认并结算稿酬对账单', 'royalty')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key LIKE 'royalty.%'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'editor' AND p.key = 'royalty.statements.view'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 严格反向：先撤权限，再按子表 → 父表顺序删表，触发器先于其表撤除。
DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key LIKE 'royalty.%');
DELETE FROM permissions WHERE key LIKE 'royalty.%';

DROP INDEX IF EXISTS idx_royalty_statement_items_statement;
DROP TABLE IF EXISTS royalty_statement_items;

DROP TRIGGER IF EXISTS trg_royalty_statements_updated ON royalty_statements;
DROP INDEX IF EXISTS idx_royalty_statements_status;
DROP INDEX IF EXISTS idx_royalty_statements_author;
DROP TABLE IF EXISTS royalty_statements;

-- +goose StatementEnd