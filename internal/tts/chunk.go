package tts

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// 各服务商单次请求的文本上限（按字符数，取比官方限制更小的保守值）。
//
// 超限时服务商通常直接 400，整章合成失败；这里统一分段，调用方不需要
// 关心是哪家的限制。上限之外还有自适应降级兜底：实际限制比配置更小时
// （例如按 UTF-8 字节计数），会自动减半重切，而不是让整章失败。
const (
	openAIChunkRunes  = 4000 // OpenAI tts 上限 4096 字符
	stepFunChunkRunes = 900  // StepFun 限制 1000 字符，留一成余量
	azureChunkRunes   = 4000 // SSML 上限远大于此，留足余量
	elevenChunkRunes  = 4000 // 多语种模型上限 5000 字符
	miniMaxChunkRunes = 4000 // 单次上限 10000 字符
	volcanoChunkRunes = 300  // v1 接口按字节限长，中文约 340 字
	// 300 是实测得出的：MiMo 的耗时与长度近似线性（300 字约 17 秒、
	// 600 字约 38 秒、1500 字要 113 秒且响应近百兆），压小才能兼顾超时与内存。
	mimoChunkRunes = 300
)

const (
	// chunkMinRunes 是自适应降级的下限：再小就会把句子切碎且请求数暴涨。
	chunkMinRunes = 100
	// chunkRetryDelay 是瞬时错误（网络、5xx、429）重试前的间隔。
	chunkRetryDelay = 800 * time.Millisecond
	// 后台可配置的单次合成上限范围。
	minChunkChars = 50
	maxChunkChars = 20000
)

// inputLimitPattern 从服务商的超限报错里提取推荐上限。
// 例如 StepFun：characters less than 1000 and greater than 0。
var inputLimitPattern = regexp.MustCompile(`(?i)(?:less than|maximum|max\b|up to|不超过|最多)[^0-9]{0,20}(\d{2,6})`)

// chunkedDriver 在单次请求驱动外按上限切分长文本。
//
// 返回的音频是各段 MP3 的拼接：章节合成固定 mp3，浏览器与常见播放器都能
// 连续解码；每段开头的 ID3 标签会被去掉，避免播放器在段边界停住。
type chunkedDriver struct {
	inner contract.TTSDriver
	limit int
}

func (d *chunkedDriver) ID() string { return d.inner.ID() }

func (d *chunkedDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	limit := d.limit
	if limit <= 0 {
		limit = openAIChunkRunes
	}
	chunks := splitText(text, limit)
	if len(chunks) == 0 {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}

	var audio []byte
	totalSecs := 0
	contentType := "audio/mpeg"
	for i := 0; i < len(chunks); i++ {
		chunk := chunks[i]
		// 上限刚被降过：后面按旧上限切出来的段也要重切，否则它们仍会超限。
		if len([]rune(chunk)) > limit {
			pieces := splitText(chunk, limit)
			rest := make([]string, 0, len(pieces)+len(chunks)-i-1)
			rest = append(rest, pieces...)
			rest = append(rest, chunks[i+1:]...)
			chunks = append(chunks[:i], rest...)
			i--
			continue
		}
		res, err := d.synthesizeWithRetry(ctx, in, chunk)
		if err != nil {
			// 服务商实际上限可能比配置小（例如按字节而非字符计数）：
			// 上限减半后只重切当前段，后续段沿用新上限，避免整章失败。
			if isInputTooLong(err) && limit > chunkMinRunes {
				next := limit / 2
				// 服务商有时会在报错里给出真实上限（例如 less than 1000）：
				// 优先按它取九成，比盲目减半更接近可用值。
				if hint := inputLimitFromError(err); hint > 0 {
					if h := hint * 9 / 10; h < next {
						next = h
					}
				}
				if next < chunkMinRunes {
					next = chunkMinRunes
				}
				if next < limit {
					limit = next
					pieces := splitText(chunk, limit)
					rest := make([]string, 0, len(pieces)+len(chunks)-i-1)
					rest = append(rest, pieces...)
					rest = append(rest, chunks[i+1:]...)
					chunks = append(chunks[:i], rest...)
					i--
					continue
				}
			}
			return contract.TTSResult{}, fmt.Errorf("第 %d/%d 段合成失败: %w", i+1, len(chunks), err)
		}
		if len(res.Audio) == 0 {
			return contract.TTSResult{}, fmt.Errorf("第 %d/%d 段返回空音频", i+1, len(chunks))
		}

		piece := res.Audio
		if len(audio) > 0 {
			// 中间段的 ID3 标签会让部分播放器误以为文件结束；首段保留原样。
			piece = stripID3v2(piece)
			if len(piece) == 0 {
				continue
			}
		}
		if len(audio)+len(piece) > maxAudioBytes {
			return contract.TTSResult{}, fmt.Errorf("合成音频超过 %d MB 上限", maxAudioBytes>>20)
		}
		audio = append(audio, piece...)
		totalSecs += res.DurationSecs
		if res.ContentType != "" {
			contentType = res.ContentType
		}
	}
	return contract.TTSResult{Audio: audio, DurationSecs: totalSecs, ContentType: contentType}, nil
}

// synthesizeWithRetry 对网络错误与 5xx/429 重试一次。
//
// 合成请求本身是幂等的（同一段文本重复合成只会多花一次额度），
// 但 4xx 参数错误重试没有意义，直接返回。
func (d *chunkedDriver) synthesizeWithRetry(ctx context.Context, in contract.TTSInput, text string) (contract.TTSResult, error) {
	part := in
	part.Text = text
	res, err := d.inner.Synthesize(ctx, part)
	if err == nil || !isRetryable(err) {
		return res, err
	}
	select {
	case <-ctx.Done():
		return contract.TTSResult{}, ctx.Err()
	case <-time.After(chunkRetryDelay):
	}
	return d.inner.Synthesize(ctx, part)
}

// isRetryable 判断错误是否值得重试一次。
func isRetryable(err error) bool {
	msg := err.Error()
	if strings.Contains(msg, "请求语音服务失败") {
		return true
	}
	for _, code := range []string{"返回 429", "返回 500", "返回 502", "返回 503", "返回 504"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

// isInputTooLong 判断错误是否是「文本超过服务商上限」。
func isInputTooLong(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, key := range []string{
		"input is invalid",
		"characters less than",
		"text too long",
		"text length",
		"输入文本过长",
		"文本长度",
	} {
		if strings.Contains(msg, key) {
			return true
		}
	}
	return false
}

// inputLimitFromError 从服务商的超限报错里读出推荐上限；读不到返回 0。
func inputLimitFromError(err error) int {
	m := inputLimitPattern.FindStringSubmatch(err.Error())
	if len(m) < 2 {
		return 0
	}
	n, convErr := strconv.Atoi(m[1])
	if convErr != nil || n <= 0 {
		return 0
	}
	return n
}

// stripID3v2 去掉 MP3 开头的 ID3v2 标签；没有标签时原样返回。
//
// 标签长度是 4 个 7 位整数（syncsafe），超过数据范围时视为没有标签。
func stripID3v2(audio []byte) []byte {
	if len(audio) < 10 || string(audio[:3]) != "ID3" {
		return audio
	}
	size := int(audio[6]&0x7f)<<21 | int(audio[7]&0x7f)<<14 |
		int(audio[8]&0x7f)<<7 | int(audio[9]&0x7f)
	end := 10 + size
	if end <= 10 || end > len(audio) {
		return audio
	}
	return audio[end:]
}

// chunkLimit 返回每次请求允许的字符数：后台配置优先，否则按服务商默认值。
func chunkLimit(cfg Config) int {
	if cfg.ChunkChars > 0 {
		return cfg.ChunkChars
	}
	switch cfg.Provider {
	case ProviderAzure:
		return azureChunkRunes
	case ProviderElevenLabs:
		return elevenChunkRunes
	case ProviderMiniMax:
		return miniMaxChunkRunes
	case ProviderVolcano:
		return volcanoChunkRunes
	case ProviderMiMo:
		return mimoChunkRunes
	}
	if voiceCatalogProvider(cfg) == "stepfun" {
		return stepFunChunkRunes
	}
	return openAIChunkRunes
}

// splitText 把正文切成不超过 limit 个字符的片段。
//
// 优先在句末、其次在逗号处断开，避免把一句话切成两半；找不到合适的
// 断点才硬切。首尾空白不在片段中保留。
func splitText(text string, limit int) []string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return nil
	}
	if limit <= 0 || len(runes) <= limit {
		return []string{string(runes)}
	}

	var out []string
	for len(runes) > 0 {
		if len(runes) <= limit {
			out = append(out, string(runes))
			break
		}
		cut := splitCut(runes, limit)
		if piece := strings.TrimSpace(string(runes[:cut])); piece != "" {
			out = append(out, piece)
		}
		runes = runes[cut:]
		for len(runes) > 0 && unicode.IsSpace(runes[0]) {
			runes = runes[1:]
		}
	}
	return out
}

// splitCut 在 [limit/2, limit) 范围内找最近的断点；没有就返回 limit。
func splitCut(runes []rune, limit int) int {
	for i := limit - 1; i >= limit/2; i-- {
		switch runes[i] {
		case '。', '！', '？', '!', '?', '；', ';', '\n', '…':
			return i + 1
		}
	}
	for i := limit - 1; i >= limit/2; i-- {
		switch runes[i] {
		case '，', ',', '、', '：', ':':
			return i + 1
		}
	}
	return limit
}
