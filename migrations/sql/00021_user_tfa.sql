-- +goose Up
-- +goose StatementBegin

-- 两步验证（TOTP）。
--
-- 独立成表而不是给 users 加列：密钥、备用码与「已验证但未开启」的中间态
-- 只在少数账号上存在，塞进 users 会让每次读用户都带上一列用不到的敏感数据。
-- backup_codes 存的是 sha256 哈希数组，明文只在生成时返回一次。
CREATE TABLE IF NOT EXISTS user_tfa (
    user_id      bigint PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret       varchar(64) NOT NULL,
    backup_codes jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- verified_at：已用验证码确认过密钥正确，但用户还没点「开启」。
    -- 开启要求它足够新，避免半年前的草稿被顺手启用。
    verified_at  timestamptz,
    enabled_at   timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- 登录时按 user_id 查「是否开启」，主键已经覆盖。

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS user_tfa;
-- +goose StatementEnd
