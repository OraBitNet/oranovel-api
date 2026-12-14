package signing

import "git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"

// 主合同状态流转表。表里没有的边就是非法迁移，服务层不直接改库。
//
//	待审核 --驳回--> 已驳回 --重新提交--> 待审核
//	待审核 --通过--> 待签署 --作者签署--> 待平台签署 --平台签署--> 生效
//	待签署 --驳回--> 已驳回
//	生效 --发起解约--> 解约中 --完成解约--> 已解约
//	解约中 --撤回--> 生效
//	生效 --到期--> 已到期
var contractTransitions = map[string][]string{
	ContractDraft:               {ContractPendingReview},
	ContractPendingReview:       {ContractRejected, ContractPendingSign},
	ContractRejected:            {ContractPendingReview},
	ContractPendingSign:         {ContractPendingPlatformSign, ContractRejected},
	ContractPendingPlatformSign: {ContractActive},
	ContractActive:              {ContractTerminating, ContractExpired},
	ContractTerminating:         {ContractTerminated, ContractActive},
	ContractTerminated:          nil,
	ContractExpired:             nil,
}

// 授权单状态流转：待审核 → 生效/撤销；生效 → 撤销/到期。
var grantTransitions = map[string][]string{
	GrantPending: {GrantActive, GrantRevoked},
	GrantActive:  {GrantRevoked, GrantExpired},
}

// CanTransitionContract 判断主合同状态迁移是否被允许。
func CanTransitionContract(from, to string) bool {
	for _, next := range contractTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// CanTransitionGrant 判断授权单状态迁移是否被允许。
func CanTransitionGrant(from, to string) bool {
	for _, next := range grantTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// TransitionContract 校验迁移合法，非法时返回统一的冲突错误。
//
// 只做校验，不触库：调用方在一个事务里先校验再更新，避免先写后判。
func TransitionContract(from, to string) error {
	if CanTransitionContract(from, to) {
		return nil
	}
	return httpx.Conflict("contract_invalid_transition",
		"合同状态不允许从「"+statusLabel(from)+"」变更为「"+statusLabel(to)+"」")
}

// TransitionGrant 是 TransitionContract 的授权单版本。
func TransitionGrant(from, to string) error {
	if CanTransitionGrant(from, to) {
		return nil
	}
	return httpx.Conflict("grant_invalid_transition",
		"授权状态不允许从「"+statusLabel(from)+"」变更为「"+statusLabel(to)+"」")
}

// statusLabel 把状态码翻成中文，用于可展示的错误文案。
//
// active / expired 是主合同与授权单共用的取值，只列一次即可同时覆盖两者。
func statusLabel(v string) string {
	switch v {
	case ContractActive:
		return "生效中"
	case ContractExpired:
		return "已到期"
	}
	switch v {
	case ContractDraft:
		return "草稿"
	case ContractPendingReview:
		return "待审核"
	case ContractRejected:
		return "已驳回"
	case ContractPendingSign:
		return "待作者签署"
	case ContractPendingPlatformSign:
		return "待平台签署"
	case ContractTerminating:
		return "解约中"
	case ContractTerminated:
		return "已解约"
	case GrantPending:
		return "待审核"
	case GrantRevoked:
		return "已撤销"
	}
	return v
}
