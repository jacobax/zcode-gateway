//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// Windows 凭据管理器里 ZCode 桌面端保存的密钥：
//
//	目标 = <sha256(credentials.json 绝对路径) hex>.<"ZCode Credential Encryption">
//	值   = UTF-16LE 的 43 字符 base64url，解码后是 32 字节 AES-256-GCM 密钥。
//
// 和客户端 @napi-rs/keyring 的 AsyncEntry("ZCode Credential Encryption", sha256(path).hex) 对应。
const desktopV2CredentialService = "ZCode Credential Encryption"

type winCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        syscall.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

var (
	advapi32      = syscall.NewLazyDLL("advapi32.dll")
	procCredReadW = advapi32.NewProc("CredReadW")
	procCredFreeW = advapi32.NewProc("CredFree")
)

func readWindowsCredential(credentialPath string) ([]byte, error) {
	if strings.TrimSpace(credentialPath) == "" {
		return nil, errors.New("缺少桌面端凭据文件路径，无法定位系统凭据管理器里的密钥")
	}
	abs, err := filepath.Abs(credentialPath)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(abs))
	account := hex.EncodeToString(sum[:])
	target := account + "." + desktopV2CredentialService
	targetPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return nil, err
	}
	var credPtr unsafe.Pointer
	r1, _, callErr := syscall.Syscall6(
		procCredReadW.Addr(),
		4,
		uintptr(unsafe.Pointer(targetPtr)),
		1, // CRED_TYPE_GENERIC
		0,
		uintptr(unsafe.Pointer(&credPtr)),
		0,
		0,
	)
	if r1 == 0 {
		if callErr != syscall.Errno(0) {
			return nil, fmt.Errorf("读取 Windows 凭据管理器失败（%s）: %v", target, callErr)
		}
		return nil, fmt.Errorf("Windows 凭据管理器里没有 %s", target)
	}
	defer procCredFreeW.Call(uintptr(credPtr))
	cred := (*winCredential)(credPtr)
	if cred.CredentialBlob == nil || cred.CredentialBlobSize == 0 {
		return nil, errors.New("Windows 凭据管理器里的密钥是空的")
	}
	blob := unsafe.Slice(cred.CredentialBlob, cred.CredentialBlobSize)
	u16 := make([]uint16, 0, len(blob)/2)
	for i := 0; i+1 < len(blob); i += 2 {
		u16 = append(u16, uint16(blob[i])|uint16(blob[i+1])<<8)
	}
	secret := strings.TrimRight(string(utf16.Decode(u16)), "\x00")
	key, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(secret))
	if err != nil {
		return nil, fmt.Errorf("系统凭据里的密钥不是 base64url: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("系统凭据里的密钥长度是 %d，需要 32 字节", len(key))
	}
	return key, nil
}
