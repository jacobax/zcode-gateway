package main

import (
	"os"
	"testing"
)

// 2027-01-01 生产发现：reportActivation 只改了内存里的 LastActivationDate
// （json:"-"、accounts.json 不落它），account_profiles.last_activation_date 列
// 28 个号全空 → 每次重启后每个号都会重发一对 event/report。
// SetLastActivationDate 要把它写进 profile 行，重开 Store 能读回。
func TestSetLastActivationDatePersists(t *testing.T) {
	dir, err := os.MkdirTemp("", "zcg-activation-")
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	acc := &Account{Label: "a", Provider: "zai", Mode: "start-plan", User: UserInfo{ID: "u1"}, Enabled: true}
	if err := store.AddAccount(acc); err != nil {
		t.Fatal(err)
	}
	if !store.SetLastActivationDate(acc.ID, "2027-01-01") {
		t.Fatal("SetLastActivationDate: account not found")
	}
	if got := store.GetAccount(acc.ID).LastActivationDate; got != "2027-01-01" {
		t.Fatalf("in-memory LastActivationDate = %q", got)
	}
	if row, err := store.db.LoadAccountProfile(acc.ID); err != nil || row.LastActivationDate != "2027-01-01" {
		t.Fatalf("profile row = %#v (err %v)", row, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	defer func() {
		_ = reopened.Close()
		_ = os.RemoveAll(dir)
	}()
	if got := reopened.GetAccount(acc.ID).LastActivationDate; got != "2027-01-01" {
		t.Fatalf("after reopen LastActivationDate = %q", got)
	}
	// 不存在的账号不 panic、返回 false。
	if reopened.SetLastActivationDate("nope", "2027-01-01") {
		t.Fatal("unknown account should return false")
	}
}
