package user

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 两步验证（TOTP）的存取。
//
// 校验本身在 auth.CheckTOTP，这里只负责「哪一步能改什么状态」：
//   setup   → 写入待验证密钥与备用码哈希，清空开启态；
//   verify  → 动态码正确后记 verified_at，作为开启的前置条件；
//   enable  → 只有最近验证过的草稿才能开启；
//   disable → 删除整行，密钥与备用码一起作废。

// TFAState 是设置页需要的状态快照。
type TFAState struct {
	Enabled         bool       `json:"enabled"`
	AddedAt         *time.Time `json:"added_at,omitempty"`
	BackupCodesLeft int        `json:"backup_codes_left"`
}

// tfaEnableWindow 是 verified_at 的有效期：验证过十分钟内必须点开启。
const tfaEnableWindow = 10 * time.Minute

type tfaRow struct {
	Secret      sql.NullString
	BackupCodes sql.NullString
	VerifiedAt  sql.NullTime
	EnabledAt   sql.NullTime
	CreatedAt   sql.NullTime
}

func (s *Service) loadTFA(ctx context.Context, userID int64) (tfaRow, bool, error) {
	var row tfaRow
	if userID <= 0 {
		return row, false, nil
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT secret, backup_codes::text AS backup_codes, verified_at, enabled_at, created_at
		FROM user_tfa WHERE user_id = ?`, userID).Scan(&row).Error
	if err != nil {
		return row, false, err
	}
	return row, row.Secret.Valid, nil
}

// GetTFA 返回当前账号的两步验证状态。
func (s *Service) GetTFA(ctx context.Context, userID int64) (TFAState, error) {
	row, ok, err := s.loadTFA(ctx, userID)
	if err != nil || !ok {
		return TFAState{}, err
	}
	out := TFAState{Enabled: row.EnabledAt.Valid}
	if row.EnabledAt.Valid {
		out.AddedAt = &row.EnabledAt.Time
	} else if row.CreatedAt.Valid {
		out.AddedAt = &row.CreatedAt.Time
	}
	out.BackupCodesLeft = countBackupCodes(row.BackupCodes.String)
	return out, nil
}

// TFAEnabled 是登录路径的热路径查询：只要一个布尔值。
func (s *Service) TFAEnabled(ctx context.Context, userID int64) bool {
	if s == nil || s.db == nil || userID <= 0 {
		return false
	}
	var enabled bool
	if err := s.db.WithContext(ctx).Raw(
		`SELECT enabled_at IS NOT NULL FROM user_tfa WHERE user_id = ?`, userID).Scan(&enabled).Error; err != nil {
		return false
	}
	return enabled
}

// StartTFASetup 写入待验证的密钥与备用码，重置开启态。
func (s *Service) StartTFASetup(ctx context.Context, userID int64, secret string, backupHashes []string) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if s.TFAEnabled(ctx, userID) {
		return httpx.Conflict("tfa_enabled", "两步验证已开启，先关闭再重新绑定")
	}
	raw, err := json.Marshal(backupHashes)
	if err != nil {
		return httpx.Internal("生成备用码失败")
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO user_tfa (user_id, secret, backup_codes, verified_at, enabled_at, created_at, updated_at)
		VALUES (?, ?, ?::jsonb, NULL, NULL, now(), now())
		ON CONFLICT (user_id) DO UPDATE SET
			secret = EXCLUDED.secret,
			backup_codes = EXCLUDED.backup_codes,
			verified_at = NULL,
			enabled_at = NULL,
			updated_at = now()`,
		userID, secret, string(raw)).Error
}

// VerifyTFASetup 校验待验证密钥上的动态码，正确时记下 verified_at。
func (s *Service) VerifyTFASetup(ctx context.Context, userID int64, code string, now time.Time) (bool, error) {
	row, ok, err := s.loadTFA(ctx, userID)
	if err != nil || !ok || !row.Secret.Valid {
		return false, err
	}
	if !auth.CheckTOTP(row.Secret.String, code, now) {
		return false, nil
	}
	if err := s.db.WithContext(ctx).Exec(
		`UPDATE user_tfa SET verified_at = now(), updated_at = now() WHERE user_id = ?`, userID).Error; err != nil {
		return false, err
	}
	return true, nil
}

// EnableTFA 打开两步验证。要求最近一次验证仍在新窗口内。
func (s *Service) EnableTFA(ctx context.Context, userID int64) error {
	res := s.db.WithContext(ctx).Exec(`
		UPDATE user_tfa SET enabled_at = now(), updated_at = now()
		WHERE user_id = ? AND enabled_at IS NULL
		  AND verified_at IS NOT NULL AND verified_at > ?`,
		userID, time.Now().UTC().Add(-tfaEnableWindow))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return httpx.BadRequest("tfa_not_verified", "请先完成动态码验证")
	}
	return nil
}

// DisableTFA 关闭两步验证并删除密钥与备用码。
func (s *Service) DisableTFA(ctx context.Context, userID int64) error {
	if !s.TFAEnabled(ctx, userID) {
		return httpx.BadRequest("tfa_not_enabled", "两步验证尚未开启")
	}
	return s.db.WithContext(ctx).Exec(`DELETE FROM user_tfa WHERE user_id = ?`, userID).Error
}

// CheckTFACode 供登录校验：接受动态码，或一个未使用过的备用码。
//
// 备用码命中后会从数组里删掉，因此同一个码不能用第二次。
func (s *Service) CheckTFACode(ctx context.Context, userID int64, code string) (bool, error) {
	row, ok, err := s.loadTFA(ctx, userID)
	if err != nil || !ok || !row.Secret.Valid {
		return false, err
	}
	if !row.EnabledAt.Valid {
		return false, nil
	}
	if auth.CheckTOTP(row.Secret.String, code, time.Now()) {
		return true, nil
	}
	return s.consumeBackupCode(ctx, userID, code)
}

// consumeBackupCode 命中哈希时把该码从数组里移除。
func (s *Service) consumeBackupCode(ctx context.Context, userID int64, code string) (bool, error) {
	var raw string
	if err := s.db.WithContext(ctx).Raw(
		`SELECT backup_codes::text FROM user_tfa WHERE user_id = ?`, userID).Scan(&raw).Error; err != nil {
		return false, err
	}
	hashes := parseBackupCodes(raw)
	hash := auth.HashBackupCode(code)
	idx := -1
	for i, h := range hashes {
		if h == hash {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	rest := append(hashes[:idx:idx], hashes[idx+1:]...)
	encoded, err := json.Marshal(rest)
	if err != nil {
		return false, err
	}
	if err := s.db.WithContext(ctx).Exec(
		`UPDATE user_tfa SET backup_codes = ?::jsonb, updated_at = now() WHERE user_id = ?`,
		string(encoded), userID).Error; err != nil {
		return false, err
	}
	return true, nil
}

func parseBackupCodes(raw string) []string {
	var out []string
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func countBackupCodes(raw string) int {
	return len(parseBackupCodes(raw))
}
