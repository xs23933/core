// Package acceptencoding 统一静态资源与动态压缩的编码权重、通配符和拒绝语义。
package acceptencoding

import (
	"net/http"
	"strings"
)

// Preferences 按客户端权重排列可用编码，同权重使用服务端顺序。
type Preferences struct {
	Codings  [3]string
	Identity bool
}

// Parse 接受不重复的 br、zstd、gzip 服务端优先级。重复声明按最低权重处理。
func Parse(values []string, order []string) Preferences {
	weights := [5]int{-1, -1, -1, -1, -1} // zstd, gzip, identity, wildcard, br
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			name, params, hasParams := strings.Cut(strings.TrimSpace(item), ";")
			index := -1
			switch {
			case strings.EqualFold(strings.TrimSpace(name), "zstd"):
				index = 0
			case strings.EqualFold(strings.TrimSpace(name), "gzip"):
				index = 1
			case strings.EqualFold(strings.TrimSpace(name), "br"):
				index = 4
			case strings.EqualFold(strings.TrimSpace(name), "identity"):
				index = 2
			case strings.TrimSpace(name) == "*":
				index = 3
			}
			if index < 0 {
				continue
			}
			weight := 1000
			if hasParams {
				key, value, ok := strings.Cut(strings.TrimSpace(params), "=")
				if !ok || !strings.EqualFold(key, "q") {
					weight = 0
				} else {
					weight = quality(strings.TrimSpace(value))
				}
			}
			if weights[index] < 0 || weight < weights[index] {
				weights[index] = weight
			}
		}
	}

	p := Preferences{Identity: weights[2] > 0 || (weights[2] < 0 && weights[3] != 0)}
	var ranked [3]int
	for _, coding := range order {
		var q int
		switch coding {
		case "zstd":
			q = weights[0]
		case "gzip":
			q = weights[1]
		case "br":
			q = weights[4]
		default:
			continue
		}
		if q < 0 {
			q = weights[3]
		}
		if q <= 0 || q < weights[2] {
			continue
		}
		for i := range ranked {
			if q > ranked[i] {
				copy(ranked[i+1:], ranked[i:])
				copy(p.Codings[i+1:], p.Codings[i:])
				ranked[i], p.Codings[i] = q, coding
				break
			}
		}
	}
	return p
}

// 非法权重不可用于启用被拒绝的编码。
func quality(value string) int {
	if value == "0" {
		return 0
	}
	if value == "1" {
		return 1000
	}
	if len(value) < 2 || len(value) > 5 || value[1] != '.' || (value[0] != '0' && value[0] != '1') {
		return 0
	}
	result := 0
	factor := 100
	for i := 2; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' || (value[0] == '1' && value[i] != '0') {
			return 0
		}
		result += int(value[i]-'0') * factor
		factor /= 10
	}
	if value[0] == '1' {
		return 1000
	}
	return result
}

// AddVary 保留已有的协商字段。
func AddVary(h http.Header) {
	for _, line := range h.Values("Vary") {
		for value := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(value), "Accept-Encoding") || strings.TrimSpace(value) == "*" {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}
