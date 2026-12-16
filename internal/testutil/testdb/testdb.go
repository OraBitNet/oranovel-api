// Package testdb 提供带迁移的真实 PostgreSQL 测试库。
//
// 不挂 build tag：阶段 9 的预算熔断并发测试必须能在
// `go test -race ./internal/campaign/...` 的原生命令下真实执行。
// 容器只在被调用时才启动，且探测不到 Docker 时会 t.Skip，因此对
// 既有测试无害（现有调用方全部自带 //go:build integration）。
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"git.orabit.net/orabit/oranovel-api/migrations"
)

var (
	once      sync.Once
	sharedDSN string
	startErr  error
)

// Start 启动（或复用）一个 PostgreSQL 16 容器，执行全部迁移后返回 GORM 句柄。
// TEST_DATABASE_URL 存在时直接使用外部库，方便 CI 复用 compose 里的 PG。
func Start(t *testing.T) *gorm.DB {
	t.Helper()
	db := connect(t)
	reset(t, db)
	return db
}

// SQL 返回底层 *sql.DB。
func SQL(t *testing.T, db *gorm.DB) *sql.DB {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("获取 sql.DB 失败: %v", err)
	}
	return sqlDB
}

func connect(t *testing.T) *gorm.DB {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		once.Do(func() { sharedDSN, startErr = bootContainer(ctx) })
		if startErr != nil {
			t.Skipf("无法启动 PostgreSQL 容器: %v", startErr)
		}
		dsn = sharedDSN
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger:  gormlogger.Default.LogMode(gormlogger.Silent),
		NowFunc: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	if _, err := migrations.Up(ctx, SQL(t, gdb), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}
	return gdb
}

func bootContainer(ctx context.Context) (string, error) {
	req := testcontainers.ContainerRequest{
		Image:        "postgres:16-alpine",
		ExposedPorts: []string{"5432/tcp"},
		Env: map[string]string{
			"POSTGRES_USER":     "jio",
			"POSTGRES_PASSWORD": "jio",
			"POSTGRES_DB":       "jio_test",
		},
		WaitingFor: wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(90 * time.Second),
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		return "", err
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		return "", err
	}
	port, err := ctr.MappedPort(ctx, "5432")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("postgres://jio:jio@%s:%s/jio_test?sslmode=disable", host, port.Port()), nil
}

// 每个测试前清空业务表，保证用例之间互不影响；迁移表保留。
var truncateTables = []string{
	"ledger_entries", "financial_flows", "ledger_transactions", "ledger_accounts",
	"idempotency_keys", "wallet_escrows",
	"commission_debts", "audit_logs", "sessions", "api_tokens", "user_roles",
	"role_permissions", "permissions", "roles", "user_profiles", "users",
	"settings", "modules", "installs",
	// V3 论坛与等级勋章。
	"forum_reply_likes", "forum_replies",
	"forum_topic_entitlements", "forum_topic_subscriptions",
	"forum_topic_votes", "forum_topic_favorites", "forum_topic_ballots",
	"forum_topic_tags", "forum_tags", "forum_topics",
	"forum_moderator_applications", "forum_plate_entitlements", "forum_plate_follows",
	"forum_plate_moderators", "forum_plates", "forum_categories",
	"user_badges", "badges", "user_exp_events", "user_levels",
	"user_restrictions", "notifications",
	// 当前安装基线：按依赖反序，子表在前。
	"user_campaign_checkins", "campaign_event_ledger", "user_campaign_progress",
	"user_campaign_claims", "novel_contest_entries", "campaigns",
	"curated_list_items", "curated_list_likes", "user_curated_lists", "user_bookmarks", "user_histories",
	"platform_leaderboards", "user_taste_profiles", "content_recommend_pools",
	"moderation_tasks", "moderation_words",
	"media_full_buyouts", "media_episode_purchases",
	"novel_reviews", "novel_urge_contributions", "novel_urge_stakes", "novel_circles",
	"novel_paragraph_comment_likes", "novel_paragraph_stats", "novel_paragraph_comments",
	"novel_chapter_reads", "novel_bookshelves",
	"novel_chapters", "novel_volumes", "novel_books",
	"content_tag_relations", "content_tags", "content_categories",
	"service_instances", "user_bonus_coin_lots",
}

func reset(t *testing.T, db *gorm.DB) {
	t.Helper()
	stmt := "TRUNCATE TABLE " + strings.Join(truncateTables, ", ") + " RESTART IDENTITY CASCADE"
	if err := db.Exec(stmt).Error; err != nil {
		t.Fatalf("清空测试数据失败: %v", err)
	}
}
