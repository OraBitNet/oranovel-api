package leaderboard

// 通用加分入口：给插件（sdk.Host.Engagement().AddLeaderboardScore）使用。
//
// 与 RecordPaidPurchase / RecordReader 的区别：那两个有明确的业务口径
// （只认真金、按读者去重）；这里是「插件自己知道该怎么加分」的通用入口，
// 只做参数校验与 ZINCRBY，不推断口径。
//
// 分值一律 int64（CLAUDE.md 铁律 1）：Redis 的 float64 只用来承载整数。

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidBoardCode 表示 boardCode 无法解析。
var ErrInvalidBoardCode = errors.New("无效的榜单代码")

// AddScore 给某榜单的成员加分。
//
// boardCode 的格式为 "<board>[:<media>[:<period>]]"，例如：
//   - "fan"                       全站粉丝应援榜（media=all，period 取默认）
//   - "bestseller:novel:weekly"   小说周畅销榜
//   - "readthrough:comic"         漫画追读榜（period 默认 weekly）
//
// 未指定的 media 回落 all（只对 fan 合法，其它榜单回落 novel 并返回错误提示）；
// 未指定的 period 回落 weekly。非法代码返回 ErrInvalidBoardCode，
// 绝不静默写到一个「猜出来」的键上。
func (s *Service) AddScore(ctx context.Context, boardCode string, memberID int64, delta int64) error {
	if s == nil || s.rdb == nil {
		// 榜单是派生数据：Redis 不可用时不应阻断业务。
		return nil
	}
	if memberID <= 0 {
		return fmt.Errorf("榜单成员 id 无效")
	}
	if delta == 0 {
		return nil
	}
	code, err := ParseBoardCode(boardCode)
	if err != nil {
		return err
	}
	key := seriesKey(code.Board, code.Media, code.Period, s.now(), s.loc)
	pipe := s.rdb.TxPipeline()
	pipe.ZIncrBy(ctx, key, float64(delta), memberText(memberID))
	pipe.Expire(ctx, key, TTLFor(code.Period))
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("榜单加分失败: %w", err)
	}
	return nil
}

// BoardCode 是解析后的榜单定位。
type BoardCode struct {
	Board  Board
	Media  Media
	Period Period
}

// ParseBoardCode 解析 "<board>[:<media>[:<period>]]"。
func ParseBoardCode(raw string) (BoardCode, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) == 0 || parts[0] == "" {
		return BoardCode{}, ErrInvalidBoardCode
	}
	board := Board(parts[0])
	if !ValidBoard(board) {
		return BoardCode{}, fmt.Errorf("%w: board=%s", ErrInvalidBoardCode, parts[0])
	}
	out := BoardCode{Board: board, Media: MediaAll, Period: PeriodWeekly}
	if len(parts) > 1 && parts[1] != "" {
		m := Media(parts[1])
		if !ValidMedia(m) {
			return BoardCode{}, fmt.Errorf("%w: media=%s", ErrInvalidBoardCode, parts[1])
		}
		out.Media = m
	}
	if len(parts) > 2 && parts[2] != "" {
		p := Period(parts[2])
		if !ValidPeriod(p) {
			return BoardCode{}, fmt.Errorf("%w: period=%s", ErrInvalidBoardCode, parts[2])
		}
		out.Period = p
	}
	// 只有粉丝应援榜有全站维度；其它榜单必须落到具体品类。
	if out.Media == MediaAll && board != BoardFan {
		return BoardCode{}, fmt.Errorf("%w: 榜单 %s 必须指定 media（novel/comic/drama）", ErrInvalidBoardCode, board)
	}
	return out, nil
}
