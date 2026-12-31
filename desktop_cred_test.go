package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// encryptDesktopV2ForTest 按 ZCode 4.2.x 的格式造一条 enc:v2 密文。
func encryptDesktopV2ForTest(plain, secret, source string) string {
	key := sha256.Sum256([]byte(secret))
	fpSum := sha256.Sum256(key[:])
	fp := hex.EncodeToString(fpSum[:])[:24]
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	iv := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(iv)
	sealed := gcm.Seal(nil, iv, []byte(plain), nil)
	tag := sealed[len(sealed)-gcm.Overhead():]
	data := sealed[:len(sealed)-gcm.Overhead()]
	payload := base64.RawURLEncoding.EncodeToString(iv) + "." +
		base64.RawURLEncoding.EncodeToString(tag) + "." +
		base64.RawURLEncoding.EncodeToString(data)
	return "enc:v2:" + source + ":" + fp + ":" + payload
}

func TestDecryptDesktopV2Env(t *testing.T) {
	const secret = "unit-test-credential-secret"
	t.Setenv("ZCODE_CREDENTIAL_SECRET", secret)
	plain := "eyJhbGciOiJIUzI1NiJ9.eyJ1c2VyX2lkIjoidTEifQ.sig"
	value := encryptDesktopV2ForTest(plain, secret, "env")
	got, err := decryptDesktop(value, nil, "")
	if err != nil {
		t.Fatalf("decryptDesktop v2 env: %v", err)
	}
	if got != plain {
		t.Fatalf("plaintext = %q, want %q", got, plain)
	}
}

func TestDecryptDesktopV2BadFingerprint(t *testing.T) {
	const secret = "unit-test-credential-secret"
	t.Setenv("ZCODE_CREDENTIAL_SECRET", secret)
	value := encryptDesktopV2ForTest("hello", secret, "env")
	parts := strings.SplitN(value, ":", 5)
	if len(parts) != 5 {
		t.Fatalf("bad test ciphertext: %q", value)
	}
	parts[3] = strings.Repeat("0", 24)
	if _, err := decryptDesktop(strings.Join(parts, ":"), nil, ""); err == nil {
		t.Fatal("fingerprint mismatch should fail")
	}
}

func TestDecryptDesktopV2OSOnNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 会去读凭据管理器，不在单测里跑")
	}
	value := encryptDesktopV2ForTest("hello", "unit-test-credential-secret", "os")
	if _, err := decryptDesktop(value, nil, "/tmp/credentials.json"); err == nil {
		t.Fatal("enc:v2:os on non-Windows must fail with a clear error")
	} else if !strings.Contains(err.Error(), "enc:v2:os") && !strings.Contains(err.Error(), "系统凭据") {
		t.Fatalf("error should explain the OS keyring limitation, got %v", err)
	}
}

// 桌面端凭据文件直接塞进「导入备份」时，必须 400 拒绝，不能把 enc:v2:os 密文
// 当 JWT 存进账号（2026-12-31 线上事故：所有上游请求 401、面板显示无套餐）。
func TestRestoreRejectsEncryptedDesktopCredentials(t *testing.T) {
	store := newTestStore(t, "dst")
	server := NewServer(store, mustUpstream(t), "http://test")
	payload := portablePayload{Accounts: []portableAccount{{
		Label:    "本机账号",
		Provider: "enc:v2:os:f015f0c13ba3a60d53238506:" + "a.b.c",
		Mode:     "start-plan",
		User:     UserInfo{ID: "user-1"},
		Enabled:  true,
		ZcodeJWT: "enc:v2:os:f015f0c13ba3a60d53238506:" + "a.b.c",
	}}}
	bundle, err := sealPortable(payload, "pass1234")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"passphrase": "pass1234", "bundle": bundle})
	rec := httptest.NewRecorder()
	server.handleRestoreAccounts(rec, httptest.NewRequest(http.MethodPost, "/api/accounts/restore", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("restore with desktop ciphertext should be 400, got %d %s", rec.Code, rec.Body.String())
	}
	if store.FindByUser("zai", "user-1") != nil {
		t.Fatal("encrypted credential must not be imported as an account")
	}
}
