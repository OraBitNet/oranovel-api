package ops

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"
)

// ErrExportTooLarge 表示导出范围超过限制。
var ErrExportTooLarge = errors.New("导出范围超过限制")

// ExportLimits 是导出硬上限。
type ExportLimits struct {
	MaxDays int
	MaxRows int
}

// Exporter 流式导出日志为 CSV。
type Exporter struct {
	q      *LogQuerier
	limits ExportLimits
}

// NewExporter 构造导出器。
func NewExporter(q *LogQuerier, limits ExportLimits) *Exporter {
	if limits.MaxDays <= 0 {
		limits.MaxDays = 7
	}
	if limits.MaxRows <= 0 {
		limits.MaxRows = 20000
	}
	return &Exporter{q: q, limits: limits}
}

// csvHeader 是导出列。
var csvHeader = []string{
	"time", "category", "severity", "actor_id", "action",
	"target_type", "target_id", "request_id", "result", "summary", "metadata",
}

// Validate 校验过滤条件是否在导出限制内。返回建议后的过滤条件。
func (e *Exporter) Validate(f LogFilter) (LogFilter, error) {
	if e == nil {
		return f, ErrExportTooLarge
	}
	now := time.Now()
	if f.To.IsZero() {
		f.To = now
	}
	if f.From.IsZero() {
		f.From = f.To.Add(-24 * time.Hour)
	}
	if f.To.Sub(f.From) > time.Duration(e.limits.MaxDays)*24*time.Hour {
		return f, ErrExportTooLarge
	}
	return f, nil
}

// Export 把查询结果写入 w。逐页读取，内存占用与总行数无关。
func (e *Exporter) Export(ctx context.Context, w io.Writer, f LogFilter) (int, error) {
	if e == nil || e.q == nil {
		return 0, errors.New("导出器未初始化")
	}
	f, err := e.Validate(f)
	if err != nil {
		return 0, err
	}

	cw := csv.NewWriter(w)
	defer cw.Flush()
	if err := cw.Write(csvHeader); err != nil {
		return 0, err
	}

	total := 0
	page := 1
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		f.Page = page
		f.PageSize = 100
		res, err := e.q.Query(ctx, f)
		if err != nil {
			return total, err
		}
		for _, item := range res.Items {
			if total >= e.limits.MaxRows {
				return total, ErrExportTooLarge
			}
			if err := cw.Write(itemRow(item)); err != nil {
				return total, err
			}
			total++
		}
		if len(res.Items) < f.PageSize || int64(page*f.PageSize) >= res.Total {
			break
		}
		page++
	}
	cw.Flush()
	return total, cw.Error()
}

func itemRow(it LogItem) []string {
	meta := ""
	if len(it.Metadata) > 0 {
		if b, err := json.Marshal(it.Metadata); err == nil {
			meta = string(b)
		}
	}
	actor := ""
	if it.ActorID != 0 {
		actor = strconv.FormatInt(it.ActorID, 10)
	}
	return []string{
		it.Time.UTC().Format(time.RFC3339),
		it.Category,
		it.Severity,
		actor,
		it.Action,
		it.TargetType,
		it.TargetID,
		it.RequestID,
		it.Result,
		it.Summary,
		meta,
	}
}
