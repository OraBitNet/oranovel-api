package ops

import (
	"database/sql"
	"os"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

// sqlDBOf 从 GORM 句柄取出底层连接池；失败返回 nil（DBStats 降级）。
func sqlDBOf(db *gorm.DB) *sql.DB {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil
	}
	return sqlDB
}

// hostname 读取主机名。
func hostname() (string, error) { return os.Hostname() }

// processID 返回当前进程 id。
func processID() int { return os.Getpid() }

// versionOf 读取构建版本；配置缺失时返回空串。
func versionOf(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Version
}
