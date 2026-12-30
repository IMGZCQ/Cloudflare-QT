// Package store 提供隧道配置的 JSON 持久化。
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cfquicktunnel/internal/config"
)

// 隧道类型
const (
	TypeQuick = "quick" // 快捷隧道（临时隧道，cloudflared --url，随机 trycloudflare 域名）
	TypeNamed = "named" // 命名隧道（Token 模式，ingress 由 Cloudflare 后台下发）
	TypeSrvus = "srvus" // SRV.US 隧道（SSH 远程转发，域名由 SSH 密钥与序号派生）
)

// maxSrvusIndex SRV.US 隧道序号上限（对应 ssh -R 的端口位）
const maxSrvusIndex = 65535

// TokenMask 命名隧道 Token 的脱敏占位。列表接口只下发该占位，
// 编辑时留空或原样回传占位都表示保持已保存的 Token 不变。
const TokenMask = "••••••••"

// Tunnel 一条隧道配置（临时隧道的公网地址每次启动都会变化，因此不持久化）
type Tunnel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`   // quick | named | srvus
	Token         string `json:"token"`  // 命名隧道 Token（仅 named 使用）
	Scheme        string `json:"scheme"` // http | https
	Host          string `json:"host"`   // 本地地址，如 127.0.0.1
	Port          int    `json:"port"`
	Path          string `json:"path"`          // 可选路径前缀，如 /@admin，会拼接到公网地址末尾
	EdgeIPVersion string `json:"edgeIpVersion"` // auto | 4 | 6，对应 cloudflared --edge-ip-version
	AutoStart     bool   `json:"autoStart"`
	Paused        bool   `json:"paused"`     // 暂停偏好，重启后恢复暂停状态
	SrvusIndex    int    `json:"srvusIndex"` // SRV.US 隧道序号，与 SSH 密钥共同决定公网域名，创建后不再变化
	CreatedAt     int64  `json:"createdAt"`
}

// IsNamed 是否为命名隧道（Token 模式）
func (t Tunnel) IsNamed() bool {
	return t.Type == TypeNamed
}

// IsSrvus 是否为 SRV.US 隧道（SSH 远程转发）
func (t Tunnel) IsSrvus() bool {
	return t.Type == TypeSrvus
}

// IsQuick 是否为快捷隧道（cloudflared 临时隧道）
func (t Tunnel) IsQuick() bool {
	return t.Type == TypeQuick
}

// CanPause 是否支持暂停：命名隧道的 ingress 由云端下发，本地无法插入代理层
func (t Tunnel) CanPause() bool {
	return !t.IsNamed()
}

// Target 拼出本地目标地址（快捷隧道与 SRV.US 隧道使用）；IPv6 字面量自动加方括号
func (t Tunnel) Target() string {
	host := t.Host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d%s", t.Scheme, host, t.Port, t.Path)
}

// OriginTarget 拼出不含路径和查询参数的本地目标地址，用于申请隧道时只提交协议、地址与端口。
func (t Tunnel) OriginTarget() string {
	host := t.Host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d", t.Scheme, host, t.Port)
}

// PublicURL 把保存的路径拼接到公网地址末尾；命名隧道没有本地路径，原样返回。
func (t Tunnel) PublicURL(base string) string {
	if base == "" || t.IsNamed() || t.Path == "" {
		return base
	}
	return strings.TrimRight(base, "/") + t.Path
}

// EdgeIPArg 返回 cloudflared --edge-ip-version 的参数值；空/未知值一律按 IPv4 处理
func (t Tunnel) EdgeIPArg() string {
	switch t.EdgeIPVersion {
	case "6", "auto":
		return t.EdgeIPVersion
	default:
		return "4"
	}
}

// normalizeToken 兼容用户整段粘贴安装/运行命令（如 "cloudflared.exe service install <token>"），
// 自动提取其中的 Token。Token 是命令的最后一个参数，且以 eyJ 开头（base64 编码的 JSON）。
func normalizeToken(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	// 优先取形如 Token 的参数（以 eyJ 开头且足够长），否则退回最后一个参数
	for i := len(fields) - 1; i >= 0; i-- {
		if f := strings.Trim(fields[i], `"'`); strings.HasPrefix(f, "eyJ") && len(f) > 20 {
			return f
		}
	}
	return strings.Trim(fields[len(fields)-1], `"'`)
}

// Normalize 校验并补全字段
func (t *Tunnel) Normalize() error {
	t.Name = strings.TrimSpace(t.Name)
	t.Type = strings.TrimSpace(t.Type)
	t.Token = strings.TrimSpace(t.Token)
	t.Host = strings.TrimSpace(t.Host)
	t.Scheme = strings.ToLower(strings.TrimSpace(t.Scheme))
	t.Path = strings.TrimSpace(t.Path)
	t.EdgeIPVersion = strings.TrimSpace(t.EdgeIPVersion)

	if t.Type == "" {
		t.Type = TypeQuick
	}
	if t.Type != TypeQuick && t.Type != TypeNamed && t.Type != TypeSrvus {
		return errors.New("隧道类型只支持快捷隧道、命名隧道或 SRV.US 隧道")
	}
	if t.EdgeIPVersion == "" {
		t.EdgeIPVersion = "4"
	}
	if t.EdgeIPVersion != "auto" && t.EdgeIPVersion != "4" && t.EdgeIPVersion != "6" {
		return errors.New("IP 版本只支持 auto / 4 / 6")
	}

	// 命名隧道：ingress 由 Cloudflare 后台下发，本地不填目标地址，只需 Token
	if t.Type == TypeNamed {
		// 兼容用户整段粘贴安装命令，自动提取其中的 Token
		t.Token = normalizeToken(t.Token)
		if t.Token == "" {
			return errors.New("请输入命名隧道 Token")
		}
		t.SrvusIndex = 0
		if t.Name == "" {
			t.Name = "命名隧道"
		}
		return nil
	}

	// 快捷隧道与 SRV.US 隧道都不使用 Token
	t.Token = ""
	if t.SrvusIndex < 0 || t.SrvusIndex > maxSrvusIndex {
		return errors.New("SRV.US 隧道序号需在 1-65535 之间")
	}
	if t.Scheme == "" {
		t.Scheme = "http"
	}
	if t.Scheme != "http" && t.Scheme != "https" {
		return errors.New("协议只支持 http 或 https")
	}
	if t.Host == "" {
		t.Host = "127.0.0.1"
	}
	// 兼容用户输入带方括号的 IPv6 地址（如 [::1]），统一存为不带括号的形式，由 Target() 负责补括号
	if strings.HasPrefix(t.Host, "[") && strings.HasSuffix(t.Host, "]") {
		t.Host = t.Host[1 : len(t.Host)-1]
	}
	if strings.ContainsAny(t.Host, " /\\?#") {
		return errors.New("本地地址格式不合法")
	}
	if t.Path != "" {
		if !strings.HasPrefix(t.Path, "/") {
			t.Path = "/" + t.Path
		}
		if strings.Contains(t.Path, "#") {
			return errors.New("路径格式不合法")
		}
	}
	if t.Port < 1 || t.Port > 65535 {
		return errors.New("端口需在 1-65535 之间")
	}
	if t.Name == "" {
		t.Name = t.Host + ":" + strconv.Itoa(t.Port)
	}
	return nil
}

// ParseTarget 从完整 URL 解析出 Tunnel 字段。
// 支持 http://127.0.0.1:8080/path?query 格式。
func ParseTarget(raw string) (Tunnel, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Tunnel{}, fmt.Errorf("地址解析失败: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Tunnel{}, errors.New("协议仅支持 http / https")
	}
	if u.Hostname() == "" {
		return Tunnel{}, errors.New("请输入完整地址")
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Tunnel{}, errors.New("端口需在 1-65535 之间")
		}
		port = n
	}
	path := u.EscapedPath()
	if path == "/" {
		path = ""
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return Tunnel{
		Scheme: u.Scheme,
		Host:   u.Hostname(),
		Port:   port,
		Path:   path,
	}, nil
}

type fileData struct {
	Tunnels []Tunnel `json:"tunnels"`
}

// Store 线程安全的隧道配置仓库
type Store struct {
	mu   sync.RWMutex
	path string
	data fileData
}

// Open 读取（或初始化）持久化文件
func Open() (*Store, error) {
	if err := config.EnsureDirs(); err != nil {
		return nil, err
	}
	s := &Store{path: config.StoreFile()}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, s.flush()
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", s.path, err)
		}
	}
	// 兼容老配置：补全新增字段的默认值并回写
	migrated := false
	for i := range s.data.Tunnels {
		t := &s.data.Tunnels[i]
		if t.EdgeIPVersion == "" {
			t.EdgeIPVersion = "4"
			migrated = true
		}
		if t.Type == "" {
			t.Type = TypeQuick
			migrated = true
		}
	}
	if migrated {
		if err := s.flush(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// List 返回全部隧道配置的副本
func (s *Store) List() []Tunnel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Tunnel, len(s.data.Tunnels))
	copy(out, s.data.Tunnels)
	return out
}

// Get 按 ID 查询
func (s *Store) Get(id string) (Tunnel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.data.Tunnels {
		if t.ID == id {
			return t, true
		}
	}
	return Tunnel{}, false
}

// Add 新增一条配置，返回带 ID 的结果
func (s *Store) Add(t Tunnel) (Tunnel, error) {
	if err := t.Normalize(); err != nil {
		return Tunnel{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// SRV.US 隧道必须持有唯一序号，域名由“SSH 密钥 + 序号”派生
	if t.IsSrvus() && t.SrvusIndex == 0 {
		idx, err := s.nextSrvusIndexLocked()
		if err != nil {
			return Tunnel{}, err
		}
		t.SrvusIndex = idx
	}
	t.ID = newID()
	t.CreatedAt = time.Now().Unix()
	oldTunnels := s.data.Tunnels
	s.data.Tunnels = append(oldTunnels, t)
	if err := s.flush(); err != nil {
		// 落盘失败时回滚内存变更，保持与磁盘一致
		s.data.Tunnels = oldTunnels
		return Tunnel{}, err
	}
	return t, nil
}

// Update 覆盖已有配置（ID、创建时间保持不变）
func (s *Store) Update(id string, t Tunnel) (Tunnel, error) {
	if err := t.Normalize(); err != nil {
		return Tunnel{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, exist := range s.data.Tunnels {
		if exist.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Tunnel{}, ErrNotFound
	}
	// 从快捷隧道切换为 SRV.US 隧道时补分配序号（已有序号保持不变，域名才会固定）
	if t.IsSrvus() && t.SrvusIndex == 0 {
		next, err := s.nextSrvusIndexLocked()
		if err != nil {
			return Tunnel{}, err
		}
		t.SrvusIndex = next
	}
	t.ID = id
	t.CreatedAt = s.data.Tunnels[idx].CreatedAt
	oldTunnel := s.data.Tunnels[idx]
	s.data.Tunnels[idx] = t
	if err := s.flush(); err != nil {
		// 落盘失败时回滚内存变更，保持与磁盘一致
		s.data.Tunnels[idx] = oldTunnel
		return Tunnel{}, err
	}
	return t, nil
}

// EnsureSrvusIndex 确保隧道持有持久化的 SRV.US 序号并返回最新配置。
// 快捷隧道被限流自动切换到 SRV.US 时调用：隧道类型仍保持快速隧道，但序号要立即落库，
// 这样重启或再次切换后公网域名保持不变。
func (s *Store) EnsureSrvusIndex(id string) (Tunnel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, exist := range s.data.Tunnels {
		if exist.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Tunnel{}, ErrNotFound
	}
	t := s.data.Tunnels[idx]
	if t.SrvusIndex > 0 {
		return t, nil
	}
	next, err := s.nextSrvusIndexLocked()
	if err != nil {
		return Tunnel{}, err
	}
	t.SrvusIndex = next
	s.data.Tunnels[idx] = t
	if err := s.flush(); err != nil {
		s.data.Tunnels[idx].SrvusIndex = 0
		return Tunnel{}, err
	}
	return t, nil
}

// Delete 删除配置
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.data.Tunnels {
		if t.ID == id {
			s.data.Tunnels = append(s.data.Tunnels[:i], s.data.Tunnels[i+1:]...)
			return s.flush()
		}
	}
	return ErrNotFound
}

// ErrNotFound 隧道不存在
var ErrNotFound = errors.New("隧道不存在")

// nextSrvusIndexLocked 分配未被占用的最小序号，调用前需持有 s.mu。
// 已切换为其它类型的隧道仍保留原序号，避免复用后公网域名与旧隧道冲突。
func (s *Store) nextSrvusIndexLocked() (int, error) {
	used := make(map[int]bool, len(s.data.Tunnels))
	for _, t := range s.data.Tunnels {
		if t.SrvusIndex > 0 {
			used[t.SrvusIndex] = true
		}
	}
	for i := 1; i <= maxSrvusIndex; i++ {
		if !used[i] {
			return i, nil
		}
	}
	return 0, errors.New("SRV.US 隧道数量已达上限")
}

// flush 先写临时文件再原子重命名，避免写入中断导致配置损坏
func (s *Store) flush() error {
	if s.data.Tunnels == nil {
		s.data.Tunnels = []Tunnel{}
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Clean(s.path))
}

// newID 生成随机 ID（6 字节随机数的 hex 编码），避免高并发下时间戳碰撞
func newID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 极端情况下（如系统熵池耗尽）退回到时间戳
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}
