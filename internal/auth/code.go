package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
)

// EmailCodeLength 是邮箱验证码的位数。
//
// 六位数字只有 100 万种组合，因此真正防穷举的不是长度而是「每条码最多试
// 5 次」与「60 秒冷却」两道闸（见 httpapi/public/auth_code.go）。
const EmailCodeLength = 6

// NewEmailCode 生成一个六位数字验证码，返回明文与库中存储的哈希。
//
// 熵源用 crypto/rand：math/rand 在 Go 1.20 之后默认也是随机播种的，但验证码
// 属于认证凭据，不该赌实现细节。
func NewEmailCode() (code, hash string, err error) {
	max := big.NewInt(1)
	for i := 0; i < EmailCodeLength; i++ {
		max.Mul(max, big.NewInt(10))
	}
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return "", "", fmt.Errorf("生成验证码: %w", err)
	}
	code = fmt.Sprintf("%0*d", EmailCodeLength, n.Int64())
	return code, HashToken(code), nil
}

// CodeMatches 以常数时间比较验证码与哈希。
//
// 常数时间在这里更多是习惯而非必需（哈希本身就是定长的，比较耗时与内容
// 无关），但保持一致可以避免以后有人把哈希换成变长摘要时忘了改这里。
func CodeMatches(code, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(HashToken(code)), []byte(hash)) == 1
}
