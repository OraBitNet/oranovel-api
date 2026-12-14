// Package tts 实现听书语音合成驱动。
//
// 默认路径是「OpenAI 兼容」：POST {base}/audio/speech，请求体 JSON、响应体音频
// 字节。OpenAI 官方、StepFun、多数中转与本地部署都是这个形状。
//
// 其余厂商的接口、鉴权与音色体系互不兼容，无法用一套字段拼出来，因此按
// 服务商各写一个适配器（Azure / ElevenLabs / MiniMax / 火山引擎），由 Config.Provider
// 分发。适配器只负责协议转换，业务侧仍只看到 contract.TTSDriver。
package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/refresh"
)

// 合成接口的上限：正文入口已按 20000 字截断，这里再兜一次响应体，
// 避免异常中转服务返回一个超大文件把内存打爆。
const (
	maxAudioBytes  = 64 << 20
	maxErrSnippet  = 512
	requestTimeout = 120 * time.Second
	// charsPerSecond 是中文 TTS 的经验语速（1 倍速），仅用于估算时长。
	charsPerSecond = 4.2
)

// contentTypes 把 response_format 映射成 Content-Type。
var contentTypes = map[string]string{
	"mp3":  "audio/mpeg",
	"opus": "audio/ogg",
	"aac":  "audio/aac",
	"flac": "audio/flac",
	"wav":  "audio/wav",
	"pcm":  "audio/pcm",
}

// provider 取值。除 openai_compatible 外，每个值对应一个独立适配器。
const (
	ProviderOpenAICompatible = "openai_compatible"
	ProviderAzure            = "azure"
	ProviderElevenLabs       = "elevenlabs"
	ProviderMiniMax          = "minimax"
	ProviderVolcano          = "volcano"
	ProviderMiMo             = "mimo"
)

// Config 是驱动配置（来自后台「全局&功能 → 听书合成」）。
//
// 各厂商字段带前缀且互不干扰：切换 provider 只是换一组字段生效，
// 已填的其他厂商参数不会被清空，方便来回对比。
type Config struct {
	Enabled  bool
	Provider string

	// OpenAI 兼容（含 StepFun、中转、本地）。
	// BaseURL 是接口根地址，形如 https://api.openai.com/v1（含版本段）。
	BaseURL string
	APIKey  string
	Model   string
	Voice   string

	// Speed 是基础语速倍数（0.25–4），会与请求里的千分比语速相乘。
	Speed  float64
	Format string
	// ChunkChars 是单次合成请求的字符上限；0 表示按服务商默认值自动选择。
	ChunkChars int

	// Azure 语音（微软）：区域决定接入点，音色用 ShortName。
	AzureRegion string
	AzureKey    string
	AzureVoice  string

	// ElevenLabs：音色 ID 是账号下的 voice_id，默认模型为多语种。
	ElevenLabsKey   string
	ElevenLabsModel string
	ElevenLabsVoice string

	// MiniMax 海螺：GroupId + API Key。
	MiniMaxBaseURL string
	MiniMaxGroupID string
	MiniMaxKey     string
	MiniMaxModel   string
	MiniMaxVoice   string

	// 火山引擎豆包：AppID + Access Token + 集群。
	VolcanoAppID   string
	VolcanoToken   string
	VolcanoCluster string
	VolcanoVoice   string

	// 小米 MiMo：走 chat completions，音频以 base64 返回。
	MiMoBaseURL string
	MiMoKey     string
	MiMoModel   string
	MiMoVoice   string
}

// normalize 补齐空值并夹住越界语速。
//
// 设置项是人工填的，一个空模型名或 0 语速就足以让整条链路 400，
// 因此默认值放在驱动里，而不是指望表单永远填对。
func (c Config) normalize() Config {
	c.Provider = c.providerKey()
	c.Format = strings.ToLower(strings.TrimSpace(c.Format))
	if _, ok := contentTypes[c.Format]; !ok {
		c.Format = "mp3"
	}
	if c.Speed <= 0 {
		c.Speed = 1
	}
	c.Speed = clampSpeed(c.Speed)
	if c.ChunkChars > 0 {
		if c.ChunkChars < minChunkChars {
			c.ChunkChars = minChunkChars
		}
		if c.ChunkChars > maxChunkChars {
			c.ChunkChars = maxChunkChars
		}
	}

	switch c.Provider {
	case ProviderAzure:
		c.AzureRegion = strings.TrimSpace(c.AzureRegion)
		c.AzureKey = strings.TrimSpace(c.AzureKey)
		c.AzureVoice = strings.TrimSpace(c.AzureVoice)
	case ProviderElevenLabs:
		c.ElevenLabsKey = strings.TrimSpace(c.ElevenLabsKey)
		c.ElevenLabsModel = strings.TrimSpace(c.ElevenLabsModel)
		if c.ElevenLabsModel == "" {
			c.ElevenLabsModel = "eleven_multilingual_v2"
		}
		c.ElevenLabsVoice = strings.TrimSpace(c.ElevenLabsVoice)
	case ProviderMiniMax:
		c.MiniMaxBaseURL = strings.TrimRight(strings.TrimSpace(c.MiniMaxBaseURL), "/")
		if c.MiniMaxBaseURL == "" {
			c.MiniMaxBaseURL = "https://api.minimax.chat"
		}
		c.MiniMaxGroupID = strings.TrimSpace(c.MiniMaxGroupID)
		c.MiniMaxKey = strings.TrimSpace(c.MiniMaxKey)
		c.MiniMaxModel = strings.TrimSpace(c.MiniMaxModel)
		if c.MiniMaxModel == "" {
			c.MiniMaxModel = "speech-01-turbo"
		}
		c.MiniMaxVoice = strings.TrimSpace(c.MiniMaxVoice)
		if c.MiniMaxVoice == "" {
			c.MiniMaxVoice = "male-qn-qingse"
		}
	case ProviderVolcano:
		c.VolcanoAppID = strings.TrimSpace(c.VolcanoAppID)
		c.VolcanoToken = strings.TrimSpace(c.VolcanoToken)
		c.VolcanoCluster = strings.TrimSpace(c.VolcanoCluster)
		if c.VolcanoCluster == "" {
			c.VolcanoCluster = "volcano_tts"
		}
		c.VolcanoVoice = strings.TrimSpace(c.VolcanoVoice)
		if c.VolcanoVoice == "" {
			c.VolcanoVoice = "zh_female_shuangkuaisisi_moon_bigtts"
		}
	case ProviderMiMo:
		c.MiMoBaseURL = strings.TrimRight(strings.TrimSpace(c.MiMoBaseURL), "/")
		if c.MiMoBaseURL == "" {
			c.MiMoBaseURL = "https://api.xiaomimimo.com/v1"
		}
		c.MiMoKey = strings.TrimSpace(c.MiMoKey)
		c.MiMoModel = strings.TrimSpace(c.MiMoModel)
		if c.MiMoModel == "" {
			c.MiMoModel = "mimo-v2.5-tts"
		}
		c.MiMoVoice = strings.TrimSpace(c.MiMoVoice)
		if c.MiMoVoice == "" {
			c.MiMoVoice = "冰糖"
		}
	default:
		c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
		c.APIKey = strings.TrimSpace(c.APIKey)
		if c.BaseURL == "" {
			c.BaseURL = "https://api.openai.com/v1"
		}
		if c.Model == "" {
			c.Model = "tts-1"
		}
		if c.Voice == "" {
			c.Voice = "alloy"
		}
	}
	return c
}

// providerKey 把空值或未知值收敛到 OpenAI 兼容，保证老配置照旧可用。
func (c Config) providerKey() string {
	switch p := strings.ToLower(strings.TrimSpace(c.Provider)); p {
	case ProviderAzure, ProviderElevenLabs, ProviderMiniMax, ProviderVolcano, ProviderMiMo:
		return p
	default:
		return ProviderOpenAICompatible
	}
}

func clampSpeed(v float64) float64 {
	if v < 0.25 {
		return 0.25
	}
	if v > 4 {
		return 4
	}
	return v
}

// ConfigFromValues 把后台表单或 settings JSON 的值解析成 Config。
//
// get 对缺失键返回 nil。JSON 解出来的数字是 float64、布尔是 bool，
// 表单有时又会把数字与布尔写成字符串，这里统一收口，避免两处解析漂移。
func ConfigFromValues(get func(key string) any) Config {
	text := func(key string) string { return strings.TrimSpace(valueString(get(key))) }
	out := Config{
		Enabled:  valueBool(get("enabled")),
		Provider: text("provider"),

		BaseURL: text("base_url"),
		APIKey:  text("api_key"),
		Model:   text("model"),
		Voice:   text("voice"),
		Format:  text("format"),

		// 留空或非法值都当 0，交给按服务商的默认上限。
		ChunkChars: valueInt(get("chunk_chars")),

		AzureRegion: text("azure_region"),
		AzureKey:    text("azure_key"),
		AzureVoice:  text("azure_voice"),

		ElevenLabsKey:   text("elevenlabs_key"),
		ElevenLabsModel: text("elevenlabs_model"),
		ElevenLabsVoice: text("elevenlabs_voice"),

		MiniMaxBaseURL: text("minimax_base_url"),
		MiniMaxGroupID: text("minimax_group_id"),
		MiniMaxKey:     text("minimax_key"),
		MiniMaxModel:   text("minimax_model"),
		MiniMaxVoice:   text("minimax_voice"),

		VolcanoAppID:   text("volcano_app_id"),
		VolcanoToken:   text("volcano_token"),
		VolcanoCluster: text("volcano_cluster"),
		VolcanoVoice:   text("volcano_voice"),

		MiMoBaseURL: text("mimo_base_url"),
		MiMoKey:     text("mimo_key"),
		MiMoModel:   text("mimo_model"),
		MiMoVoice:   text("mimo_voice"),
	}
	if v, err := strconv.ParseFloat(text("speed"), 64); err == nil {
		out.Speed = v
	}
	return out
}

func valueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	}
	return ""
}

func valueBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	}
	return false
}

// valueInt 把 JSON 数字或表单里的数字字符串转成整数；无法解析时返回 0。
func valueInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case float32:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

type driver struct {
	cfg    Config
	client *http.Client
}

// Open 按配置构造驱动。
//
// 返回 (nil, nil) 表示「未启用」：听书功能整体关闭，与「配置写错」区分开，
// 后者返回错误让后台把话说明白。与 storage.OpenPrivate 的约定一致。
//
// 返回的驱动外面包了一层分段器：不少服务商对单次文本有硬上限
// （StepFun 1000 字符、火山 v1 更短），长章节必须拆成多段再拼接音频。
func Open(cfg Config) (contract.TTSDriver, error) {
	cfg = cfg.normalize()
	if !cfg.Enabled {
		return nil, nil
	}
	drv, err := openDriver(cfg)
	if err != nil || drv == nil {
		return drv, err
	}
	return &chunkedDriver{inner: drv, limit: chunkLimit(cfg)}, nil
}

// openDriver 按服务商构造单次请求驱动。
func openDriver(cfg Config) (contract.TTSDriver, error) {
	client := &http.Client{Timeout: requestTimeout}

	switch cfg.Provider {
	case ProviderAzure:
		if cfg.AzureKey == "" {
			return nil, errors.New("Azure 语音 Key 为空")
		}
		if cfg.AzureRegion == "" {
			return nil, errors.New("Azure 区域为空（例如 eastasia）")
		}
		if cfg.AzureVoice == "" {
			return nil, errors.New("音色 ID 为空")
		}
		return &azureDriver{cfg: cfg, client: client}, nil
	case ProviderElevenLabs:
		if cfg.ElevenLabsKey == "" {
			return nil, errors.New("ElevenLabs API Key 为空")
		}
		if cfg.ElevenLabsVoice == "" {
			return nil, errors.New("音色 ID 为空，请在 ElevenLabs 控制台复制 voice_id")
		}
		return &elevenLabsDriver{cfg: cfg, client: client}, nil
	case ProviderMiniMax:
		if cfg.MiniMaxKey == "" {
			return nil, errors.New("MiniMax API Key 为空")
		}
		if cfg.MiniMaxGroupID == "" {
			return nil, errors.New("MiniMax GroupId 为空")
		}
		return &miniMaxDriver{cfg: cfg, client: client}, nil
	case ProviderVolcano:
		if cfg.VolcanoAppID == "" {
			return nil, errors.New("火山引擎 AppID 为空")
		}
		if cfg.VolcanoToken == "" {
			return nil, errors.New("火山引擎 Access Token 为空")
		}
		return &volcanoDriver{cfg: cfg, client: client}, nil
	case ProviderMiMo:
		if cfg.MiMoKey == "" {
			return nil, errors.New("MiMo API Key 为空")
		}
		u, err := url.Parse(cfg.MiMoBaseURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("服务地址无效: %q", cfg.MiMoBaseURL)
		}
		// 合成耗时与文本长度近似线性，用更长的超时单独构造客户端。
		return &mimoDriver{cfg: cfg, client: &http.Client{Timeout: mimoRequestTimeout}}, nil
	}

	if cfg.APIKey == "" {
		return nil, errors.New("API Key 为空")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("服务地址无效: %q", cfg.BaseURL)
	}
	return &driver{cfg: cfg, client: client}, nil
}

// ID 实现 contract.TTSDriver。
func (d *driver) ID() string { return "openai" }

// Synthesize 实现 contract.TTSDriver。
func (d *driver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}

	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.Voice
	}
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if _, ok := contentTypes[format]; !ok {
		format = d.cfg.Format
	}
	// 请求里的 Speed 是千分比（1000 = 原速），与设置里的基础语速相乘。
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}

	payload, err := json.Marshal(map[string]any{
		"model":           d.cfg.Model,
		"input":           text,
		"voice":           voice,
		"response_format": format,
		"speed":           speed,
	})
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.BaseURL+"/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("请求语音服务失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrSnippet))
		return contract.TTSResult{}, fmt.Errorf("语音服务返回 %d: %s",
			resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	audio, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes+1))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("读取合成音频失败: %w", err)
	}
	if len(audio) > maxAudioBytes {
		return contract.TTSResult{}, fmt.Errorf("合成音频超过 %d MB 上限", maxAudioBytes>>20)
	}
	if len(audio) == 0 {
		return contract.TTSResult{}, errors.New("语音服务返回空音频")
	}

	// 中转服务的 Content-Type 有时是 application/octet-stream，按格式兜底。
	contentType := contentTypes[format]
	if v := resp.Header.Get("Content-Type"); strings.HasPrefix(v, "audio/") {
		contentType = v
	}

	return contract.TTSResult{
		Audio:        audio,
		DurationSecs: estimateSeconds(text, speed),
		ContentType:  contentType,
	}, nil
}

// estimateSeconds 估算音频时长。
//
// 接口不返回时长，但播放器在元数据到位前要用它渲染进度条；
// 宁可用一个偏保守的估算，也不要显示 0:00。
func estimateSeconds(text string, speed float64) int {
	n := len([]rune(text))
	if n == 0 || speed <= 0 {
		return 0
	}
	secs := int(math.Round(float64(n) / charsPerSecond / speed))
	if secs < 1 {
		secs = 1
	}
	return secs
}

// Resolver 在设置变更后重建听书驱动。
//
// 配置由调用方按需读取，后台保存后 Reload 一次即可生效，不需要重启进程。
// 未启用时 Current 返回 nil，模块据此把整条听书链路降级为「未配置」。
//
// 「保存时 Reload」只覆盖处理该请求的进程：serve 与 worker 是两个独立进程，
// worker 不认识那次写入。因此读路径额外走 refresh.Policy 的 TTL 自愈，
// 详见该包说明。
type Resolver struct {
	mu     sync.RWMutex
	cfgFn  func() Config
	driver contract.TTSDriver
	policy *refresh.Policy
}

// resolverReloadTTL 是跨进程配置生效的最大延迟。
//
// 取 30 秒是因为代价只有一次设置读取（缓存未失效时命中进程内缓存），
// 而收益是运维改完配置不必记住重启 worker。
const resolverReloadTTL = 30 * time.Second

// NewResolver 构造解析器；cfgFn 每次返回当前期望配置。
func NewResolver(cfgFn func() Config) *Resolver {
	r := &Resolver{cfgFn: cfgFn}
	r.policy = refresh.New(resolverReloadTTL, r.rebuild)
	return r
}

// rebuild 按 cfgFn 的当前值重建并替换驱动；由 policy 串行调用。
//
// 构造失败时保留上一份可用驱动：一次笔误不该把已经在用的听书能力打挂，
// 同时把错误交回调用方，让后台知道新配置没生效。
func (r *Resolver) rebuild() error {
	if r.cfgFn == nil {
		return nil
	}
	drv, err := Open(r.cfgFn())
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.driver = drv
	r.mu.Unlock()
	return nil
}

// Reload 按当前配置强制重建驱动。
func (r *Resolver) Reload() error {
	if r == nil {
		return nil
	}
	return r.policy.Run()
}

// Current 返回当前驱动（未启用时为 nil）。
//
// 过期时先在读路径上自愈一次；失败不向调用方报错，沿用上一份驱动比让
// 听书整体不可用更好，配置错误的真实原因会由下一次合成请求暴露出来。
func (r *Resolver) Current() contract.TTSDriver {
	if r == nil {
		return nil
	}
	_ = r.policy.RunIfStale()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.driver
}
