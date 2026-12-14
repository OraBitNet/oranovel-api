package ops

// round2 保留两位小数，避免把浮点噪声带进监控面板。
func round2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}
