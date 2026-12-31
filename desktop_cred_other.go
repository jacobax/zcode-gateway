//go:build !windows

package main

import "errors"

// 非 Windows 主机读不到 Windows 凭据管理器；Linux VPS 导入桌面端凭据文件时
// enc:v2:os 只能明确报错，让用户在本机解密后导入明文 JWT。
func readWindowsCredential(credentialPath string) ([]byte, error) {
	return nil, errors.New("当前主机不是 Windows，读不到系统凭据管理器里的 ZCode Credential Encryption 密钥")
}
