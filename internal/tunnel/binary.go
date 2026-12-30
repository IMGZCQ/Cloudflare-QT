// Package tunnel 管理 cloudflared 可执行文件与临时隧道进程。
package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"cfquicktunnel/internal/config"
)

// githubURL cloudflared 官方 latest 下载地址模板
const githubURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/%s"

// defaultMirrors 下载源前缀，按优先级排列（实测国内直连速度），
// 空串表示 GitHub 官方直连，放在最后兜底。
// 可用 CFQT_MIRRORS 覆盖：逗号分隔的前缀列表，填 off/direct 表示只用官方源。
var defaultMirrors = []string{
	"https://gh.catmak.name/",
	"https://ghproxy.imciel.com/",
	"https://gh.monlor.com/",
	"https://github.tbap.top/",
	"https://ghfast.top/",
	"https://cdn.gh-proxy.com/",
	"",
}

// minBinarySize cloudflared 实际体积在 30MB 以上，
// 用来识别加速源返回的错误页面等异常响应
const minBinarySize = 5 << 20

// srcTimeout 单个下载源的整体超时
const srcTimeout = 10 * time.Minute

// 测速参数：正式下载前对各源并发采样，按速度降序重排
const (
	// probeSampleSize 每源采样 1MB
	probeSampleSize = 1 << 20
	// probeMinSample 采样低于此值判为错误页/异常源
	probeMinSample = 64 << 10
	// probeSrcTimeout 单源测速超时
	probeSrcTimeout = 8 * time.Second
	// probeTotalTimeout 整体测速超时
	probeTotalTimeout = 10 * time.Second
)

// latestVersionURL GitHub releases latest 接口，用于获取最新版本号
const latestVersionURL = "https://api.github.com/repos/cloudflare/cloudflared/releases/latest"

// versionCacheTTL 最新版本号缓存时长，避免频繁请求 GitHub API
const versionCacheTTL = 1 * time.Hour

// downloadClient 缩短连接与响应头超时，让失效的源尽快失败以便切换下一个
var downloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	},
}

// BinaryStatus cloudflared 可执行文件状态
type BinaryStatus struct {
	Path        string `json:"path"`
	Ready       bool   `json:"ready"`
	Version     string `json:"version"`
	Downloading bool   `json:"downloading"`
	Progress    int    `json:"progress"`
	Message     string `json:"message"`
}

type binary struct {
	mu          sync.Mutex
	downloading bool
	progress    int
	message     string
	version     string
	callbacks   []func() // 下载完成后的回调（由 Manager 注册，用于重试待启动隧道）

	latest    string    // 缓存的最新版本号
	latestAt  time.Time // 缓存时间
	latestErr error     // 上次查询失败的错误
	latestMu  sync.Mutex
}

// onReady 注册下载完成回调，由 Manager 在初始化时调用
func (b *binary) onReady(f func()) {
	b.mu.Lock()
	b.callbacks = append(b.callbacks, f)
	b.mu.Unlock()
}

// notifyReady 通知所有回调（在锁外执行，避免回调里拿锁死锁）
func (b *binary) notifyReady() {
	b.mu.Lock()
	callbacks := make([]func(), len(b.callbacks))
	copy(callbacks, b.callbacks)
	b.mu.Unlock()
	for _, f := range callbacks {
		f()
	}
}

// assetName 按当前平台推导 release 资产名
func assetName() (string, error) {
	switch runtime.GOOS {
	case "linux":
		switch runtime.GOARCH {
		case "amd64", "arm64", "arm", "386":
			return "cloudflared-linux-" + runtime.GOARCH, nil
		}
	case "windows":
		switch runtime.GOARCH {
		case "amd64", "386":
			return "cloudflared-windows-" + runtime.GOARCH + ".exe", nil
		}
	}
	return "", fmt.Errorf("暂不支持自动下载 %s/%s，请手动放置 cloudflared 到 %s",
		runtime.GOOS, runtime.GOARCH, config.CloudflaredPath())
}

// Status 返回可执行文件状态
func (b *binary) Status() BinaryStatus {
	b.mu.Lock()
	defer b.mu.Unlock()

	path := config.CloudflaredPath()
	st := BinaryStatus{
		Path:        path,
		Downloading: b.downloading,
		Progress:    b.progress,
		Message:     b.message,
		Version:     b.version,
	}
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Size() > 0 {
		st.Ready = true
		if st.Version == "" {
			st.Version = probeVersion(path)
			b.version = st.Version
		}
	}
	return st
}

// Ensure 确保可执行文件就绪，缺失时自动下载
func (b *binary) Ensure(ctx context.Context) error {
	if st := b.Status(); st.Ready {
		return nil
	}
	return b.Download(ctx)
}

// Download 下载 cloudflared 并立即安装（用于首次就绪，此时无隧道运行）
func (b *binary) Download(ctx context.Context) error {
	if err := b.DownloadToTemp(ctx); err != nil {
		return err
	}
	if err := b.Install(); err != nil {
		return err
	}
	// 下载成功：通知 Manager 重试因等待二进制而失败的隧道
	b.notifyReady()
	return nil
}

// DownloadToTemp 下载最新版本到临时文件，不替换正在使用的可执行文件。
// 更新流程用它在不停隧道的情况下先完成下载。
func (b *binary) DownloadToTemp(ctx context.Context) error {
	asset, err := assetName()
	if err != nil {
		return err
	}

	b.mu.Lock()
	if b.downloading {
		b.mu.Unlock()
		return fmt.Errorf("正在下载中，请稍候")
	}
	b.downloading = true
	b.progress = 0
	b.message = "开始下载 " + asset
	b.mu.Unlock()

	err = b.doDownload(ctx, asset)

	b.mu.Lock()
	b.downloading = false
	if err != nil {
		b.message = "下载失败: " + err.Error()
	} else {
		b.progress = 100
		// message 已由 doDownload 写入命中的下载源
	}
	b.mu.Unlock()
	return err
}

// binaryBackupSuffix 更新前旧内核的备份后缀；更新失败或重启校验失败时据此自动回滚
const binaryBackupSuffix = ".bak"

// probeBinaryVersion 可在测试中替换，用于模拟新内核校验成功/失败
var probeBinaryVersion = probeVersion

// VerifyDownload 在停止现有隧道前检查已下载的临时文件是否为可运行的新内核。
// Windows 下临时文件带 .download 后缀无法直接执行，安装后会由 Install 校验并回滚。
func (b *binary) VerifyDownload() error {
	dst := filepath.Clean(config.CloudflaredPath())
	tmp := dst + ".download"
	info, err := os.Stat(tmp)
	if err != nil {
		return fmt.Errorf("没有待安装的更新文件")
	}
	if info.IsDir() || info.Size() < minBinarySize {
		return fmt.Errorf("待安装内核体积异常（%d 字节）", info.Size())
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if probeBinaryVersion(tmp) == "" {
		os.Remove(tmp)
		return fmt.Errorf("新内核无法运行（版本检查失败），未停止现有隧道")
	}
	return nil
}

// Verify 检查当前已安装的 cloudflared 是否仍可执行，用于更新后判断隧道启动失败是否由内核引起
func (b *binary) Verify() error {
	dst := filepath.Clean(config.CloudflaredPath())
	info, err := os.Stat(dst)
	if err != nil {
		return fmt.Errorf("cloudflared 可执行文件缺失: %w", err)
	}
	if info.IsDir() || info.Size() < minBinarySize {
		return fmt.Errorf("cloudflared 可执行文件体积异常（%d 字节）", info.Size())
	}
	if probeBinaryVersion(dst) == "" {
		return fmt.Errorf("cloudflared 可执行文件无法运行（版本检查失败）")
	}
	return nil
}

// Install 用已下载的临时文件替换 cloudflared 可执行文件。
// 替换前备份旧内核；新内核权限设置或可执行校验失败时自动恢复旧内核并返回错误。
// 调用前必须确保没有 cloudflared 进程在运行（Windows 下无法覆盖正在运行的文件）。
func (b *binary) Install() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	version, err := installBinaryFile(config.CloudflaredPath())
	if err != nil {
		return err
	}
	b.version = version
	return nil
}

// Rollback 用更新时保留的备份恢复旧内核（需先停止所有 cloudflared 隧道）
func (b *binary) Rollback() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	version, err := rollbackBinaryFile(config.CloudflaredPath())
	if err != nil {
		return err
	}
	b.version = version
	return nil
}

// installBinaryFile 安装新内核并在校验失败时自动恢复旧内核；成功返回新内核版本信息
func installBinaryFile(dst string) (string, error) {
	dst = filepath.Clean(dst)
	tmp := dst + ".download"
	if _, err := os.Stat(tmp); err != nil {
		return "", fmt.Errorf("没有待安装的更新文件")
	}
	backup := dst + binaryBackupSuffix
	os.Remove(backup)
	hadOld := false
	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, backup); err != nil {
			return "", fmt.Errorf("备份旧内核失败: %w", err)
		}
		hadOld = true
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		if hadOld {
			_ = os.Rename(backup, dst)
		}
		return "", err
	}
	restore := func(cause error) error {
		_ = os.Remove(dst)
		if !hadOld {
			return cause
		}
		if err := os.Rename(backup, dst); err != nil {
			return fmt.Errorf("%w；恢复旧内核失败: %v", cause, err)
		}
		_ = os.Chmod(dst, 0o755)
		return fmt.Errorf("%w，已自动恢复旧内核", cause)
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		return "", restore(fmt.Errorf("设置内核权限失败: %w", err))
	}
	if info, err := os.Stat(dst); err != nil || info.IsDir() || info.Size() < minBinarySize {
		return "", restore(fmt.Errorf("新内核文件异常"))
	}
	version := probeBinaryVersion(dst)
	if version == "" {
		return "", restore(fmt.Errorf("新内核无法运行（版本检查失败）"))
	}
	return version, nil
}

// rollbackBinaryFile 用备份恢复旧内核；成功返回旧内核版本信息
func rollbackBinaryFile(dst string) (string, error) {
	dst = filepath.Clean(dst)
	backup := dst + binaryBackupSuffix
	if _, err := os.Stat(backup); err != nil {
		return "", fmt.Errorf("没有可回滚的旧内核备份")
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("移除新内核失败: %w", err)
	}
	if err := os.Rename(backup, dst); err != nil {
		return "", fmt.Errorf("恢复旧内核失败: %w", err)
	}
	_ = os.Chmod(dst, 0o755)
	version := probeBinaryVersion(dst)
	if version == "" {
		return "", fmt.Errorf("旧内核校验失败")
	}
	return version, nil
}

// mirrors 返回按优先级排列的下载源前缀
func mirrors() []string {
	v := strings.TrimSpace(os.Getenv(config.EnvMirrors))
	if v == "" {
		return defaultMirrors
	}
	if v == "off" || v == "direct" {
		return []string{""}
	}
	var list []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.HasSuffix(s, "/") {
			s += "/"
		}
		list = append(list, s)
	}
	// 自定义列表末尾仍保留官方源兜底
	return append(list, "")
}

// sourceName 提取源的展示名
func sourceName(prefix string) string {
	if prefix == "" {
		return "GitHub 官方"
	}
	if u, err := url.Parse(prefix); err == nil && u.Host != "" {
		return u.Host
	}
	return prefix
}

// probeSource 对单个源并发采样，返回估算速度（字节/秒）。
// 带 Range 头试探但不依赖服务器支持：200/206 都照读，读够样本即断连。
func probeSource(parent context.Context, rawURL string) (int64, error) {
	ctx, cancel := context.WithTimeout(parent, probeSrcTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", probeSampleSize-1))
	start := time.Now()
	resp, err := downloadClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("HTTP %s", resp.Status)
	}
	// 仅 200 且体积异常才判错误页；206 的 ContentLength 是分片大小，不适用
	if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength < minBinarySize {
		return 0, fmt.Errorf("响应体积异常（%d 字节），疑似错误页面", resp.ContentLength)
	}

	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, probeSampleSize))
	// 不 drain，直接取消释放连接
	cancel()
	if err != nil && n < probeMinSample {
		return 0, fmt.Errorf("采样失败（%d 字节）: %w", n, err)
	}
	if n < probeMinSample {
		return 0, fmt.Errorf("样本不足（%d 字节）", n)
	}
	elapsed := time.Since(start)
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	return n * int64(time.Second) / int64(elapsed), nil
}

// rankMirrors 并发测速后按速度降序重排下载源。
// 只负责排序，不替代 failover：测速失败的源按原优先级垫底，
// 全部失败或调用方已取消则返回原列表。
func (b *binary) rankMirrors(parent context.Context, origin string, list []string) []string {
	if len(list) <= 1 {
		return list
	}
	ctx, cancel := context.WithTimeout(parent, probeTotalTimeout)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex
	speeds := make(map[int]int64)
	done := 0

	for i, prefix := range list {
		wg.Add(1)
		go func(i int, prefix string) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}
			speed, err := probeSource(ctx, prefix+origin)
			mu.Lock()
			done++
			if err == nil {
				speeds[i] = speed
			}
			msg := fmt.Sprintf("正在测速（%d/%d）…", done, len(list))
			mu.Unlock()
			// b.mu 与 mu 不嵌套持锁
			b.mu.Lock()
			b.message = msg
			b.mu.Unlock()
		}(i, prefix)
	}
	wg.Wait()

	if parent.Err() != nil || len(speeds) == 0 {
		return list
	}

	type ranked struct {
		prefix string
		speed  int64
	}
	ok := make([]ranked, 0, len(speeds))
	var rest []string
	for i, prefix := range list {
		if speed, hit := speeds[i]; hit {
			ok = append(ok, ranked{prefix, speed})
		} else {
			rest = append(rest, prefix)
		}
	}
	// 按速度降序，同速保持原优先级（稳定排序）
	sort.SliceStable(ok, func(a, b int) bool { return ok[a].speed > ok[b].speed })

	b.mu.Lock()
	b.message = fmt.Sprintf("测速完成，最快源 %s（%.0f KB/s）",
		sourceName(ok[0].prefix), float64(ok[0].speed)/1024)
	b.mu.Unlock()

	rankedList := make([]string, 0, len(list))
	for _, r := range ok {
		rankedList = append(rankedList, r.prefix)
	}
	return append(rankedList, rest...)
}

// doDownload 先并发测速重排下载源，再按顺序逐个尝试，任一源成功即返回
func (b *binary) doDownload(ctx context.Context, asset string) error {
	if err := config.EnsureDirs(); err != nil {
		return err
	}

	origin := fmt.Sprintf(githubURL, asset)
	list := b.rankMirrors(ctx, origin, mirrors())
	var lastErr error
	for i, prefix := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := sourceName(prefix)
		b.mu.Lock()
		b.progress = 0
		b.message = fmt.Sprintf("正在从 %s 下载 %s（源 %d/%d）", name, asset, i+1, len(list))
		b.mu.Unlock()

		err := b.fetch(ctx, prefix+origin)
		if err == nil {
			b.mu.Lock()
			b.message = "已从 " + name + " 下载完成"
			b.mu.Unlock()
			return nil
		}
		lastErr = fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("所有下载源均失败，最后一个错误 %w", lastErr)
}

// fetch 从单个地址下载到临时文件（dst.download），不替换正在使用的可执行文件；
// 替换动作由 Install 统一执行，便于更新流程先下载再停机替换
func (b *binary) fetch(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, srcTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	if resp.ContentLength > 0 && resp.ContentLength < minBinarySize {
		return fmt.Errorf("响应体积异常（%d 字节），疑似错误页面", resp.ContentLength)
	}

	dst := config.CloudflaredPath()
	tmp := dst + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}

	total := resp.ContentLength
	written, err := io.Copy(f, &progressReader{r: resp.Body, total: total, onProgress: func(p int) {
		b.mu.Lock()
		b.progress = p
		b.mu.Unlock()
	}})
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil && written < minBinarySize {
		err = fmt.Errorf("下载内容不完整（%d 字节）", written)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

type progressReader struct {
	r          io.Reader
	total      int64
	read       int64
	last       int
	onProgress func(int)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 && p.total > 0 {
		p.read += int64(n)
		pct := int(p.read * 100 / p.total)
		if pct > 100 {
			pct = 100
		}
		if pct != p.last {
			p.last = pct
			p.onProgress(pct)
		}
	}
	return n, err
}

// probeVersion 执行 cloudflared --version 读取版本号
func probeVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

// LatestVersion 查询 GitHub 上 cloudflared 的最新 release 版本号，带 1 小时缓存。
// 返回形如 "2026.8.3" 的纯版本号；查询失败时返回错误。
func (b *binary) LatestVersion(ctx context.Context) (string, error) {
	b.latestMu.Lock()
	if b.latest != "" && time.Since(b.latestAt) < versionCacheTTL {
		v, err := b.latest, b.latestErr
		b.latestMu.Unlock()
		return v, err
	}
	b.latestMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestVersionURL, nil)
	if err != nil {
		return "", err
	}
	// 部分环境下未设置 UA 会被 GitHub API 拒绝
	req.Header.Set("User-Agent", "cf-quicktunnel")
	resp, err := downloadClient.Do(req)
	if err != nil {
		b.latestMu.Lock()
		b.latestErr = err
		b.latest = ""
		b.latestAt = time.Now()
		b.latestMu.Unlock()
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("GitHub API 返回 HTTP %s", resp.Status)
		b.latestMu.Lock()
		b.latestErr = err
		b.latest = ""
		b.latestAt = time.Now()
		b.latestMu.Unlock()
		return "", err
	}
	var data struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		b.latestMu.Lock()
		b.latestErr = err
		b.latest = ""
		b.latestAt = time.Now()
		b.latestMu.Unlock()
		return "", err
	}
	// tag_name 可能带 v 前缀，统一去掉
	tag := strings.TrimPrefix(data.TagName, "v")
	b.latestMu.Lock()
	b.latest = tag
	b.latestErr = nil
	b.latestAt = time.Now()
	b.latestMu.Unlock()
	return tag, nil
}

// parseVersionNumber 从 "cloudflared version 2026.8.3 (built ...)" 中提取纯版本号 "2026.8.3"
func parseVersionNumber(full string) string {
	// 形如 "cloudflared version 2026.8.3 (built 2026-08-31-10:04 UTC)"
	full = strings.TrimSpace(full)
	if i := strings.Index(full, "version "); i >= 0 {
		full = full[i+len("version "):]
	}
	if i := strings.Index(full, " "); i >= 0 {
		full = full[:i]
	}
	return strings.TrimSpace(full)
}
