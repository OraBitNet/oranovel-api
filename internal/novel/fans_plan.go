package novel

// 粉丝体系：阅读/订阅/打赏/催更带来的「本书专属贡献值」，以及它对应的头衔。
//
// 贡献值只影响本书内的展示（粉丝榜、头衔徽章），不参与任何定价或分账，
// 因此这里的计算全部是整数加法，不需要事务保护；唯一需要原子性的是
// novel_bookshelves.fan_exp_points 的自增（由 SQL 的 ON CONFLICT 保证）。

// 粉丝头衔阈值。达到阈值即晋级；阈值之间是「下一档还差多少」。
const (
	FanThresholdSteward  = 1_000  // 执事
	FanThresholdHelmsman = 10_000 // 舵主
	FanThresholdOverlord = 50_000 // 盟主
)

// 头衔名称。
const (
	FanTitleApprentice = "学徒"
	FanTitleSteward    = "执事"
	FanTitleHelmsman   = "舵主"
	FanTitleOverlord   = "盟主"
)

// FanExpForCoins 把消费金额换算成贡献值：1 书币 = 1 点。
//
// 负数（退款冲正）归零：贡献值只增不减，退订不应把读者从粉丝榜上抹掉。
func FanExpForCoins(coins int64) int64 {
	if coins <= 0 {
		return 0
	}
	return coins
}

// FanTitle 返回头衔与下一档阈值（已封顶时 next = 0）。
func FanTitle(points int64) (title string, next int64) {
	switch {
	case points >= FanThresholdOverlord:
		return FanTitleOverlord, 0
	case points >= FanThresholdHelmsman:
		return FanTitleHelmsman, FanThresholdOverlord
	case points >= FanThresholdSteward:
		return FanTitleSteward, FanThresholdHelmsman
	default:
		return FanTitleApprentice, FanThresholdSteward
	}
}

// FanLevel 返回头衔档位（0=学徒 .. 3=盟主），供排序与配色使用。
func FanLevel(points int64) int {
	switch {
	case points >= FanThresholdOverlord:
		return 3
	case points >= FanThresholdHelmsman:
		return 2
	case points >= FanThresholdSteward:
		return 1
	default:
		return 0
	}
}
