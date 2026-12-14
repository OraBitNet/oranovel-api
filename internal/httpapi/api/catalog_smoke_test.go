package api

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/database"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/migrations"
)

// TestCatalogAgainstMigratedDB 是对真实 PostgreSQL 的冒烟测试：
// 迁移基线 -> 目录接口 -> 校验信封与关键字段。
//
// 需要 ORANOVEL_TEST_DSN 指向一个可写的空库，未设置时跳过，因此
// `go test ./...` 在无数据库的环境里仍然通过。
func TestCatalogAgainstMigratedDB(t *testing.T) {
	dsn := os.Getenv("ORANOVEL_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 ORANOVEL_TEST_DSN，跳过真实库冒烟")
	}
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	db, err := database.Open(database.Config{DSN: dsn, MaxOpenConns: 5, MaxIdleConns: 2, ConnectTimeout: 0}, log)
	if err != nil {
		t.Fatalf("连接数据库失败: %v", err)
	}
	defer db.Close()
	if _, err := migrations.Up(ctx, db.SQL, log); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	novelSvc := novel.NewService(novel.Options{DB: db.Gorm, Log: log})
	apiDeps := &Deps{
		Config: &config.Config{Version: "test", CORS: config.CORSConfig{}},
		Log:    log, DB: db.Gorm,
		Redis:         redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 1}),
		Novel:         novelSvc,
		Engagement:    engagement.NewService(engagement.Options{DB: db.Gorm, Log: log}),
		NovelTaxonomy: novel.NewTaxonomy(db.Gorm),
		Leaderboard:   leaderboard.NewService(leaderboard.Options{DB: db.Gorm, Log: log}),
		Forum:         forum.NewService(forum.Options{DB: db.Gorm, Log: log}),
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.CORS(config.CORSConfig{AllowedOrigins: []string{"http://localhost:3000"}, AllowCredentials: true}))
	g := r.Group("/api/v1/user", middleware.OptionalSession(db.Gorm))
	g.GET("/home", apiDeps.CatalogHome)
	g.GET("/novels", apiDeps.CatalogNovels)
	g.GET("/novels/:id", apiDeps.CatalogNovelDetail)
	g.GET("/categories", apiDeps.CatalogCategories)
	g.GET("/tags", apiDeps.CatalogTags)
	g.GET("/search", apiDeps.CatalogSearch)
	g.GET("/lists", apiDeps.CatalogLists)
	g.GET("/forum", apiDeps.CatalogForumIndex)

	for _, path := range []string{
		"/api/v1/user/home",
		"/api/v1/user/novels",
		"/api/v1/user/categories",
		"/api/v1/user/tags",
		"/api/v1/user/search?q=x",
		"/api/v1/user/lists",
		"/api/v1/user/forum",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Origin", "http://localhost:3000")
		r.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s -> %d: %s", path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct[:16] != "application/json" {
			t.Fatalf("%s 非 JSON: %s", path, ct)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") == "" {
			t.Fatalf("%s 缺少 CORS 头", path)
		}
		if !contains(rec.Body.String(), `"success":true`) {
			t.Fatalf("%s 信封无 success: %s", path, rec.Body.String())
		}
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
