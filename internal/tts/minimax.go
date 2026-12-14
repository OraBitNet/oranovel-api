package tts

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

type miniMaxDriver struct {
	cfg    Config
	client *http.Client
}

func (d *miniMaxDriver) ID() string { return ProviderMiniMax }

// Synthesize 调 MiniMax T2A v2 接口。
//
// MiniMax 的错误藏在 HTTP 200 的 base_resp.status_code 里，且音频是十六进制
// 字符串而不是二进制，这两点都必须在这里收口，否则上层只会看到「空音频」。
func (d *miniMaxDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.MiniMaxVoice
	}
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}
	speed = clampMiniMaxSpeed(speed)

	payload, err := json.Marshal(map[string]any{
		"model":  d.cfg.MiniMaxModel,
		"text":   text,
		"stream": false,
		"voice_setting": map[string]any{
			"voice_id": voice,
			"speed":    speed,
			"vol":      1,
			"pitch":    0,
		},
		"audio_setting": map[string]any{
			"sample_rate": 32000,
			"bitrate":     128000,
			"format":      "mp3",
			"channel":     1,
		},
	})
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}

	endpoint := d.cfg.MiniMaxBaseURL + "/v1/t2a_v2?GroupId=" + url.QueryEscape(d.cfg.MiniMaxGroupID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.MiniMaxKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("请求语音服务失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes*2+1))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("读取合成结果失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return contract.TTSResult{}, fmt.Errorf("语音服务返回 %d: %s",
			resp.StatusCode, clipSnippet(raw))
	}

	var result struct {
		Data struct {
			Audio string `json:"audio"`
		} `json:"data"`
		ExtraInfo struct {
			AudioLength int `json:"audio_length"`
		} `json:"extra_info"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return contract.TTSResult{}, fmt.Errorf("解析合成结果失败: %w", err)
	}
	if result.BaseResp.StatusCode != 0 {
		return contract.TTSResult{}, fmt.Errorf("MiniMax 返回 %d: %s",
			result.BaseResp.StatusCode, strings.TrimSpace(result.BaseResp.StatusMsg))
	}

	audio, err := hex.DecodeString(strings.TrimSpace(result.Data.Audio))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("解析 MiniMax 音频失败: %w", err)
	}
	if len(audio) == 0 {
		return contract.TTSResult{}, errors.New("语音服务返回空音频")
	}
	out := audioResult(audio, text, speed)
	if secs := secondsFromMillis(result.ExtraInfo.AudioLength); secs > 0 {
		out.DurationSecs = secs
	}
	return out, nil
}

func clampMiniMaxSpeed(v float64) float64 {
	if v < 0.5 {
		return 0.5
	}
	if v > 2 {
		return 2
	}
	return v
}

// miniMaxVoices 是 MiniMax 文档里的常用系统音色。
//
// MiniMax 没有面向普通调用的公开音色接口，账号自建音色只能在控制台查看，
// 因此这里枚举官方系统音色作为选择起点；不在列表里的填 ID 即可。
var miniMaxVoices = []VoiceDetail{
	{ID: "male-qn-qingse", Name: "青涩青年音色", Description: "普通话男声", Scene: "通用 / 有声书"},
	{ID: "male-qn-jingying", Name: "精英青年音色", Description: "普通话男声", Scene: "通用 / 讲解"},
	{ID: "male-qn-badao", Name: "霸道青年音色", Description: "普通话男声", Scene: "小说 / 对话"},
	{ID: "male-qn-daxuesheng", Name: "青年大学生音色", Description: "普通话男声", Scene: "校园 / 日常"},
	{ID: "female-shaonv", Name: "少女音色", Description: "普通话女声", Scene: "小说 / 日常"},
	{ID: "female-yujie", Name: "御姐音色", Description: "普通话女声", Scene: "小说 / 对话"},
	{ID: "female-chengshu", Name: "成熟女性音色", Description: "普通话女声", Scene: "通用 / 讲解"},
	{ID: "female-tianmei", Name: "甜美女性音色", Description: "普通话女声", Scene: "故事 / 儿童"},
	{ID: "presenter_male", Name: "男性主持人", Description: "普通话男声", Scene: "播音 / 旁白"},
	{ID: "presenter_female", Name: "女性主持人", Description: "普通话女声", Scene: "播音 / 旁白"},
	{ID: "audiobook_male_1", Name: "男性有声书 1", Description: "普通话男声", Scene: "有声书"},
	{ID: "audiobook_female_1", Name: "女性有声书 1", Description: "普通话女声", Scene: "有声书"},
}
