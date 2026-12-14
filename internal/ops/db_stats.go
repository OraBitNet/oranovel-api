package ops

import (
	"database/sql"
	"sync"
	"sync/atomic"
)

// QueryStat 是按表聚合的数据库查询统计。
type QueryStat struct {
	Table      string  `json:"table"`
	Count      int64   `json:"count"`
	ErrorCount int64   `json:"error_count"`
	AvgMS      float64 `json:"avg_ms"`
	MaxMS      float64 `json:"max_ms"`
}

type queryBucket struct {
	count   atomic.Int64
	errors  atomic.Int64
	totalUS atomic.Int64
	maxUS   atomic.Int64
}

// DBStats 采集 GORM 查询耗时与连接池统计。
//
// 实现 database.QueryObserver：只接收「表名 + 耗时 + 是否失败」，
// 绝不接收 SQL 文本或参数，因此不会被误用于记录敏感值。
type DBStats struct {
	db      *sql.DB
	mu      sync.RWMutex
	buckets map[string]*queryBucket

	// 慢查询阈值（微秒），超过即计数（用于「慢查询」卡片）。
	slowThresholdUS int64
	slowCount       atomic.Int64
	totalCount      atomic.Int64
	errorCount      atomic.Int64
}

// NewDBStats 构造数据库统计器。db 可为 nil（未安装模式）。
func NewDBStats(db *sql.DB) *DBStats {
	return &DBStats{
		db:              db,
		buckets:         map[string]*queryBucket{},
		slowThresholdUS: 200_000, // 200ms
	}
}

// SetDB 在连接池建立后补挂句柄。
//
// 存在的理由：观察者必须在 database.Open 之前构造（否则拿不到 Open 期间的
// 查询），而 *sql.DB 只有 Open 返回后才有。
func (s *DBStats) SetDB(db *sql.DB) {
	if s == nil {
		return
	}
	s.db = db
}

// ObserveQuery 实现 database.QueryObserver。
func (s *DBStats) ObserveQuery(table string, durationUS int64, failed bool) {
	if s == nil {
		return
	}
	if table == "" {
		table = "unknown"
	}
	s.totalCount.Add(1)
	if failed {
		s.errorCount.Add(1)
	}
	if durationUS >= s.slowThresholdUS {
		s.slowCount.Add(1)
	}

	s.mu.RLock()
	b, ok := s.buckets[table]
	s.mu.RUnlock()
	if !ok {
		s.mu.Lock()
		b, ok = s.buckets[table]
		if !ok {
			b = &queryBucket{}
			s.buckets[table] = b
		}
		s.mu.Unlock()
	}
	b.count.Add(1)
	if failed {
		b.errors.Add(1)
	}
	b.totalUS.Add(durationUS)
	for {
		cur := b.maxUS.Load()
		if durationUS <= cur || b.maxUS.CompareAndSwap(cur, durationUS) {
			break
		}
	}
}

// ConnectionStats 是连接池快照。
type ConnectionStats struct {
	Available      bool    `json:"available"`
	Reason         string  `json:"reason,omitempty"`
	Open           int     `json:"open"`
	InUse          int     `json:"in_use"`
	Idle           int     `json:"idle"`
	MaxOpen        int     `json:"max_open"`
	WaitCount      int64   `json:"wait_count"`
	WaitDurationMS float64 `json:"wait_duration_ms"`
	UtilizationPct float64 `json:"utilization_pct"`
}

// Connections 返回连接池统计。
func (s *DBStats) Connections() ConnectionStats {
	if s == nil || s.db == nil {
		return ConnectionStats{Available: false, Reason: "数据库未连接"}
	}
	st := s.db.Stats()
	out := ConnectionStats{
		Available:      true,
		Open:           st.OpenConnections,
		InUse:          st.InUse,
		Idle:           st.Idle,
		MaxOpen:        st.MaxOpenConnections,
		WaitCount:      st.WaitCount,
		WaitDurationMS: float64(st.WaitDuration.Microseconds()) / 1000.0,
	}
	if out.MaxOpen > 0 {
		out.UtilizationPct = float64(out.InUse) / float64(out.MaxOpen) * 100
	}
	return out
}

// QuerySnapshot 是查询统计的对外快照。
type QuerySnapshot struct {
	Total           int64       `json:"total"`
	Errors          int64       `json:"errors"`
	Slow            int64       `json:"slow"`
	SlowThresholdMS float64     `json:"slow_threshold_ms"`
	Tables          []QueryStat `json:"tables"`
}

// Queries 返回按表聚合的查询统计（按次数倒序）。
func (s *DBStats) Queries() QuerySnapshot {
	if s == nil {
		return QuerySnapshot{}
	}
	s.mu.RLock()
	names := make([]string, 0, len(s.buckets))
	buckets := make([]*queryBucket, 0, len(s.buckets))
	for k, b := range s.buckets {
		names = append(names, k)
		buckets = append(buckets, b)
	}
	s.mu.RUnlock()

	out := QuerySnapshot{
		Total:           s.totalCount.Load(),
		Errors:          s.errorCount.Load(),
		Slow:            s.slowCount.Load(),
		SlowThresholdMS: float64(s.slowThresholdUS) / 1000.0,
		Tables:          make([]QueryStat, 0, len(buckets)),
	}
	for i, b := range buckets {
		n := b.count.Load()
		var avg float64
		if n > 0 {
			avg = float64(b.totalUS.Load()) / float64(n) / 1000.0
		}
		out.Tables = append(out.Tables, QueryStat{
			Table:      names[i],
			Count:      n,
			ErrorCount: b.errors.Load(),
			AvgMS:      round2(avg),
			MaxMS:      round2(float64(b.maxUS.Load()) / 1000.0),
		})
	}
	for i := 1; i < len(out.Tables); i++ {
		for j := i; j > 0 && out.Tables[j].Count > out.Tables[j-1].Count; j-- {
			out.Tables[j], out.Tables[j-1] = out.Tables[j-1], out.Tables[j]
		}
	}
	return out
}

// Reset 清空查询统计（不影响连接池）。
func (s *DBStats) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.buckets = map[string]*queryBucket{}
	s.mu.Unlock()
	s.totalCount.Store(0)
	s.errorCount.Store(0)
	s.slowCount.Store(0)
}
