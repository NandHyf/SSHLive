// Package redact 对日志载荷做 A 层脱敏:只替换 sshlive 自己持有的已知秘密字面值,
// 不对命令文本做正则猜测(原因见 ADR-0054)。
package redact

import "strings"

const Mask = "***"

// Strings 把 secrets 中每个非空字面值替换成 Mask。只做精确子串替换,
// 不解析 shell、不猜变量名;调用方负责把"已知秘密"传进来。
func Strings(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, Mask)
	}
	return s
}

// Args 对 argv 逐项脱敏,返回新切片,不修改入参。
func Args(argv []string, secrets []string) []string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = Strings(a, secrets)
	}
	return out
}

// Values 对结构化 args 的字符串值脱敏,返回新 map,不修改入参。
// 结构化载荷既可能来自 Go( []string )也可能来自 JSON 解码( []any、嵌套 map ),
// 两者都递归处理;其它类型原样保留。
func Values(args map[string]any, secrets []string) map[string]any {
	if args == nil {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = Any(v, secrets)
	}
	return out
}

// Any 递归脱敏任意 JSON 兼容值(ADR-0071 ④:覆盖前端上报的嵌套 args)。
func Any(v any, secrets []string) any {
	switch x := v.(type) {
	case string:
		return Strings(x, secrets)
	case []string:
		return Args(x, secrets)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = Any(e, secrets)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = Any(e, secrets)
		}
		return out
	default:
		return v
	}
}
