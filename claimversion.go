package main

// 活动/领取这一族接口上报的客户端版本。
//
// 上游按客户端版本下发活动：低于门槛（2026-11 实测是 3.17.1）时
// marketing/touch 回 deliveries:[]、领取回 1004「暂不满足领取条件」，
// 达到门槛才有横幅、领取才 200。写死一个版本号，上游每发一版就要改一次代码，
// 所以这里从官网 /releases 页解析最新版本，缓存起来定期刷新。
//
// 取值优先级（高 → 低）：
//  1. 环境变量 ZCODE_CLAIM_APP_VERSION —— 显式指定，完全不联网，用来应急
//  2. /releases 解析到的最新版本 —— 6 小时刷新一次，失败 1 小时后重试
//  3. claimVersionFloor —— 内置兜底，保证从没联网成功过时也能用
//
// 只升不降：解析结果比当前值旧时忽略，避免页面改版/回滚把版本号带回去。
// 注意它和 appVersion 不是一回事：模型请求（/v1/messages 等）报新版本会被
// 上游判 3012，那边必须留在 3.16.3，两个版本号不能合并。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// claimVersionFloor 是内置的活动客户端版本硬下限。上游门槛只会越来越高，
	// 这个值的作用是「联网失败、且没有可用的 last-known-good 时，别退回到会被
	// 判 1004 的版本」。它只随发版更新，不在运行时改写。
	claimVersionFloor = "3.17.1"

	claimVersionURL     = "https://zcode.z.ai/releases"
	claimVersionTTL     = 6 * time.Hour
	claimVersionRetry   = time.Hour
	claimVersionTimeout = 25 * time.Second
	claimVersionMaxBody = 8 << 20

	// last-known-good（LKG）：动态版本被实际领取成功验证后持久化，供
	// /releases 拉取失败时兜底。提升条件刻意保守：至少 3 个不同账号成功、
	// 当前候选版本已使用 6 小时以上、没有 3001 失败连击。
	claimVersionLKGMinAge       = 6 * time.Hour
	claimVersionLKGMaxAge       = 30 * 24 * time.Hour
	claimVersionBadCooldown     = 6 * time.Hour
	claimVersionLKGPromoteOK    = 3
	claimVersionLKGMaxAccounts  = 32
	claimVersionLKGMaxMajorBump = 1 // 3.x floor 允许 4.x 自动提升，5.x 必须人工
)

// claimVersionEvidence 是「当前候选版本被验证」的证据。按账号去重，避免
// 同一个号连续成功 3 次就提升。
type claimVersionEvidence struct {
	Successes int      `json:"successes,omitempty"`
	Accounts  []string `json:"accounts,omitempty"`
	FirstAt   int64    `json:"firstAt,omitempty"`
	LastAt    int64    `json:"lastAt,omitempty"`
}

// claimVersionState 是持久化的版本状态，落在 data/claimversion.json。
// 和 claimVersionValue（当前生效版本）分开：当前版本可能来自 /releases、
// 显式 env、LKG 或 floor；LKG 只在被验证后更新。
type claimVersionState struct {
	LastKnownGood string               `json:"lastKnownGood,omitempty"`
	Previous      string               `json:"previous,omitempty"`
	UpdatedAt     int64                `json:"updatedAt,omitempty"`
	BadVersion    string               `json:"badVersion,omitempty"`
	BadUntil      int64                `json:"badUntil,omitempty"`
	Candidate     string               `json:"candidate,omitempty"`
	Evidence      claimVersionEvidence `json:"evidence,omitempty"`
	FailureStreak int                  `json:"failureStreak,omitempty"`
}

var (
	claimVersionOverride = strings.TrimSpace(os.Getenv("ZCODE_CLAIM_APP_VERSION"))
	claimVersionValue    atomic.Value // string
	claimVersionNextAt   atomic.Int64 // unix 秒；到点才允许再拉
	claimVersionLastErr  atomic.Value // string
	claimVersionFetched  atomic.Int64 // unix 秒；最近一次成功解析的时间
	claimVersionSource   atomic.Value // string: floor/env/lkg/releases

	claimVersionMu         sync.Mutex
	claimVersionRefreshing bool

	claimVersionStateMu sync.Mutex
	claimVersionLKG     claimVersionState
)

// releaseVersionPatterns 从 /releases 页面抠版本号。两条独立证据：
// 更新日志标题 `Release v3.17.2`，以及下载直链 `.../releases/3.17.2/macos-arm64/...`。
// 页面结构改版时只要有一条还在就能继续工作。
var releaseVersionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`Release\s+v(\d+\.\d+\.\d+)`),
	regexp.MustCompile(`/releases/(\d+\.\d+\.\d+)/`),
}

func init() {
	claimVersionValue.Store(claimVersionFloor)
	claimVersionLastErr.Store("")
	claimVersionSource.Store("floor")
	if claimVersionOverride != "" {
		claimVersionValue.Store(claimVersionOverride)
		claimVersionSource.Store("env")
		// 显式指定 = 用户接管，永不自动刷新。
		claimVersionNextAt.Store(1 << 62)
		return
	}
	// 启动时先加载持久化的 LKG：/releases 拉取失败或还没回来时，至少有一个
	// 经过实际领取验证的版本可用，而不是直接掉到 3.17.1 的硬下限。
	claimVersionLKG = loadClaimVersionState()
	if claimVersionLKGUsable(claimVersionLKG, time.Now()) {
		claimVersionValue.Store(claimVersionLKG.LastKnownGood)
		claimVersionSource.Store("lkg")
	}
}

// claimAppVersion 返回当前要上报给活动/领取接口的客户端版本。
func claimAppVersion() string {
	return claimVersionValue.Load().(string)
}

// claimVersionStatus 给面板/健康检查看：当前版本、来源、LKG、漂移和最近错误。
func claimVersionStatus() map[string]any {
	source, _ := claimVersionSource.Load().(string)
	if source == "" {
		source = "floor"
	}
	out := map[string]any{
		"version": claimAppVersion(),
		"source":  source,
	}
	if at := claimVersionFetched.Load(); at > 0 {
		out["fetchedAt"] = at
	}
	if msg, _ := claimVersionLastErr.Load().(string); msg != "" {
		out["error"] = msg
	}
	claimVersionStateMu.Lock()
	st := claimVersionLKG
	claimVersionStateMu.Unlock()
	if st.LastKnownGood != "" {
		out["lastKnownGood"] = st.LastKnownGood
		out["lkgUpdatedAt"] = st.UpdatedAt
		out["lkgEvidence"] = st.Evidence
	}
	if st.Previous != "" {
		out["previous"] = st.Previous
	}
	if st.BadVersion != "" {
		out["badVersion"] = st.BadVersion
		out["badUntil"] = st.BadUntil
	}
	if st.Candidate != "" {
		out["candidate"] = st.Candidate
		out["failureStreak"] = st.FailureStreak
	}
	out["appVersion"] = appVersion
	out["drift"] = compareVersions(claimAppVersion(), appVersion) > 0
	return out
}

// ensureClaimVersion 在缓存过期时异步刷新一次，立即返回，不阻塞调用方。
// 活动探测是热路径，不能为了一个版本号卡住。
func ensureClaimVersion() {
	if claimVersionOverride != "" {
		return
	}
	if time.Now().Unix() < claimVersionNextAt.Load() {
		return
	}
	claimVersionMu.Lock()
	if claimVersionRefreshing {
		claimVersionMu.Unlock()
		return
	}
	claimVersionRefreshing = true
	claimVersionMu.Unlock()

	go func() {
		// panic 兜底：拉版本号失败最多是版本旧一点，不该把进程带走。
		defer guardPanic("claimVersion")
		defer func() {
			claimVersionMu.Lock()
			claimVersionRefreshing = false
			claimVersionMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), claimVersionTimeout)
		defer cancel()
		version, err := fetchLatestClaimVersion(ctx)
		if err != nil {
			claimVersionLastErr.Store(err.Error())
			claimVersionNextAt.Store(time.Now().Add(claimVersionRetry).Unix())
			return
		}
		current := claimAppVersion()
		now := time.Now()
		claimVersionStateMu.Lock()
		badVersion, badUntil := claimVersionLKG.BadVersion, claimVersionLKG.BadUntil
		claimVersionStateMu.Unlock()
		if version == badVersion && now.Unix() < badUntil {
			log.Printf("活动客户端版本 %s 在降级冷却期内（到 %s），暂时跳过",
				version, time.Unix(badUntil, 0).Format("2006-01-02 15:04"))
		} else if compareVersions(version, current) >= 0 {
			if compareVersions(version, current) > 0 {
				claimVersionValue.Store(version)
				log.Printf("活动客户端版本更新：%s → %s（来自 %s）", current, version, claimVersionURL)
			}
			claimVersionSource.Store("releases")
			noteClaimVersionCandidate(version, now)
			if compareVersions(version, appVersion) > 0 {
				log.Printf("警告：活动/领取版本 %s 高于模型版本 %s——balance 的 Start Plan 发放会用动态版本兜底（quotaProvisionVersion），模型请求版本仍按单账号 A/B 流程单独升级",
					version, appVersion)
			}
		}
		claimVersionLastErr.Store("")
		claimVersionFetched.Store(time.Now().Unix())
		claimVersionNextAt.Store(time.Now().Add(claimVersionTTL).Unix())
	}()
}

// fetchLatestClaimVersion 拉 /releases 页面，取其中最大的版本号。
func fetchLatestClaimVersion(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claimVersionURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "ZCode/"+appVersion)
	req.Header.Set("Accept", "text/html")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("拉取 %s 失败: %w", claimVersionURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("拉取 %s 返回 HTTP %d", claimVersionURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, claimVersionMaxBody))
	if err != nil {
		return "", fmt.Errorf("读取 %s 失败: %w", claimVersionURL, err)
	}
	best := pickLatestReleaseVersion(string(body))
	if best == "" {
		return "", fmt.Errorf("%s 页面里没找到版本号（页面结构可能变了）", claimVersionURL)
	}
	return best, nil
}

// pickLatestReleaseVersion 从 /releases 页面里挑出最大的版本号。
// 抽出来是为了能脱网测：页面结构改版时单测会先炸，而不是等线上领不到才发现。
func pickLatestReleaseVersion(page string) string {
	best := ""
	for _, pattern := range releaseVersionPatterns {
		for _, match := range pattern.FindAllStringSubmatch(page, -1) {
			if len(match) < 2 {
				continue
			}
			if compareVersions(match[1], best) > 0 {
				best = match[1]
			}
		}
	}
	return best
}

// compareVersions 比较两个 major.minor.patch 版本号，返回 -1 / 0 / 1。
// 解析不出来的段按 0 处理，够用且不会 panic。
func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := range pa {
		switch {
		case pa[i] < pb[i]:
			return -1
		case pa[i] > pb[i]:
			return 1
		}
	}
	return 0
}

func versionParts(v string) [3]int {
	var out [3]int
	for i, part := range strings.SplitN(strings.TrimSpace(v), ".", 3) {
		if i > 2 {
			break
		}
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 0 {
			continue
		}
		out[i] = n
	}
	return out
}

// ---------- last-known-good（LKG） ----------
//
// 设计取舍：claimVersionFloor 是编译期硬下限，永远不在运行时改写；LKG 是
// 「动态版本被实际领取验证过」的持久化副本，只在 /releases 拉取失败或启动
// 早期使用。提升要 3 个不同账号成功、候选版本已用满 6 小时、且没有 3001
// 连击；降级只认 3001（1004 是定向投放、3012 是出口/风控，都可能是账号
// 信号而不是版本信号）。跨 major 默认不自动提升，避免 5.x 未经 A/B 就被
// 固化成兜底版本。

func claimVersionStatePath() string {
	return filepath.Join(envOr("ZCODE_GATEWAY_DATA", "data"), "claimversion.json")
}

func loadClaimVersionState() claimVersionState {
	data, err := os.ReadFile(claimVersionStatePath())
	if err != nil {
		return claimVersionState{}
	}
	var st claimVersionState
	if err := json.Unmarshal(data, &st); err != nil {
		log.Printf("claimversion: 状态文件损坏，按空状态处理: %v", err)
		return claimVersionState{}
	}
	return st
}

// saveClaimVersionStateLocked 调用方必须持有 claimVersionStateMu。
func saveClaimVersionStateLocked() {
	data, err := json.MarshalIndent(claimVersionLKG, "", "  ")
	if err != nil {
		log.Printf("claimversion: 序列化状态失败: %v", err)
		return
	}
	path := claimVersionStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Printf("claimversion: 创建目录失败: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("claimversion: 写临时状态失败: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("claimversion: 落盘状态失败: %v", err)
	}
}

func claimVersionMajorAllowed(version string) bool {
	floorMajor := versionParts(claimVersionFloor)[0]
	return versionParts(version)[0] <= floorMajor+claimVersionLKGMaxMajorBump
}

// claimVersionLKGUsable 判断持久化的 LKG 现在能不能当兜底：必须高于硬下限、
// 未过期、未被标记为坏版本，且 major 在允许范围内。
func claimVersionLKGUsable(st claimVersionState, now time.Time) bool {
	if st.LastKnownGood == "" || compareVersions(st.LastKnownGood, claimVersionFloor) <= 0 {
		return false
	}
	if st.UpdatedAt <= 0 || now.Unix()-st.UpdatedAt > int64(claimVersionLKGMaxAge.Seconds()) {
		return false
	}
	if st.BadVersion == st.LastKnownGood && now.Unix() < st.BadUntil {
		return false
	}
	return claimVersionMajorAllowed(st.LastKnownGood)
}

// noteClaimVersionCandidate 在当前动态版本变化时重置验证证据。
func noteClaimVersionCandidate(version string, now time.Time) {
	if version == "" {
		return
	}
	claimVersionStateMu.Lock()
	defer claimVersionStateMu.Unlock()
	if claimVersionLKG.Candidate == version {
		return
	}
	claimVersionLKG.Candidate = version
	claimVersionLKG.Evidence = claimVersionEvidence{FirstAt: now.Unix()}
	claimVersionLKG.FailureStreak = 0
	saveClaimVersionStateLocked()
}

// claimVersionPromotionReady 是纯函数，便于单测：候选版本是否已经够格提升。
func claimVersionPromotionReady(st claimVersionState, now time.Time, current string, minAge time.Duration) bool {
	if current == "" || st.Candidate != current || st.FailureStreak > 0 {
		return false
	}
	if compareVersions(current, claimVersionFloor) <= 0 || !claimVersionMajorAllowed(current) {
		return false
	}
	if st.Evidence.Successes < claimVersionLKGPromoteOK || len(st.Evidence.Accounts) < claimVersionLKGPromoteOK {
		return false
	}
	if st.Evidence.FirstAt <= 0 || now.Unix()-st.Evidence.FirstAt < int64(minAge.Seconds()) {
		return false
	}
	return true
}

// recordClaimVersionSuccess 在一次真实领取成功后累计证据，够格时提升 LKG。
// 只统计当前来自 /releases 的版本：env 接管、LKG/floor 兜底期间不产生新
// 的验证结论。
func recordClaimVersionSuccess(accountID string) {
	source, _ := claimVersionSource.Load().(string)
	if source != "releases" {
		return
	}
	current := claimAppVersion()
	now := time.Now()
	claimVersionStateMu.Lock()
	defer claimVersionStateMu.Unlock()
	if claimVersionLKG.Candidate != current {
		claimVersionLKG.Candidate = current
		claimVersionLKG.Evidence = claimVersionEvidence{FirstAt: now.Unix()}
		claimVersionLKG.FailureStreak = 0
	}
	ev := &claimVersionLKG.Evidence
	ev.Successes++
	ev.LastAt = now.Unix()
	if ev.FirstAt == 0 {
		ev.FirstAt = now.Unix()
	}
	if accountID != "" && len(ev.Accounts) < claimVersionLKGMaxAccounts {
		found := false
		for _, id := range ev.Accounts {
			if id == accountID {
				found = true
				break
			}
		}
		if !found {
			ev.Accounts = append(ev.Accounts, accountID)
		}
	}
	if claimVersionPromotionReady(claimVersionLKG, now, current, claimVersionLKGMinAge) {
		claimVersionLKG.Previous = claimVersionLKG.LastKnownGood
		claimVersionLKG.LastKnownGood = current
		claimVersionLKG.UpdatedAt = now.Unix()
		claimVersionLKG.BadVersion = ""
		claimVersionLKG.BadUntil = 0
		claimVersionLKG.Evidence = claimVersionEvidence{}
		claimVersionLKG.FailureStreak = 0
		log.Printf("活动客户端版本 LKG 提升：%s（上一版 %s，%d 个账号验证）",
			current, claimVersionLKG.Previous, claimVersionLKGPromoteOK)
	}
	saveClaimVersionStateLocked()
}

// recordClaimVersionFailure 只在 3001（参数/头不一致，通常是版本闸门）时
// 记版本失败；1004/3012 不参与降级，避免把账号资格或出口风控误判成版本问题。
func recordClaimVersionFailure(code int) {
	if code != 3001 {
		return
	}
	source, _ := claimVersionSource.Load().(string)
	if source != "releases" {
		return
	}
	current := claimAppVersion()
	now := time.Now()
	claimVersionStateMu.Lock()
	defer claimVersionStateMu.Unlock()
	claimVersionLKG.FailureStreak++
	if claimVersionLKG.FailureStreak < claimVersionLKGPromoteOK {
		saveClaimVersionStateLocked()
		return
	}
	fallback := claimVersionLKG.Previous
	if fallback == "" || compareVersions(fallback, claimVersionFloor) <= 0 || !claimVersionMajorAllowed(fallback) {
		fallback = claimVersionFloor
	}
	claimVersionLKG.BadVersion = current
	claimVersionLKG.BadUntil = now.Add(claimVersionBadCooldown).Unix()
	claimVersionLKG.Candidate = ""
	claimVersionLKG.Evidence = claimVersionEvidence{}
	claimVersionLKG.FailureStreak = 0
	saveClaimVersionStateLocked()
	claimVersionValue.Store(fallback)
	if fallback == claimVersionFloor {
		claimVersionSource.Store("floor")
	} else {
		claimVersionSource.Store("lkg")
	}
	log.Printf("活动客户端版本降级：%s → %s（连续 %d 次 3001，冷却到 %s）",
		current, fallback, claimVersionLKGPromoteOK,
		time.Unix(claimVersionLKG.BadUntil, 0).Format("2006-01-02 15:04"))
}
