package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Config 描述 S3 兼容存储（AWS S3 / 阿里云 OSS / 腾讯云 COS / MinIO）。
type S3Config struct {
	Endpoint       string
	Bucket         string
	Region         string
	AccessKey      string
	SecretKey      string
	ForcePathStyle bool
}

// S3Driver 基于 S3 兼容接口的存储驱动。
// 私有对象通过短时预签名 URL 分发；公开对象可直接走 CDN/桶策略。
type S3Driver struct {
	client *s3.Client
	bucket string
}

// NewS3 构造 S3 驱动。
func NewS3(ctx context.Context, cfg S3Config) (*S3Driver, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("S3 bucket 未配置")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")),
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.ForcePathStyle
	})
	return &S3Driver{client: client, bucket: cfg.Bucket}, nil
}

// Name 实现 Driver。
func (d *S3Driver) Name() string { return "s3" }

// Put 实现 Driver。
func (d *S3Driver) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	in := &s3.PutObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(key),
		Body:   r,
	}
	if size > 0 {
		in.ContentLength = aws.Int64(size)
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	_, err := d.client.PutObject(ctx, in)
	return err
}

// Open 实现 Driver。
func (d *S3Driver) Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	out, err := d.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var nsk *types.NoSuchKey
		if ok := errorAs(err, &nsk); ok {
			return nil, ObjectInfo{}, ErrNotFound
		}
		if strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "StatusCode: 404") {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	info := ObjectInfo{}
	if out.ContentLength != nil {
		info.Size = *out.ContentLength
	}
	if out.ContentType != nil {
		info.ContentType = *out.ContentType
	}
	if out.LastModified != nil {
		info.ModTime = *out.LastModified
	}
	return out.Body, info, nil
}

// Delete 实现 Driver。
func (d *S3Driver) Delete(ctx context.Context, key string) error {
	_, err := d.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(key),
	})
	return err
}

// Exists 实现 Driver。
func (d *S3Driver) Exists(ctx context.Context, key string) bool {
	_, err := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(key),
	})
	return err == nil
}

// Presign 生成短时 GET 预签名 URL。
func (d *S3Driver) Presign(ctx context.Context, key string, ttl time.Duration) (string, error) {
	pre := s3.NewPresignClient(d.client)
	out, err := pre.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(key),
	}, func(o *s3.PresignOptions) {
		o.Expires = ttl
	})
	if err != nil {
		return "", err
	}
	return out.URL, nil
}

// errorAs 是 errors.As 的薄封装，避免与局部变量名冲突。
func errorAs(err error, target any) bool { return errors.As(err, target) }

// Probe 实现 Prober：HeadBucket 同时验证端点可达、凭据有效与桶存在。
//
// 不写对象：私有桶可能只授予读写对象、不含列表权限，HeadBucket 是权限要求
// 最低且能覆盖三件事的探测。
func (d *S3Driver) Probe(ctx context.Context) error {
	_, err := d.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(d.bucket)})
	if err != nil {
		return fmt.Errorf("S3 桶 %s 不可用: %w", d.bucket, err)
	}
	return nil
}
