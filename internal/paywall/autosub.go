package paywall

import (
	"strconv"

	"git.orabit.net/orabit/oranovel-api/internal/ident"
)

// AutoSubscribeOpKey 是「自动订阅扣费」的确定性幂等键。
//
// 自动订阅是静默扣款：读者没有点击动作可做防重，全靠这把键。同一用户同一章
// 永远得到同一个 key，因此
//   - 网络重试、浏览器并发打开同一章，第二次都会命中账本重放路径（Replayed=true），
//     不会再扣一次；
//   - 与手动购买并发时，双方各自的凭证插入会撞 media_episode_purchases 的
//     唯一约束，输的那一方整个事务回滚（含扣款），不会出现「扣两次只给一份权益」。
//
// 注意：键里刻意不含价格——价格变化必须由调用方先重新 Resolve 再决定是否扣费，
// 而不是靠 key 变化来「绕过」幂等。
func AutoSubscribeOpKey(userID, chapterID int64) string {
	return ident.Deterministic("autosub",
		strconv.FormatInt(userID, 10), strconv.FormatInt(chapterID, 10))
}

// BatchUnlockOpKey 是「批量解锁」的确定性幂等键。
//
// 同一用户对同一批章节重复提交只扣一次；换了批次（章节集合不同）才是新交易。
func BatchUnlockOpKey(userID, seriesID int64, scope string) string {
	return ident.Deterministic("batch-unlock",
		strconv.FormatInt(userID, 10), strconv.FormatInt(seriesID, 10), scope)
}

// BuyoutOpKey 是「全本买断」的确定性幂等键。
func BuyoutOpKey(userID, seriesID int64) string {
	return ident.Deterministic("buyout",
		strconv.FormatInt(userID, 10), strconv.FormatInt(seriesID, 10))
}

// ShouldAutoSubscribe 判断当前这次判定是否应当走静默扣费。
//
// 前提缺一不可：读者已登录、已开启自动订阅、这一章确实需要付费。
// 免费章不该产生账本分录（会污染流水），付费但已被放行的章节同理。
// FinalCoins 再兜一次：账本拒绝 0 金额分录，宁可在调用前挡掉。
func ShouldAutoSubscribe(d Decision, user UserContext) bool {
	return user.UserID > 0 && user.AutoSubscribeOn &&
		d.RequirePay && d.CanAutoSubscribe && d.FinalCoins > 0
}
