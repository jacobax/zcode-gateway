package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 版本号只升不降：解析结果比当前值旧时忽略。compareVersions 是这条规则的实现。
func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"3.17.2", "3.17.1", 1},
		{"3.17.1", "3.17.1", 0},
		{"3.16.3", "3.17.1", -1},
		{"3.18.0", "3.17.9", 1},
		{"4.0.0", "3.99.99", 1},
		{"", "3.17.1", -1},
		{"3.17", "3.17.0", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// /releases 页面的两条版本号来源：更新日志标题和下载直链。
// 只要还有一条能匹配上，动态版本号就不会退化成内置下限。
func TestPickLatestReleaseVersion(t *testing.T) {
	page := `<h2 class="text-3xl">Release v3.17.2</h2>
<span class="font-mono text-sm">3.17.2</span>
<a href="https://cdn-zcode.z.ai/zcode/electron/releases/3.17.2/macos-arm64/ZCode-3.17.2-mac-arm64.dmg">dmg</a>
<h2 class="text-3xl">Release v3.16.3</h2>
<a href="https://cdn-zcode.z.ai/zcode/electron/releases/3.16.3/win-x64/ZCode-3.16.3-win-x64.exe">exe</a>`
	if got := pickLatestReleaseVersion(page); got != "3.17.2" {
		t.Fatalf("pickLatestReleaseVersion = %q, want 3.17.2", got)
	}

	// 只有下载直链、没有 "Release v" 标题时也要能解析出来。
	onlyLinks := `<a href="https://cdn-zcode.z.ai/zcode/electron/releases/3.18.0/macos-arm64/ZCode.dmg">dmg</a>
<a href="https://cdn-zcode.z.ai/zcode/electron/releases/3.17.2/macos-x64/ZCode.dmg">dmg</a>`
	if got := pickLatestReleaseVersion(onlyLinks); got != "3.18.0" {
		t.Fatalf("only links: got %q, want 3.18.0", got)
	}

	// 页面改版到两条都匹配不上时返回空串，调用方据此保留旧值。
	if got := pickLatestReleaseVersion("<html>nothing here</html>"); got != "" {
		t.Fatalf("empty page: got %q, want empty", got)
	}
}

// 内置下限必须能被比较函数识别，且是合法版本号。
func TestClaimVersionFloor(t *testing.T) {
	if compareVersions(claimVersionFloor, "0.0.0") <= 0 {
		t.Fatalf("claimVersionFloor = %q, want a positive version", claimVersionFloor)
	}
	if got := versionParts(claimVersionFloor); got[0] < 3 {
		t.Fatalf("claimVersionFloor major = %d, want >= 3", got[0])
	}
}

func TestClaimVersionMajorAllowed(t *testing.T) {
	cases := map[string]bool{
		"4.2.0":  true,  // 3.x floor + 1 个 major
		"5.0.0":  false, // 跨两个 major，必须人工
		"3.17.1": true,
		"":       true, // 解析成 0.0.0，不高于上限
	}
	for v, want := range cases {
		if got := claimVersionMajorAllowed(v); got != want {
			t.Errorf("claimVersionMajorAllowed(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestClaimVersionLKGUsable(t *testing.T) {
	now := time.Now()
	valid := claimVersionState{LastKnownGood: "4.2.0", UpdatedAt: now.Add(-time.Hour).Unix()}
	if !claimVersionLKGUsable(valid, now) {
		t.Fatal("valid LKG should be usable")
	}
	if claimVersionLKGUsable(claimVersionState{LastKnownGood: claimVersionFloor, UpdatedAt: now.Unix()}, now) {
		t.Fatal("floor must not be treated as LKG")
	}
	if claimVersionLKGUsable(claimVersionState{LastKnownGood: "4.2.0", UpdatedAt: now.Add(-claimVersionLKGMaxAge - time.Hour).Unix()}, now) {
		t.Fatal("expired LKG must not be usable")
	}
	bad := claimVersionState{LastKnownGood: "4.2.0", UpdatedAt: now.Unix(),
		BadVersion: "4.2.0", BadUntil: now.Add(time.Hour).Unix()}
	if claimVersionLKGUsable(bad, now) {
		t.Fatal("bad LKG must not be usable while cooling down")
	}
	bad.BadUntil = now.Add(-time.Hour).Unix()
	if !claimVersionLKGUsable(bad, now) {
		t.Fatal("LKG should be usable after cooldown")
	}
	if claimVersionLKGUsable(claimVersionState{LastKnownGood: "5.0.0", UpdatedAt: now.Unix()}, now) {
		t.Fatal("cross-major LKG must not be auto-promoted")
	}
}

func TestClaimVersionPromotionReady(t *testing.T) {
	now := time.Now()
	base := claimVersionState{
		Candidate: "4.2.0",
		Evidence: claimVersionEvidence{
			Successes: 3,
			Accounts:  []string{"a", "b", "c"},
			FirstAt:   now.Add(-7 * time.Hour).Unix(),
		},
	}
	if !claimVersionPromotionReady(base, now, "4.2.0", claimVersionLKGMinAge) {
		t.Fatal("3 accounts x 3 successes x 7h should be ready")
	}
	notEnough := base
	notEnough.Evidence.Successes = 2
	if claimVersionPromotionReady(notEnough, now, "4.2.0", claimVersionLKGMinAge) {
		t.Fatal("2 successes must not promote")
	}
	fewAccounts := base
	fewAccounts.Evidence.Accounts = []string{"a", "b"}
	if claimVersionPromotionReady(fewAccounts, now, "4.2.0", claimVersionLKGMinAge) {
		t.Fatal("2 accounts must not promote")
	}
	young := base
	young.Evidence.FirstAt = now.Add(-time.Hour).Unix()
	if claimVersionPromotionReady(young, now, "4.2.0", claimVersionLKGMinAge) {
		t.Fatal("young candidate must not promote")
	}
	if claimVersionPromotionReady(base, now, "4.1.2", claimVersionLKGMinAge) {
		t.Fatal("candidate mismatch must not promote")
	}
	failing := base
	failing.FailureStreak = 1
	if claimVersionPromotionReady(failing, now, "4.2.0", claimVersionLKGMinAge) {
		t.Fatal("failure streak must block promotion")
	}
	if claimVersionPromotionReady(base, now, "5.0.0", claimVersionLKGMinAge) {
		t.Fatal("cross-major must not promote")
	}
}

func TestClaimVersionStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZCODE_GATEWAY_DATA", dir)
	claimVersionStateMu.Lock()
	old := claimVersionLKG
	claimVersionLKG = claimVersionState{
		LastKnownGood: "4.2.0",
		Previous:      "4.1.2",
		UpdatedAt:     123,
		Candidate:     "4.2.0",
		Evidence: claimVersionEvidence{
			Successes: 3,
			Accounts:  []string{"a", "b", "c"},
			FirstAt:   1,
			LastAt:    2,
		},
	}
	saveClaimVersionStateLocked()
	claimVersionStateMu.Unlock()
	defer func() {
		claimVersionStateMu.Lock()
		claimVersionLKG = old
		claimVersionStateMu.Unlock()
	}()
	if _, err := os.Stat(filepath.Join(dir, "claimversion.json")); err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	got := loadClaimVersionState()
	if got.LastKnownGood != "4.2.0" || got.Previous != "4.1.2" || got.UpdatedAt != 123 {
		t.Fatalf("round trip mismatch: %#v", got)
	}
	if got.Evidence.Successes != 3 || len(got.Evidence.Accounts) != 3 {
		t.Fatalf("evidence mismatch: %#v", got.Evidence)
	}
}

func TestClaimVersionStateCorruptFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZCODE_GATEWAY_DATA", dir)
	if err := os.WriteFile(filepath.Join(dir, "claimversion.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadClaimVersionState(); got.LastKnownGood != "" {
		t.Fatalf("corrupt state should be empty, got %#v", got)
	}
}
