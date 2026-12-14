// Package wallet owns the site's dual-currency ledger and escrow flows.
package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

const platformUsername = "jio_platform"

var (
	ErrInvalidRequest = errors.New("wallet: invalid request")
	ErrEscrowConflict = errors.New("wallet: escrow state conflict")
)

// Service owns the site's dual-currency wallet and escrow flows.
type Service struct {
	db     *gorm.DB
	ledger *ledger.Service
	loc    *time.Location
	log    *slog.Logger
	now    func() time.Time
}

type escrowRow struct {
	EscrowNo     string `gorm:"column:escrow_no"`
	OperationKey string `gorm:"column:operation_key"`
	CurrencyType string `gorm:"column:currency_type"`
	BizOrderNo   string `gorm:"column:biz_order_no"`
	Status       string `gorm:"column:status"`
	PayerID      int64  `gorm:"column:payer_id"`
	ReceiverID   int64  `gorm:"column:receiver_id"`
	AmountMinor  int64  `gorm:"column:amount_minor"`
	Version      int32  `gorm:"column:version"`
}

func (escrowRow) TableName() string { return "wallet_escrows" }

// Options configures the core wallet service.
type Options struct {
	DB     *gorm.DB
	Ledger *ledger.Service
	Loc    *time.Location
	Log    *slog.Logger
	Now    func() time.Time
}

func NewService(opts Options) *Service {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	loc := opts.Loc
	if loc == nil {
		loc = time.UTC
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{db: opts.DB, ledger: opts.Ledger, loc: loc, log: log, now: now}
}

// GrantBonus is idempotent on the caller supplied operation key.
func (s *Service) GrantBonus(ctx context.Context, userID, coins int64, expireDays int, opKey string) error {
	if s == nil || s.db == nil || s.ledger == nil || userID <= 0 || coins <= 0 || strings.TrimSpace(opKey) == "" {
		return ErrInvalidRequest
	}
	if expireDays <= 0 {
		expireDays = 30
	}
	expiresAt := s.now().UTC().AddDate(0, 0, expireDays)
	var existing struct {
		UserID       int64 `gorm:"column:user_id"`
		InitialCoins int64 `gorm:"column:initial_coins"`
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT user_id, initial_coins FROM user_bonus_coin_lots WHERE source_op_key = ?`, opKey).Scan(&existing).Error; err != nil {
		return err
	}
	if existing.UserID != 0 {
		if existing.UserID != userID || existing.InitialCoins != coins {
			return fmt.Errorf("%w: bonus operation payload mismatch", ErrEscrowConflict)
		}
		return nil
	}
	payloadHash := hashPayload(struct {
		UserID int64  `json:"user_id"`
		Coins  int64  `json:"coins"`
		Expiry string `json:"expires_at"`
	}{userID, coins, expiresAt.Format(time.RFC3339Nano)})
	_, err := s.ledger.GrantBonusCoins(ctx, &ledger.GrantBonusRequest{
		UserID: userID, SourceOpKey: opKey, InitialCoins: coins, ExpiresAt: expiresAt,
		Metadata: map[string]any{"wallet_operation_key": opKey},
	}, ledger.Options{Mutation: s.idempotencyMutation(opKey, payloadHash, "bonus_lot", opKey)})
	return err
}

// ChargeAndSplit performs FIFO bonus consumption, paid coin fallback, and
// isolated royalty/subsidy postings in one ledger transaction.
func (s *Service) ChargeAndSplit(ctx context.Context, req ChargeSplitReq) (*ChargeResult, error) {
	if s == nil || s.ledger == nil || strings.TrimSpace(req.OperationKey) == "" || req.BuyerID <= 0 ||
		req.TotalCoins <= 0 || req.AuthorID < 0 || req.AuthorSplitBP < 0 || req.AuthorSplitBP > 10000 {
		return nil, ErrInvalidRequest
	}
	reason := sanitize(req.BizType, "wallet_charge")
	refType := sanitize(req.BizType, "plugin")
	if len(refType) > 32 {
		refType = refType[:32]
	}
	payloadHash := hashPayload(req)
	res, err := s.ledger.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
		OperationKey: req.OperationKey, UserID: req.BuyerID, AmountMinor: req.TotalCoins,
		AuthorID: req.AuthorID, AuthorShareBP: int(req.AuthorSplitBP), Reason: reason,
		RefType: refType, RefKey: fmt.Sprintf("%d", req.BizTargetID), ActorUserID: req.BuyerID,
		Metadata: map[string]any{"biz_type": req.BizType, "biz_target_id": req.BizTargetID},
	}, ledger.Options{Mutation: s.idempotencyMutation(req.OperationKey, payloadHash, "ledger_transaction", req.OperationKey)})
	if err != nil {
		return nil, err
	}
	out := &ChargeResult{TransactionID: res.TransactionID, PaidCoinsUsed: res.PaidConsumedMinor, BonusCoinsUsed: res.BonusConsumedMinor}
	for _, entry := range res.Entries {
		if entry.UserID == req.BuyerID && entry.Asset == string(money.AssetCoinsPaid) && entry.DeltaMinor < 0 {
			out.LedgerEntryID = entry.ID
			break
		}
	}
	return out, nil
}

// HoldEscrow transfers the payer asset into the platform escrow account.
func (s *Service) HoldEscrow(ctx context.Context, req EscrowHoldReq) (string, error) {
	if s == nil || s.db == nil || s.ledger == nil || req.PayerID <= 0 || req.ReceiverID <= 0 ||
		req.PayerID == req.ReceiverID || req.AmountMinor <= 0 || strings.TrimSpace(req.OperationKey) == "" {
		return "", ErrInvalidRequest
	}
	payerAsset, platformAsset, _, err := escrowAssets(req.CurrencyType)
	if err != nil {
		return "", err
	}
	var existing escrowRow
	if err := s.db.WithContext(ctx).Where("operation_key = ?", req.OperationKey).Take(&existing).Error; err == nil {
		if existing.PayerID != req.PayerID || existing.ReceiverID != req.ReceiverID || existing.AmountMinor != req.AmountMinor || existing.CurrencyType != req.CurrencyType || existing.BizOrderNo != req.BizOrderNo {
			return "", fmt.Errorf("%w: escrow operation payload mismatch", ErrEscrowConflict)
		}
		return existing.EscrowNo, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	platformID, err := s.platformID(ctx)
	if err != nil {
		return "", err
	}
	escrowNo := money.NewNumber(s.now(), s.loc)
	payloadHash := hashPayload(req)
	cmd := &ledger.Command{
		OperationKey: req.OperationKey, Reason: "escrow_hold", RefType: "escrow", RefKey: req.BizOrderNo,
		ActorUserID: req.PayerID, Metadata: map[string]any{"escrow_no": escrowNo, "currency_type": req.CurrencyType},
		Entries: []ledger.Entry{
			{UserID: req.PayerID, Asset: payerAsset, DeltaMinor: -req.AmountMinor, EntryType: "escrow_debit", CounterpartyUserID: platformID, Remark: "托管冻结"},
			{UserID: platformID, Asset: platformAsset, DeltaMinor: req.AmountMinor, EntryType: "escrow_credit", CounterpartyUserID: req.PayerID, Remark: "平台托管"},
		},
	}
	res, err := s.ledger.Post(ctx, cmd, ledger.Options{Mutation: func(ctx context.Context, tx *gorm.DB, result *ledger.Result) error {
		if err := s.ensureIdempotency(ctx, tx, req.OperationKey, payloadHash, "wallet_escrow", escrowNo, result); err != nil {
			return err
		}
		return tx.WithContext(ctx).Exec(`
			INSERT INTO wallet_escrows
				(escrow_no, operation_key, payer_id, receiver_id, amount_minor, currency_type, biz_order_no, status, version, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'held', 1, ?, ?)
			ON CONFLICT (operation_key) DO NOTHING`,
			escrowNo, req.OperationKey, req.PayerID, req.ReceiverID, req.AmountMinor, req.CurrencyType, req.BizOrderNo, s.now().UTC(), s.now().UTC()).Error
	}})
	if err != nil {
		return "", err
	}
	if res.Replayed {
		var row struct {
			EscrowNo string `gorm:"column:escrow_no"`
		}
		if err := s.db.WithContext(ctx).Raw(`SELECT escrow_no FROM wallet_escrows WHERE operation_key = ?`, req.OperationKey).Scan(&row).Error; err != nil {
			return "", err
		}
		return row.EscrowNo, nil
	}
	return escrowNo, nil
}

// SettleEscrow performs a CAS transition from held to settled or refunded.
func (s *Service) SettleEscrow(ctx context.Context, escrowNo string, toReceiver bool, platformFeeBP int64, opKey string) error {
	if s == nil || s.db == nil || s.ledger == nil || strings.TrimSpace(escrowNo) == "" || strings.TrimSpace(opKey) == "" || platformFeeBP < 0 || platformFeeBP > 10000 {
		return ErrInvalidRequest
	}
	var escrow escrowRow
	if err := s.db.WithContext(ctx).Where("escrow_no = ?", escrowNo).Take(&escrow).Error; err != nil {
		return err
	}
	target := "refunded"
	if toReceiver {
		target = "settled"
	}
	if escrow.Status == target {
		return nil
	}
	if escrow.Status != "held" {
		return fmt.Errorf("%w: escrow=%s status=%s target=%s", ErrEscrowConflict, escrowNo, escrow.Status, target)
	}
	payerAsset, platformAsset, receiverAsset, err := escrowAssets(escrow.CurrencyType)
	if err != nil {
		return err
	}
	platformID, err := s.platformID(ctx)
	if err != nil {
		return err
	}
	fee := int64(0)
	net := escrow.AmountMinor
	if toReceiver {
		fee = roundBP(escrow.AmountMinor, platformFeeBP)
		net = escrow.AmountMinor - fee
	}
	entries := []ledger.Entry{{UserID: platformID, Asset: platformAsset, DeltaMinor: -net, EntryType: "escrow_release", CounterpartyUserID: escrow.ReceiverID, Remark: "托管释放"}}
	if toReceiver {
		if net > 0 {
			entries = append(entries, ledger.Entry{UserID: escrow.ReceiverID, Asset: receiverAsset, DeltaMinor: net, EntryType: "escrow_settle", CounterpartyUserID: platformID, Remark: "托管结算"})
		}
	} else {
		entries[0].DeltaMinor = -escrow.AmountMinor
		entries[0].CounterpartyUserID = escrow.PayerID
		entries = append(entries, ledger.Entry{UserID: escrow.PayerID, Asset: payerAsset, DeltaMinor: escrow.AmountMinor, EntryType: "escrow_refund", CounterpartyUserID: platformID, Remark: "托管退款"})
	}
	// The escrow and target form the ledger idempotency identity. This makes
	// concurrent callers settling the same direction replay the same transfer,
	// while the row CAS still rejects an opposite terminal transition.
	cmd := &ledger.Command{
		OperationKey: "escrow-settle:" + escrowNo + ":" + target, Reason: "escrow_settle", RefType: "escrow", RefKey: escrowNo,
		ActorUserID: escrow.PayerID, Metadata: map[string]any{"escrow_no": escrowNo, "target": target, "fee_minor": fee}, Entries: entries,
	}
	payloadHash := hashPayload(struct {
		EscrowNo   string
		ToReceiver bool
		FeeBP      int64
	}{escrowNo, toReceiver, platformFeeBP})
	_, err = s.ledger.Post(ctx, cmd, ledger.Options{Mutation: func(ctx context.Context, tx *gorm.DB, result *ledger.Result) error {
		if err := s.ensureIdempotency(ctx, tx, opKey, payloadHash, "wallet_escrow", escrowNo, result); err != nil {
			return err
		}
		res := tx.WithContext(ctx).Exec(`
			UPDATE wallet_escrows SET status = ?, platform_fee_minor = ?, version = version + 1, settled_at = ?, updated_at = ?
			WHERE escrow_no = ? AND status = 'held' AND version = ?`, target, fee, s.now().UTC(), s.now().UTC(), escrowNo, escrow.Version)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrEscrowConflict
		}
		return nil
	}})
	if err != nil {
		var current escrowRow
		if readErr := s.db.WithContext(ctx).Where("escrow_no = ?", escrowNo).Take(&current).Error; readErr == nil && current.Status == target {
			return nil
		}
		if readErr := s.db.WithContext(ctx).Where("escrow_no = ?", escrowNo).Take(&current).Error; readErr == nil && current.Status != "held" {
			return fmt.Errorf("%w: escrow=%s status=%s target=%s", ErrEscrowConflict, escrowNo, current.Status, target)
		}
	}
	return err
}

func (s *Service) ExpireBonusCoinLots(ctx context.Context, batch int) (ledger.ExpireStats, error) {
	if s == nil || s.ledger == nil {
		return ledger.ExpireStats{}, ErrInvalidRequest
	}
	return s.ledger.ExpireBonusCoinLots(ctx, batch)
}

func (s *Service) platformID(ctx context.Context) (int64, error) {
	var id int64
	if err := s.db.WithContext(ctx).Raw(`SELECT id FROM users WHERE username = ?`, platformUsername).Scan(&id).Error; err != nil {
		return 0, err
	}
	if id <= 0 {
		return 0, fmt.Errorf("wallet: platform account %s not found", platformUsername)
	}
	return id, nil
}

func escrowAssets(currency string) (payerAsset, platformAsset, receiverAsset string, err error) {
	switch strings.ToLower(strings.TrimSpace(currency)) {
	case "cny_minor":
		return string(money.AssetBalance), string(money.AssetServiceEscrow), string(money.AssetBalance), nil
	case "coins_paid":
		return string(money.AssetCoinsPaid), string(money.AssetCoinsPaid), string(money.AssetCoinsPaid), nil
	default:
		return "", "", "", fmt.Errorf("%w: unsupported currency_type=%s", ErrInvalidRequest, currency)
	}
}

func (s *Service) idempotencyMutation(opKey, payloadHash, resourceType, resourceID string) ledger.Mutation {
	return func(ctx context.Context, tx *gorm.DB, result *ledger.Result) error {
		return s.ensureIdempotency(ctx, tx, opKey, payloadHash, resourceType, resourceID, result)
	}
}

func (s *Service) ensureIdempotency(ctx context.Context, tx *gorm.DB, key, hash, resourceType, resourceID string, result *ledger.Result) error {
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return err
	}
	inserted := tx.WithContext(ctx).Exec(`
		INSERT INTO idempotency_keys (operation_key, payload_hash, resource_type, resource_id, result_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?::jsonb, ?, ?)
		ON CONFLICT (operation_key) DO NOTHING`,
		key, hash, resourceType, resourceID, string(resultJSON), s.now().UTC(), s.now().UTC()).Error
	if inserted != nil {
		return inserted
	}
	var existing struct {
		PayloadHash string `gorm:"column:payload_hash"`
	}
	if err := tx.WithContext(ctx).Raw(`SELECT payload_hash FROM idempotency_keys WHERE operation_key = ? FOR UPDATE`, key).Scan(&existing).Error; err != nil {
		return err
	}
	if existing.PayloadHash != hash {
		return fmt.Errorf("%w: idempotency key payload mismatch", ErrEscrowConflict)
	}
	return nil
}

func hashPayload(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func sanitize(raw, fallback string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	for strings.Contains(out, "__") {
		out = strings.ReplaceAll(out, "__", "_")
	}
	if out == "" {
		return fallback
	}
	if len(out) > 64 {
		return out[:64]
	}
	return out
}

func roundBP(amount, bp int64) int64 {
	if amount <= 0 || bp <= 0 {
		return 0
	}
	whole := (amount / 10000) * bp
	rem := (amount % 10000) * bp
	return whole + (rem+5000)/10000
}
