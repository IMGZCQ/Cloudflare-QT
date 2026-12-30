package tunnel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"cfquicktunnel/internal/config"
)

// urlPattern 匹配 cloudflared 输出里的临时隧道地址，捕获子域标签（如 xxx-yyy）
var urlPattern = regexp.MustCompile(`https://([a-z0-9][a-z0-9-]*)\.trycloudflare\.com`)

// registeredPattern 匹配命名隧道与 Cloudflare 边缘连接建立的日志（命名隧道没有临时域名输出）
var registeredPattern = regexp.MustCompile(`Registered tunnel connection`)

// configPattern 匹配命名隧道云端下发配置的日志行，捕获其中转义后的 JSON 配置（含 ingress 主机名）
var configPattern = regexp.MustCompile(`Updated to new configuration config="(.*)"`)

// cloudflaredProvider 通过 cloudflared 子进程建立隧道
type cloudflaredProvider struct {
	deps providerDeps

	mu          sync.Mutex
	cmd         *exec.Cmd
	pid         int
	stopping    bool
	failReason  string
	rateLimited bool
	err         error

	done     chan struct{}
	doneOnce sync.Once
}

func newCloudflaredProvider(deps providerDeps) provider {
	return &cloudflaredProvider{deps: deps, done: make(chan struct{})}
}

// Start 拉起 cloudflared，等待临时域名或连接注册成功
func (p *cloudflaredProvider) Start(ctx context.Context) (string, error) {
	cfg := p.deps.cfg
	baseArgs := []string{"tunnel", "--no-autoupdate", "--protocol", "auto", "--edge-ip-version", cfg.EdgeIPArg(), "--retries", "20"}
	var args []string
	if cfg.IsNamed() {
		args = append(baseArgs, "run", "--token", cfg.Token)
	} else {
		args = append(baseArgs, "--url", p.deps.localAddr)
	}

	cmd := exec.Command(config.CloudflaredPath(), args...)
	hideWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}

	p.mu.Lock()
	p.cmd = cmd
	p.pid = cmd.Process.Pid
	stopping := p.stopping
	p.mu.Unlock()
	if stopping {
		_ = cmd.Process.Kill()
	}

	if cfg.IsNamed() {
		p.deps.logf("启动 cloudflared 命名隧道（Token 模式）")
	} else {
		p.deps.logf("启动 cloudflared，目标 " + cfg.OriginTarget())
	}

	readyCh := make(chan string, 1)
	go p.scanOutput(stdout, readyCh)
	go p.scanOutput(stderr, readyCh)
	go p.reap(cmd)

	select {
	case url := <-readyCh:
		return url, nil
	case <-p.done:
		// 进程可能在地址输出后立即退出，优先采用已就绪的地址
		select {
		case url := <-readyCh:
			return url, nil
		default:
		}
		return "", p.Err()
	case <-time.After(startWaitURL):
		p.Stop()
		if cfg.IsNamed() {
			return "", errors.New("等待命名隧道连接超时，请检查 Token 是否正确")
		}
		return "", errors.New("等待隧道地址超时，请查看日志")
	case <-ctx.Done():
		p.Stop()
		return "", ctx.Err()
	}
}

func (p *cloudflaredProvider) Stop() {
	p.mu.Lock()
	cmd := p.cmd
	p.stopping = true
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := terminate(cmd.Process); err != nil {
		_ = cmd.Process.Kill()
	}
}

func (p *cloudflaredProvider) PID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pid
}

func (p *cloudflaredProvider) Done() <-chan struct{} { return p.done }

func (p *cloudflaredProvider) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// reap 回收子进程并记录退出原因
func (p *cloudflaredProvider) reap(cmd *exec.Cmd) {
	waitErr := cmd.Wait()

	p.mu.Lock()
	if p.cmd != cmd {
		p.mu.Unlock()
		return
	}
	p.cmd = nil
	p.pid = 0
	reason := p.failReason
	limited := p.rateLimited
	var outErr error
	if reason != "" {
		if limited {
			outErr = &rateLimitError{msg: reason}
		} else {
			outErr = errors.New(reason)
		}
	} else if waitErr != nil {
		outErr = fmt.Errorf("cloudflared 异常退出: %w", waitErr)
	}
	p.err = outErr
	p.mu.Unlock()

	p.doneOnce.Do(func() { close(p.done) })
}

// scanOutput 逐行读取 cloudflared 输出，记录日志并提取隧道就绪信号。
// 快捷隧道就绪信号为临时域名；命名隧道无域名输出，就绪信号为空串（以连接注册成功为准）。
func (p *cloudflaredProvider) scanOutput(r io.Reader, readyCh chan<- string) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	named := p.deps.cfg.IsNamed()
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		p.deps.logf(line)
		if reason := classifyFailure(line); reason != "" {
			p.mu.Lock()
			p.failReason = reason
			// 标记为限流失败，启动结束后据此决定是否退避重试
			p.rateLimited = true
			p.mu.Unlock()
		}
		if url := quickTunnelURL(line); url != "" {
			select {
			case readyCh <- url:
			default:
			}
		} else if named {
			if host := parseHostname(line); host != "" {
				// 云端下发配置里带公网主机名，据此自动获知命名隧道的访问地址
				u := "https://" + host
				p.deps.setURL(u)
				select {
				case readyCh <- u:
				default:
				}
			} else if registeredPattern.MatchString(line) {
				select {
				case readyCh <- "":
				default:
				}
			}
		}
	}
	// 检查 Scanner 读取错误，避免静默丢失输出
	if err := sc.Err(); err != nil {
		p.deps.logf(fmt.Sprintf("scan output error: %v", err))
	}
}

// ingressConfig 云端下发的 ingress 配置（只关心公网主机名）
type ingressConfig struct {
	Ingress []struct {
		Hostname string `json:"hostname"`
	} `json:"ingress"`
}

// parseHostname 从“Updated to new configuration”日志行中提取第一个公网主机名；无法解析返回空串。
// 日志里的 config 是转义后的 JSON 字符串（形如 config="{\"ingress\":[...]}"），需先反转义再解析。
func parseHostname(line string) string {
	m := configPattern.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	raw, err := strconv.Unquote(`"` + m[1] + `"`)
	if err != nil {
		return ""
	}
	var cfg ingressConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return ""
	}
	for _, rule := range cfg.Ingress {
		if rule.Hostname != "" {
			return rule.Hostname
		}
	}
	return ""
}

// reservedQuickHosts trycloudflare.com 下的固定域名（API/官网等），不是 cloudflared 分配的临时子域
var reservedQuickHosts = map[string]bool{
	"api": true, "www": true, "login": true, "dash": true, "account": true,
	"update": true, "cdn": true, "static": true, "docs": true, "support": true,
	"status": true, "blog": true, "help": true, "developers": true,
}

// errorLinePattern 匹配 cloudflared 错误日志：级别标记、失败文案或 HTTP 报错
var errorLinePattern = regexp.MustCompile(`(?i)\b(ERR|ERRO|ERROR|FATAL|FAILED)\b|http status \d{3}`)

// isErrorOutput 判断该行是否为错误输出。
// 错误行里的地址（如请求失败的 API 端点）不是隧道地址，不能据此判定隧道就绪。
func isErrorOutput(line string) bool {
	return classifyFailure(line) != "" || errorLinePattern.MatchString(line)
}

// quickTunnelURL 从输出行中提取临时隧道地址；错误行或非随机子域返回空串。
// 必须排除错误输出：限流报错形如 Post "https://api.trycloudflare.com/tunnel": HTTP status 429 …
func quickTunnelURL(line string) string {
	if isErrorOutput(line) {
		return ""
	}
	m := urlPattern.FindStringSubmatch(line)
	if m == nil || !isQuickTunnelLabel(m[1]) {
		return ""
	}
	return "https://" + m[1] + ".trycloudflare.com"
}

// isQuickTunnelLabel 判断子域标签是否为 cloudflared 随机分配的隧道名：
// 随机名由多个单词用连字符拼接且较长，固定域名（api、www、update 等）较短且不含连字符
func isQuickTunnelLabel(label string) bool {
	if label == "" || reservedQuickHosts[label] {
		return false
	}
	return strings.Contains(label, "-") || len(label) >= 8
}

// classifyFailure 从 cloudflared 输出中识别明确的失败原因，返回友好提示；无法识别返回空串
func classifyFailure(line string) string {
	lower := strings.ToLower(line)
	// 429 + 1015：trycloudflare 快速隧道限流
	if strings.Contains(line, "429") && strings.Contains(line, "1015") {
		return "Cloudflare 资源受限，暂时无法分配新隧道（429），请稍后再试"
	}
	if strings.Contains(lower, "provisioning failed") && strings.Contains(line, "429") {
		return "Cloudflare 资源受限，暂时无法分配新隧道（429），请稍后再试"
	}
	return ""
}
