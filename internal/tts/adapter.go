package tts

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// voiceCatalogTimeout 是查询官方音色目录的超时：它只服务后台的一次点击，
// 不该占着请求等太久。
const voiceCatalogTimeout = 20 * time.Second

// readAudio 读取响应体并限制大小；空音频视为失败。
//
// 各厂商都可能返回 200 但内容为空（余额不足、音色被停用），
// 这种情况不能存成 0 字节音频，否则读者侧拿到一个无法播放的文件。
func readAudio(resp *http.Response) ([]byte, error) {
	audio, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取合成音频失败: %w", err)
	}
	if len(audio) > maxAudioBytes {
		return nil, fmt.Errorf("合成音频超过 %d MB 上限", maxAudioBytes>>20)
	}
	if len(audio) == 0 {
		return nil, fmt.Errorf("语音服务返回空音频")
	}
	return audio, nil
}

// providerStatusError 把非 2xx 响应转成带状态码与服务端片段的错误。
func providerStatusError(resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrSnippet))
	return fmt.Errorf("语音服务返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
}

// secondsFromMillis 把服务商返回的毫秒时长换算成秒（向上取整）。
func secondsFromMillis(ms int) int {
	if ms <= 0 {
		return 0
	}
	secs := (ms + 999) / 1000
	if secs < 1 {
		secs = 1
	}
	return secs
}

// clipSnippet 截断服务端错误片段，避免把整页 HTML 塞进提示。
func clipSnippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > maxErrSnippet {
		s = s[:maxErrSnippet]
	}
	return s
}

// audioResult 统一填充合成结果：音频固定按 MP3 输出，时长优先用估算值。
func audioResult(audio []byte, text string, speed float64) contract.TTSResult {
	return contract.TTSResult{
		Audio:        audio,
		DurationSecs: estimateSeconds(text, speed),
		ContentType:  "audio/mpeg",
	}
}
