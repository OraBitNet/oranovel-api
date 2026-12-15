package signing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 稿酬对账单状态，与 ck_royalty_statements_status 一致。
const (
	StatementDraft     = "draft"
	StatementConfirmed = "confirmed"
	StatementVoid      = "void"
)

// RoyaltyStatement 对应 royalty_statements 表（合同 + 期间的稿酬聚合）。
type RoyaltyStatement struct {
	ID             int64      `gorm:"column:id;primaryKey" json:"id"`
	ContractID     int64      `gorm:"column:contract_id" json:"contract_id"`
	AuthorID       int64      `gorm:"column:author_id" json:"author_id"`
	PeriodStart    time.Time  `gorm:"column:period_start" json:"period_start"`
	PeriodEnd      time.Time  `gorm:"column:period_end" json:"period_end"`
	Status         string     `gorm:"column:status" json:"status"`
	RevenueShareBP int        `gorm:"column:revenue_share_bp" json:"revenue_share_bp"`
	GrossMinor     int64      `gorm:"column:gross_minor" json:"gross_minor"`
	IncomeMinor    int64      `gorm:"column:income_minor" json:"income_minor"`
	PayableMinor   int64      `gorm:"column:payable_minor" json:"payable_minor"`
	Currency       string     `gorm:"column:currency" json:"currency"`
	ItemCount      int        `gorm:"column:item_count" json:"item_count"`
	SettledBy      *int64     `gorm:"column:settled_by" json:"settled_by"`
	SettledAt      *time.Time `gorm:"column:settled_at" json:"settled_at"`
	Note           string     `gorm:"column:note" json:"note"`
	CreatedAt      time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

func (RoyaltyStatement) TableName() string { return "royalty_statements" }

// RoyaltyStatementItem 对应 royalty_statement_items 表：一条对应一笔 royalty_cash 入账。
type RoyaltyStatementItem struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	StatementID int64     `gorm:"column:statement_id" json:"statement_id"`
	EntryID     int64     `gorm:"column:entry_id" json:"entry_id"`
	BookID      int64     `gorm:"column:book_id" json:"book_id"`
	BookTitle   string    `gorm:"column:book_title" json:"book_title"`
	OccurredAt  time.Time `gorm:"column:occurred_at" json:"occurred_at"`
	RefType     string    `gorm:"column:ref_type" json:"ref_type"`
	RefKey      string    `gorm:"column:ref_key" json:"ref_key"`
	GrossMinor  int64     `gorm:"column:gross_minor" json:"gross_minor"`
	IncomeMinor int64     `gorm:"column:income_minor" json:"income_minor"`
	Remark      string    `gorm:"column:remark" json:"remark"`
}

func (RoyaltyStatementItem) TableName() string { return "royalty_statement_items" }

// StatementRow 是后台列表行：对账单 + 合同编号与作者名。
type StatementRow struct {
	RoyaltyStatement
	ContractUUID string `gorm:"column:contract_uuid" json:"contract_uuid"`
	AuthorName   string `gorm:"column:author_name" json:"author_name"`
}

// StatementFilter 是后台对账单列表的筛选条件。
type StatementFilter struct {
	Status      string
	AuthorID    int64
	ContractID  int64
	PeriodStart *time.Time
	PeriodEnd   *time.Time
	Keyword     string
	Page        int
	PageSize    int
}

// StatementSummary 是后台列表顶部的汇总指标。
type StatementSummary struct {
	Statements     int64 `json:"statements"`
	DraftCount     int64 `json:"draft_count"`
	ConfirmedCount int64 `json:"confirmed_count"`
	GrossMinor     int64 `json:"gross_minor"`
	IncomeMinor    int64 `json:"income_minor"`
	PayableMinor   int64 `json:"payable_minor"`
}

// StatementDetail 是对账单详情：单据 + 明细。
type StatementDetail struct {
	Statement StatementRow           `json:"statement"`
	Items     []RoyaltyStatementItem `json:"items"`
}

// BuildResult 是一次月度聚合的结果计数。
type BuildResult struct {
	Statements int `json:"statements"`
	Items      int `json:"items"`
}

const statementFrom = `
	FROM royalty_statements rs
	JOIN author_contracts c ON c.id = rs.contract_id
	LEFT JOIN users u ON u.id = rs.author_id`

const statementSelect = `
	SELECT rs.*, c.contract_uuid, COALESCE(u.display_name, u.username, '') AS author_name`

// statementWhere 依据筛选条件拼出 WHERE 子句与参数。
func statementWhere(f StatementFilter) (string, []any) {
	where := " WHERE 1=1"
	args := make([]any, 0, 8)
	if f.Status != "" {
		where += " AND rs.status = ?"
		args = append(args, f.Status)
	}
	if f.AuthorID > 0 {
		where += " AND rs.author_id = ?"
		args = append(args, f.AuthorID)
	}
	if f.ContractID > 0 {
		where += " AND rs.contract_id = ?"
		args = append(args, f.ContractID)
	}
	if f.PeriodStart != nil {
		where += " AND rs.period_start >= ?"
		args = append(args, *f.PeriodStart)
	}
	if f.PeriodEnd != nil {
		where += " AND rs.period_end <= ?"
		args = append(args, *f.PeriodEnd)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		where += " AND (c.contract_uuid::text ILIKE ? OR u.display_name ILIKE ? OR u.username ILIKE ?)"
		args = append(args, like, like, like)
	}
	return where, args
}

// BuildStatements 按合同与期间聚合 royalty_cash 入账，生成稿酬对账单。
//
// 参数 start 含、end 不含（通常是「上一个自然月」的起止）。幂等：
//   - 对账单按 (contract_id, period_start, period_end) 唯一，重复执行不会新增；
//   - 明细按 entry_id 唯一，同一笔入账不会被两个月度单据重复计入；
//   - 期间没有任何入账的合同不生成空单据。
//
// 只对 status=active 的主合同、且只汇总其名下生效授权作品的入账；
// 历史 legacy 授权单没有合同实例，不进入对账（仍按旧链路结算）。
func (s *Service) BuildStatements(ctx context.Context, start, end time.Time) (BuildResult, error) {
	out := BuildResult{}
	if !end.After(start) {
		return out, nil
	}
	type contractRow struct {
		ID             int64
		AuthorID       int64
		RevenueShareBP int
	}
	var contracts []contractRow
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, author_id, revenue_share_bp FROM author_contracts
		 WHERE status = ? AND revenue_share_bp > 0`,
		ContractActive).Scan(&contracts).Error; err != nil {
		return out, err
	}
	for _, c := range contracts {
		created, count, err := s.buildStatement(ctx, c.ID, c.AuthorID, c.RevenueShareBP, start, end)
		if err != nil {
			return out, err
		}
		if created {
			out.Statements++
			out.Items += count
		}
	}
	return out, nil
}

// buildStatement 生成单个合同的对账单；返回是否新建及明细条数。
func (s *Service) buildStatement(ctx context.Context, contractID, authorID int64,
	shareBP int, start, end time.Time) (bool, int, error) {
	db := s.db.WithContext(ctx)

	var bookIDs []int64
	if err := db.Raw(`
		SELECT book_id FROM book_grants
		WHERE contract_id = ? AND status = ?
		  AND (expires_at IS NULL OR expires_at > ?)
		  AND (effective_at IS NULL OR effective_at < ?)`,
		contractID, GrantActive, start, end).Scan(&bookIDs).Error; err != nil {
		return false, 0, err
	}
	if len(bookIDs) == 0 {
		return false, 0, nil
	}

	items := make([]statementItemRow, 0, 32)
	if err := db.Raw(`
		SELECT e.id AS entry_id,
		       nb.id AS book_id,
		       COALESCE(nb.title, '') AS book_title,
		       e.created_at AS occurred_at,
		       lt.ref_type AS ref_type,
		       lt.ref_key AS ref_key,
		       e.delta_minor AS income_minor,
		       COALESCE(tx_gross.gross, 0) AS gross_minor,
		       COALESCE(e.remark, '') AS remark
		FROM ledger_entries e
		JOIN ledger_transactions lt ON lt.id = e.transaction_id
		JOIN novel_books nb ON nb.id = (lt.metadata->>'series_id')::bigint
		LEFT JOIN (
			SELECT lte.transaction_id AS transaction_id,
			       SUM(-le.delta_minor) AS gross
			FROM ledger_entries le
			JOIN ledger_transactions lte ON lte.id = le.transaction_id
			WHERE le.asset IN ('coins_paid','coins_bonus') AND le.delta_minor < 0
			  AND lte.created_at >= ? AND lte.created_at < ?
			GROUP BY lte.transaction_id
		) tx_gross ON tx_gross.transaction_id = e.transaction_id
		WHERE e.user_id = ?
		  AND e.asset = 'royalty_cash' AND e.delta_minor > 0
		  AND e.created_at >= ? AND e.created_at < ?
		  AND lt.metadata->>'series_id' ~ '^[0-9]+$'
		  AND nb.id = ANY(?)
		ORDER BY e.created_at ASC, e.id ASC`,
		start, end, authorID, start, end, bookIDs).Scan(&items).Error; err != nil {
		return false, 0, err
	}
	if len(items) == 0 {
		return false, 0, nil
	}

	var gross, income int64
	for _, it := range items {
		gross += it.GrossMinor
		income += it.IncomeMinor
	}

	periodStart := start.Format("2006-01-02")
	periodEnd := end.AddDate(0, 0, -1).Format("2006-01-02")

	created := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []int64
		if err := tx.Raw(`
			INSERT INTO royalty_statements
				(contract_id, author_id, period_start, period_end, status,
				 revenue_share_bp, gross_minor, income_minor, payable_minor,
				 item_count, currency)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'CNY')
			ON CONFLICT (contract_id, period_start, period_end) DO NOTHING
			RETURNING id`,
			contractID, authorID, periodStart, periodEnd, StatementDraft,
			shareBP, gross, income, income, len(items)).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil // 该合同该期间已出账，幂等跳过
		}
		created = true
		statementID := ids[0]
		rows := make([]RoyaltyStatementItem, 0, len(items))
		for _, it := range items {
			rows = append(rows, RoyaltyStatementItem{
				StatementID: statementID, EntryID: it.EntryID, BookID: it.BookID,
				BookTitle: it.BookTitle, OccurredAt: it.OccurredAt,
				RefType: it.RefType, RefKey: it.RefKey,
				GrossMinor: it.GrossMinor, IncomeMinor: it.IncomeMinor, Remark: it.Remark,
			})
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "entry_id"}},
			DoNothing: true,
		}).Create(&rows).Error
	})
	if err != nil {
		return false, 0, err
	}
	if !created {
		return false, 0, nil
	}
	return true, len(items), nil
}

// statementItemRow 是聚合查询的中间行。
type statementItemRow struct {
	EntryID     int64     `gorm:"column:entry_id"`
	BookID      int64     `gorm:"column:book_id"`
	BookTitle   string    `gorm:"column:book_title"`
	OccurredAt  time.Time `gorm:"column:occurred_at"`
	RefType     string    `gorm:"column:ref_type"`
	RefKey      string    `gorm:"column:ref_key"`
	GrossMinor  int64     `gorm:"column:gross_minor"`
	IncomeMinor int64     `gorm:"column:income_minor"`
	Remark      string    `gorm:"column:remark"`
}

// ListStatements 返回后台对账单列表（分页）。
func (s *Service) ListStatements(ctx context.Context, f StatementFilter) ([]StatementRow, int64, error) {
	page, size := f.Page, f.PageSize
	if page <= 0 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	where, args := statementWhere(f)

	var total int64
	if err := s.db.WithContext(ctx).Raw(`SELECT COUNT(*)`+statementFrom+where, args...).
		Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]StatementRow, 0, size)
	pageArgs := append(args, size, (page-1)*size)
	if err := s.db.WithContext(ctx).Raw(
		statementSelect+statementFrom+where+` ORDER BY rs.period_start DESC, rs.id DESC LIMIT ? OFFSET ?`,
		pageArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// StatementsSummary 汇总当前筛选条件下的金额与单量。
func (s *Service) StatementsSummary(ctx context.Context, f StatementFilter) (StatementSummary, error) {
	var out StatementSummary
	where, args := statementWhere(f)
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS statements,
		       COUNT(*) FILTER (WHERE rs.status = 'draft') AS draft_count,
		       COUNT(*) FILTER (WHERE rs.status = 'confirmed') AS confirmed_count,
		       COALESCE(SUM(rs.gross_minor), 0) AS gross_minor,
		       COALESCE(SUM(rs.income_minor), 0) AS income_minor,
		       COALESCE(SUM(rs.payable_minor), 0) AS payable_minor`+
		statementFrom+where, args...).Scan(&out).Error
	return out, err
}

// StatementDetail 读取单张对账单及其明细。
func (s *Service) StatementDetail(ctx context.Context, id int64) (*StatementDetail, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "对账单编号无效")
	}
	var rows []StatementRow
	if err := s.db.WithContext(ctx).Raw(
		statementSelect+statementFrom+` WHERE rs.id = ?`, id).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, httpx.NotFound("对账单不存在")
	}
	items := make([]RoyaltyStatementItem, 0, 32)
	if err := s.db.WithContext(ctx).Where("statement_id = ?", id).
		Order("id ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return &StatementDetail{Statement: rows[0], Items: items}, nil
}

// SettleStatement 把待确认对账单置为 confirmed（作者侧自此可见）。
func (s *Service) SettleStatement(ctx context.Context, id, actorID int64, note string) (*RoyaltyStatement, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "对账单编号无效")
	}
	var out RoyaltyStatement
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var st RoyaltyStatement
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", id).Take(&st).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("对账单不存在")
			}
			return err
		}
		if st.Status != StatementDraft {
			return httpx.Conflict("statement_invalid_transition", "只有待确认的对账单可以结算")
		}
		updates := map[string]any{
			"status":     StatementConfirmed,
			"settled_by": actorID,
			"settled_at": time.Now().UTC(),
		}
		if n := strings.TrimSpace(note); n != "" {
			updates["note"] = truncateRunes(n, 1000)
		}
		if err := tx.Model(&RoyaltyStatement{}).Where("id = ?", id).
			Updates(updates).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	s.push(ctx, out.AuthorID, "稿酬对账单已确认",
		fmt.Sprintf("%s 的稿酬对账单已确认，本期应付 ¥%.2f，可在创作台合同详情查看。",
			out.PeriodStart.Format("2006-01"), float64(out.PayableMinor)/100))
	return &out, nil
}

// AuthorStatements 返回作者某合同下已确认的对账单（作者侧只可见 confirmed）。
func (s *Service) AuthorStatements(ctx context.Context, authorID, contractID int64) ([]RoyaltyStatement, error) {
	if contractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "合同编号无效")
	}
	items := make([]RoyaltyStatement, 0, 8)
	err := s.db.WithContext(ctx).Raw(`
		SELECT rs.* FROM royalty_statements rs
		WHERE rs.contract_id = ? AND rs.author_id = ? AND rs.status = ?
		ORDER BY rs.period_start DESC, rs.id DESC`,
		contractID, authorID, StatementConfirmed).Scan(&items).Error
	return items, err
}
