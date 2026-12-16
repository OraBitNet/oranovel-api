# 活动引擎 API 文档

> 适用版本：`oranovel-api` 活动引擎（迁移 `00025_campaign_engine.sql`）
>
> 覆盖范围：活动管理、机制配置、配置预览/发布、前台活动中心、领取与签到。
>
> 统一前缀：`/api/v1`

## 1. 概览

活动引擎由「活动定义 + 机制插件 + 进度账本 + 奖励管线」组成：

- 活动定义：`campaigns` 表，描述活动标题、类型、时间窗、预算、规则与 UI。
- 机制插件：`task`（通用任务）、`checkin`（每日签到）、`writing_contest`（征文）、`flash_free`（限时免费）。
- 进度账本：`user_campaign_progress`、`campaign_event_ledger`、`user_campaign_checkins`。
- 领奖：`user_campaign_claims`，状态机为 `in_progress → claimable → grant_pending → claimed`。

接口分为两类：

| 分组 | 前缀 | 认证 |
|---|---|---|
| 管理端 | `/api/v1/admin/campaigns` | `RequireJWT → RequireAdminRole → RequirePermission("campaign.manage")` |
| 用户端 | `/api/v1/user/campaigns` | `OptionalSession`；列表/详情匿名可读，领取/签到需登录 |

## 2. 通用约定

### 2.1 响应信封

所有接口统一返回：

```json
{
  "success": true,
  "code": "success",
  "data": {},
  "message": "操作成功",
  "request_id": "req_xxx"
}
```

失败示例：

```json
{
  "success": false,
  "code": "error",
  "message": "该奖励已领取",
  "error": {
    "code": "already_claimed"
  },
  "request_id": "req_xxx"
}
```

### 2.2 时间与数值

- 时间：RFC3339，例如 `2026-12-16T10:00:00+08:00`。
- `max_budget_amount`、`used_budget_amount`、`coins`：整数，单位为赠币数量；`max_budget_amount=0` 表示不限预算。
- `target`、`progress`：单位由机制指标决定，例如 `read_seconds` 为秒，`checkin_days` 为天。
- 活动周期键 `cycle_key`：
  - `daily`：`yyyymmdd`，例如 `20261216`
  - `weekly`：ISO 周，例如 `2026W51`
  - `monthly`：`yyyyMM`，例如 `202612`
  - `once`：固定为 `all`

### 2.3 认证

管理端：

```http
Authorization: Bearer <admin_access_token>
```

用户端：

```http
Cookie: oranovel_session=<session>
```

列表与详情允许匿名访问；领取、签到、签到日历需要登录，未登录返回 `401 unauthorized`。

### 2.4 幂等

- 领取接口按业务键 `(campaign_id, user_id, tier_key, cycle_key)` 幂等，同一节点同一周期只发一次奖励。
- 签到按 `(campaign_id, user_id, checkin_date)` 唯一，同日重复签到返回 `replayed=true`。
- 客户端写请求建议携带 `Idempotency-Key`；服务端领取本身不依赖该头也能保证不重复发奖。
- 重复领取返回 `409 already_claimed`，不是重复发放。

### 2.5 分页

管理端列表接口：

```http
GET /api/v1/admin/campaigns?page=1&page_size=20&campaign_type=task
```

分页响应：

```json
{
  "items": [],
  "total": 0,
  "page": 1,
  "page_size": 20
}
```

`page_size` 最大 `100`。

### 2.6 枚举

**活动状态 `status`**

| 值 | 说明 |
|---|---|
| `draft` | 草稿，可编辑规则 |
| `active` | 进行中，可发奖 |
| `paused` | 已暂停，可编辑规则 |
| `circuit_broken` | 预算熔断，只能通过重置预算恢复 |
| `ended` | 已结束 |

**领取状态 `status`（NodeView / Claim）**

| 值 | 说明 |
|---|---|
| `in_progress` | 进行中 |
| `claimable` | 已达标，可领取 |
| `grant_pending` | 已占预算，奖励发放中/待补偿 |
| `claimed` | 已领取 |

**机制类型 `campaign_type`**

| 值 | 说明 |
|---|---|
| `task` | 通用任务（每日阅读、时长、累计任务） |
| `checkin` | 每日签到 |
| `writing_contest` | 征文与连续日更全勤 |
| `flash_free` | 限时免费 |

**奖励类型 `reward.type`**

| 值 | 说明 | 首批状态 |
|---|---|---|
| `bonus_coins` | 限时赠币 | 已支持 |
| `coupon` | 优惠券 | 预留扩展 |
| `exposure_quota` | 曝光配额 | 预留扩展 |
| `badge` | 徽章 | 预留扩展 |
| `external` | 外部履约 | 预留扩展 |

> 首批活动（task / checkin / 征文）实际发奖使用 `bonus_coins`；征文已有的 `exposure` 全勤奖仍由征文扫描旧链路处理。

## 3. 数据模型

### 3.1 Campaign

```json
{
  "id": 1,
  "code": "daily_read_chest",
  "title": "每日阅读宝箱",
  "campaign_type": "task",
  "status": "active",
  "start_at": "2026-12-01T00:00:00+08:00",
  "end_at": "2027-12-01T00:00:00+08:00",
  "max_budget_amount": 0,
  "used_budget_amount": 0,
  "trigger_event": "",
  "rule_config": {},
  "lua_script_path": "",
  "ui_config": {},
  "version": 3,
  "published_at": "2026-12-01T00:00:00+08:00",
  "created_at": "2026-11-30T12:00:00+08:00",
  "updated_at": "2026-12-01T00:00:00+08:00"
}
```

### 3.2 CampaignStats

```json
{
  "claimed": 120,
  "grant_pending": 0,
  "remaining_budget": 880,
  "active_tiers": 4
}
```

`remaining_budget=-1` 表示不限预算。

### 3.3 MechanicMeta

`GET /admin/campaigns/mechanics` 返回的机制元数据：

```json
{
  "type": "task",
  "name": "通用任务",
  "description": "每日阅读 / 时长 / 累计任务",
  "config_schema": {
    "type": "object",
    "required": ["metric", "tiers"],
    "properties": {}
  },
  "ui_schema": {}
}
```

后台可据此渲染类型选择与规则表单。

### 3.4 CampaignView / NodeView

用户端列表和详情返回：

```json
{
  "campaign": { "id": 1, "code": "daily_read_chest", "title": "每日阅读宝箱", "campaign_type": "task", "status": "active" },
  "cycle_key": "20261216",
  "progress": {
    "read_seconds": 1200
  },
  "nodes": [
    {
      "key": "read_5m",
      "target": 300,
      "progress": 1200,
      "status": "claimed",
      "reward": { "type": "bonus_coins", "coins": 10, "expire_days": 7 },
      "meta": { "metric": "read_seconds" }
    }
  ]
}
```

`progress` 是「指标键 → 当前周期累计值」；匿名访问时为空对象。

### 3.5 ClaimResult

```json
{
  "campaign_id": 1,
  "campaign_code": "daily_read_chest",
  "tier_key": "read_5m",
  "cycle_key": "20261216",
  "coins": 10,
  "lot_id": 1001,
  "expires_at": "2026-12-23T10:00:00+08:00",
  "replayed": false
}
```

### 3.6 CheckinResult

```json
{
  "date": "2026-12-16",
  "streak_days": 3,
  "replayed": false
}
```

### 3.7 CheckinState

```json
{
  "month": "2026-12",
  "days": ["2026-12-01", "2026-12-02"],
  "streak_days": 2,
  "nodes": [
    {
      "key": "daily",
      "target": 1,
      "reward": { "type": "bonus_coins", "coins": 5 }
    }
  ]
}
```

### 3.8 ContestEntry

```json
{
  "id": 1,
  "campaign_id": 2,
  "book_id": 100,
  "author_id": 20,
  "contest_track": "fantasy",
  "valid_words_added": 5200,
  "streak_days": 7,
  "last_update_date": "20261216",
  "votes_received": 0,
  "contest_score": "",
  "enrolled_at": "2026-12-01T10:00:00+08:00"
}
```

## 4. 管理端 API

所有管理端接口需要 `campaign.manage` 权限。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/campaigns` | 分页列表 |
| POST | `/admin/campaigns` | 新建活动 |
| GET | `/admin/campaigns/:id` | 活动详情 |
| PATCH | `/admin/campaigns/:id` | 编辑活动基础信息 |
| GET | `/admin/campaigns/mechanics` | 已注册机制与配置 Schema |
| PUT | `/admin/campaigns/:id/config` | 保存规则与 UI 配置（仅 draft/paused） |
| POST | `/admin/campaigns/:id/preview` | 预览归一化规则与预算估算 |
| POST | `/admin/campaigns/:id/publish` | 发布活动 |
| POST | `/admin/campaigns/:id/status` | 切换状态 |
| POST | `/admin/campaigns/:id/budget/reset` | 重置预算并恢复 active |
| GET | `/admin/campaigns/:id/contest/entries` | 征文条目列表 |
| POST | `/admin/campaigns/:id/contest/entries` | 征文报名 |
| POST | `/admin/campaigns/claims/repair` | 手动补偿 `grant_pending` |

### 4.1 GET `/admin/campaigns`

查询参数：

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `page` | int | 否 | 默认 1 |
| `page_size` | int | 否 | 默认 20，最大 100 |
| `campaign_type` | string | 否 | `task` / `checkin` / `writing_contest` / `flash_free` |

响应 `data.items[]` 在 `Campaign` 基础上追加 `stats`：

```json
{
  "items": [
    {
      "id": 1,
      "code": "daily_read_chest",
      "title": "每日阅读宝箱",
      "campaign_type": "task",
      "status": "active",
      "max_budget_amount": 1000,
      "used_budget_amount": 120,
      "rule_config": {},
      "ui_config": {},
      "version": 2,
      "stats": {
        "claimed": 10,
        "grant_pending": 0,
        "remaining_budget": 880,
        "active_tiers": 4
      }
    }
  ],
  "total": 1,
  "page": 1,
  "page_size": 20
}
```

### 4.2 POST `/admin/campaigns`

请求体 `CampaignInput`：

```json
{
  "code": "spring_read",
  "title": "新春阅读活动",
  "campaign_type": "task",
  "status": "draft",
  "start_at": "2026-12-20T00:00:00+08:00",
  "end_at": "2027-01-20T00:00:00+08:00",
  "max_budget_amount": 10000,
  "rule_config": {},
  "ui_config": {}
}
```

字段说明：

| 字段 | 必填 | 说明 |
|---|---|---|
| `code` | 是 | 小写字母、数字、下划线，最长 64，创建后不可改 |
| `title` | 是 | 最长 128 字符 |
| `campaign_type` | 是 | 必须命中已注册机制 |
| `status` | 否 | 默认 `draft`；草稿允许空 `rule_config`，直接创建 `active` 必须通过机制校验 |
| `start_at` / `end_at` | 是 | RFC3339，开始必须早于结束 |
| `max_budget_amount` | 否 | 默认 0（不限），不能为负 |
| `rule_config` | 否 | 草稿可空；类型/规则由机制校验 |
| `ui_config` | 否 | 空则 `{}` |

响应 `data` 为新建的 `Campaign`，`message` 为「活动已创建」。

### 4.3 GET `/admin/campaigns/:id`

响应 `data`：

```json
{
  "campaign": { "...": "Campaign" },
  "stats": { "...": "CampaignStats" }
}
```

### 4.4 PATCH `/admin/campaigns/:id`

请求体同 `CampaignInput`。`code` 与 `campaign_type` 创建后不可修改；传空表示沿用原值。活动规则变更建议使用 `PUT /config`，直接 PATCH 在草稿/暂停状态也会经过机制校验。

响应 `data` 为更新后的 `Campaign`。

### 4.5 GET `/admin/campaigns/mechanics`

响应：

```json
{
  "items": [
    {
      "type": "task",
      "name": "通用任务",
      "description": "每日阅读 / 时长 / 累计任务",
      "config_schema": {},
      "ui_schema": {}
    }
  ]
}
```

### 4.6 PUT `/admin/campaigns/:id/config`

仅 `draft` / `paused` 可保存；`active` 返回 `400 invalid_campaign_config`。

请求体：

```json
{
  "rule_config": {
    "metric": {
      "key": "read_seconds",
      "event": "reading.heartbeat",
      "aggregate": "sum"
    },
    "cycle": { "kind": "daily", "timezone": "Asia/Shanghai" },
    "tiers": [
      { "key": "read_5m", "target": 300, "reward": { "type": "bonus_coins", "coins": 10, "expire_days": 7 } }
    ]
  },
  "ui_config": {
    "blocks": [
      { "type": "progress", "metric": "read_seconds", "unit": "分钟" },
      { "type": "tier_list", "title": "奖励档位" }
    ]
  }
}
```

服务端会调用机制 `Validate` 归一化 `rule_config`，并 `version + 1`。响应 `data` 为更新后的 `Campaign`。

### 4.7 POST `/admin/campaigns/:id/preview`

请求体同 `PUT /config`，只校验、不写库、不写审计。

响应：

```json
{
  "rule_config": {},
  "ui_config": {},
  "budget_estimate": {
    "tier_count": 4,
    "coins_per_user": 330,
    "max_budget_amount": 10000
  }
}
```

### 4.8 POST `/admin/campaigns/:id/publish`

仅 `draft` / `paused` 可发布。服务端重新校验 `rule_config`，成功后：

- `status = active`
- `published_at = now()`
- `version + 1`
- 失效活动定义缓存

响应 `data` 为更新后的 `Campaign`。

### 4.9 POST `/admin/campaigns/:id/status`

请求体：

```json
{ "status": "paused" }
```

允许 `draft` / `active` / `paused` / `ended`。`circuit_broken` 不能手动设置；熔断活动需调用预算重置。

响应 `data` 为更新后的 `Campaign`。

### 4.10 POST `/admin/campaigns/:id/budget/reset`

把 `used_budget_amount` 清零并恢复 `active`，用于预算熔断后的运营恢复。

响应 `data` 为 `Campaign`，`message` 为「预算已重置并恢复为 active」。

### 4.11 征文条目

**GET `/admin/campaigns/:id/contest/entries`**

响应：

```json
{ "items": [ { "...": "ContestEntry" } ] }
```

**POST `/admin/campaigns/:id/contest/entries`**

请求体：

```json
{
  "book_id": 100,
  "author_id": 20,
  "track": "fantasy"
}
```

响应：

```json
{ "enrolled": true }
```

### 4.12 POST `/admin/campaigns/claims/repair`

手动触发 `grant_pending` 记录补偿重放。

响应：

```json
{ "repaired": 3 }
```

## 5. 用户端 API

| 方法 | 路径 | 登录 | 说明 |
|---|---|---|---|
| GET | `/user/campaigns` | 否 | 活动中心列表 |
| GET | `/user/campaigns/:code` | 否 | 活动详情 |
| POST | `/user/campaigns/:code/claim` | 是 | 领取节点 |
| POST | `/user/campaigns/:code/checkin` | 是 | 每日签到 |
| GET | `/user/campaigns/:code/checkin` | 是 | 签到日历状态 |

### 5.1 GET `/user/campaigns`

返回当前时间窗内 `active` 的活动 `CampaignView[]`（数组直接放在 `data`，不是分页对象）。匿名访问时 `progress` 为空对象。

### 5.2 GET `/user/campaigns/:code`

返回单个 `CampaignView`。不存在返回 `404 not_found`。

### 5.3 POST `/user/campaigns/:code/claim`

请求体：

```json
{ "node_key": "read_5m" }
```

`node_key` 对应 `NodeView.key`。服务端自行计算 `cycle_key`，客户端不需要传周期。

成功响应 `data` 为 `ClaimResult`，`message` 为「奖励已到账」。

常见错误：

| HTTP | 错误码 | 场景 |
|---|---|---|
| 400 | `tier_not_reached` | 进度未达标 |
| 400 | `invalid_node` | 节点不存在 |
| 401 | `unauthorized` | 未登录 |
| 404 | `not_found` | 活动不存在 |
| 409 | `already_claimed` | 同周期已领 |
| 409 | `budget_exhausted` | 预算耗尽/已熔断 |
| 409 | `campaign_inactive` | 活动不在 `active` 或不在时间窗 |

### 5.4 POST `/user/campaigns/:code/checkin`

记录当天签到并自动领取当前达成条件的签到节点。

成功响应 `data` 为：

```json
{
  "date": "2026-12-16",
  "streak_days": 4,
  "replayed": false
}
```

同日重复签到返回 200，`replayed=true`，不会重复写签到记录或重复发奖。

### 5.5 GET `/user/campaigns/:code/checkin`

返回 `CheckinState`（当月签到日期、连签天数、可领取节点）。仅签到机制可用，其它机制返回 `400 not_checkin_campaign`。

### 5.6 兼容接口（过渡期）

旧阅读宝箱接口仍保留：

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/user/campaign/read_heartbeat` | 旧阅读心跳；前端已改为 novel 心跳统一上报 |
| GET | `/user/campaign/chest` | 旧宝箱进度 |
| POST | `/user/campaign/claim` | 旧领取，body `{campaign_code, tier_key}` |

新客户端应优先使用 `/user/campaigns/*`。旧接口底层复用同一份领取记录与预算逻辑，不会重复发奖。

## 6. `rule_config` 配置

### 6.1 task（通用任务）

```json
{
  "metric": {
    "key": "read_seconds",
    "event": "reading.heartbeat",
    "aggregate": "sum",
    "filter": { "media_type": "novel" },
    "daily_cap": 43200
  },
  "cycle": { "kind": "daily", "timezone": "Asia/Shanghai" },
  "tiers": [
    {
      "key": "read_5m",
      "target": 300,
      "reward": { "type": "bonus_coins", "coins": 10, "expire_days": 7 }
    },
    {
      "key": "read_30m",
      "target": 1800,
      "reward": { "type": "bonus_coins", "coins": 40, "expire_days": 7 }
    }
  ],
  "audience": {}
}
```

字段：

| 字段 | 说明 |
|---|---|
| `metric.key` | 进度指标键，默认 `read_seconds` |
| `metric.event` | 订阅事件主题，默认 `reading.heartbeat` |
| `metric.aggregate` | `sum` / `count` / `max`，默认 `sum` |
| `metric.filter` | 事件属性过滤，全部匹配才计入 |
| `metric.daily_cap` | 单日进度上限，0 为不限 |
| `cycle.kind` | `once` / `daily` / `weekly` / `monthly` |
| `cycle.timezone` | IANA 时区，默认站点时区 |
| `tiers[].key` | 节点唯一键 |
| `tiers[].target` | 达成目标值，单位随 metric |
| `tiers[].reward` | 奖励配置 |

累计任务把 `cycle.kind` 改为 `once`，按目标累计即可；时长活动使用 `metric.key=read_seconds` 或其它时长指标。

> 兼容：旧版 `{"tiers":[{"key":"read_5m","minutes":5,"coins":10,"expire_days":7}]}` 结构仍可被解析并自动转换为新结构；新活动建议直接使用上述新 schema。

### 6.2 checkin（每日签到）

```json
{
  "cycle": { "kind": "daily", "timezone": "Asia/Shanghai" },
  "daily_reward": {
    "type": "bonus_coins",
    "coins": 5
  },
  "streak": [
    {
      "days": 3,
      "reward": { "type": "bonus_coins", "coins": 20 }
    },
    {
      "days": 7,
      "reward": { "type": "bonus_coins", "coins": 60 }
    },
    {
      "days": 30,
      "reward": { "type": "badge", "params": { "badge_code": "checkin_30" } }
    }
  ]
}
```

约束：

- `cycle.kind` 必须为 `daily`。
- `daily_reward.type` 必填。
- `streak[].days` 必须为正且严格递增。

### 6.3 writing_contest（征文）

```json
{
  "min_words_per_day": 4000,
  "full_streak_days": 30,
  "streak_reward": {
    "type": "bonus",
    "coins": 500,
    "expire_days": 7
  },
  "tracks": ["fantasy", "urban"],
  "ranking_board_code": "contest_2026_spring"
}
```

`streak_reward.type` 兼容历史写法：

- `bonus`：赠币，`coins` 必填。
- `exposure`：曝光配额，`quota` 必填。

### 6.4 flash_free（限时免费）

```json
{
  "media_types": ["novel"],
  "series_ids": [12, 34]
}
```

限时免费由 `paywall.FlashStore` 每分钟刷新到 Redis，不涉及领取。

## 7. `ui_config` 区块

`ui_config` 由前台活动页解释，建议使用以下区块：

```json
{
  "blocks": [
    {
      "type": "banner",
      "title": "新春阅读活动",
      "subtitle": "读满时长领书币",
      "image": "/uploads/campaign/spring.png",
      "link": "/campaign/spring_read"
    },
    { "type": "progress", "metric": "read_seconds", "unit": "分钟" },
    { "type": "tier_list", "title": "奖励档位", "style": "cards" },
    { "type": "rules", "markdown": "活动期间单日阅读满 5 分钟即可领取 10 书币。" },
    { "type": "checkin_calendar", "title": "每日签到" },
    { "type": "leaderboard", "title": "活动榜单" }
  ]
}
```

支持的 `type`：

| 类型 | 说明 |
|---|---|
| `banner` | 活动横幅 |
| `progress` | 进度条，`metric` 指定指标 |
| `tier_list` | 档位列表与领取按钮 |
| `rules` | 规则文本/简单 Markdown |
| `checkin_calendar` | 签到日历 |
| `leaderboard` | 榜单入口 |

未配置 `ui_config` 时，前台自动回退显示「进度 + 档位」。

## 8. 错误码

| 错误码 | HTTP | 说明 |
|---|---|---|
| `unauthorized` | 401 | 未登录或会话失效 |
| `forbidden` / `permission_denied` | 403 | 缺少 `campaign.manage` 权限 |
| `not_found` | 404 | 活动或资源不存在 |
| `invalid_payload` | 400 | 请求体不是合法 JSON |
| `invalid_campaign` | 400 | 活动字段/规则校验失败 |
| `invalid_campaign_config` | 400 | 配置保存/预览校验失败 |
| `publish_failed` | 400 | 发布失败（规则不合法/状态不允许） |
| `invalid_status` | 409 | 非法状态切换 |
| `tier_not_reached` | 400 | 尚未达到领取条件 |
| `invalid_node` / `invalid_tier` | 400 | 节点或档位不存在 |
| `not_checkin_campaign` | 400 | 非签到活动调用签到接口 |
| `already_claimed` | 409 | 同周期已领取 |
| `budget_exhausted` | 409 | 预算不足/活动熔断 |
| `campaign_inactive` | 409 | 活动未激活或不在时间窗 |
| `rate_limited` | 429 | 触发限流 |
| `service_unavailable` | 503 | 活动服务未装配 |

## 9. 活动状态与领取流程

### 9.1 活动状态

```text
draft ──publish──> active ──pause──> paused ──publish──> active
  │                    │
  │                    ├──end──> ended
  │                    └──budget exhausted──> circuit_broken
  │                                              │
  └──update rule（草稿可改）                      └──budget/reset──> active
```

规则修改只允许在 `draft` 或 `paused`；`active` 必须暂停后修改。

### 9.2 领取状态

```text
in_progress ──达到目标──> claimable ──领取事务──> grant_pending ──发奖成功──> claimed
                                                          │
                                                          └──发奖失败──> 保持 grant_pending，等待 RepairPendingGrants 重放
```

预算在 `grant_pending` 之前占用；失败方向永远是「少发」，不会「超发」。

## 10. 调用示例

### 10.1 创建并发布一个每日阅读任务

```bash
# 1. 创建草稿
curl -X POST 'http://localhost:8080/api/v1/admin/campaigns' \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -d '{
    "code": "spring_read",
    "title": "新春阅读活动",
    "campaign_type": "task",
    "status": "draft",
    "start_at": "2026-12-20T00:00:00+08:00",
    "end_at": "2027-01-20T00:00:00+08:00",
    "max_budget_amount": 10000
  }'

# 2. 保存规则
curl -X PUT 'http://localhost:8080/api/v1/admin/campaigns/1/config' \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -d '{
    "rule_config": {
      "metric": {"key":"read_seconds","event":"reading.heartbeat","aggregate":"sum"},
      "cycle": {"kind":"daily"},
      "tiers": [
        {"key":"read_5m","target":300,"reward":{"type":"bonus_coins","coins":10,"expire_days":7}}
      ]
    },
    "ui_config": {"blocks":[{"type":"progress","metric":"read_seconds"}]}
  }'

# 3. 发布
curl -X POST 'http://localhost:8080/api/v1/admin/campaigns/1/publish' \
  -H 'Authorization: Bearer <token>'
```

### 10.2 用户查看活动并领取

```bash
# 活动列表（可匿名）
curl 'http://localhost:8080/api/v1/user/campaigns'

# 活动详情
curl 'http://localhost:8080/api/v1/user/campaigns/spring_read'

# 领取
curl -X POST 'http://localhost:8080/api/v1/user/campaigns/spring_read/claim' \
  -H 'Content-Type: application/json' \
  -H 'Cookie: oranovel_session=<session>' \
  -H 'Idempotency-Key: <uuid>' \
  -d '{"node_key":"read_5m"}'
```

### 10.3 签到

```bash
curl -X POST 'http://localhost:8080/api/v1/user/campaigns/daily_checkin/checkin' \
  -H 'Cookie: oranovel_session=<session>' \
  -H 'Idempotency-Key: <uuid>'

curl 'http://localhost:8080/api/v1/user/campaigns/daily_checkin/checkin' \
  -H 'Cookie: oranovel_session=<session>'
```

## 11. 实现备注

- 阅读心跳统一入口为 `POST /api/v1/user/novels/:id/chapters/:cid/heartbeat`；novel 发布 `reading.heartbeat` 事件后活动引擎累计，前端不需要再调用旧活动心跳。
- 活动定义有 30 秒 Redis 缓存，管理端保存/发布后会主动失效；多实例最长 30 秒收敛。
- `config_schema` 由各机制提供，后台编辑器应以其 `properties` 生成表单；复杂数组/对象可使用 JSON 编辑模式。
