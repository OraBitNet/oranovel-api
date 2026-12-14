-- +goose Up
-- +goose StatementBegin

-- 手机号登录。后台「注册与登录」里的 phone_login 开关一直存在，但 users 表
-- 没有手机号列，整条链路是断的；这里补上列与验证码表。
ALTER TABLE users ADD COLUMN IF NOT EXISTS phone varchar(20) NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS phone_verified_at timestamptz;

-- email 改为「可空串」：手机号注册的账号没有邮箱。
--
-- 保留 NOT NULL，只把 UNIQUE 换成部分唯一索引：PostgreSQL 的 UNIQUE 约束
-- 允许多条 NULL 但不允许多条空串，而 Go 侧的 string 字段读回空串最自然，
-- 因此用 WHERE email <> '' 的部分索引承载唯一性，模型不需要改成 *string。
--
-- 约束名在各环境不一定都是 users_email_key，按定义匹配后删除。
DO $$
DECLARE c text;
BEGIN
    FOR c IN
        SELECT conname FROM pg_constraint
        WHERE conrelid = 'users'::regclass AND contype = 'u'
          AND pg_get_constraintdef(oid) LIKE '%(email)%'
    LOOP
        EXECUTE format('ALTER TABLE users DROP CONSTRAINT %I', c);
    END LOOP;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_email
    ON users (email) WHERE email <> '';
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_phone
    ON users (phone) WHERE phone <> '';

-- 手机号一次性验证码：与 auth_email_codes 同构。
-- 同样只存 sha256 哈希，attempts 满 5 次作废。
CREATE TABLE IF NOT EXISTS auth_phone_codes (
    id          bigserial PRIMARY KEY,
    purpose     varchar(16) NOT NULL,
    phone       varchar(20) NOT NULL,
    code_hash   char(64) NOT NULL,
    attempts    smallint NOT NULL DEFAULT 0,
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz,
    ip          varchar(64) NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 取「某手机号某用途的最近一条」是发码与校验的主查询。
CREATE INDEX IF NOT EXISTS idx_auth_phone_codes_lookup
    ON auth_phone_codes (phone, purpose, created_at DESC);

-- 清理过期行按 expires_at 顺序扫。
CREATE INDEX IF NOT EXISTS idx_auth_phone_codes_expiry
    ON auth_phone_codes (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS auth_phone_codes;
DROP INDEX IF EXISTS uq_users_phone;
DROP INDEX IF EXISTS uq_users_email;
-- 回滚前需先处理掉空邮箱账号，否则这条唯一约束加不上。
ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email);
ALTER TABLE users DROP COLUMN IF EXISTS phone_verified_at;
ALTER TABLE users DROP COLUMN IF EXISTS phone;

-- +goose StatementEnd
