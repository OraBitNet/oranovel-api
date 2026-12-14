package signing

import "context"

// ShareOverrideBP 返回作品稿酬的分成基点覆盖值。
//
// 分成优先级：作品授权单 > 作者主合同 > 平台 VIP 等级比例（调用方兜底）。
// 返回 (0, false, nil) 表示两级都没有约定，调用方应回退到等级比例：
//   - 授权单上 revenue_share_bp 非空且大于 0 时优先（作品级约定更具体）；
//   - 否则取作品作者「生效中 / 解约中」主合同的分成基点；
//   - 合同未约定（0）视为继承，继续向下回退。
//
// 只读派生查询，不写任何缓存：分成比例随合同与授权变更实时生效。
func (s *Service) ShareOverrideBP(ctx context.Context, bookID int64) (int, bool, error) {
	if bookID <= 0 {
		return 0, false, nil
	}
	db := s.db.WithContext(ctx)

	var grantBP []int
	err := db.Raw(`
		SELECT g.revenue_share_bp FROM book_grants g
		WHERE g.book_id = ? AND g.status = ?
		  AND (g.expires_at IS NULL OR g.expires_at > now())
		  AND g.revenue_share_bp IS NOT NULL AND g.revenue_share_bp > 0
		ORDER BY g.effective_at DESC NULLS LAST, g.id DESC
		LIMIT 1`, bookID, GrantActive).Scan(&grantBP).Error
	if err != nil {
		return 0, false, err
	}
	if len(grantBP) > 0 && grantBP[0] > 0 {
		return grantBP[0], true, nil
	}

	var contractBP []int
	err = db.Raw(`
		SELECT c.revenue_share_bp FROM author_contracts c
		JOIN novel_books b ON b.author_id = c.author_id
		WHERE b.id = ? AND c.status IN ?
		  AND (c.expires_at IS NULL OR c.expires_at > now())
		  AND c.revenue_share_bp > 0
		ORDER BY c.effective_at DESC NULLS LAST, c.id DESC
		LIMIT 1`, bookID, []string{ContractActive, ContractTerminating}).Scan(&contractBP).Error
	if err != nil {
		return 0, false, err
	}
	if len(contractBP) > 0 && contractBP[0] > 0 {
		return contractBP[0], true, nil
	}
	return 0, false, nil
}
