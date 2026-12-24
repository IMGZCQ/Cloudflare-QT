package tunnel

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"cfquicktunnel/internal/config"
)

const (
	srvusKeyFile   = "id_ed25519"
	srvusHostsFile = "known_hosts"
)

// srvusSSHMu 串行化密钥生成与 known_hosts 读写，避免多条隧道同时首次启动时竞争
var srvusSSHMu sync.Mutex

// srvusSSHConfigFiles 确保 SSH 密钥与 known_hosts 已生成，返回签名器与主机密钥校验回调。
// 密钥与 known_hosts 都放在程序数据目录的 ssh 子目录下，随数据目录一起备份即可保持域名不变。
func srvusSSHConfigFiles() (ssh.Signer, ssh.HostKeyCallback, error) {
	srvusSSHMu.Lock()
	defer srvusSSHMu.Unlock()

	dir := config.SSHDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("创建 SSH 目录失败: %w", err)
	}
	signer, err := loadOrCreateSSHKey(filepath.Join(dir, srvusKeyFile))
	if err != nil {
		return nil, nil, err
	}
	return signer, srvusHostKeyTOFU(filepath.Join(dir, srvusHostsFile)), nil
}

// srvusStageKey 生成并校验新的 SRV.US 共用 SSH 密钥，写入独立临时文件但不替换现有密钥。
// 调用方在停止隧道后再用 srvusCommitKey 原子替换；生成失败时现有密钥与运行状态不受影响。
func srvusStageKey() (string, error) {
	srvusSSHMu.Lock()
	defer srvusSSHMu.Unlock()

	dir := config.SSHDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建 SSH 目录失败: %w", err)
	}
	stage := filepath.Join(dir, srvusKeyFile+".next")
	_ = os.Remove(stage)
	_ = os.Remove(stage + ".tmp")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "cfquicktunnel")
	if err != nil {
		return "", err
	}
	raw := pem.EncodeToMemory(block)
	if _, err := ssh.ParsePrivateKey(raw); err != nil {
		return "", fmt.Errorf("校验新 SSH 密钥失败: %w", err)
	}
	if err := writeFileAtomic(stage, raw, 0o600); err != nil {
		_ = os.Remove(stage)
		return "", fmt.Errorf("写入新 SSH 密钥失败: %w", err)
	}
	return stage, nil
}

// srvusCommitKey 用已生成的新密钥原子替换 SRV.US 共用的 SSH 密钥。
// 公网域名由密钥与序号共同派生，换密钥后所有 SRV.US 隧道都会得到全新域名；
// known_hosts 保留，用于继续校验 srv.us 主机密钥以防中间人。
// 替换失败时旧密钥保持不变并清理临时文件，调用方可用旧密钥恢复隧道。
func srvusCommitKey(stage string) error {
	srvusSSHMu.Lock()
	defer srvusSSHMu.Unlock()

	path := filepath.Join(config.SSHDir(), srvusKeyFile)
	if err := os.Rename(stage, path); err != nil {
		_ = os.Remove(stage)
		return fmt.Errorf("替换 SSH 密钥失败: %w", err)
	}
	_ = os.Remove(path + ".tmp")
	return nil
}

// loadOrCreateSSHKey 读取已有密钥；不存在时生成 ed25519 密钥并以 OpenSSH 格式落盘
func loadOrCreateSSHKey(path string) (ssh.Signer, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		signer, perr := ssh.ParsePrivateKey(raw)
		if perr != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", path, perr)
		}
		return signer, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "cfquicktunnel")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	return ssh.NewSignerFromKey(priv)
}

// srvusHostKeyTOFU 首次连接时信任并记录 srv.us 主机密钥，之后按记录校验
func srvusHostKeyTOFU(path string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		srvusSSHMu.Lock()
		defer srvusSSHMu.Unlock()

		known, err := readKnownHost(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if known != nil {
			if !bytes.Equal(known.Marshal(), key.Marshal()) {
				return fmt.Errorf("srv.us 主机密钥与 %s 记录不一致，可能存在中间人风险；确认无误后删除该文件重试", path)
			}
			return nil
		}

		line := fmt.Sprintf("%s %s %s\n", srvusHostName, key.Type(), base64.StdEncoding.EncodeToString(key.Marshal()))
		if err := appendFile(path, []byte(line), 0o600); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", path, err)
		}
		return nil
	}
}

// srvusHostName known_hosts 中记录的主机名（与 SSH 目标一致）
const srvusHostName = "srv.us"

// readKnownHost 从 known_hosts 读取 srv.us 的主机公钥；文件存在但没有记录时返回 nil
func readKnownHost(path string) (ssh.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != srvusHostName {
			continue
		}
		blob, derr := base64.StdEncoding.DecodeString(fields[2])
		if derr != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", path, derr)
		}
		key, kerr := ssh.ParsePublicKey(blob)
		if kerr != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", path, kerr)
		}
		return key, nil
	}
	return nil, nil
}

// writeFileAtomic 先写临时文件再重命名，避免生成密钥时中断留下半截文件
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// appendFile 追加写入并保证文件权限
func appendFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
