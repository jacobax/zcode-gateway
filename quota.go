package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func (s *Server) quotaLoop(ctx context.Context) {
	for {
		s.refreshAllQuotas(ctx)
		interval := time.Duration(s.store.Settings().QuotaIntervalSec) * time.Second
		if interval < 10*time.Second {
			interval = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (s *Server) refreshAllQuotas(ctx context.Context) {
	if s.store.db != nil {
		s.store.db.PruneBindings(time.Now().Unix())
	}
	accounts := s.store.AccountsForRefresh()
	sem := make(chan struct{}, 2)
	done := make(chan struct{}, len(accounts))
	spawned := 0
	for _, acc := range accounts {
		// 禁用的号也要刷，但只刷「额度待生效」的：它们被禁用唯一的原因就是
		// 额度还没到 effective_at，不刷新就永远发现不了到账——claimer 靠
		// remaining > 0 决定启用，网关不更新它就只能永远等下去。
		// 真正停用的号（401 / 手动禁用 / 上游确认没套餐）不刷，省掉无谓请求。
		if !acc.Enabled && acc.Quota.Source != "api-pending" {
			continue
		}
		sem <- struct{}{}
		spawned++
		go func() {
			defer func() { <-sem; done <- struct{}{} }()
			// panic 兜底：一个号的额度响应畸形不该把整个网关带走。
			defer guardPanic("refreshQuota")
			_ = s.refreshQuota(ctx, acc)
		}()
	}
	// 只等真正启动的 goroutine：禁用账号不会发 done，按 len(accounts) 等会永久卡死
	for i := 0; i < spawned; i++ {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// quotaHTTP 返回额度接口用的 HTTPDoer。生产走 upstream；测试注入 quotaClient
// 后可以脱网跑完整的 refreshQuota。
func (s *Server) quotaHTTP() HTTPDoer {
	if s.quotaClient != nil {
		return s.quotaClient
	}
	return s.upstream
}

// forceQuotaRefresh 在 1005 命中后立刻刷一次真实额度（对齐 zcode2api-plus 的
// fireRefresh）。按号去重：1005 风暴时每个号最多 30 秒强制刷一次，定时刷新
// 本来就兜底，别把 billing 接口打爆。
func (s *Server) forceQuotaRefresh(acc *Account) {
	if acc == nil {
		return
	}
	now := time.Now().Unix()
	quotaForceMu.Lock()
	if last, ok := quotaForceAt[acc.ID]; ok && now-last < int64(quotaForceWait.Seconds()) {
		quotaForceMu.Unlock()
		return
	}
	quotaForceAt[acc.ID] = now
	quotaForceMu.Unlock()
	go func() {
		defer guardPanic("forceQuotaRefresh")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.refreshQuota(ctx, acc)
	}()
}

var (
	quotaForceMu   sync.Mutex
	quotaForceAt   = map[string]int64{}
	quotaForceWait = 30 * time.Second
)

// healModelStates 在额度恢复时清掉对应的模型级熔断。
//
// 为什么按模型清：上游按模型分桶记账，账号级合计>0 不代表每个模型都有额度
// （2026-11-11 线上实测：Flash 桶耗尽但合计 3M，账号级清熔断把 10 分钟冷却
// 每 30 秒洗一次，造成无限重试「失败 200」）。只清「快照里该模型剩余>0」的
// 熔断；快照缺这个模型的条目时保守不动。快照整体缺失（len(Models)==0，
// 比如两个接口都抽风）也整个跳过——下一次成功的刷新会补上。
func (s *Server) healModelStates(acc *Account, quota Quota) {
	if acc == nil || len(quota.Models) == 0 {
		return
	}
	states := s.store.ModelStatesFor(acc.ID)
	if len(states) == 0 {
		return
	}
	var cleared []string
	for _, st := range states {
		remaining, found := modelRemaining(quota.Models, st.Model)
		if !found || remaining <= 0 {
			continue
		}
		s.store.ResetModelState(acc.ID, st.Model)
		cleared = append(cleared, st.Model)
	}
	if len(cleared) == 0 {
		return
	}
	sort.Strings(cleared)
	s.recordAccountEvent(acc, "模型熔断解除",
		fmt.Sprintf("额度恢复，清除 %s", strings.Join(cleared, ", ")))
}

// refreshQuota 拉一次额度并落库：billing/current 给套餐定义，billing/balance
// 给余额桶。两个接口都会时不时抽风，所以分工是「谁有数据用谁」；具体规则
// 全部拆在下面的纯函数里，便于单测（这个函数原来 324 行、零覆盖）。
func (s *Server) refreshQuota(ctx context.Context, acc *Account) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	now := time.Now()
	quota := Quota{Source: "local", UpdatedAt: now.Unix()}

	// billing/current 从 2026-10 起对所有账号返回 plans: []，偶尔还 429 回空
	// body。它失败不该拖死整次刷新——真实套餐在下面的 billing/balance 里。
	// 原来这里直接 return err，一次 429 就让这个号的额度停在旧值上一整轮。
	plan, planErr := fetchCurrentPlan(ctx, s.quotaHTTP(), acc.ZcodeJWT, s.profileHeaders(acc), *s.store.EnsureProfile(acc))
	var activePlans []*PlanInfo
	var currentPlan *PlanInfo
	if planErr != nil {
		quota.Error = planErr.Error()
	} else {
		activePlans, currentPlan = activePlansOf(plan.Data.Plans)
		if currentPlan != nil {
			quota.PlanName = currentPlan.Name
			quota.PlanID = currentPlan.PlanID
			quota.Status = currentPlan.Status
			quota.EndsAt = currentPlan.EndsAt
		}
	}

	usageByModel := usageSnapshot(acc.Models)
	balanceResp, balanceErr := s.tryBalance(ctx, acc, currentPlan)
	var balances []Balance
	var balancePlans []PlanInfo
	if balanceResp != nil {
		balances = balanceResp.Data.Balances
		balancePlans = balanceResp.Data.Plans
	}

	// 首次激活按出口 IP 限流（每个 IP 约 5 个号）：直连读不到任何套餐时，
	// 走中继再试一次。已激活的号直连就能读到，不会走到这里。
	//
	// granted==0 的号按「批量发放」处理：用更短的轮换间隔（默认 5s），一轮
	// 41 个号就能走 10+ 个出口；否则 30s 节流会把 37 个新号的发放拖成几十
	// 小时。即使轮换被节流，也用当前中继出口试一次——这个出口可能还有名额。
	if balanceErr == nil && len(balancePlans) == 0 && len(balances) == 0 &&
		quotaRotateFallback() && s.upstream.HasClaimProxy() {
		wait := quotaRotateWait
		if acc.Quota.Granted == 0 {
			wait = quotaProvisionRotateWait()
		}
		ip := rotateQuotaExit(ctx, s.upstream, wait)
		retry, retryErr := s.tryBalanceWith(ctx, s.upstream.Claim(), acc, currentPlan)
		if retryErr == nil && retry != nil {
			balanceResp = retry
			balances = retry.Data.Balances
			balancePlans = retry.Data.Plans
			if ip != "" {
				log.Printf("quota: %s 直连无套餐，换出口 %s 后 plans=%d balances=%d",
					acc.Label, ip, len(balancePlans), len(balances))
			} else {
				log.Printf("quota: %s 直连无套餐，用当前中继出口 plans=%d balances=%d",
					acc.Label, len(balancePlans), len(balances))
			}
		} else if retryErr != nil {
			log.Printf("quota: %s 中继出口重试失败: %v", acc.Label, retryErr)
		}
	}

	// billing/current 现在对所有账号返回 plans: []（2026-10 上游行为变化）。
	// 真实套餐定义在 billing/balance 的 data.plans 里——那里同时有 name 和
	// entitlements[].effective_at，比按 balance 反推更准。没有 plans 时才退
	// 回从 balances 合成，避免面板额度恒为 0。
	if len(activePlans) == 0 && balanceErr == nil {
		if len(balancePlans) > 0 {
			activePlans, currentPlan = activePlansOf(balancePlans)
		} else if len(balances) > 0 {
			activePlans, currentPlan = plansFromBalances(balances)
		}
		if currentPlan != nil {
			quota.PlanName = currentPlan.Name
			quota.PlanID = currentPlan.PlanID
			quota.Status = "active"
		}
	}

	byEntitlement, byPlanName := indexBalances(balances)
	// 已领到、但 effective_at 还在未来的额度：上游此时不建 balance 桶，
	// 所以它不在 granted/remaining 里。单独列出来，别让它把「没额度」和
	// 「还没到账」混成一种状态——前者该禁用，后者只能等。
	quota.Pending = pendingEntitlements(activePlans, byEntitlement, now.Unix())
	quota.Source = quotaSourceFor(balanceErr, balances, quota.Pending)
	quota.Plans = buildQuotaPlans(activePlans, byEntitlement, byPlanName, usageByModel, now.Unix(), quota.Source)
	quota.Models = aggregateQuotaModels(quota.Plans)
	for _, p := range quota.Plans {
		quota.Granted += p.Granted
		quota.Used += p.Used
		quota.Remaining += p.Remaining
	}

	// 面板上显示的套餐名要跟着"哪份额度真的能用"走，而不是优先级最高的那份。
	// 例：领了优先级 111 的 GLOBAL BUILD（3 亿、23:00 才生效），号上原有的
	// 0817 还在用（8M 立即可用）——这时候 granted 来自 0817，名字也该是 0817，
	// 否则概览会把 8M 错算进 GLOBAL BUILD 名下。
	if best := displayPlan(quota.Plans); best != nil {
		quota.PlanName = best.Name
		quota.PlanID = best.PlanID
		quota.Status = best.Status
		quota.EndsAt = best.EndsAt
		if currentPlan == nil {
			currentPlan = &PlanInfo{PlanID: best.PlanID, Name: best.Name, Status: best.Status}
		}
	}
	if quota.Granted > 0 {
		quota.Percent = float64(quota.Remaining) / float64(quota.Granted) * 100
	}
	if balanceErr != nil && quota.Source == "local" {
		quota.Error = "" // local accounting is still valid; do not show an API error
	}

	prevError := acc.LastError
	prevPlan, prevGranted := acc.Quota.PlanName, acc.Quota.Granted
	s.store.UpdateAccount(acc.ID, func(a *Account) {
		applyQuotaState(a, quota, currentPlan, now)
	})
	if updated := s.store.GetAccount(acc.ID); updated != nil {
		for _, event := range quotaTransitions(prevError, prevPlan, prevGranted, updated, quota) {
			s.recordAccountEvent(updated, event.action, event.detail)
		}
	}
	// 额度恢复时把模型级熔断一起清掉：Disabled 的 (账号,模型) 对没有流量
	// 就永远无法自愈（2026-11-10 实测 5 号站额度恢复后仍显示已禁用）。
	s.healModelStates(acc, quota)
	if quota.Granted > 0 && quota.Remaining <= 0 {
		// Hard failure: no session can stay on an account without quota.
		s.pool.InvalidateAccount(acc.ID)
	}
	// 两条路都断了才算刷新失败；只挂一条（current 空/429）时 balance 往往还
	// 能给出真实额度，不该让调用方以为整次刷新白跑。
	if planErr != nil && balanceErr != nil {
		return planErr
	}
	return nil
}

// ---------- 下面全是纯函数：不碰网络、不碰 store，可以表驱动测 ----------

// activePlansOf 过滤出 status=active 的套餐，并挑出优先级最高的那份。
func activePlansOf(plans []PlanInfo) ([]*PlanInfo, *PlanInfo) {
	var active []*PlanInfo
	var current *PlanInfo
	for i := range plans {
		if !strings.EqualFold(plans[i].Status, "active") {
			continue
		}
		active = append(active, &plans[i])
		if current == nil || plans[i].Priority > current.Priority {
			current = &plans[i]
		}
	}
	return active, current
}

// plansFromBalances 在上游没给套餐定义时，从余额桶反推套餐：按
// plan_id+user_plan_id 分组，每组就是一份套餐，授予额度取组内合计。
func plansFromBalances(balances []Balance) ([]*PlanInfo, *PlanInfo) {
	groups := map[string]*PlanInfo{}
	var order []string
	for _, b := range balances {
		key := b.PlanID + "|" + b.UserPlanID
		plan, ok := groups[key]
		if !ok {
			plan = &PlanInfo{
				UserPlanID: b.UserPlanID,
				PlanID:     b.PlanID,
				Name:       b.PlanID,
				Status:     "active",
			}
			groups[key] = plan
			order = append(order, key)
		}
		plan.Entitlements = append(plan.Entitlements, PlanEntitlement{
			EntitlementID: b.EntitlementID,
			ShowName:      b.ShowName,
			GrantUnits:    b.TotalUnits,
			Period:        "one_time",
		})
	}
	active := make([]*PlanInfo, 0, len(order))
	var current *PlanInfo
	bestTotal := int64(-1)
	for _, key := range order {
		plan := groups[key]
		var total int64
		for _, ent := range plan.Entitlements {
			total += ent.GrantUnits
		}
		active = append(active, plan)
		if total > bestTotal {
			current, bestTotal = plan, total
		}
	}
	return active, current
}

// indexBalances 建两个索引：按权益 ID，以及按 user_plan_id+模型名（小写）。
// 前者是主路径；后者兜底上游没回 entitlement_id 的老响应。
func indexBalances(balances []Balance) (byEntitlement, byPlanName map[string]Balance) {
	byEntitlement = map[string]Balance{}
	byPlanName = map[string]Balance{}
	for _, b := range balances {
		if b.EntitlementID != "" {
			byEntitlement[b.EntitlementID] = b
		}
		if b.UserPlanID != "" {
			byPlanName[b.UserPlanID+"|"+strings.ToLower(b.ShowName)] = b
		}
	}
	return byEntitlement, byPlanName
}

// pendingEntitlements 挑出「有套餐、有授予额度，但 balance 桶还没建、
// effective_at 在未来」的权益。这些额度现在用不了，不能算进 granted。
func pendingEntitlements(activePlans []*PlanInfo, byEntitlement map[string]Balance, now int64) []QuotaPending {
	var out []QuotaPending
	for _, plan := range activePlans {
		for _, ent := range plan.Entitlements {
			if ent.EffectiveAt <= now || ent.EffectiveAt == 0 {
				continue
			}
			if _, ok := byEntitlement[ent.EntitlementID]; ok {
				continue
			}
			out = append(out, QuotaPending{
				PlanID:      plan.PlanID,
				PlanName:    plan.Name,
				Model:       ent.ShowName,
				Amount:      ent.GrantUnits,
				EffectiveAt: ent.EffectiveAt,
			})
		}
	}
	return out
}

// quotaSourceFor 决定这次刷新的数据源，自动启停只看它：
//
//	api         上游给了余额桶
//	api-empty   上游明确回了空列表（确实没套餐）
//	api-pending 有套餐但还没到生效时间
//	local       余额没查到，本地账本仍然有效，谁都不能据此禁用账号
func quotaSourceFor(balanceErr error, balances []Balance, pending []QuotaPending) string {
	switch {
	case balanceErr != nil:
		return "local"
	case len(balances) > 0:
		return "api"
	case len(pending) > 0:
		return "api-pending"
	default:
		return "api-empty"
	}
}

// usageSnapshot 拷一份本地用量，用来在没有余额桶时估算已用额度。
func usageSnapshot(models map[string]*UsageTotals) map[string]UsageTotals {
	out := make(map[string]UsageTotals, len(models))
	for name, totals := range models {
		if totals != nil {
			out[name] = *totals
		}
	}
	return out
}

// buildQuotaPlans 把「套餐 × 权益」摊平成面板用的 QuotaPlan 列表。
//
// 每个权益先找 entitlement_id 的余额桶，找不到再按 user_plan_id+模型名兜底；
// 两种都没有且 effective_at 还在未来时跳过——那份额度现在用不了，算进
// granted 会让选号以为它有产能，发出去就是 1005。
func buildQuotaPlans(activePlans []*PlanInfo, byEntitlement, byPlanName map[string]Balance, usageByModel map[string]UsageTotals, now int64, source string) []QuotaPlan {
	var out []QuotaPlan
	for _, plan := range activePlans {
		qp := QuotaPlan{
			UserPlanID: plan.UserPlanID,
			PlanID:     plan.PlanID,
			Name:       plan.Name,
			Status:     plan.Status,
			Priority:   plan.Priority,
			StartsAt:   plan.StartsAt,
			EndsAt:     plan.EndsAt,
			Models:     []QuotaModel{},
		}
		for _, ent := range plan.Entitlements {
			balance, ok := byEntitlement[ent.EntitlementID]
			if !ok {
				balance, ok = byPlanName[plan.UserPlanID+"|"+strings.ToLower(ent.ShowName)]
			}
			if !ok && ent.EffectiveAt > now {
				continue
			}
			used := int64(0)
			if ok {
				used = balance.UsedUnits
				if used == 0 && balance.TotalUnits > 0 {
					used = balance.TotalUnits - balance.RemainingUnits
				}
			} else if totals, hit := usageByModel[ent.ShowName]; hit {
				used = int64(totals.Total())
			}
			granted := ent.GrantUnits
			if ok && balance.TotalUnits > 0 {
				granted = balance.TotalUnits
			}
			remaining := granted - used
			if remaining < 0 {
				remaining = 0
			}
			percent := 0.0
			if granted > 0 {
				percent = float64(remaining) / float64(granted) * 100
			}
			model := QuotaModel{
				Name: ent.ShowName, Granted: granted, Used: used, Remaining: remaining, Percent: percent, Source: source,
			}
			qp.Models = append(qp.Models, model)
			qp.Granted += granted
			qp.Used += used
			qp.Remaining += remaining
		}
		if qp.Granted > 0 {
			qp.Percent = float64(qp.Remaining) / float64(qp.Granted) * 100
		}
		out = append(out, qp)
	}
	return out
}

// aggregateQuotaModels 把各套餐下的同名模型（大小写不敏感）合成一行。
// 顺序按首次出现，和面板原来的展示顺序一致。
func aggregateQuotaModels(plans []QuotaPlan) []QuotaModel {
	var order []string
	aggregate := map[string]*QuotaModel{}
	for _, plan := range plans {
		for _, model := range plan.Models {
			key := strings.ToLower(model.Name)
			agg, ok := aggregate[key]
			if !ok {
				clone := model
				aggregate[key] = &clone
				order = append(order, key)
				continue
			}
			agg.Granted += model.Granted
			agg.Used += model.Used
			agg.Remaining += model.Remaining
			if agg.Granted > 0 {
				agg.Percent = float64(agg.Remaining) / float64(agg.Granted) * 100
			}
		}
	}
	var out []QuotaModel
	for _, key := range order {
		out = append(out, *aggregate[key])
	}
	return out
}

// applyQuotaState 把这次刷新的结论落到账号上：套餐模式、耗尽/待生效的
// 冷却窗口、以及「额度恢复后把错误清掉」。只改内存，落盘由调用方负责。
func applyQuotaState(acc *Account, quota Quota, currentPlan *PlanInfo, now time.Time) {
	acc.Quota = quota
	if currentPlan != nil {
		if strings.EqualFold(currentPlan.Status, "active") {
			if strings.Contains(currentPlan.PlanID, "start-plan") {
				acc.Mode = "start-plan"
			} else {
				acc.Mode = "coding-plan"
			}
		} else {
			acc.ExhaustedUntil = now.Add(10 * time.Minute).Unix()
			acc.LastError = "套餐已过期"
		}
	}
	// 已领到但还没生效：现在发请求必吃 1005，先别让选号挑中它。
	if quota.Granted == 0 && len(quota.Pending) > 0 {
		acc.ExhaustedUntil = now.Add(10 * time.Minute).Unix()
		acc.LastError = "套餐待生效"
	} else if quota.Remaining <= 0 && quota.Granted > 0 {
		acc.ExhaustedUntil = now.Add(10 * time.Minute).Unix()
		acc.LastError = "额度耗尽"
	} else {
		if acc.ExhaustedUntil < now.Unix() {
			acc.ExhaustedUntil = 0
		}
		if acc.LastError == "额度耗尽" || acc.LastError == "套餐待生效" {
			acc.LastError = ""
			acc.LastErrorAt = 0
		}
	}
}

// quotaEvent 是一条待写入日志的账号状态变化。
type quotaEvent struct {
	action string
	detail string
}

// quotaTransitions 把「刷新前 vs 刷新后」翻成要记的事件。只报真实变化：
// ExhaustedUntil 在耗尽期间每轮都会往后滚，拿它比较会把日志刷爆，所以
// 这里比的是 LastError 文案和套餐名/授予额度。
func quotaTransitions(prevError, prevPlan string, prevGranted int64, updated *Account, quota Quota) []quotaEvent {
	var events []quotaEvent
	if updated.LastError != prevError {
		switch {
		case updated.LastError == "额度耗尽":
			events = append(events, quotaEvent{"额度耗尽", fmt.Sprintf("剩余 %d / 共 %d", quota.Remaining, quota.Granted)})
		case prevError == "额度耗尽" && updated.LastError == "":
			events = append(events, quotaEvent{"额度恢复", fmt.Sprintf("剩余 %d / 共 %d", quota.Remaining, quota.Granted)})
		case updated.LastError == "套餐已过期":
			events = append(events, quotaEvent{"套餐过期", "上游返回非 active 状态"})
		case updated.LastError == "套餐待生效":
			events = append(events, quotaEvent{"额度待生效", fmt.Sprintf("%s，到账时间 %s",
				pendingSummary(quota.Pending), pendingWhen(quota.Pending))})
		}
	}
	newPlan, newGranted := updated.Quota.PlanName, updated.Quota.Granted
	switch {
	case newPlan != prevPlan && newPlan == "":
		events = append(events, quotaEvent{"套餐到期", fmt.Sprintf("原套餐 %s，授予 %d", prevPlan, prevGranted)})
	case newPlan != prevPlan && prevPlan == "":
		events = append(events, quotaEvent{"新套餐", fmt.Sprintf("%s，授予 %d", newPlan, newGranted)})
	case newPlan != prevPlan:
		events = append(events, quotaEvent{"套餐变更", fmt.Sprintf("%s → %s", prevPlan, newPlan)})
	case prevGranted == 0 && newGranted > 0:
		events = append(events, quotaEvent{"额度到账", fmt.Sprintf("授予 %d", newGranted)})
	case prevGranted > 0 && newGranted == 0:
		events = append(events, quotaEvent{"额度清零", fmt.Sprintf("原授予 %d", prevGranted)})
	}
	return events
}

func pendingSummary(items []QuotaPending) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, fmt.Sprintf("%s %d", item.Model, item.Amount))
	}
	return strings.Join(parts, "，")
}

// displayPlan 挑面板上该显示哪个套餐名：优先「真的还有可用额度」的那份，
// 都没额度时才退回优先级最高的。避免把 A 套餐的额度记到 B 套餐名下。
func displayPlan(plans []QuotaPlan) *QuotaPlan {
	var withQuota *QuotaPlan
	var byPriority *QuotaPlan
	for i := range plans {
		p := &plans[i]
		if p.Remaining > 0 && (withQuota == nil || p.Remaining > withQuota.Remaining) {
			withQuota = p
		}
		if byPriority == nil || p.Priority > byPriority.Priority {
			byPriority = p
		}
	}
	if withQuota != nil {
		return withQuota
	}
	return byPriority
}

func pendingWhen(items []QuotaPending) string {
	for _, item := range items {
		if item.EffectiveAt > 0 {
			return time.Unix(item.EffectiveAt, 0).Format("2006-01-02 15:04")
		}
	}
	return "未知"
}

func (s *Server) tryBalance(ctx context.Context, acc *Account, plan *PlanInfo) (*PlanResponse, error) {
	return s.tryBalanceWith(ctx, s.quotaHTTP(), acc, plan)
}

// quotaProvisionFloor 是「能发放新号 Start Plan」的最低活动客户端版本。
//
// 2026-12-14 实测：balance 用 4.1.2 读不到 zcode-v3-start-plan-0817（新号 8M，
// 5 天、GLM-5.4 3M/天 + Flash 5M/天），换成 4.2.0 读一次后 plan 才被创建；
// 创建后 4.1.2 也能看到并正常使用。也就是说版本在这里是「发放/激活」的闸门，
// 不是永久的读取视图。默认值跟着官方当时的最新版走，可用
// ZCODE_QUOTA_MIN_VERSION 覆盖；ZCODE_QUOTA_PROVISION=0 可整体关闭。
const quotaProvisionFloor = "4.2.0"

// quotaProvisionVersion 返回 balance 的兜底发放版本：动态最新版，且必须
// 不低于 quotaProvisionFloor、与当前模型版本不同。空 = 不做兜底。
func quotaProvisionVersion() string {
	switch strings.ToLower(strings.TrimSpace(envOr("ZCODE_QUOTA_PROVISION", "1"))) {
	case "0", "false", "off", "no":
		return ""
	}
	ensureClaimVersion()
	version := claimAppVersion()
	if version == "" || compareVersions(version, appVersion) == 0 {
		return ""
	}
	floor := strings.TrimSpace(envOr("ZCODE_QUOTA_MIN_VERSION", quotaProvisionFloor))
	if compareVersions(version, floor) < 0 {
		return ""
	}
	return version
}

// tryBalanceWith 用指定出口读一次 balance；换出口重试时传中继的 doer。
//
// 先用模型版本（appVersion）读；如果读到了合法的空结果，再用动态最新版
// （quotaProvisionVersion）试一次。后者负责让上游创建新号的 Start Plan，
// 创建之后 appVersion 的后续读取就能看到它。兜底失败不影响主结果：宁可
// 保持 api-empty，也不要因为一次 3001 把整次刷新判成网络失败。
func (s *Server) tryBalanceWith(ctx context.Context, doer HTTPDoer, acc *Account, plan *PlanInfo) (*PlanResponse, error) {
	resp, err := s.balanceWithVersion(ctx, doer, acc, plan, appVersion)
	if err != nil || resp == nil || len(resp.Data.Plans) > 0 || len(resp.Data.Balances) > 0 {
		return resp, err
	}
	provision := quotaProvisionVersion()
	if provision == "" {
		return resp, nil
	}
	pdoer := s.provisionDoer(doer)
	retry, retryErr := s.balanceWithVersion(ctx, pdoer, acc, plan, provision)
	if retryErr != nil || retry == nil {
		logProvisionThrottled(acc, fmt.Sprintf("provisioning 版本 %s 请求失败: %v（%s）",
			provision, retryErr, s.provisionEgressLabel()))
		return resp, nil
	}
	if len(retry.Data.Plans) > 0 || len(retry.Data.Balances) > 0 {
		log.Printf("quota: %s 用 %s 读不到套餐，provisioning 版本 %s 读到 plans=%d balances=%d",
			acc.Label, appVersion, provision, len(retry.Data.Plans), len(retry.Data.Balances))
		return retry, nil
	}
	logProvisionThrottled(acc, fmt.Sprintf("provisioning 版本 %s 仍无套餐（%s）",
		provision, s.provisionEgressLabel()))
	return resp, nil
}

// provisionDoer 选 Start Plan 发放用的出口：测试注入 > 独立发放出口 > 调用方 doer。
func (s *Server) provisionDoer(fallback HTTPDoer) HTTPDoer {
	if s.provisionClient != nil {
		return s.provisionClient
	}
	if s.upstream != nil {
		if p := s.upstream.Provision(); p != nil {
			return p
		}
	}
	return fallback
}

// provisionEgressLabel 给日志用：说清楚这次发放走的是哪个出口。
func (s *Server) provisionEgressLabel() string {
	if s.provisionClient != nil {
		return "injected"
	}
	if s.upstream != nil && s.upstream.HasProvisionProxy() {
		return "provision=" + proxyDisplay(s.upstream.ProvisionProxyURL())
	}
	return "主出口（未配 ZCODE_PROXY_URL_PROVISION）"
}

var (
	provisionLogMu   sync.Mutex
	provisionLogAt   = map[string]int64{}
	provisionLogWait = 10 * time.Minute
)

// logProvisionThrottled 把「发放仍为空/失败」按账号节流写日志：额度刷新每轮都
// 重试，不节流会刷满日志；但完全不打又会被「直连无套餐」掩盖。
func logProvisionThrottled(acc *Account, msg string) {
	now := time.Now().Unix()
	key := acc.ID
	if key == "" {
		key = acc.Label
	}
	provisionLogMu.Lock()
	if now-provisionLogAt[key] < int64(provisionLogWait.Seconds()) {
		provisionLogMu.Unlock()
		return
	}
	provisionLogAt[key] = now
	provisionLogMu.Unlock()
	log.Printf("quota: %s %s", acc.Label, msg)
}

// balanceWithVersion 是指定版本的 balance 读取。Query 与两个版本头必须同值：
// 上游按 UA / X-ZCode-App-Version 判断客户端身份，只改 query 不够。
func (s *Server) balanceWithVersion(ctx context.Context, doer HTTPDoer, acc *Account, plan *PlanInfo, version string) (*PlanResponse, error) {
	base := upstreamBase() + "/api/v1/zcode-plan/billing/balance"
	headers := s.profileHeaders(acc)
	applyClientVersion(headers, version)
	headers["Authorization"] = "Bearer " + acc.ZcodeJWT
	headers["Accept"] = "application/json"
	headers["X-Request-Id"] = randomUUID()
	headers["X-ZCode-Session-Type"] = "main"
	headers["X-ZCode-Trace-Id"] = randomUUID()
	headers["X-Query-Id"] = "01" + randomHex(11)
	headers["X-ZCode-Query-Source"] = "main_turn"
	headers["X-Session-Id"] = "session_" + randomHex(16)
	query := "?app_version=" + version
	if plan != nil && plan.UserPlanID != "" {
		query += "&user_plan_id=" + plan.UserPlanID
	}
	resp, err := doRequest(ctx, doer, http.MethodGet, base+query, headers, nil)
	if err != nil {
		return nil, err
	}
	data, err := readJSON(resp)
	if err != nil {
		return nil, err
	}
	var parsed PlanResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	if parsed.Code != 0 || resp.StatusCode != 200 {
		return nil, fmt.Errorf("balance code=%d HTTP %d", parsed.Code, resp.StatusCode)
	}
	return &parsed, nil
}

// quotaRotateFallback 控制「首次激活被出口 IP 限流时换中继出口重试」，默认开。
// 关掉只需 ZCODE_QUOTA_ROTATE_FALLBACK=0。
func quotaRotateFallback() bool {
	switch strings.ToLower(strings.TrimSpace(envOr("ZCODE_QUOTA_ROTATE_FALLBACK", "1"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

var (
	quotaRotateAt   atomic.Int64
	quotaRotateWait = 30 * time.Second
)

// quotaProvisionRotateWait 是 granted==0 的号在批量发放时的出口轮换间隔。
// 默认 5s（一轮 41 个号能走 10+ 个出口）；ZCODE_QUOTA_PROVISION_ROTATE_SEC
// 覆盖，<=0 回落 30s 的正常间隔。
func quotaProvisionRotateWait() time.Duration {
	raw := strings.TrimSpace(envOr("ZCODE_QUOTA_PROVISION_ROTATE_SEC", "5"))
	sec, err := strconv.Atoi(raw)
	if err != nil || sec <= 0 {
		return quotaRotateWait
	}
	return time.Duration(sec) * time.Second
}

// rotateQuotaExit 按 wait 节流换一次中继出口；返回新出口，空 = 没换。
// 正常额度刷新用 30s；没发过套餐的新号用更短的间隔，避免整批发放被节流拖慢。
func rotateQuotaExit(ctx context.Context, u *Upstream, wait time.Duration) string {
	if wait <= 0 {
		wait = quotaRotateWait
	}
	now := time.Now().Unix()
	for {
		last := quotaRotateAt.Load()
		if now-last < int64(wait.Seconds()) {
			return ""
		}
		if quotaRotateAt.CompareAndSwap(last, now) {
			break
		}
	}
	return u.RotateClaimProxy(ctx)
}
