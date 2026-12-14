// 合同归档导出：按状态与申请时间区间批量读取合同行，供 CSV 导出使用。
//
// 与审核列表的区别是不分页——归档要求完整，但为避免一次拉全表，
// 仍设一个上限并在超出时明确报错，让调用方收窄筛选条件。
package signing

import (
	"context"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 归档导出的行数上限。超出时返回 400 而不是静默截断：
// 截断的归档文件在合规场景里比没有更危险。
const (
	archiveDefaultLimit = 5000
	archiveMaxLimit     = 10000
)

// ArchiveFilter 是归档导出的筛选条件。From/To 按合同创建时间过滤，左闭右开。
type ArchiveFilter struct {
	Status string
	From   *time.Time
	To     *time.Time
	Limit  int
}

// ArchiveRows 读取符合条件的合同行。
func (s *Service) ArchiveRows(ctx context.Context, f ArchiveFilter) ([]ReviewRow, error) {
	status := strings.TrimSpace(f.Status)
	if status != "" && !ValidContractStatus(status) {
		return nil, httpx.BadRequest("invalid_status", "合同状态取值无效")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = archiveDefaultLimit
	}
	if limit > archiveMaxLimit {
		limit = archiveMaxLimit
	}

	conds := []string{"1=1"}
	args := make([]any, 0, 4)
	if status != "" {
		conds = append(conds, "c.status = ?")
		args = append(args, status)
	}
	if f.From != nil {
		conds = append(conds, "c.created_at >= ?")
		args = append(args, f.From.UTC())
	}
	if f.To != nil {
		conds = append(conds, "c.created_at < ?")
		args = append(args, f.To.UTC())
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM author_contracts c`+where, args...).Scan(&total).Error; err != nil {
		return nil, err
	}
	if total > int64(archiveMaxLimit) {
		return nil, httpx.BadRequest("archive_too_large",
			"符合条件的合同超过导出上限，请收窄状态或时间范围")
	}

	args = append(args, limit)
	rows := make([]ReviewRow, 0, limit)
	if err := s.db.WithContext(ctx).Raw(reviewRowSelect+where+`
		ORDER BY c.id ASC
		LIMIT ?`, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
