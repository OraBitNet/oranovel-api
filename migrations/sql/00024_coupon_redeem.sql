-- +goose Up
-- +goose StatementBegin

-- 优惠券与兑换码链路补齐（数据层）。
--
-- 基线只建了 coupons/coupon_usages/charge_cards 的骨架，orders 也缺金额拆分字段；
-- 00005 下线未接线权限时又把 coupons.manage/charge_cards.manage 一并删除。这里一次性
-- 把三张表运营必需的列、订单折扣字段与缺失的权限点补齐，作为后续服务层（Task 2+）的
-- 落库契约。所有加列/建索引均带 IF NOT EXISTS，可重复执行。

-- 优惠券：标题、描述、创建人、更新时间，供后台列表与详情展示。
ALTER TABLE coupons ADD COLUMN IF NOT EXISTS title       varchar(120) NOT NULL DEFAULT '';
ALTER TABLE coupons ADD COLUMN IF NOT EXISTS description varchar(500) NOT NULL DEFAULT '';
ALTER TABLE coupons ADD COLUMN IF NOT EXISTS created_by  bigint       NOT NULL DEFAULT 0;
ALTER TABLE coupons ADD COLUMN IF NOT EXISTS updated_at  timestamptz  NOT NULL DEFAULT now();
-- 后台按「状态 + 有效期」筛选可用券。
CREATE INDEX IF NOT EXISTS idx_coupons_status_expires ON coupons (status, expires_at);

-- 优惠券核销记录：补充券码快照、原价与占用状态，支持「占用→已使用→已释放」生命周期。
ALTER TABLE coupon_usages ADD COLUMN IF NOT EXISTS coupon_code            varchar(60) NOT NULL DEFAULT '';
ALTER TABLE coupon_usages ADD COLUMN IF NOT EXISTS original_amount_minor  bigint      NOT NULL DEFAULT 0;
ALTER TABLE coupon_usages ADD COLUMN IF NOT EXISTS status                 varchar(16) NOT NULL DEFAULT 'used';
ALTER TABLE coupon_usages ADD COLUMN IF NOT EXISTS released_at            timestamptz;
-- 逐券核对占用/已用数量，供释放任务扫描。
CREATE INDEX IF NOT EXISTS idx_coupon_usages_coupon_status ON coupon_usages (coupon_id, status);

-- 订单：拆分原价/优惠/实付，落券 ID 与券码快照，便于订单详情与对账。
ALTER TABLE orders ADD COLUMN IF NOT EXISTS original_amount_minor bigint      NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN IF NOT EXISTS discount_minor        bigint      NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN IF NOT EXISTS coupon_id             bigint      NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN IF NOT EXISTS coupon_code           varchar(60) NOT NULL DEFAULT '';
-- 历史订单没有原价概念：实付即原价，回填后由业务逻辑继续维护。
UPDATE orders SET original_amount_minor = amount_minor WHERE original_amount_minor = 0;
-- 只有用券订单 coupon_id>0，用部分索引更省空间。
CREATE INDEX IF NOT EXISTS idx_orders_coupon ON orders (coupon_id) WHERE coupon_id > 0;

-- 充值卡：批次与创建人；卡号由「可空且不唯一」收紧为「非空全局唯一」。
ALTER TABLE charge_cards ADD COLUMN IF NOT EXISTS batch_id   varchar(32) NOT NULL DEFAULT '';
ALTER TABLE charge_cards ADD COLUMN IF NOT EXISTS created_by bigint      NOT NULL DEFAULT 0;
-- 类型语义由旧的 balance|points|vip 收敛为 coins|points|vip（书币即余额）。
ALTER TABLE charge_cards ALTER COLUMN type SET DEFAULT 'coins';
COMMENT ON COLUMN charge_cards.type IS 'coins|points|vip';
-- 卡号必须全局唯一（空串视为未生成，不参与唯一约束）。
CREATE UNIQUE INDEX IF NOT EXISTS uniq_charge_cards_card_no ON charge_cards (card_no) WHERE card_no <> '';
CREATE INDEX IF NOT EXISTS idx_charge_cards_batch ON charge_cards (batch_id);

-- 权限点：00005 曾删除这两个未接线权限，随本链路补齐后重新落库。
INSERT INTO permissions (key, name, grp) VALUES
    ('coupons.manage',      '管理优惠券', 'orders'),
    ('charge_cards.manage', '管理充值卡', 'orders')
ON CONFLICT (key) DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 严格反向：先撤索引，再撤列，最后回收权限。
DROP INDEX IF EXISTS idx_charge_cards_batch;
DROP INDEX IF EXISTS uniq_charge_cards_card_no;
-- 恢复旧的默认值与注释，避免回滚后新旧口径混用。
ALTER TABLE charge_cards ALTER COLUMN type SET DEFAULT 'balance';
COMMENT ON COLUMN charge_cards.type IS 'balance|points|vip';
ALTER TABLE charge_cards DROP COLUMN IF EXISTS created_by;
ALTER TABLE charge_cards DROP COLUMN IF EXISTS batch_id;

DROP INDEX IF EXISTS idx_orders_coupon;
ALTER TABLE orders DROP COLUMN IF EXISTS coupon_code;
ALTER TABLE orders DROP COLUMN IF EXISTS coupon_id;
ALTER TABLE orders DROP COLUMN IF EXISTS discount_minor;
ALTER TABLE orders DROP COLUMN IF EXISTS original_amount_minor;

DROP INDEX IF EXISTS idx_coupon_usages_coupon_status;
ALTER TABLE coupon_usages DROP COLUMN IF EXISTS released_at;
ALTER TABLE coupon_usages DROP COLUMN IF EXISTS status;
ALTER TABLE coupon_usages DROP COLUMN IF EXISTS original_amount_minor;
ALTER TABLE coupon_usages DROP COLUMN IF EXISTS coupon_code;

DROP INDEX IF EXISTS idx_coupons_status_expires;
ALTER TABLE coupons DROP COLUMN IF EXISTS updated_at;
ALTER TABLE coupons DROP COLUMN IF EXISTS created_by;
ALTER TABLE coupons DROP COLUMN IF EXISTS description;
ALTER TABLE coupons DROP COLUMN IF EXISTS title;

DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key IN ('coupons.manage', 'charge_cards.manage'));
DELETE FROM permissions WHERE key IN ('coupons.manage', 'charge_cards.manage');

-- +goose StatementEnd
