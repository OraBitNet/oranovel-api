package lifecycle

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// noopProvisioner 是默认履约器：不产生任何外部副作用。
//
// 默认安装没有接入外部 SaaS/会员系统时，生命周期状态机仍然可用——
// 状态流转、续费扣款、巡检都照常工作，只是不会同步到外部系统。
type noopProvisioner struct{}

func (n *noopProvisioner) ID() string { return ProvisionerInternal }

func (n *noopProvisioner) Provision(context.Context, contract.ProvisionRequest) (contract.ProvisionResult, error) {
	return contract.ProvisionResult{}, nil
}

func (n *noopProvisioner) Renew(context.Context, int64, time.Time) error { return nil }

func (n *noopProvisioner) Suspend(context.Context, int64, string) error { return nil }

func (n *noopProvisioner) Resume(context.Context, int64) error { return nil }

func (n *noopProvisioner) Terminate(context.Context, int64, string) error { return nil }
