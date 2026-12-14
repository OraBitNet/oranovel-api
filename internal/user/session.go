package user

import (
	"context"
	"time"
)

// 活跃会话：登录设备列表与远程退出。
//
// 数据源就是认证中间件用的 sessions 表，没有第二份镜像：这里能看到、
// 能删掉的，就是真正决定「下次请求算不算登录」的那些行。

// SessionInfo 是一条登录记录。
type SessionInfo struct {
	ID        int64     `json:"id"`
	IP        string    `json:"ip"`
	UA        string    `json:"ua"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// Current 表示当前请求是否就来自这条会话。
	Current bool `json:"current"`
}

// ListSessions 列出未过期的会话，最新的在前。
func (s *Service) ListSessions(ctx context.Context, userID int64, currentHash string) ([]SessionInfo, error) {
	items := []SessionInfo{}
	if userID <= 0 {
		return items, nil
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, ip, ua, created_at, expires_at, (token_hash = ?) AS current
		FROM sessions
		WHERE user_id = ? AND expires_at > now()
		ORDER BY created_at DESC`, currentHash, userID).Scan(&items).Error
	return items, err
}

// RevokeSession 删除一条会话，并报告删掉的是不是当前会话。
//
// 用 RETURNING 取回 token_hash：删之前再查一次会多一趟往返，而且在并发
// 退出时两次结果可能不一致。
func (s *Service) RevokeSession(ctx context.Context, userID, sessionID int64, currentHash string) (revoked, wasCurrent bool, err error) {
	if userID <= 0 || sessionID <= 0 {
		return false, false, nil
	}
	var hash string
	err = s.db.WithContext(ctx).Raw(
		`DELETE FROM sessions WHERE id = ? AND user_id = ? RETURNING token_hash`,
		sessionID, userID).Scan(&hash).Error
	if err != nil || hash == "" {
		return false, false, nil
	}
	return true, currentHash != "" && hash == currentHash, nil
}

// RevokeOtherSessions 删除当前会话之外的全部会话，返回删除条数。
func (s *Service) RevokeOtherSessions(ctx context.Context, userID int64, currentHash string) (int64, error) {
	// 没有当前会话哈希时宁可不删：那会变成「退出所有设备」，与文案不符。
	if userID <= 0 || currentHash == "" {
		return 0, nil
	}
	res := s.db.WithContext(ctx).Exec(
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, currentHash)
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}
