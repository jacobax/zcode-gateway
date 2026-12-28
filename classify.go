package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// upstreamVerdict 是上游一次失败的可执行结论。
//
// 关键是把三件事分开表达，而不是压成一个 cooldown 数字：
//   - Retry：要不要换号重试
//   - Wait：账号本身健康，原地等一会儿再试同一个号（429 频控 / 模型并发）
//   - Cooldown / Disable：这次失败对账号造成了多大伤害
//
// 混在一起就会把健康产能踢出池：429 是频控不是故障，冷却它等于自己减员。
type upstreamVerdict struct {
	Retry       bool
	Wait        time.Duration
	Cooldown    time.Duration
	Disable     bool
	Risk        bool // 3012 类风控：冷却时长按 strike 指数退避，由调用方算
	ModelScoped bool // 只影响这个模型，不动账号
	RateLimited bool
	// InfraBlock 表示请求在网关/WAF 层就被拒了，根本没进业务层。这类拒绝
	// 与账号无关，记 strike 只会把一次 WAF 抖动摊成整池冷却；换出口或换号
	// 可以继续，但不动账号状态。
	InfraBlock bool
	// VersionRefused 表示上游回了「静默空信封」（HTTP 200 + code 0 但没有任何
	// 业务形状）。这是客户端版本/形态级拒绝，不是账号问题：换号只会把整池
	// 逐个试一遍并刷 LastError。命中后立刻失败并报当前版本（gakiyukr/zcode2api-plus
	// 2.5.0-go 2026-12-27 M15 IsRefusedEnvelope：不记账号失败、不换号）。
	VersionRefused bool
	// Suspended 表示账号被上游判定封停（"account has been suspended for
	// misusing the Start Plan" / "blocked due to unusual activity"）。
	// 与 Risk 的区别是语义：Risk 是抖动、冷却后还能试；Suspended 是账号级
	// 标记，只有人工申诉能解，继续重试反而会加深标记。
	Suspended bool
	Reason    string
}

const (
	authCooldown        = 30 * time.Minute
	serverErrorCooldown = 5 * time.Minute
	riskCooldownBase    = 15 * time.Minute
	// 封顶从 24h 下调到 4h（2026-11-22）：3012 多为出口环境/并发形态问题而非
	// 单号滥用，误伤时 24h 等于把号废一天；4h 足够让真滥用者冷却，也让误伤
	// 当天可恢复。指数退避本身不变（15m→30m→1h→2h→4h）。
	riskCooldownMax = 4 * time.Hour
	// suspendedCooldown 用于「账号封停」文案：6 小时。比 risk 封顶更长，
	// 因为真封停需要人工申诉；但也不是永久——2026-11-27 实证该文案会被
	// 形态问题触发（改回 3.17.2 后 4/4 账号全部 200），永久停用会误杀。
	suspendedCooldown   = 6 * time.Hour
	defaultRetryAfter   = 5 * time.Second
	maxRetryAfter       = 120 * time.Second
	modelBusyRetryAfter = time.Second
)

// 上游业务码（HTTP 200 或 4xx 都可能带）。
const (
	codeQuotaExhausted = 1005 // 额度/名额用完，属正常业务态
	codeNoResourcePack = 1113 // Key 没有资源包，永久态
	codeSessionExpired = 3004 // OAuth 会话过期
	codeCaptchaReject  = 3007 // 验证码被拒
	codeUserBusy       = 3008 // user 级并发上限：同号并发挤爆，瞬态（dengyie/hj01857655 口径）
	codeModelBusy      = 3009 // 模型并发准入（dengyie 口径）
	codeModelAdmit     = 3010 // 模型并发准入（zcode2api-plus 口径）
	codeRiskControl    = 3012 // 风控：账号或网络环境异常
)

// quotaExhaustedCodes 是「这个号在这份套餐上没额度了」的码族。
//
// 处理方式统一：换号 + 模型级熔断，不冷却账号——额度用尽是正常业务态，
// 冷却它只会把还有额度的号也一起误伤。13xx 全族来自 zcode2api-plus 的实测，
// 我们原来只认 1113，其余全部落到默认分支透传给客户端。
var quotaExhaustedCodes = map[int]bool{
	1005: true, // 额度/名额用完
	1113: true, // Key 没有资源包
	1308: true, // 用量上限
	1309: true, // 套餐过期
	1310: true, // 周/月上限
	1311: true, // 套餐不含此模型
	1313: true, // 公平使用限制
	1316: true, // 5 小时上限
	1317: true, // 7 天上限
	1318: true, // 子账户上限
	1319: true, // 企业消费上限
	1320: true,
	1321: true,
}

// transientRateLimitCodes 是瞬时限流：账号健康，按短退避换号。
var transientRateLimitCodes = map[int]bool{
	1302: true,
	1305: true,
}

// captchaChallengeHeaders 是阿里云验证码挑战的响应头。
//
// 上游在 400/403 上带这些头时，语义是「重新解一次验证码」——账号本身没问题。
// 只看 body 的 3007 会漏掉这类挑战，然后落进「401/403 → Disable」把好号停用
// 30 分钟（dengyie 的注释专门警告过这个坑）。
var captchaChallengeHeaders = []string{
	"x-aliyun-captcha-verify-param",
	"x-aliyun-captcha-verify-region",
	"x-aliyun-captcha-challenge",
}

// upstreamEnvelope 是上游响应里的业务码与文案。
type upstreamEnvelope struct {
	Code    int
	Msg     string
	TypeStr string // error.type 的字符串形态（如 overloaded_error），供非数字类语义判断
}

// parseUpstreamEnvelope 从三种响应形态里提取业务码：
//
//	{"code":1005,"msg":"..."}                     zcode-plan 包装
//	{"error":{"code":1005,"message":"..."}}       Anthropic 风格
//	{"error":{"type":"1000","message":"..."}}     api.z.ai 回退通道（码在 type 里）
//
// type 既可能是数字字符串（"1000"），也可能是符号名（"rate_limit_error"），
// 后者解析不出数字，不参与业务码判断。
func parseUpstreamEnvelope(body []byte) upstreamEnvelope {
	var parsed struct {
		Code  json.RawMessage `json:"code"`
		Msg   string          `json:"msg"`
		Error struct {
			Code    json.RawMessage `json:"code"`
			Type    json.RawMessage `json:"type"`
			Message string          `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return upstreamEnvelope{}
	}
	typeStr := ""
	if json.Unmarshal(parsed.Error.Type, &typeStr) == nil && !isJSONNumber(parsed.Error.Type) {
		// 数字字符串（"1000"）留给 firstInt，符号名（overloaded_error）留给
		// 过载族判断。
		if firstInt(parsed.Error.Type) == 0 {
			typeStr = strings.TrimSpace(typeStr)
		} else {
			typeStr = ""
		}
	}
	return upstreamEnvelope{
		Code:    firstInt(parsed.Code, parsed.Error.Code, parsed.Error.Type),
		Msg:     firstNonEmpty(parsed.Msg, parsed.Error.Message),
		TypeStr: typeStr,
	}
}

// isJSONNumber 判断 raw 是不是 JSON 数字字面量（用于把数字与字符串分开）。
func isJSONNumber(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var n float64
	return json.Unmarshal(raw, &n) == nil
}

// headerGetter 让 classifyUpstream 同时接受 net/http.Header 和 fhttp.Header
// ——上游响应头是 fhttp 的类型，测试里构造的是 net/http 的，两者不能直接互转。
type headerGetter interface {
	Get(string) string
}

// firstInt 返回第一个能解析成整数的值（数字或数字字符串）。
func firstInt(values ...json.RawMessage) int {
	for _, raw := range values {
		if len(raw) == 0 {
			continue
		}
		var n int
		if json.Unmarshal(raw, &n) == nil {
			return n
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
				return n
			}
		}
	}
	return 0
}

// classifyUpstream 把一次非 200 响应翻成可执行结论。
//
// 顺序很重要：验证码挑战要排在「401/403 → Disable」前面，业务码要排在
// HTTP 状态前面——上游会用 200/400 承载同一套业务码。
func classifyUpstream(status int, headers headerGetter, body []byte) upstreamVerdict {
	env := parseUpstreamEnvelope(body)
	reason := firstNonEmpty(env.Msg, fmt.Sprintf("上游 HTTP %d", status))
	text := strings.ToLower(env.Msg)

	// 验证码挑战优先：它可能以 400/403 出现，body 里不一定有 3007。
	if verdict, ok := captchaChallengeVerdict(status, headers, env, text); ok {
		return verdict
	}

	// 账号封停（suspended / unusual-activity 标记）必须排在业务码之前：它以
	// 405 + code 3012 承载，和「风控抖动」同码同状态，但语义是永久态——
	// 只有人工申诉能解。按 Risk 处理会 15 分钟冷却后继续重试，而外部实践
	// （magpie plugins#1559）证实：对已标记账号持续重试会把软拦截推成真封停。
	if verdict, ok := suspendedVerdict(env.Msg, text); ok {
		return verdict
	}

	if env.Code != 0 && env.Code != 200 {
		if verdict, ok := businessCodeVerdict(env.Code, reason); ok {
			// 瞬时限流码在 429 上以 Retry-After 为准——服务端给了具体秒数，
			// 比默认 5 秒更准。
			if status == 429 && transientRateLimitCodes[env.Code] {
				verdict.Wait = parseRetryAfter(headers.Get("Retry-After"))
			}
			return verdict
		}
	}

	if status == 429 {
		// 频控：账号是健康的，按 Retry-After 原地等一下再打同一个号。
		return upstreamVerdict{
			Retry: true, Wait: parseRetryAfter(headers.Get("Retry-After")),
			RateLimited: true, Reason: firstNonEmpty(env.Msg, "上游限流 429"),
		}
	}

	// 529 / overloaded_error 是上游过载（Anthropic 族语义，AutoZcoder
	// model_retry 同款，2026-11-18 对标吸收）：服务器容量问题，账号没坏——
	// 落 5xx 会白记 5 分钟冷却。与 3009/3010 同族：模型级、等 1s 重试。
	if status == 529 || env.TypeStr == "overloaded_error" {
		return upstreamVerdict{
			Retry: true, ModelScoped: true, Wait: modelBusyRetryAfter,
			Reason: firstNonEmpty(env.Msg, "上游过载"),
		}
	}

	switch {
	case status == 401 || status == 403:
		// CDN/WAF 的 HTML 拦截页（AutoZcoder breaker.py 2026-09-16 捕获的
		// 边缘封禁：按出口 IP 生效、与账号无关）走 InfraBlock——落「停用」
		// 会为网络层条件逐号清空整池。业务层的认证失败一定是 JSON，
		// isUpstreamWAFBlock 的 "{" 前缀排除不会误伤。
		if isUpstreamWAFBlock(body) {
			return upstreamVerdict{Retry: true, InfraBlock: true,
				Reason: "上游 WAF/CDN 拦截页（请求未到业务层）"}
		}
		return upstreamVerdict{Retry: true, Disable: true, Cooldown: authCooldown, Reason: firstNonEmpty(env.Msg, "认证失败")}

	case status == 405:
		// 405 有两种来源，处置相反：
		//   WAF 的 HTML 页面 = 请求在网关层就被拦了，没进业务层，与账号无关；
		//   业务 JSON 3012 = 账号/形态风控，换号是对的。
		// 早先一律按 Risk 处理，于是阿里云 WAF 的一次 HTML 405 就能给账号记一笔
		// strike（2026-11-22 实证：20 个号的「第 N 次风控退避」全是 WAF 页面，
		// Reason 落成 fallback 文案「上游风控 3012」即 body 里没有 msg）。
		if isUpstreamWAFBlock(body) {
			return upstreamVerdict{Retry: true, InfraBlock: true,
				Reason: "上游 WAF 405（请求未到业务层）"}
		}
		// 风控不原地重试：对已被标记的账号持续施压只会加剧。
		return upstreamVerdict{Retry: true, Risk: true, Reason: firstNonEmpty(env.Msg, "上游风控 3012")}

	case status >= 500:
		return upstreamVerdict{Retry: true, Cooldown: serverErrorCooldown, Reason: reason}

	case isContentPolicyReject(text):
		// 提示词被判违规：多半是 system 指纹误报，换号即可，别记账号的账。
		return upstreamVerdict{Retry: true, Reason: firstNonEmpty(env.Msg, "内容策略拦截")}
	}

	return upstreamVerdict{Retry: false, Reason: reason}
}

// businessCodeVerdict 把业务码翻成结论。ok=false 表示这个码没有已知语义，
// 调用方继续按 HTTP 状态判断，别把未知码当成错误吞掉。
func businessCodeVerdict(code int, reason string) (upstreamVerdict, bool) {
	switch {
	case code == codeSessionExpired:
		return upstreamVerdict{Retry: true, Disable: true, Cooldown: authCooldown, Reason: reason}, true

	case code == codeRiskControl:
		return upstreamVerdict{Retry: true, Risk: true, Reason: reason}, true

	case code == codeCaptchaReject:
		// 码被拒：下一次请求会重新求解，账号和模型都不该背锅。
		return upstreamVerdict{Retry: true, Reason: reason}, true

	case quotaExhaustedCodes[code]:
		return upstreamVerdict{Retry: true, ModelScoped: true, RateLimited: true, Reason: reason}, true

	case transientRateLimitCodes[code]:
		return upstreamVerdict{Retry: true, Wait: defaultRetryAfter, RateLimited: true, Reason: reason}, true

	case code == codeUserBusy || code == codeModelBusy || code == codeModelAdmit:
		// 并发准入族（3008 user 级 / 3009-3010 模型级）：账号没坏，等一秒
		// 重来（原版客户端也是 1s/2s 退避）。3008 的根治靠调度层的在飞上限
		// （slotLimit），这里只兜瞬态；没有这档的话 3008 若以 400 承载会落
		// 进「不重试」直接甩给客户端（dengyie 2.7.44 / hj01857655 同款处置）。
		return upstreamVerdict{Retry: true, ModelScoped: true, Wait: modelBusyRetryAfter, Reason: reason}, true
	}
	return upstreamVerdict{}, false
}

// captchaChallengeVerdict 识别「要求重新验证」的响应。
//
// 三条独立证据：响应头、body 里的 3007、以及只对 400/403 生效的文案匹配。
// 文案限定状态码是为了避开 5xx 里偶然出现的 "verify" 字样。
func captchaChallengeVerdict(status int, headers headerGetter, env upstreamEnvelope, text string) (upstreamVerdict, bool) {
	if env.Code == codeCaptchaReject {
		return upstreamVerdict{Retry: true, Reason: firstNonEmpty(env.Msg, "验证码被拒")}, true
	}
	if status != 400 && status != 403 {
		return upstreamVerdict{}, false
	}
	if headers != nil {
		for _, name := range captchaChallengeHeaders {
			if headers.Get(name) != "" {
				return upstreamVerdict{Retry: true, Reason: "上游要求重新验证（验证码挑战）"}, true
			}
		}
	}
	for _, needle := range []string{"captcha", "f001", "verify token", "verify failed"} {
		if strings.Contains(text, needle) {
			return upstreamVerdict{Retry: true, Reason: firstNonEmpty(env.Msg, "验证码挑战")}, true
		}
	}
	return upstreamVerdict{}, false
}

// suspendedVerdict 识别「账号被封停」文案。
//
// 上游两种文案并存（zai-org/feedback #1610 / #716）：
//   - "Your account has been suspended for misusing the Start Plan, such as
//     proxying it to non-ZCode clients."  ← 2026-11-21 起大量出现
//   - "request has been blocked due to unusual activity."  ← 更早的措辞
//
// 两者都是账号级标记：官方客户端同样被拒、换出口无效、额度照常可见。
// 只认文案不认 HTTP 状态：同一条可能以 405 或 429 承载。
func suspendedVerdict(reason string, text string) (upstreamVerdict, bool) {
	for _, needle := range []string{
		"has been suspended",
		"misusing the start plan",
		"blocked due to unusual activity",
		"unusual-activity",
	} {
		if strings.Contains(text, needle) {
			return upstreamVerdict{Retry: true, Suspended: true,
				Reason: firstNonEmpty(reason, "上游封停（suspended）")}, true
		}
	}
	return upstreamVerdict{}, false
}

func isContentPolicyReject(text string) bool {
	for _, needle := range []string{
		"unapproved channel",
		"illegal api invocation",
		"blocked by security policy",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// parseRetryAfter 读 Retry-After（秒数或 HTTP 日期），夹在 [0, 120s]。
func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultRetryAfter
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 0 {
			return 0
		}
		wait := time.Duration(secs) * time.Second
		if wait > maxRetryAfter {
			return maxRetryAfter
		}
		return wait
	}
	if when, err := http.ParseTime(raw); err == nil {
		wait := time.Until(when)
		if wait < 0 {
			return 0
		}
		if wait > maxRetryAfter {
			return maxRetryAfter
		}
		return wait
	}
	return defaultRetryAfter
}

// riskCooldownFor 把连续风控次数翻成冷却时长：15 分钟起，逐次翻倍，封顶 24 小时。
func riskCooldownFor(strikes int) time.Duration {
	if strikes < 1 {
		strikes = 1
	}
	cooldown := riskCooldownBase
	for i := 1; i < strikes; i++ {
		cooldown *= 2
		if cooldown >= riskCooldownMax {
			return riskCooldownMax
		}
	}
	return cooldown
}

// clientShapeRejectMarkers 是「客户端形态不被支持」这一档 3012 的文案特征。
// 与账号风控的区别至关重要：形态问题是**构建级**故障，每个号都会拒（对方
// 文档原话 "a build problem fails on every account"），把号一个个打进冷却
// 只会把一个 5 分钟的可修问题摊成整池 15 分钟~24 小时的指数退避。
var clientShapeRejectMarkers = []string{
	"not supported",
	"official zcode client",
	"不支持的客户端",
	"请使用官方",
}

// isClientShapeReject 判断这次的 3012 是否属于形态/构建问题而非账号风控。
func isClientShapeReject(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	text := strings.ToLower(string(body))
	for _, marker := range clientShapeRejectMarkers {
		if strings.Contains(text, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

// wafBlockMarkers 是网关/WAF 层拒绝页面的特征。阿里云的 405 页面长这样：
// <!doctypehtml><html lang="zh-cn">…<meta name="data-spm" content="a3c0e">
// <title>405</title>…，正文里没有任何业务码，也没进业务层。
var wafBlockMarkers = []string{
	"<!doctypehtml",
	"<!doctype html",
	"<title>405</title>",
	"data-spm",
	// CDN 边缘封禁页（AutoZcoder breaker.py，2026-09-16 捕获）：按出口 IP
	// 的 HTML 403，与账号无关——它的三种正文标记照搬过来。
	"does not have permission to get url",
	"403 forbidden",
	"error: forbidden",
}

// isUpstreamWAFBlock 判断响应是不是网关/WAF 的拦截页而不是业务响应。
// 业务响应一定是 JSON；HTML 只可能来自中间层。长度限制只是为了不在 2MB
// 的错误体上白做一次小写转换。
func isUpstreamWAFBlock(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	if len(body) > 8192 {
		body = body[:8192]
	}
	text := strings.ToLower(string(body))
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		return false
	}
	for _, marker := range wafBlockMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
