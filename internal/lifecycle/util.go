package lifecycle

import (
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// jsonMarshal 是 encoding/json.Marshal 的薄封装，集中处理错误。
func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// isUniqueViolation 识别 PostgreSQL 唯一约束冲突（23505）。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}
