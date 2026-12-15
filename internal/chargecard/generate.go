package chargecard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// GenerateInput 批量生成入参。字段与前端约定为 snake_case。
type GenerateInput struct {
	Type        string     `json:"type"`
	Count       int        `json:"count"`
	AmountMinor int64      `json:"amount_minor"`
	Points      int64      `json:"points"`
	VIPLevel    int        `json:"vip_level"`
	VIPDays     int        `json:"vip_days"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Note        string     `json:"note"`
	// CreatedBy 由 handler 从会话填充，不接受前端传入。
	CreatedBy int64 `json:"-"`
}

// GeneratedCard 本次生成的明文卡号与卡密（只有这一次可见）。
type GeneratedCard struct {
	CardNo   string `json:"card_no"`
	Password string `json:"password"`
}

// GenerateResult 批量生成结果。
type GenerateResult struct {
	BatchID string          `json:"batch_id"`
	Cards   []GeneratedCard `json:"cards"`
}

// cardAlphabet 去掉了易混淆字符（0/O/1/I），便于人工抄写。
const cardAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// passwordAlphabet 卡密允许全部大写字母与数字。
const passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// generateCardNo 生成指定长度的随机大写卡号。
func generateCardNo(n int) (string, error) { return randomFrom(cardAlphabet, n) }

// generatePassword 生成指定长度的随机卡密明文。
func generatePassword(n int) (string, error) { return randomFrom(passwordAlphabet, n) }

// randomFrom 用 crypto/rand 从给定字符集均匀采样指定长度。
func randomFrom(alphabet string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b), nil
}

// sha256hex 返回入参的小写十六进制 SHA-256（64 字符），与 password_hash 列等宽。
func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// validateGenerate 校验批量生成入参。
func validateGenerate(in *GenerateInput) error {
	in.Note = strings.TrimSpace(in.Note)
	if in.Count < 1 || in.Count > 500 {
		return httpx.BadRequest("invalid_count", "数量需在 1-500 之间")
	}
	switch in.Type {
	case TypeCoins:
		if in.AmountMinor <= 0 {
			return httpx.BadRequest("invalid_amount", "书币面额必须大于 0")
		}
	case TypePoints:
		if in.Points <= 0 {
			return httpx.BadRequest("invalid_points", "积分数量必须大于 0")
		}
	case TypeVIP:
		if in.VIPLevel != 1 && in.VIPLevel != 2 {
			return httpx.BadRequest("invalid_vip_level", "会员档位只能是 1 或 2")
		}
		if in.VIPDays < 1 || in.VIPDays > 3650 {
			return httpx.BadRequest("invalid_vip_days", "会员天数需在 1-3650 之间")
		}
	default:
		return httpx.BadRequest("invalid_type", "卡密类型必须为 coins、points 或 vip")
	}
	if len([]rune(in.Note)) > 255 {
		return httpx.BadRequest("invalid_note", "备注不能超过 255 个字符")
	}
	return nil
}

// Generate 批量生成卡密。所有卡在同一事务内插入；唯一冲突只对自动生成的
// 卡号重试（最多 5 次），仍失败则回滚并返回错误，不落任何半成品记录。
func (s *Service) Generate(ctx context.Context, in GenerateInput) (*GenerateResult, error) {
	if err := validateGenerate(&in); err != nil {
		return nil, err
	}
	batchID, err := newBatchID()
	if err != nil {
		return nil, httpx.Internal("生成批次号失败")
	}
	now := time.Now().UTC()

	for attempt := 0; attempt < 5; attempt++ {
		cards, plain, err := buildCards(in, batchID, now)
		if err != nil {
			return nil, httpx.Internal("生成卡号失败")
		}
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return tx.Create(&cards).Error
		})
		if err == nil {
			return &GenerateResult{BatchID: batchID, Cards: plain}, nil
		}
		if isUniqueViolation(err) {
			// 卡号或卡密哈希撞唯一约束：整批换号重试。
			continue
		}
		return nil, err
	}
	return nil, httpx.Internal("生成卡号失败，请重试")
}

// buildCards 按入参构造一批待落库的卡密记录与对应的明文列表。
func buildCards(in GenerateInput, batchID string, now time.Time) ([]payment.ChargeCard, []GeneratedCard, error) {
	cards := make([]payment.ChargeCard, 0, in.Count)
	plain := make([]GeneratedCard, 0, in.Count)
	seen := make(map[string]struct{}, in.Count)
	for i := 0; i < in.Count; i++ {
		var no string
		for {
			v, err := generateCardNo(16)
			if err != nil {
				return nil, nil, err
			}
			if _, dup := seen[v]; !dup {
				no = v
				break
			}
		}
		seen[no] = struct{}{}
		pwd, err := generatePassword(16)
		if err != nil {
			return nil, nil, err
		}
		cards = append(cards, payment.ChargeCard{
			CardNo:       no,
			BatchID:      batchID,
			PasswordHash: sha256hex(pwd),
			Type:         in.Type,
			AmountMinor:  in.AmountMinor,
			Points:       in.Points,
			VIPLevel:     int16(in.VIPLevel),
			VIPDays:      in.VIPDays,
			Status:       StatusActive,
			ExpiresAt:    in.ExpiresAt,
			Note:         in.Note,
			CreatedBy:    in.CreatedBy,
			CreatedAt:    now,
		})
		plain = append(plain, GeneratedCard{CardNo: no, Password: pwd})
	}
	return cards, plain, nil
}

// newBatchID 生成批次号：CC + yyyymmdd + 6 位随机大写。
func newBatchID() (string, error) {
	suffix, err := randomFrom(cardAlphabet, 6)
	if err != nil {
		return "", err
	}
	return "CC" + time.Now().UTC().Format("20060102") + suffix, nil
}
