package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	testcontainers "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startPostgres 启动一次性 PostgreSQL 容器并返回连上它的连接池。
//
// 无法启动容器时 Skip 而不是 Fatal：本地没装 Docker 的开发者仍应能跑其余用例。
// 但跳过信息里必须写明「未验证」——之前的版本只写「无法启动容器」，跳过与
// 通过长得太像，导致迁移语义长期处于「看起来绿了、其实一次没跑」的状态。
//
// Windows 上 Docker Desktop 的端点常常不在 DOCKER_HOST 里，testcontainers
// 的自动探测会逐条策略失败，最终把 rootless 那条 Windows 错误一起抛出来，
// 看起来像「Windows 不支持」。实测显式指定端点即可：
//
//	DOCKER_HOST=npipe:////./pipe/dockerDesktopLinuxEngine go test ./migrations/
func startPostgres(t *testing.T) *sql.DB {
	t.Helper()

	ctx := context.Background()
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER": "jio", "POSTGRES_PASSWORD": "jio", "POSTGRES_DB": "jio_test",
			},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Skipf("跳过（迁移语义未验证）：无法启动 PostgreSQL 容器: %v", err)
	}
	t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432")
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("pgx", "postgres://jio:jio@"+host+":"+port.Port()+"/jio_test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return db
}

// wantSQLState 断言 err 是带指定 SQLSTATE 的 PostgreSQL 错误。
//
// 只断言「报错了」是不够的：唯一索引冲突、外键冲突、CHECK 冲突都会让语句失败，
// 但如果约束写错，往往仍然会以另一种错误码失败，用例照样绿。
func wantSQLState(t *testing.T, err error, want string) {
	t.Helper()

	if err == nil {
		t.Fatalf("期望 SQLSTATE %s 的约束错误，实际语句执行成功", want)
	}
	code := sqlState(err)
	if code != want {
		t.Fatalf("期望 SQLSTATE %s，实际 %s：%v", want, code, err)
	}
}

// sqlState 取出 PostgreSQL 错误的 SQLSTATE，取不到时返回空串。
func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()

	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("执行失败: %v\nSQL: %s", err, query)
	}
}
