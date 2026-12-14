package extension

import (
	"context"
	"errors"
	"io"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
)

// signedURLSigner 是可选能力：S3 驱动提供 Presign。
type signedURLSigner interface {
	Presign(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// storageAdapter 把既有 storage.Driver 包装成 contract.StorageDriver。
//
// 之所以不直接改 internal/storage：下载模块、服务交易模块与支付装配都在用
// 原接口，包一层能新增 GetSignedURL 而不触碰既有调用方。
type storageAdapter struct {
	id  string
	drv storage.Driver
}

// NewStorageAdapter 构造适配器。id 用于注册表与日志区分（local / s3）。
func NewStorageAdapter(id string, drv storage.Driver) contract.StorageDriver {
	if id == "" && drv != nil {
		id = drv.Name()
	}
	return &storageAdapter{id: id, drv: drv}
}

// ID 实现 contract.StorageDriver。
func (a *storageAdapter) ID() string { return a.id }

// Put 实现 contract.StorageDriver。
func (a *storageAdapter) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	return a.drv.Put(ctx, key, r, size, contentType)
}

// Open 实现 contract.StorageDriver。
func (a *storageAdapter) Open(ctx context.Context, key string) (io.ReadCloser, contract.ObjectInfo, error) {
	rc, info, err := a.drv.Open(ctx, key)
	if err != nil {
		return nil, contract.ObjectInfo{}, err
	}
	return rc, contract.ObjectInfo{
		Size:        info.Size,
		ContentType: info.ContentType,
		ModTime:     info.ModTime,
	}, nil
}

// Delete 实现 contract.StorageDriver。
func (a *storageAdapter) Delete(ctx context.Context, key string) error {
	return a.drv.Delete(ctx, key)
}

// Exists 实现 contract.StorageDriver。
func (a *storageAdapter) Exists(ctx context.Context, key string) bool {
	return a.drv.Exists(ctx, key)
}

// GetSignedURL 实现 contract.StorageDriver。
// 支持预签名的驱动（S3/OSS/COS）直接下发短时直链；本地驱动返回
// contract.ErrSignedURLUnsupported，调用方应回落到受控令牌下载。
func (a *storageAdapter) GetSignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if signer, ok := a.drv.(signedURLSigner); ok {
		return signer.Presign(ctx, key, ttl)
	}
	return "", contract.ErrSignedURLUnsupported
}

// IsSignedURLUnsupported 便于调用方做 errors.Is 判断。
func IsSignedURLUnsupported(err error) bool {
	return errors.Is(err, contract.ErrSignedURLUnsupported)
}
