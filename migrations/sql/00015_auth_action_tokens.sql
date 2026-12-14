-- +goose Up
-- +goose StatementBegin

-- 一次性的无密码动作令牌：密码重置、邮箱验证。
--
-- 与 auth_email_codes 的区别是「验证码」用于当场输入，这条用于点开邮件里的
-- 链接——令牌是 32 字节随机串，只在邮件里出现一次，库里只留哈希。
CREATE TABLE IF NOT EXISTS auth_action_tokens (
    id          bigserial PRIMARY KEY,
    purpose     varchar(24) NOT NULL,
    user_id     bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    email       citext NOT NULL DEFAULT '',
    token_hash  char(64) NOT NULL UNIQUE,
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz,
    ip          varchar(64) NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_auth_action_tokens_user
    ON auth_action_tokens (user_id, purpose, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_auth_action_tokens_expiry
    ON auth_action_tokens (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS auth_action_tokens;

-- +goose StatementEnd
