// Package money 提供全站唯一的金额表示与运算。
//
// 硬约束：金额一律 int64 最小单位（分/厘/积分），禁止 float。
// 这里的解析与舍入规则逐条对齐旧版 PHP AssetAmount（tests/asset-ledger/AssetAmountTest.php），
// 任何改动都必须先改测试。
package money

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// 资产类型。commission（佣金池）与 balance 同为两位小数口径，points 是整数。
//
// V5 双轨货币引入四个新科目，记账单位统一为「1 书币 = 1 分」，因此全部沿用
// 两位小数的货币口径（points 是唯一的整数科目）：
//   - coins_paid   真金充值书币：永不过期，消费后按分成比例进入作者可提现现金；
//   - coins_bonus  活动限时赠币：真相是 user_bonus_coin_lots 批次表，账户余额必须等于
//     该用户所有 active 批次的 remaining_coins 之和；
//   - royalty_cash 作者可提现现金科目（人民币分）；
//   - subsidy_pool 活动补贴池科目：赠币消费的去处，不可直接提现；
//   - stake_escrow  平台托管科目：催更悬赏众筹期间的读者真金，达标后转作者现金、
//     未达标原路退回。它不属于任何真实用户，由保留的 `jio_platform` 账户持有。
type AssetType string

const (
	AssetPoints     AssetType = "points"
	AssetBalance    AssetType = "balance"
	AssetCommission AssetType = "commission"

	AssetCoinsPaid   AssetType = "coins_paid"
	AssetCoinsBonus  AssetType = "coins_bonus"
	AssetRoyaltyCash AssetType = "royalty_cash"
	AssetSubsidyPool AssetType = "subsidy_pool"
	AssetStakeEscrow AssetType = "stake_escrow"
	// AssetServiceEscrow 是服务交易托管科目（阶段 7）：买家付款后真金先进入
	// 平台 service_escrow，验收/超时自动确认后才转成服务商 balance。
	// 与催更的 stake_escrow 刻意分开：两笔业务的托管池必须能各自对平。
	AssetServiceEscrow AssetType = "service_escrow"
)

// 错误值。调用方按 errors.Is 判断，HTTP 层再映射状态码。
var (
	ErrDecimalInvalid  = errors.New("balance_decimal_invalid")
	ErrDecimalOverflow = errors.New("balance_decimal_overflow")
	ErrPointsNegative  = errors.New("points_must_be_non_negative")
	ErrMinorNegative   = errors.New("asset_minor_must_be_non_negative")
	ErrPercentInvalid  = errors.New("asset_percentage_invalid")
	ErrAssetInvalid    = errors.New("asset_type_invalid")
)

// maxInt64 用字符串比较做解析溢出检查，避免 strconv 失败信息不一致。
const maxInt64Str = "9223372036854775807"

// canonicalDecimal 只接受规范十进制：无符号、无前导零（0 除外）、最多两位小数。
// 与 PHP 版保持一致的正则，注意它刻意拒绝 .50 / 1. / +1.00 / 1e2 / 1,00。
var canonicalDecimal = regexp.MustCompile(`^(0|[1-9]\d*)(?:\.(\d{1,2}))?$`)

// ParseBalance 把 "12.34" 解析成 1234 分。任何非规范输入都返回错误。
func ParseBalance(decimal string) (int64, error) {
	s := strings.TrimSpace(decimal)
	m := canonicalDecimal.FindStringSubmatch(s)
	if m == nil {
		return 0, ErrDecimalInvalid
	}
	wholeStr := m[1]
	fracStr := m[2] + strings.Repeat("0", 2-len(m[2]))

	// 先做字符串级溢出判断：whole 部分超过 maxInt64/100 必定溢出。
	if len(wholeStr) > len(maxInt64Str)-2 {
		return 0, ErrDecimalOverflow
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil {
		return 0, ErrDecimalOverflow
	}
	frac, _ := strconv.ParseInt(fracStr, 10, 64)
	if whole > (1<<63-1-frac)/100 {
		return 0, ErrDecimalOverflow
	}
	return whole*100 + frac, nil
}

// ParsePoints 解析积分为整数。积分为最小单位本身，不接受小数。
func ParsePoints(value string) (int64, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, ErrDecimalInvalid
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		if err == nil {
			return 0, ErrPointsNegative
		}
		return 0, ErrDecimalInvalid
	}
	return n, nil
}

// FormatDecimal 把最小单位格式化为两位小数字符串，纯整数运算。
func FormatDecimal(minor int64) string {
	if minor < 0 {
		return "-" + FormatDecimal(-minor)
	}
	return strconv.FormatInt(minor/100, 10) + "." + pad2(minor%100)
}

// FormatAsset 按资产类型输出：points 输出整数，其余输出两位小数。
func FormatAsset(asset AssetType, minor int64) (string, error) {
	if !asset.Valid() {
		return "", ErrAssetInvalid
	}
	if asset == AssetPoints {
		return strconv.FormatInt(minor, 10), nil
	}
	return FormatDecimal(minor), nil
}

// ParseAsset 按资产类型解析用户输入。
func ParseAsset(asset AssetType, value string) (int64, error) {
	if !asset.Valid() {
		return 0, ErrAssetInvalid
	}
	if asset == AssetPoints {
		return ParsePoints(value)
	}
	return ParseBalance(value)
}

// FromMinor 校验非负并返回原值，供构造 DTO 时统一校验。
func FromMinor(minor int64) (int64, error) {
	if minor < 0 {
		return 0, ErrMinorNegative
	}
	return minor, nil
}

// PercentHalfUp 以 half-up 规则应用整数百分比，全程整数运算。
// 对应 PHP：whole := (minor/100)*pct; rem := (minor%100)*pct; whole + (rem+50)/100。
func PercentHalfUp(minor int64, percent int) (int64, error) {
	if minor < 0 {
		return 0, ErrMinorNegative
	}
	if percent < 0 || percent > 100 {
		return 0, ErrPercentInvalid
	}
	whole := (minor / 100) * int64(percent)
	rem := (minor % 100) * int64(percent)
	return whole + (rem+50)/100, nil
}

// PercentFloor 以向下取整应用百分比。提现手续费与积分收益使用此规则，
// 与 half-up 不可混用（旧版两处费率口径不同，是必须保留的业务差异）。
func PercentFloor(minor int64, percent int) (int64, error) {
	if minor < 0 {
		return 0, ErrMinorNegative
	}
	if percent < 0 || percent > 100 {
		return 0, ErrPercentInvalid
	}
	whole := (minor / 100) * int64(percent)
	rem := (minor % 100) * int64(percent)
	return whole + rem/100, nil
}

// AddChecked 做溢出检查的加法，账本预算余额时使用。
func AddChecked(a, b int64) (int64, error) {
	if b > 0 && a > 1<<63-1-b {
		return 0, ErrDecimalOverflow
	}
	if b < 0 && a < -1<<63-b {
		return 0, ErrDecimalOverflow
	}
	return a + b, nil
}

// FormatThousands 输出带千分位的金额，用于展示层（如 1,234,567.89）。
func FormatThousands(minor int64) string {
	sign := ""
	if minor < 0 {
		sign = "-"
		minor = -minor
	}
	whole := strconv.FormatInt(minor/100, 10)
	frac := pad2(minor % 100)
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + b.String() + "." + frac
}

func pad2(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}

// Valid 报告资产类型是否是已定义值。
func (a AssetType) Valid() bool {
	switch a {
	case AssetPoints, AssetBalance, AssetCommission,
		AssetCoinsPaid, AssetCoinsBonus, AssetRoyaltyCash, AssetSubsidyPool,
		AssetStakeEscrow, AssetServiceEscrow:
		return true
	}
	return false
}

// IsLotBacked 表示该资产的余额必须由 user_bonus_coin_lots 批次背书。
// 目前只有赠币科目如此：任何绕过批次表直接调整余额的写路径都会破坏
// 「账户余额 == SUM(active 批次 remaining_coins)」不变量。
func (a AssetType) IsLotBacked() bool { return a == AssetCoinsBonus }

// IsCurrency 表示该资产是否为两位小数的货币口径（非积分）。
func (a AssetType) IsCurrency() bool { return a != AssetPoints }

// FormatAssetMust 按资产类型格式化；资产类型无效时退化为整数输出。
func FormatAssetMust(asset AssetType, minor int64) string {
	if s, err := FormatAsset(asset, minor); err == nil {
		return s
	}
	return strconv.FormatInt(minor, 10)
}
