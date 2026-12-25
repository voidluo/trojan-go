package actions

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// hysteriaServiceName 是统一后的 Hysteria2 systemd 单元名。
	// 面板（internal/webserver/operations.go）与 CLI 都使用该名称，
	// 旧的 hysteria.service 由 takeoverLegacyHysteriaUnit 接管迁移。
	hysteriaServiceName = "trojan-go-hysteria"

	// hysteriaLegacyServiceName 是 trojan CLI 历史部署使用的旧单元名。
	hysteriaLegacyServiceName = "hysteria"

	hysteriaBinaryPath        = "/usr/local/bin/hysteria"
	hysteriaInternalTokenPath = "/var/lib/trojan-go/internal-token"
	hysteriaAdminAddr         = "127.0.0.1:8081"
)

// HysteriaCommand 是 trojan hysteria <subcommand> 的唯一安装与生命周期管理入口。
// install-hysteria.sh 与交互菜单都只调用这一套实现，避免版本、默认值、
// unit 命名和校验规则在不同入口之间漂移。
func HysteriaCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: trojan hysteria <apply|remove|status|start|stop|restart> [flags]")
	}
	switch args[0] {
	case "apply":
		return hysteriaApply(args[1:])
	case "remove":
		return hysteriaRemove()
	case "status":
		return hysteriaStatus()
	case "start", "stop", "restart":
		return hysteriaServiceControl(args[0])
	default:
		return fmt.Errorf("unknown hysteria subcommand %q", args[0])
	}
}

func hysteriaRequireRoot() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("hysteria management requires root privileges")
	}
	return nil
}

// hysteriaApply 下载二进制、生成配置、渲染 unit、启动并验证，最后更新订阅发布状态。
func hysteriaApply(args []string) error {
	if err := hysteriaRequireRoot(); err != nil {
		return err
	}
	fs := flag.NewFlagSet("hysteria apply", flag.ContinueOnError)
	listen := fs.Int("listen", 443, "UDP listen port")
	cert := fs.String("cert", "", "TLS certificate path (required)")
	key := fs.String("key", "", "TLS private key path (required)")
	control := fs.Int("control", defaultControlServicePort, "control service port")
	up := fs.Int("up", 100, "upstream bandwidth in Mbps")
	down := fs.Int("down", 500, "downstream bandwidth in Mbps")
	masquerade := fs.String("masquerade", "https://www.bilibili.com", "masquerade proxy URL")
	deployPath := fs.String("deploy-path", "/mnt/trojan-go", "deployment directory")
	force := fs.Bool("force", false, "re-download the binary even if already installed")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// 1. 下载 / 复用二进制（幂等：已存在且可执行则跳过）
	if !*force && hysteriaBinaryInstalled() {
		fmt.Println("hysteria binary already installed, skipping download (use --force to re-download)")
	} else {
		fmt.Printf("downloading hysteria %s ...\n", hysteriaVersion)
		if err := installHysteriaBinary(); err != nil {
			return err
		}
	}

	// 2. 接管旧 unit（hysteria.service -> trojan-go-hysteria.service）
	if err := takeoverLegacyHysteriaUnit(); err != nil {
		return err
	}

	// 3. 生成配置（含输入校验）
	cfg, err := buildHysteriaConfig(deploymentHysteriaConfigInput{
		ListenPort: *listen, CertPath: *cert, KeyPath: *key,
		ControlPort: *control, UpMbps: *up, DownMbps: *down, MasqueradeURL: *masquerade,
	})
	if err != nil {
		return err
	}
	configDir := filepath.Join(*deployPath, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create hysteria config dir: %w", err)
	}
	configPath := filepath.Join(configDir, "hysteria.yaml")
	if err := os.WriteFile(configPath, cfg, 0o600); err != nil {
		return fmt.Errorf("write hysteria config: %w", err)
	}

	// 4. 渲染并写入统一 unit
	unitPath := filepath.Join("/etc/systemd/system", hysteriaServiceName+".service")
	if err := os.WriteFile(unitPath, []byte(hysteriaUnitContent(*deployPath, configPath)), 0o644); err != nil {
		return fmt.Errorf("write hysteria unit: %w", err)
	}
	if err := runCmd("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}

	// 5. 启动并等待服务稳定
	if err := runCmd("systemctl", "enable", "--now", hysteriaServiceName+".service"); err != nil {
		return fmt.Errorf("start hysteria service: %w", err)
	}
	if err := waitHysteriaActive(); err != nil {
		return err
	}

	// 6. 更新订阅发布状态
	if err := updateHysteriaPublishState(true, *listen, *up, *down, *masquerade); err != nil {
		return fmt.Errorf("hysteria installed but failed to publish subscription state: %w", err)
	}

	fmt.Printf("Hysteria2 installed and published (UDP :%d)\n", *listen)
	return nil
}

// hysteriaRemove 撤销订阅发布、停止并删除 unit 与配置。
// 不删除 /usr/local/bin/hysteria：该二进制可能来自手工安装或其它管理工具，
// 避免误删非受管资源（审核 P1-5.4）。
func hysteriaRemove() error {
	if err := hysteriaRequireRoot(); err != nil {
		return err
	}

	// 1. 先撤销订阅发布，避免卸载后订阅仍指向已删除的节点
	if err := updateHysteriaPublishState(false, 443, 100, 500, ""); err != nil {
		fmt.Printf("warning: failed to unpublish subscription state: %v\n", err)
	}

	// 2. 停止并禁用服务（不存在则忽略）
	_ = runCmd("systemctl", "disable", "--now", hysteriaServiceName+".service")

	// 3. 删除统一 unit 与遗留 unit
	_ = os.Remove(filepath.Join("/etc/systemd/system", hysteriaServiceName+".service"))
	_ = os.Remove(filepath.Join("/etc/systemd/system", hysteriaLegacyServiceName+".service"))
	_ = runCmd("systemctl", "daemon-reload")

	fmt.Println("Hysteria2 uninstalled (subscription unpublished, unit/config removed, binary kept)")
	return nil
}

func hysteriaStatus() error {
	if !hysteriaBinaryInstalled() {
		fmt.Println("binary:   not installed")
	} else {
		fmt.Printf("binary:   installed at %s\n", hysteriaBinaryPath)
	}
	if _, err := os.Stat(filepath.Join("/etc/systemd/system", hysteriaServiceName+".service")); err == nil {
		out, _ := exec.Command("systemctl", "is-active", hysteriaServiceName+".service").Output()
		fmt.Printf("service:  %s\n", strings.TrimSpace(string(out)))
	} else {
		fmt.Println("service:  not installed")
	}
	return nil
}

func hysteriaServiceControl(action string) error {
	if err := hysteriaRequireRoot(); err != nil {
		return err
	}
	return runCmd("systemctl", action, hysteriaServiceName+".service")
}

func hysteriaBinaryInstalled() bool {
	if _, err := os.Stat(hysteriaBinaryPath); err != nil {
		return false
	}
	return runCmd(hysteriaBinaryPath, "version") == nil
}

// takeoverLegacyHysteriaUnit 停用并删除历史 hysteria.service，避免与统一 unit 争抢同一 UDP 端口。
func takeoverLegacyHysteriaUnit() error {
	legacyPath := filepath.Join("/etc/systemd/system", hysteriaLegacyServiceName+".service")
	if _, err := os.Stat(legacyPath); os.IsNotExist(err) {
		return nil
	}
	fmt.Println("detected legacy hysteria.service, taking over ...")
	_ = runCmd("systemctl", "disable", "--now", hysteriaLegacyServiceName+".service")
	if err := os.Remove(legacyPath); err != nil {
		return fmt.Errorf("remove legacy hysteria unit: %w", err)
	}
	return runCmd("systemctl", "daemon-reload")
}

// hysteriaUnitContent 渲染统一的 Hysteria2 systemd 单元。
// 不硬编码 control 依赖：control 不可用时认证会失败但进程不崩溃，
// 且不同部署布局下 control 单元名不同，硬编码会导致依赖缺失。
func hysteriaUnitContent(deployPath, configPath string) string {
	sandbox := serviceSandboxDirectives(true, deployPath)
	return fmt.Sprintf(`[Unit]
Description=Hysteria2 QUIC/UDP Server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s server -c %s
Restart=on-failure
RestartSec=10s
%s
[Install]
WantedBy=multi-user.target
`, hysteriaBinaryPath, configPath, sandbox)
}

func waitHysteriaActive() error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("systemctl", "is-active", hysteriaServiceName+".service").Output()
		if err == nil && strings.TrimSpace(string(out)) == "active" {
			return nil
		}
		time.Sleep(1 * time.Second)
	}
	return fmt.Errorf("hysteria service did not become active within 30s")
}

// updateHysteriaPublishState 通过带内部令牌的本机控制面 API 更新订阅发布状态，
// 复用面板已有的校验、事务与订阅缓存失效逻辑，避免独立 shell 直接写 MySQL。
func updateHysteriaPublishState(enabled bool, port, upMbps, downMbps int, masquerade string) error {
	token, err := os.ReadFile(hysteriaInternalTokenPath)
	if err != nil {
		return fmt.Errorf("read internal token: %w", err)
	}
	tokenStr := strings.TrimSpace(string(token))
	if tokenStr == "" {
		return fmt.Errorf("internal token is empty")
	}

	body := map[string]string{
		"hysteria_enabled":        strconv.FormatBool(enabled),
		"hysteria_port":           strconv.Itoa(port),
		"hysteria_up_mbps":        strconv.Itoa(upMbps),
		"hysteria_down_mbps":      strconv.Itoa(downMbps),
		"hysteria_masquerade_url": masquerade,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("http://%s/internal/control/v1/settings/hysteria", hysteriaAdminAddr)
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", tokenStr)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("update publish state: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update publish state: HTTP %d", resp.StatusCode)
	}
	return nil
}

// HysteriaMenuInstall 交互式安装/更新 Hysteria2（菜单入口，收集参数后调用唯一引擎）。
func HysteriaMenuInstall() {
	if os.Geteuid() != 0 {
		fmt.Println("\033[31m错误：安装 Hysteria2 需要 sudo 权限！\033[0m")
		return
	}
	listen := getStdin("请输入 Hysteria2 监听端口 (默认 443): ", "Enter Hysteria2 listen port (default 443): ")
	if listen == "" {
		listen = "443"
	}
	cert := getStdin("请输入 TLS 证书路径: ", "Enter TLS cert path: ")
	key := getStdin("请输入 TLS 私钥路径: ", "Enter TLS key path: ")
	up := getStdin("请输入上行带宽 Mbps (默认 100): ", "Enter upstream Mbps (default 100): ")
	if up == "" {
		up = "100"
	}
	down := getStdin("请输入下行带宽 Mbps (默认 500): ", "Enter downstream Mbps (default 500): ")
	if down == "" {
		down = "500"
	}
	masquerade := getStdin("请输入伪装 URL (默认 https://www.bilibili.com): ", "Enter masquerade URL (default https://www.bilibili.com): ")
	if masquerade == "" {
		masquerade = "https://www.bilibili.com"
	}
	deployPath := getStdin("请输入部署路径 (默认 /mnt/trojan-go): ", "Enter deploy path (default /mnt/trojan-go): ")
	if deployPath == "" {
		deployPath = "/mnt/trojan-go"
	}

	err := HysteriaCommand([]string{
		"apply", "--listen", listen, "--cert", cert, "--key", key,
		"--up", up, "--down", down, "--masquerade", masquerade, "--deploy-path", deployPath,
	})
	if err != nil {
		fmt.Printf("\033[31m安装 Hysteria2 失败: %v\033[0m\n", err)
		return
	}
	fmt.Println("✓ Hysteria2 安装成功")
}

// HysteriaMenuRemove 交互式卸载 Hysteria2。
func HysteriaMenuRemove() {
	if os.Geteuid() != 0 {
		fmt.Println("\033[31m错误：卸载 Hysteria2 需要 sudo 权限！\033[0m")
		return
	}
	confirm := getStdin("确认卸载 Hysteria2？只会移除运行组件并撤销订阅发布，不删除用户和流量数据 (y/N): ", "Uninstall Hysteria2? Only removes runtime components and unpublishes subscription, keeps user/traffic data (y/N): ")
	if confirm != "y" && confirm != "Y" {
		fmt.Println("已取消")
		return
	}
	if err := HysteriaCommand([]string{"remove"}); err != nil {
		fmt.Printf("\033[31m卸载 Hysteria2 失败: %v\033[0m\n", err)
		return
	}
	fmt.Println("✓ Hysteria2 卸载成功")
}
