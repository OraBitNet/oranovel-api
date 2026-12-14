package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"

	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// Entry 是账本内的一行分录。delta 有符号：正为入账，负为出账。
// 分录顺序是业务载荷的一部分（line_no 与 payload_hash 都依赖它），不得重排。
type Entry struct {
	UserID             int64  `json:"user_id"`
	Asset              string `json:"asset"`
	DeltaMinor         int64  `json:"delta_minor"`
	EntryType          string `json:"entry_type"`
	CounterpartyUserID int64  `json:"counterparty_user_id,omitempty"`
	Remark             string `json:"remark,omitempty"`
}

// Command 一次账务提交。OperationKey 是幂等主键，reason 是业务原因（也是流水类型）。
type Command struct {
	OperationKey string         `json:"operation_key"`
	Reason       string         `json:"reason"`
	Entries      []Entry        `json:"entries"`
	RefType      string         `json:"ref_type"`
	RefKey       string         `json:"ref_key"`
	ActorUserID  int64          `json:"actor_user_id"`
	Metadata     map[string]any `json:"metadata"`
}

var (
	reasonPattern    = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	entryTypePattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

// Validate 校验命令。返回的错误均为 *Error，handler 直接映射 HTTP 状态。
func (c *Command) Validate() error {
	if !validOperationKey(c.OperationKey) {
		return errOperationKey()
	}
	if !reasonPattern.MatchString(c.Reason) {
		return errReason()
	}
	if len(c.Entries) == 0 {
		return errEntries()
	}
	if c.ActorUserID < 0 {
		return errActor()
	}
	if err := rejectFloats(c.Metadata); err != nil {
		return err
	}
	for _, e := range c.Entries {
		if !money.AssetType(e.Asset).Valid() {
			return errAsset()
		}
		if e.UserID <= 0 {
			return errEntry()
		}
		if e.DeltaMinor == 0 || e.DeltaMinor == math.MinInt64 {
			return errEntry()
		}
		if !entryTypePattern.MatchString(e.EntryType) {
			return errEntry()
		}
		if e.CounterpartyUserID < 0 {
			return errEntry()
		}
	}
	return nil
}

// payload 是参与哈希的字段集合。字段名与顺序必须稳定：
// encoding/json 会稳定输出结构体字段，map 自动按字典序排序，slice 保持顺序。
type payload struct {
	Reason      string         `json:"reason"`
	Entries     []Entry        `json:"entries"`
	RefType     string         `json:"ref_type"`
	RefKey      string         `json:"ref_key"`
	ActorUserID int64          `json:"actor_user_id"`
	Metadata    map[string]any `json:"metadata"`
}

// PayloadHash 计算业务载荷的 SHA-256（小写十六进制）。
// metadata 键序无关；不允许出现浮点数——浮点在不同语言/平台上的序列化不一致，
// 会把同一个业务载荷算成两个哈希，破坏幂等含义。
func (c *Command) PayloadHash() (string, error) {
	if err := rejectFloats(c.Metadata); err != nil {
		return "", err
	}
	metadata := c.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	b, err := CanonicalJSON(payload{
		Reason:      c.Reason,
		Entries:     c.Entries,
		RefType:     c.RefType,
		RefKey:      c.RefKey,
		ActorUserID: c.ActorUserID,
		Metadata:    metadata,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// CanonicalJSON 与 PHP wp_json_encode(JSON_UNESCAPED_UNICODE|JSON_UNESCAPED_SLASHES)
// 对齐：关闭 HTML 转义、无缩进、无尾换行。
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	return bytes.TrimSuffix(out, []byte("\n")), nil
}

// TransferCommand 构造一次带手续费的转账。
// fee=0 时只有两行（转出/转入），fee>0 时追加手续费行；metadata 固定含 gross/fee/net。
func TransferCommand(opKey, reason string, senderID, recipientID int64, asset money.AssetType,
	grossMinor, feeMinor int64, refType, refKey, senderRemark, recipientRemark string,
	metadata map[string]any) (*Command, error) {
	if !asset.Valid() {
		return nil, errAsset()
	}
	if senderID <= 0 || recipientID <= 0 || senderID == recipientID || grossMinor <= 0 ||
		feeMinor < 0 || feeMinor >= grossMinor {
		return nil, newError(CodeTransfer, "转账参数无效", 400, nil)
	}
	net := grossMinor - feeMinor
	entries := []Entry{{
		UserID:             senderID,
		Asset:              string(asset),
		DeltaMinor:         -net,
		EntryType:          "transfer_out",
		CounterpartyUserID: recipientID,
		Remark:             senderRemark,
	}}
	if feeMinor > 0 {
		entries = append(entries, Entry{
			UserID:             senderID,
			Asset:              string(asset),
			DeltaMinor:         -feeMinor,
			EntryType:          "fee",
			CounterpartyUserID: recipientID,
			Remark:             "转账手续费",
		})
	}
	entries = append(entries, Entry{
		UserID:             recipientID,
		Asset:              string(asset),
		DeltaMinor:         net,
		EntryType:          "transfer_in",
		CounterpartyUserID: senderID,
		Remark:             recipientRemark,
	})
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["gross_minor"] = grossMinor
	metadata["fee_minor"] = feeMinor
	metadata["net_minor"] = net
	return &Command{
		OperationKey: opKey,
		Reason:       reason,
		Entries:      entries,
		RefType:      refType,
		RefKey:       refKey,
		ActorUserID:  senderID,
		Metadata:     metadata,
	}, nil
}

// rejectFloats 递归检查 metadata 中是否混入浮点数。
func rejectFloats(v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case float32, float64:
		return newError(CodeEntry, "账务载荷不允许浮点数", 400, nil)
	case map[string]any:
		for _, item := range x {
			if err := rejectFloats(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := rejectFloats(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// validOperationKey 直接复用 ident 包的规则，避免两处漂移。
func validOperationKey(v string) bool { return ident.ValidOperationKey(v) }

// MaxKeyLen 与 VARCHAR(191) 对齐。
const MaxKeyLen = ident.MaxOperationKeyLength
