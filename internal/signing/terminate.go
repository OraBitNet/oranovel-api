package signing

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 解约相关审计事件。
const (
	EventTerminateRequested = "terminate_requested"
	EventTerminated         = "terminated"
	EventTerminateRejected  = "terminate_rejected"
)

// RequestTerminate 作者申请解约：生效中的主合同进入解约中，等待平台审核。
//
// 解约不是作者单方面终止：合同一旦生效就涉及稿酬与授权，必须由运营/法务确认。
// 审核通过前合同仍然有效（active → terminating 只是挂起解约），
// 作者在审核通过前无法撤回——需要撤回的情况走后台驳回（terminating → active）。
func (s *Service) RequestTerminate(ctx context.Context, contractID, authorID int64, reason string) (*AuthorContract, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("terminate_reason_required", "请填写解约原因")
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, authorID)
		if err != nil {
			return err
		}
		if err := TransitionContract(c.Status, ContractTerminating); err != nil {
			return err
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).
			Update("terminate_reason", truncateRunes(reason, maxNoteRunes)).Error; err != nil {
			return err
		}
		if err := recordEvent(tx, contractID, authorID, SignerRoleAuthor, EventTerminateRequested,
			"作者申请解约："+reason, nil); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReviewTerminate 平台审核解约申请。
//
// 通过：合同转已解约，名下待审核/生效中的授权单全部撤销，逐本同步签约角标。
// 驳回：合同回到生效中，解约原因保留在 terminate_reason 供作者查看。
func (s *Service) ReviewTerminate(ctx context.Context, contractID, reviewerID int64, approve bool, note string) (*AuthorContract, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return nil, httpx.BadRequest("review_note_required", "驳回解约需要填写审核说明")
	}
	var out AuthorContract
	var revokedBookIDs []int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, 0)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if !approve {
			if err := TransitionContract(c.Status, ContractActive); err != nil {
				return err
			}
			if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).Updates(map[string]any{
				"status":      ContractActive,
				"reviewed_by": reviewerID,
				"reviewed_at": now,
				"review_note": note,
			}).Error; err != nil {
				return err
			}
			if err := recordEvent(tx, contractID, reviewerID, SignerRolePlatform,
				EventTerminateRejected, "解约申请驳回："+note, nil); err != nil {
				return err
			}
			return tx.Where("id = ?", contractID).Take(&out).Error
		}

		if err := TransitionContract(c.Status, ContractTerminated); err != nil {
			return err
		}
		// 合同终止后其名下授权不再有依附对象：待审核与生效中的一并撤销。
		var grants []BookGrant
		if err := tx.Where("contract_id = ? AND status IN ?", contractID,
			[]string{GrantPending, GrantActive}).Find(&grants).Error; err != nil {
			return err
		}
		for _, g := range grants {
			if err := TransitionGrant(g.Status, GrantRevoked); err != nil {
				return err
			}
			if err := tx.Model(&BookGrant{}).Where("id = ?", g.ID).Updates(map[string]any{
				"status":      GrantRevoked,
				"revoked_at":  now,
				"review_note": "主合同解约，授权自动撤销",
			}).Error; err != nil {
				return err
			}
			if err := s.syncBookFlag(ctx, tx, g.BookID); err != nil {
				return err
			}
			revokedBookIDs = append(revokedBookIDs, g.BookID)
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).Updates(map[string]any{
			"status":        ContractTerminated,
			"terminated_at": now,
			"reviewed_by":   reviewerID,
			"reviewed_at":   now,
			"review_note":   note,
		}).Error; err != nil {
			return err
		}
		eventNote := "解约申请通过，合同终止"
		if note != "" {
			eventNote += "：" + note
		}
		if err := recordEvent(tx, contractID, reviewerID, SignerRolePlatform,
			EventTerminated, eventNote, bookIDsPayload(revokedBookIDs)); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	if approve {
		s.push(ctx, out.AuthorID, "解约已生效",
			"主合同已终止，名下作品授权同步撤销；如需重新签约请提交新的申请。")
	} else {
		s.push(ctx, out.AuthorID, "解约申请未通过", "审核说明："+note)
	}
	return &out, nil
}
