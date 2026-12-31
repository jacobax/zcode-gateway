package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type Store struct {
	mu          sync.RWMutex
	modelMu     sync.RWMutex
	dir         string
	master      []byte
	accounts    []*Account
	settings    Settings
	db          *DB
	modelStates map[string]ModelState
}

type storedFile struct {
	Version  int             `json:"version"`
	Accounts []storedAccount `json:"accounts"`
	Settings Settings        `json:"settings"`
}

// defaultClaimWindow 是新建实例（以及缺 claimWindow 字段的老配置）用的领取时段。
// 19:00 是活动常见开闸点，见 store.go 里 load() 的注释。
const defaultClaimWindow = "19-21"

type storedAccount struct {
	Account
	Secrets map[string]string `json:"secrets"`
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		dir:      dir,
		settings: Settings{Fingerprint: true, StoreBodies: true, QuotaIntervalSec: 30, DefaultConcurrency: 1, PromptMode: "append", ClaimWindow: defaultClaimWindow},
	}
	if err := s.loadMasterKey(); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	db, err := OpenDB(s.dirPath("gateway.db"))
	if err != nil {
		return nil, err
	}
	s.db = db
	if err := ensureProfileColumns(db); err != nil {
		return nil, err
	}
	if err := ensureModelStateColumns(db); err != nil {
		return nil, err
	}
	_ = db.ImportJSONL(s.dirPath("logs.jsonl"))
	if len(s.accounts) == 0 {
		before := len(s.accounts)
		err := s.ImportDesktop()
		switch {
		case err == nil:
			log.Printf("已从桌面端导入 %d 个账号（来源 %s）", len(s.accounts)-before, desktopCredentialsPath())
		case errors.Is(err, os.ErrNotExist):
			log.Printf("未发现桌面端凭据 %s，跳过自动导入", desktopCredentialsPath())
		default:
			log.Printf("桌面端凭据导入失败（%s）：%v", desktopCredentialsPath(), err)
		}
	}
	s.attachProfiles()
	if err := s.loadModelStates(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) dirPath(name string) string {
	return filepath.Join(s.dir, name)
}

func (s *Store) loadMasterKey() error {
	path := s.dirPath("master.key")
	data, err := os.ReadFile(path)
	if err == nil && len(data) == 32 {
		s.master = data
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return err
	}
	s.master = key
	return nil
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Store) encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(s.master)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, []byte(plain), nil)
	tag := sealed[len(sealed)-gcm.Overhead():]
	data := sealed[:len(sealed)-gcm.Overhead()]
	return "enc:v1:" + b64url(iv) + "." + b64url(tag) + "." + b64url(data), nil
}

func (s *Store) decrypt(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if !strings.HasPrefix(value, "enc:v1:") {
		return value, nil
	}
	parts := strings.Split(strings.TrimPrefix(value, "enc:v1:"), ".")
	if len(parts) != 3 {
		return "", errors.New("invalid ciphertext")
	}
	iv, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", err
	}
	tag, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.master)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	sealed := append(append([]byte{}, data...), tag...)
	plain, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (s *Store) load() error {
	path := s.dirPath("accounts.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var file storedFile
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	if file.Settings.QuotaIntervalSec <= 0 {
		file.Settings.QuotaIntervalSec = 30
	}
	if file.Settings.DefaultConcurrency <= 0 {
		file.Settings.DefaultConcurrency = 1
	}
	if file.Settings.PromptMode == "" {
		file.Settings.PromptMode = "append"
	}
	if !file.Settings.FingerprintSet {
		// Older files predate the field; fingerprinting is the safe default.
		file.Settings.Fingerprint = true
	}
	// ClaimWindow 的 "" 是合法值（不限时段），所以不能像上面那样按空值兜底，
	// 得看 JSON 里到底有没有这个 key——没有才是老文件，补上默认的 19-21。
	//
	// 默认给三段而不是两段：活动多半在 19:00 开闸，19:03 那轮抢名额，20:03 补
	// 首轮失败的号，21:03 兜住「晚一两个小时才开」的活动。已经领到的号在本地
	// 比对后直接跳过，不花时间，所以多排一轮几乎不增加成本。
	var keyProbe struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(data, &keyProbe) == nil {
		if _, ok := keyProbe.Settings["claimWindow"]; !ok {
			file.Settings.ClaimWindow = defaultClaimWindow
		}
	}
	s.settings = file.Settings
	s.accounts = nil
	for _, sa := range file.Accounts {
		acc := sa.Account
		for key, value := range sa.Secrets {
			plain, err := s.decrypt(value)
			if err != nil {
				continue
			}
			switch key {
			case "zcodeJwt":
				acc.ZcodeJWT = plain
			case "accessToken":
				acc.AccessToken = plain
			case "projectToken":
				acc.ProjectToken = plain
			}
		}
		if acc.Models == nil {
			acc.Models = map[string]*UsageTotals{}
		}
		s.accounts = append(s.accounts, &acc)
	}
	sort.SliceStable(s.accounts, func(i, j int) bool {
		if s.accounts[i].Priority != s.accounts[j].Priority {
			return s.accounts[i].Priority < s.accounts[j].Priority
		}
		return s.accounts[i].CreatedAt < s.accounts[j].CreatedAt
	})
	s.normalizePrioritiesLocked()
	return nil
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	s.settings.FingerprintSet = true
	file := storedFile{Version: 1, Settings: s.settings}
	for _, acc := range s.accounts {
		sa := storedAccount{Account: *acc, Secrets: map[string]string{}}
		if acc.ZcodeJWT != "" {
			enc, err := s.encrypt(acc.ZcodeJWT)
			if err != nil {
				return err
			}
			sa.Secrets["zcodeJwt"] = enc
		}
		if acc.AccessToken != "" {
			enc, err := s.encrypt(acc.AccessToken)
			if err != nil {
				return err
			}
			sa.Secrets["accessToken"] = enc
		}
		if acc.ProjectToken != "" {
			enc, err := s.encrypt(acc.ProjectToken)
			if err != nil {
				return err
			}
			sa.Secrets["projectToken"] = enc
		}
		sa.ZcodeJWT = ""
		sa.AccessToken = ""
		sa.ProjectToken = ""
		file.Accounts = append(file.Accounts, sa)
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.dirPath("accounts.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.dirPath("accounts.json"))
}

func (s *Store) appendLog(e *LogEntry) {
	if s.db != nil {
		_ = s.db.InsertLog(e)
	}
}
func (s *Store) Accounts() []*Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Account, len(s.accounts))
	copy(out, s.accounts)
	return out
}

func (s *Store) FindByUser(provider, userID string) *Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, acc := range s.accounts {
		if acc.Provider == provider && acc.User.ID == userID {
			copy := *acc
			return &copy
		}
	}
	return nil
}

func (s *Store) GetAccount(id string) *Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			copy := *acc
			return &copy
		}
	}
	return nil
}

func (s *Store) sortedLocked() []*Account {
	out := make([]*Account, len(s.accounts))
	copy(out, s.accounts)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

func (s *Store) normalizePrioritiesLocked() {
	for i, acc := range s.accounts {
		acc.Priority = i + 1
	}
}

func (s *Store) SetActive(id string) {
	s.mu.Lock()
	s.settings.ActiveAccountID = id
	s.mu.Unlock()
}

func (s *Store) MarkExhausted(id string, until time.Time, reason string) {
	s.mu.Lock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			acc.ExhaustedUntil = until.Unix()
			acc.LastError = reason
			acc.LastErrorAt = time.Now().Unix()
			if s.settings.ActiveAccountID == id {
				s.settings.ActiveAccountID = ""
			}
			break
		}
	}
	s.mu.Unlock()
	_ = s.Save()
}

// BumpRiskStrikes 记一次风控并返回累计次数；冷却时长由它决定指数退避。
func (s *Store) BumpRiskStrikes(id string) int {
	strikes := 0
	s.mu.Lock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			acc.RiskStrikes++
			strikes = acc.RiskStrikes
			break
		}
	}
	s.mu.Unlock()
	_ = s.Save()
	return strikes
}

// ResetRiskStrikes 在一次成功请求后清空风控计数，让账号回到正常退避节奏。
func (s *Store) ResetRiskStrikes(id string) {
	s.mu.Lock()
	changed := false
	for _, acc := range s.accounts {
		if acc.ID == id {
			if acc.RiskStrikes != 0 {
				acc.RiskStrikes = 0
				changed = true
			}
			break
		}
	}
	s.mu.Unlock()
	if changed {
		_ = s.Save()
	}
}

// SetClaimBlocked 记录该账号下次可以再试领取的时间（0 = 清空）。
func (s *Store) SetClaimBlocked(id string, until int64) {
	s.mu.Lock()
	changed := false
	for _, acc := range s.accounts {
		if acc.ID == id {
			if acc.ClaimBlockedUntil != until {
				acc.ClaimBlockedUntil = until
				changed = true
			}
			break
		}
	}
	s.mu.Unlock()
	if changed {
		_ = s.Save()
	}
}

// DisableAccount 把凭据失效的账号停用，避免每轮都拿它去撞一次 401。
func (s *Store) DisableAccount(id, reason string) {
	s.mu.Lock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			acc.Enabled = false
			acc.LastError = reason
			acc.LastErrorAt = time.Now().Unix()
			if s.settings.ActiveAccountID == id {
				s.settings.ActiveAccountID = ""
			}
			break
		}
	}
	s.mu.Unlock()
	_ = s.Save()
}

// NoteFailure 只记原因不冷却：用于 429/验证码这类「账号没坏」的失败。
func (s *Store) NoteFailure(id, reason string) {
	s.mu.Lock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			acc.LastError = reason
			acc.LastErrorAt = time.Now().Unix()
			break
		}
	}
	s.mu.Unlock()
}

// UpdateAccount applies fn to the account and persists the result. The bool
// reports whether the account exists; a failed write is logged instead of
// being returned, so a disk error never reads as "account not found".
func (s *Store) UpdateAccount(id string, fn func(*Account)) bool {
	var saveErr error
	found := false
	s.mu.Lock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			fn(acc)
			saveErr = s.saveLocked()
			found = true
			break
		}
	}
	s.mu.Unlock()
	// 落盘失败要记日志，但不能持锁打：log 自己也有锁，持着账号锁去拿它，
	// 跟任何「先打日志再改账号」的路径叠起来就是锁序风险。
	if saveErr != nil {
		log.Printf("保存账号 %s 失败：%v（内存已更新，落盘未生效）", id, saveErr)
	}
	return found
}

func (s *Store) UpdateAccountMemory(id string, fn func(*Account)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			fn(acc)
			return true
		}
	}
	return false
}

func (s *Store) AddAccount(acc *Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc.ID == "" {
		acc.ID = randomID()
	}
	if acc.CreatedAt == 0 {
		acc.CreatedAt = time.Now().Unix()
	}
	if acc.Priority == 0 {
		acc.Priority = len(s.accounts) + 1
	}
	if acc.Models == nil {
		acc.Models = map[string]*UsageTotals{}
	}
	profile := s.EnsureProfile(acc)
	// Persist even when the caller supplied the profile (OAuth flow), so the
	// identity used at login is the one stored for later traffic.
	_ = s.saveProfile(acc.ID, *profile, acc.Concurrency, acc.LastActivationDate)
	s.accounts = append(s.accounts, acc)
	sort.SliceStable(s.accounts, func(i, j int) bool {
		if s.accounts[i].Priority != s.accounts[j].Priority {
			return s.accounts[i].Priority < s.accounts[j].Priority
		}
		return s.accounts[i].CreatedAt < s.accounts[j].CreatedAt
	})
	s.normalizePrioritiesLocked()
	if s.settings.ActiveAccountID == "" {
		s.settings.ActiveAccountID = acc.ID
	}
	return s.saveLocked()
}

func (s *Store) DeleteAccount(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.accounts[:0]
	for _, acc := range s.accounts {
		if acc.ID != id {
			out = append(out, acc)
		}
	}
	s.accounts = out
	if s.settings.ActiveAccountID == id {
		s.settings.ActiveAccountID = ""
	}
	if s.db != nil {
		s.db.DeleteAccountProfile(id)
		s.db.UnbindAccount(id)
	}
	s.ResetAccountModelStates(id)
	_ = s.saveLocked()
}

func (s *Store) Logs(limit int, status string, accountID string) []*LogEntry {
	if s.db == nil {
		return nil
	}
	out, err := s.db.Logs(limit, status, accountID)
	if err != nil {
		return nil
	}
	for _, e := range out {
		e.RequestBody = ""
		e.ResponseBody = ""
	}
	return out
}

func (s *Store) GetLog(id string) *LogEntry {
	if s.db == nil {
		return nil
	}
	e, err := s.db.GetLog(id)
	if err != nil {
		return nil
	}
	return e
}

func (s *Store) TodayTotals() (requests, total int, u Usage) {
	if s.db == nil {
		return 0, 0, Usage{}
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	return s.db.TodayTotals(start)
}

func (s *Store) AccountTodayStats() map[string]*TodayStats {
	if s.db == nil {
		return map[string]*TodayStats{}
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	return s.db.AccountStats(start)
}
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

// effectiveConcurrencyLocked resolves the per-account limit while s.mu is held.
func (s *Store) effectiveConcurrencyLocked(acc *Account) int {
	if acc != nil && acc.Concurrency > 0 {
		return clampConcurrency(acc.Concurrency)
	}
	if s.settings.DefaultConcurrency > 0 {
		return clampConcurrency(s.settings.DefaultConcurrency)
	}
	return 1
}

// EffectiveConcurrency is the limit actually applied to an account: its own
// setting when present, otherwise the global default.
func (s *Store) EffectiveConcurrency(acc *Account) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.effectiveConcurrencyLocked(acc)
}

// UpdateSettings 先落盘、成功后才算数。
//
// 为什么不是「先改内存再尽力落盘」：写失败时界面显示改成功、进程也按新值跑，
// 但重启后又变回旧值——用户会以为设置随机丢失。现在失败就回滚内存并记日志，
// 至少行为是可预期的（等于这次修改没发生）。
func (s *Store) UpdateSettings(fn func(*Settings)) {
	s.mu.Lock()
	prev := s.settings
	fn(&s.settings)
	if err := s.saveLocked(); err != nil {
		s.settings = prev
		s.mu.Unlock()
		log.Printf("保存设置失败：%v（已回滚内存）", err)
		return
	}
	s.mu.Unlock()
}

func (s *Store) Summaries() []*AccountSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	today := s.AccountTodayStats()
	now := time.Now()
	out := make([]*AccountSummary, 0, len(s.accounts))
	for _, acc := range s.sortedLocked() {
		out = append(out, s.summaryLocked(acc, today[acc.ID], now))
	}
	return out
}

// SummaryFor 是单个账号的摘要，和 Summaries() 走同一套口径——列表和单账号
// 接口各算一套状态的话，迟早会漂成两种说法。
func (s *Store) SummaryFor(id string) *AccountSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	today := s.AccountTodayStats()
	now := time.Now()
	for _, acc := range s.accounts {
		if acc.ID == id {
			return s.summaryLocked(acc, today[id], now)
		}
	}
	return nil
}

// summaryLocked 只在持有 s.mu 时调用。
func (s *Store) summaryLocked(acc *Account, stats *TodayStats, now time.Time) *AccountSummary {
	status := "可用"
	if !acc.Enabled {
		status = "已禁用"
	} else if acc.Quota.Granted > 0 && acc.Quota.Remaining <= 0 {
		status = "额度耗尽"
	} else if acc.Quota.Granted == 0 && len(acc.Quota.Pending) > 0 {
		// 已领到套餐，但 effective_at 还没到，上游还没建 balance 桶。
		status = "待生效"
	} else if acc.ExhaustedUntil > now.Unix() {
		status = "冷却中"
	}
	if stats == nil {
		stats = &TodayStats{}
	}
	var platform, osVersion, screen, deviceMid string
	if acc.Profile != nil {
		platform = acc.Profile.Platform + "-" + acc.Profile.Arch
		osVersion = acc.Profile.OSVersion
		screen = acc.Profile.Screen
		deviceMid = acc.Profile.DeviceMid
	}
	lastUsed := acc.LastUsedAt
	if stats.LastUsed > lastUsed {
		lastUsed = stats.LastUsed
	}
	return &AccountSummary{
		ID:                   acc.ID,
		Label:                acc.Label,
		Provider:             acc.Provider,
		Mode:                 acc.Mode,
		Priority:             acc.Priority,
		Enabled:              acc.Enabled,
		Status:               status,
		Concurrency:          normalizeConcurrency(acc.Concurrency),
		ModelStates:          s.ModelStatesFor(acc.ID),
		User:                 acc.User,
		Quota:                acc.Quota,
		LastError:            acc.LastError,
		ExhaustedUntil:       acc.ExhaustedUntil,
		ClaimBlockedUntil:    acc.ClaimBlockedUntil,
		LastUsedAt:           lastUsed,
		CreatedAt:            acc.CreatedAt,
		Usage:                acc.Usage,
		Today:                *stats,
		ConcurrencyEffective: s.effectiveConcurrencyLocked(acc),
		Platform:             platform,
		OSVersion:            osVersion,
		Screen:               screen,
		DeviceMid:            deviceMid,
	}
}

func (s *Store) AccountsForRefresh() []*Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Account, 0, len(s.accounts))
	for _, acc := range s.accounts {
		out = append(out, acc)
	}
	return out
}

// ---------- desktop credential import ----------

func desktopKeys() [][]byte {
	if secret := os.Getenv("ZCODE_CREDENTIAL_SECRET"); secret != "" {
		sum := sha256.Sum256([]byte(secret))
		return [][]byte{sum[:]}
	}
	platform := runtime.GOOS
	if platform == "windows" {
		platform = "win32" // Node's process.platform value used by ZCode.
	}
	home, _ := os.UserHomeDir()
	names := []string{}
	if u, err := user.Current(); err == nil {
		names = append(names, u.Username)
		if i := strings.LastIndexAny(u.Username, `\/`); i >= 0 {
			names = append(names, u.Username[i+1:])
		}
	}
	if v := os.Getenv("USERNAME"); v != "" {
		names = append(names, v)
	}
	seen := map[string]bool{}
	var keys [][]byte
	for _, name := range names {
		secret := fmt.Sprintf("zcode-credential-fallback:%s:%s:%s", platform, home, name)
		if seen[secret] {
			continue
		}
		seen[secret] = true
		sum := sha256.Sum256([]byte(secret))
		keys = append(keys, sum[:])
	}
	return keys
}

// decryptDesktop 解 ZCode 桌面端的两种凭据格式：
//   - enc:v1:<iv>.<tag>.<data>：旧版，密钥由 desktopKeys() 派生；
//   - enc:v2:<os|env>:<fingerprint>:<iv>.<tag>.<data>：4.2.x 起的新版。
//     os 源的密钥在系统凭据管理器里（Windows：<sha256(凭据文件绝对路径)>.
//     "ZCode Credential Encryption"）；env 源来自 ZCODE_CREDENTIAL_SECRET。
//
// 解不了必须报错，绝不能把密文原样当 JWT 存进账号（否则所有请求 401、面板显示无套餐）。
func decryptDesktop(value string, keys [][]byte, credentialPath string) (string, error) {
	if strings.HasPrefix(value, "enc:v2:") {
		return decryptDesktopV2(value, credentialPath)
	}
	if !strings.HasPrefix(value, "enc:v1:") {
		return value, nil
	}
	payload := strings.TrimPrefix(value, "enc:v1:")
	var lastErr error
	for _, key := range keys {
		plain, err := decryptDesktopPayload(payload, key)
		if err == nil {
			return plain, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("invalid desktop ciphertext")
	}
	return "", lastErr
}

func decryptDesktopPayload(payload string, key []byte) (string, error) {
	parts := strings.Split(payload, ".")
	if len(parts) != 3 {
		return "", errors.New("invalid desktop ciphertext")
	}
	iv, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", err
	}
	tag, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	sealed := append(append([]byte{}, data...), tag...)
	plain, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func decryptDesktopV2(value, credentialPath string) (string, error) {
	parts := strings.SplitN(strings.TrimPrefix(value, "enc:v2:"), ":", 3)
	if len(parts) != 3 {
		return "", errors.New("invalid desktop v2 ciphertext")
	}
	source, fingerprint, payload := parts[0], parts[1], parts[2]
	var key []byte
	switch source {
	case "os":
		if runtime.GOOS != "windows" {
			return "", errors.New("桌面端凭据是 enc:v2:os 格式：密钥在导入机器的系统凭据管理器里，当前主机无法解密；请在原 Windows 机器上用网关导入，或导出明文 JWT 后批量导入")
		}
		k, err := readWindowsCredential(credentialPath)
		if err != nil {
			return "", err
		}
		key = k
	case "env":
		secret := os.Getenv("ZCODE_CREDENTIAL_SECRET")
		if secret == "" {
			if file := strings.TrimSpace(os.Getenv("ZCODE_CREDENTIAL_SECRET_FILE")); file != "" {
				data, err := os.ReadFile(file)
				if err != nil {
					return "", fmt.Errorf("读取 ZCODE_CREDENTIAL_SECRET_FILE 失败: %w", err)
				}
				secret = string(data)
			}
		}
		if secret == "" {
			return "", errors.New("桌面端凭据是 enc:v2:env 格式，需要设置 ZCODE_CREDENTIAL_SECRET 或 ZCODE_CREDENTIAL_SECRET_FILE")
		}
		sum := sha256.Sum256([]byte(secret))
		key = sum[:]
	default:
		return "", fmt.Errorf("不支持的桌面端凭据加密来源: %s", source)
	}
	sum := sha256.Sum256(key)
	if hex.EncodeToString(sum[:])[:24] != fingerprint {
		return "", errors.New("桌面端凭据指纹不匹配：系统凭据管理器里的密钥不对，或凭据文件不是这台机器生成的")
	}
	return decryptDesktopPayload(payload, key)
}

// desktopCredentialsPath 是 ZCode 桌面端存放登录凭据的位置，导入账号时读它。
func desktopCredentialsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".zcode", "v2", "credentials.json")
}

func (s *Store) ImportDesktop() error {
	path := desktopCredentialsPath()
	if path == "" {
		return os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var file map[string]string
	if err := json.Unmarshal(raw, &file); err != nil {
		return err
	}
	keys := desktopKeys()
	decryptAny := func(name string) (string, error) {
		value, ok := file[name]
		if !ok {
			return "", os.ErrNotExist
		}
		return decryptDesktop(value, keys, path)
	}
	zcodeJWT, err := decryptAny("zcodejwttoken")
	if err != nil {
		return err
	}
	if strings.HasPrefix(zcodeJWT, "enc:") || !looksLikeJWT(zcodeJWT) {
		return errors.New("桌面端凭据解密失败：zcodejwttoken 仍是密文或不是合法 JWT；请在当前 Windows 用户下运行网关，或设置 ZCODE_CREDENTIAL_SECRET")
	}
	accessToken, _ := decryptAny("oauth:zai:access_token")
	userInfoRaw, _ := decryptAny("oauth:zai:user_info")
	providerRaw, _ := decryptAny("oauth:active_provider")
	provider := strings.TrimSpace(providerRaw)
	if provider == "" {
		provider = "zai"
	}
	var userInfo UserInfo
	if userInfoRaw != "" {
		var parsed struct {
			UserID string `json:"user_id"`
			Email  string `json:"email"`
			Name   string `json:"name"`
			Avatar string `json:"avatar"`
		}
		if json.Unmarshal([]byte(userInfoRaw), &parsed) == nil {
			userInfo = UserInfo{ID: parsed.UserID, Email: parsed.Email, Name: parsed.Name, Avatar: parsed.Avatar}
		}
	}
	if userInfo.ID == "" {
		userInfo.ID = "imported-" + randomID()
	}
	var project *ProjectLocation
	for name, value := range file {
		const prefix = "project-key-location:v1:"
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		decodedName, err := urlDecode(name[len(prefix):])
		if err != nil {
			continue
		}
		var meta []any
		if json.Unmarshal([]byte(decodedName), &meta) != nil || len(meta) < 6 {
			continue
		}
		plain, err := decryptDesktop(value, keys, path)
		if err != nil {
			continue
		}
		var detail struct {
			OrganizationID string `json:"organizationId"`
			ProjectID      string `json:"projectId"`
			APIKeyID       string `json:"apiKeyId"`
		}
		if json.Unmarshal([]byte(plain), &detail) != nil {
			continue
		}
		origin, _ := meta[0].(string)
		family, _ := meta[1].(string)
		project = &ProjectLocation{
			OrganizationID: detail.OrganizationID,
			ProjectID:      detail.ProjectID,
			APIKeyID:       detail.APIKeyID,
			Origin:         origin,
			Family:         family,
		}
		break
	}
	label := userInfo.Name
	if label == "" {
		label = userInfo.Email
	}
	if label == "" {
		label = "本机账号"
	}
	if existing := s.FindByUser(provider, userInfo.ID); existing != nil {
		s.UpdateAccount(existing.ID, func(a *Account) {
			a.ZcodeJWT = zcodeJWT
			a.AccessToken = accessToken
			if project != nil {
				a.Project = project
			}
			a.LastError = ""
			a.ExhaustedUntil = 0
		})
		return nil
	}
	acc := &Account{
		Label:       label,
		Provider:    provider,
		Mode:        "start-plan",
		User:        userInfo,
		Project:     project,
		Priority:    len(s.accounts) + 1,
		Enabled:     true,
		CreatedAt:   time.Now().Unix(),
		ZcodeJWT:    zcodeJWT,
		AccessToken: accessToken,
		Models:      map[string]*UsageTotals{},
	}
	return s.AddAccount(acc)
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b64url(b)
}

func urlDecode(s string) (string, error) {
	// The credential key uses percent-encoding, not plus-as-space.
	return url.PathUnescape(s)
}
