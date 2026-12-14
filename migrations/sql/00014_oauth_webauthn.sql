-- +goose Up
-- +goose StatementBegin

-- 第三方登录账号绑定。
--
-- (provider, provider_uid) 唯一：同一个 GitHub 账号只能绑到一个本站账号。
-- user_id 上加唯一约束是为了「一个用户每个平台只绑一个账号」——
-- 换绑时先删旧行再插新行，避免出现两条并存导致登录时无法判断用哪个。
CREATE TABLE IF NOT EXISTS user_oauth_accounts (
    id            bigserial PRIMARY KEY,
    user_id       bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider      varchar(32) NOT NULL,
    provider_uid  varchar(191) NOT NULL,
    nickname      varchar(191) NOT NULL DEFAULT '',
    avatar_url    varchar(512) NOT NULL DEFAULT '',
    email         citext NOT NULL DEFAULT '',
    raw           jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, provider_uid),
    UNIQUE (user_id, provider)
);

CREATE INDEX IF NOT EXISTS idx_user_oauth_accounts_user ON user_oauth_accounts (user_id);

-- WebAuthn 凭据（passkey）。
--
-- credential_id 是浏览器生成的二进制串，按 base64url 存成文本；
-- 同一台设备可能给不同账号各注册一把钥匙，因此不对 user_id 加唯一约束。
CREATE TABLE IF NOT EXISTS user_webauthn_credentials (
    id              bigserial PRIMARY KEY,
    user_id         bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id   text NOT NULL UNIQUE,
    public_key      bytea NOT NULL,
    sign_count      bigint NOT NULL DEFAULT 0,
    transports      varchar(255) NOT NULL DEFAULT '',
    aaguid          varchar(64) NOT NULL DEFAULT '',
    attestation     varchar(64) NOT NULL DEFAULT '',
    backup_eligible boolean NOT NULL DEFAULT false,
    backup_state    boolean NOT NULL DEFAULT false,
    label           varchar(120) NOT NULL DEFAULT '',
    last_used_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_user_webauthn_credentials_user ON user_webauthn_credentials (user_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS user_webauthn_credentials;
DROP TABLE IF EXISTS user_oauth_accounts;

-- +goose StatementEnd
