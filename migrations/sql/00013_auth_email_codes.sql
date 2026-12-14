-- +goose Up
-- +goose StatementBegin

-- 邮箱一次性验证码。
--
-- 只存 sha256 哈希，与 sessions.token_hash 同一口径：数据库被读走也无法
-- 直接拿到可用的验证码。attempts 满 5 次就把这条作废（置 consumed_at），
-- 避免六位数字被穷举。
CREATE TABLE IF NOT EXISTS auth_email_codes (
    id          bigserial PRIMARY KEY,
    purpose     varchar(16) NOT NULL,
    email       citext NOT NULL,
    code_hash   char(64) NOT NULL,
    attempts    smallint NOT NULL DEFAULT 0,
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz,
    ip          varchar(64) NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 取「某邮箱某用途的最近一条」是发码与校验的主查询。
CREATE INDEX IF NOT EXISTS idx_auth_email_codes_lookup
    ON auth_email_codes (email, purpose, created_at DESC);

-- 清理过期行按 expires_at 顺序扫。
CREATE INDEX IF NOT EXISTS idx_auth_email_codes_expiry
    ON auth_email_codes (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS auth_email_codes;

-- +goose StatementEnd
