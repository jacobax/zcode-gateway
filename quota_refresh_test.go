package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// 这一组测试跑的是 refreshQuota 的编排层（取数 → 选套餐 → 算额度 → 落状态 →
// 记事件 → 踢会话），上游用 fakeQuotaDoer 顶掉，全程不联网。

type fakeQuotaDoer struct {
	current        string
	balance        string
	currentStatus  int
	balanceStatus  int
	err            error
	balanceReadErr bool
}

func (d fakeQuotaDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	if d.err != nil {
		return nil, d.err
	}
	switch {
	case strings.Contains(req.URL.Path, "/billing/current"):
		return fakeJSON(d.currentStatus, d.current), nil
	case strings.Contains(req.URL.Path, "/billing/balance"):
		if d.balanceReadErr {
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: errReadCloser{}}, nil
		}
		return fakeJSON(d.balanceStatus, d.balance), nil
	default:
		return fakeJSON(404, `{"code":404,"msg":"unexpected path"}`), nil
	}
}

// errReadCloser 模拟「连接断了、body 读不出来」。
type errReadCloser struct{}

func (errReadCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReadCloser) Close() error             { return nil }

func fakeJSON(status int, body string) *fhttp.Response {
	if status == 0 {
		status = 200
	}
	return &fhttp.Response{StatusCode: status, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func newQuotaTestServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	acc := &Account{ID: "acc1", Label: "test", Enabled: true, ZcodeJWT: "jwt", Mode: "start-plan", Models: map[string]*UsageTotals{}}
	if err := store.AddAccount(acc); err != nil {
		t.Fatal(err)
	}
	return NewServer(store, &Upstream{}, "http://test"), store
}

func accountEventActions(store *Store) []string {
	var out []string
	for _, e := range store.Logs(20, "account", "") {
		out = append(out, e.Model)
	}
	return out
}

const quotaCurrentOnePlan = `{"code":0,"data":{"plans":[
 {"plan_id":"start-plan-1","name":"Start","status":"active","priority":1,
  "entitlements":[{"entitlement_id":"e1","show_name":"GLM-5.3","grant_units":100}]}]}}`

func TestRefreshQuotaHappyPath(t *testing.T) {
	server, store := newQuotaTestServer(t)
	server.quotaClient = fakeQuotaDoer{
		current: quotaCurrentOnePlan,
		balance: `{"code":0,"data":{"balances":[{"entitlement_id":"e1","show_name":"GLM-5.3",
		 "total_units":100,"used_units":30,"remaining_units":70,"user_plan_id":"u1","plan_id":"start-plan-1"}]}}`,
	}
	if err := server.refreshQuota(context.Background(), store.GetAccount("acc1")); err != nil {
		t.Fatalf("refreshQuota: %v", err)
	}
	updated := store.GetAccount("acc1")
	if updated.Quota.Source != "api" || updated.Quota.Error != "" {
		t.Fatalf("source/error: %#v", updated.Quota)
	}
	if updated.Quota.Granted != 100 || updated.Quota.Used != 30 || updated.Quota.Remaining != 70 || updated.Quota.Percent != 70 {
		t.Fatalf("totals: %#v", updated.Quota)
	}
	if updated.Quota.PlanName != "Start" || updated.Quota.PlanID != "start-plan-1" {
		t.Fatalf("plan: %#v", updated.Quota)
	}
	if len(updated.Quota.Plans) != 1 || len(updated.Quota.Models) != 1 || len(updated.Quota.Pending) != 0 {
		t.Fatalf("shape: %#v", updated.Quota)
	}
	if updated.Mode != "start-plan" || updated.ExhaustedUntil != 0 || updated.LastError != "" {
		t.Fatalf("state: mode=%q exhausted=%d lastError=%q", updated.Mode, updated.ExhaustedUntil, updated.LastError)
	}
	if actions := accountEventActions(store); len(actions) != 1 || actions[0] != "新套餐" {
		t.Fatalf("events: %v", actions)
	}
}

func TestRefreshQuotaExhausted(t *testing.T) {
	server, store := newQuotaTestServer(t)
	server.quotaClient = fakeQuotaDoer{
		current: quotaCurrentOnePlan,
		balance: `{"code":0,"data":{"balances":[{"entitlement_id":"e1","show_name":"GLM-5.3",
		 "total_units":100,"used_units":100,"remaining_units":0,"user_plan_id":"u1","plan_id":"start-plan-1"}]}}`,
	}
	now := time.Now().Unix()
	store.db.Bind("sess", "acc1", now, 600)

	if err := server.refreshQuota(context.Background(), store.GetAccount("acc1")); err != nil {
		t.Fatalf("refreshQuota: %v", err)
	}
	updated := store.GetAccount("acc1")
	if updated.LastError != "额度耗尽" || updated.ExhaustedUntil <= now {
		t.Fatalf("exhausted state: %#v", updated)
	}
	if _, ok := store.db.GetBinding("sess", now+1); ok {
		t.Fatal("exhausted account must drop session bindings")
	}
	if actions := strings.Join(accountEventActions(store), ","); !strings.Contains(actions, "额度耗尽") {
		t.Fatalf("events: %v", actions)
	}
}

func TestRefreshQuotaPending(t *testing.T) {
	server, store := newQuotaTestServer(t)
	effective := time.Now().Add(time.Hour).Unix()
	server.quotaClient = fakeQuotaDoer{
		current: fmt.Sprintf(`{"code":0,"data":{"plans":[{"plan_id":"p1","name":"P1","status":"active","priority":1,
		 "entitlements":[{"entitlement_id":"e9","show_name":"GLM-5.3","grant_units":500,"effective_at":%d}]}]}}`, effective),
		balance: `{"code":0,"data":{}}`,
	}
	if err := server.refreshQuota(context.Background(), store.GetAccount("acc1")); err != nil {
		t.Fatalf("refreshQuota: %v", err)
	}
	updated := store.GetAccount("acc1")
	if updated.Quota.Source != "api-pending" {
		t.Fatalf("source: %q", updated.Quota.Source)
	}
	if updated.Quota.Granted != 0 || len(updated.Quota.Pending) != 1 {
		t.Fatalf("future entitlement must not count as capacity: %#v", updated.Quota)
	}
	if updated.LastError != "套餐待生效" || updated.ExhaustedUntil == 0 {
		t.Fatalf("pending state: %#v", updated)
	}
	if actions := strings.Join(accountEventActions(store), ","); !strings.Contains(actions, "额度待生效") {
		t.Fatalf("events: %v", actions)
	}
}

func TestRefreshQuotaBothFetchesFail(t *testing.T) {
	server, store := newQuotaTestServer(t)
	server.quotaClient = fakeQuotaDoer{
		currentStatus: 500, current: `{"code":500,"msg":"boom"}`,
		balanceStatus: 500, balance: `{"code":500,"msg":"boom"}`,
	}
	if err := server.refreshQuota(context.Background(), store.GetAccount("acc1")); err == nil {
		t.Fatal("expected an error when both fetches fail")
	}
	updated := store.GetAccount("acc1")
	if updated.Quota.Source != "local" || updated.Quota.Error != "" {
		t.Fatalf("local fallback must not surface the API error: %#v", updated.Quota)
	}
	if updated.LastError != "" || updated.ExhaustedUntil != 0 {
		t.Fatalf("unknown quota must not disable the account: %#v", updated)
	}
}

func TestRefreshQuotaPlanFailsBalanceOK(t *testing.T) {
	server, store := newQuotaTestServer(t)
	server.quotaClient = fakeQuotaDoer{
		currentStatus: 500, current: `{"code":500,"msg":"boom"}`,
		balance: `{"code":0,"data":{
		 "plans":[{"plan_id":"p2","name":"P2","status":"active","priority":2,
		  "entitlements":[{"entitlement_id":"e2","show_name":"GLM-5.3","grant_units":200}]}],
		 "balances":[{"entitlement_id":"e2","show_name":"GLM-5.3","total_units":200,
		  "used_units":50,"remaining_units":150,"user_plan_id":"u2","plan_id":"p2"}]}}`,
	}
	if err := server.refreshQuota(context.Background(), store.GetAccount("acc1")); err != nil {
		t.Fatalf("one failed fetch should not fail the refresh: %v", err)
	}
	updated := store.GetAccount("acc1")
	if updated.Quota.Source != "api" || updated.Quota.PlanID != "p2" || updated.Quota.Remaining != 150 {
		t.Fatalf("balance should drive the quota: %#v", updated.Quota)
	}
	if updated.Quota.Error == "" {
		t.Fatal("billing/current error should still be reported while balance data is used")
	}
}

func TestQuotaHTTPFallsBackToUpstream(t *testing.T) {
	server, _ := newQuotaTestServer(t)
	if got := server.quotaHTTP(); got != HTTPDoer(server.upstream) {
		t.Fatalf("nil quotaClient must fall back to upstream, got %#v", got)
	}
	fake := fakeQuotaDoer{}
	server.quotaClient = fake
	if got := server.quotaHTTP(); got != HTTPDoer(fake) {
		t.Fatalf("injected client must win, got %#v", got)
	}
}

func TestTryBalanceErrorBranches(t *testing.T) {
	server, store := newQuotaTestServer(t)
	acc := store.GetAccount("acc1")
	ctx := context.Background()
	cases := []struct {
		name string
		doer fakeQuotaDoer
	}{
		{"传输层失败", fakeQuotaDoer{err: errors.New("dial failed")}},
		{"读 body 失败", fakeQuotaDoer{balanceReadErr: true}},
		{"响应不是 JSON", fakeQuotaDoer{balance: `<html>oops</html>`}},
		{"HTTP 非 200", fakeQuotaDoer{balanceStatus: 502, balance: `{"code":0}`}},
		{"业务码非 0", fakeQuotaDoer{balance: `{"code":1308,"msg":"usage limit"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server.quotaClient = tc.doer
			if _, err := server.tryBalance(ctx, acc, nil); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

type versionedQuotaDoer struct {
	versions []string
}

func (d *versionedQuotaDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	version := req.URL.Query().Get("app_version")
	d.versions = append(d.versions, version)
	if strings.Contains(req.URL.Path, "/billing/balance") {
		if version == "4.2.0" {
			return fakeJSON(200, `{"code":0,"data":{
			 "plans":[{"plan_id":"zcode-v3-start-plan-0817","name":"ZCode Start Plan","status":"active","priority":90,
			  "entitlements":[{"entitlement_id":"e1","show_name":"GLM-5.4","grant_units":3000000}]}],
			 "balances":[{"entitlement_id":"e1","show_name":"GLM-5.4","total_units":3000000,
			  "remaining_units":3000000,"plan_id":"zcode-v3-start-plan-0817"}]}}`), nil
		}
		return fakeJSON(200, `{"code":0,"data":{"plans":[],"balances":[]}}`), nil
	}
	return fakeJSON(200, `{"code":0}`), nil
}

// 2026-12-14：balance 用模型版本（4.1.2）读不到新号 Start Plan，但用动态
// 最新版（4.2.0）读一次就会创建 plan；创建后模型版本也能看到。tryBalanceWith
// 必须在「合法的空结果」上自动做这一次 provisioning，且只做一次。
func TestTryBalanceProvisionsWithClaimVersion(t *testing.T) {
	t.Setenv("ZCODE_QUOTA_PROVISION", "1")
	t.Setenv("ZCODE_QUOTA_MIN_VERSION", "4.2.0")
	server, store := newQuotaTestServer(t)

	oldNext := claimVersionNextAt.Load()
	oldVal := claimAppVersion()
	oldSource, _ := claimVersionSource.Load().(string)
	claimVersionNextAt.Store(1 << 62) // 禁止 ensureClaimVersion 联网
	claimVersionValue.Store("4.2.0")
	claimVersionSource.Store("releases")
	defer func() {
		claimVersionNextAt.Store(oldNext)
		claimVersionValue.Store(oldVal)
		claimVersionSource.Store(oldSource)
	}()

	doer := &versionedQuotaDoer{}
	resp, err := server.tryBalanceWith(context.Background(), doer, store.GetAccount("acc1"), nil)
	if err != nil {
		t.Fatalf("tryBalanceWith: %v", err)
	}
	if len(resp.Data.Plans) != 1 || resp.Data.Plans[0].PlanID != "zcode-v3-start-plan-0817" {
		t.Fatalf("provisioning result not used: %#v", resp.Data)
	}
	if len(doer.versions) != 2 || doer.versions[0] != appVersion || doer.versions[1] != "4.2.0" {
		t.Fatalf("expected one primary + one provisioning call, got %v", doer.versions)
	}
}

// 2026-12-28：上游对 Start Plan 发放按出口 IP 门控——直连/领取中继会被静默回空，
// 干净出口才建 plan。配了 ZCODE_PROXY_URL_PROVISION 时，4.2.x 兜底必须走发放出口，
// 模型版本的读取仍走原 doer。
func TestTryBalanceProvisionUsesProvisionEgress(t *testing.T) {
	t.Setenv("ZCODE_QUOTA_PROVISION", "1")
	t.Setenv("ZCODE_QUOTA_MIN_VERSION", "4.2.0")
	server, store := newQuotaTestServer(t)

	oldNext := claimVersionNextAt.Load()
	oldVal := claimAppVersion()
	oldSource, _ := claimVersionSource.Load().(string)
	claimVersionNextAt.Store(1 << 62)
	claimVersionValue.Store("4.2.0")
	claimVersionSource.Store("releases")
	defer func() {
		claimVersionNextAt.Store(oldNext)
		claimVersionValue.Store(oldVal)
		claimVersionSource.Store(oldSource)
	}()

	primary := &versionedQuotaDoer{}
	provision := &versionedQuotaDoer{}
	server.quotaClient = primary
	server.provisionClient = provision

	resp, err := server.tryBalance(context.Background(), store.GetAccount("acc1"), nil)
	if err != nil {
		t.Fatalf("tryBalance: %v", err)
	}
	if len(resp.Data.Plans) != 1 || resp.Data.Plans[0].PlanID != "zcode-v3-start-plan-0817" {
		t.Fatalf("provisioning result not used: %#v", resp.Data)
	}
	if len(primary.versions) != 1 || primary.versions[0] != appVersion {
		t.Fatalf("primary egress should only see app version %s, got %v", appVersion, primary.versions)
	}
	if len(provision.versions) != 1 || provision.versions[0] != "4.2.0" {
		t.Fatalf("provision egress should see only 4.2.0, got %v", provision.versions)
	}
}

func TestNewUpstreamProvisionProxyEnv(t *testing.T) {
	t.Setenv("ZCODE_PROXY_URL_PROVISION", "127.0.0.1:2081")
	u, err := NewUpstream()
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	if !u.HasProvisionProxy() || u.ProvisionProxyURL() != "http://127.0.0.1:2081" {
		t.Fatalf("provision proxy not parsed: has=%v url=%q", u.HasProvisionProxy(), u.ProvisionProxyURL())
	}
	if u.Provision() == nil {
		t.Fatal("Provision() should return a doer when configured")
	}

	t.Setenv("ZCODE_PROXY_URL_PROVISION", "")
	u2, err := NewUpstream()
	if err != nil {
		t.Fatalf("NewUpstream without provision: %v", err)
	}
	if u2.HasProvisionProxy() || u2.Provision() != nil {
		t.Fatal("Provision() must be nil when ZCODE_PROXY_URL_PROVISION is unset")
	}
}
