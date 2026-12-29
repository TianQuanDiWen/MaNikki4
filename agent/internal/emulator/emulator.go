package emulator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TianQuanDiWen/MaNikki4/agent/internal/runtimepath"
)

const (
	vmTimeout         = 60 * time.Second
	defaultADBAddress = "127.0.0.1:16384"
	pretaskName       = "__MXU_PRETASK__启动模拟器与游戏"
	loginEntry        = "登陆游戏"
)

var knownExecutables = []string{
	"MuMuNxMain.exe",
	"MuMuPlayer.exe",
	"MuMuManager.exe",
	"NemuPlayer.exe",
}

// Run 启动供 MXU Controller 前置执行的预任务。
func Run(args []string) error {
	flags := flag.NewFlagSet("pretask", flag.ContinueOnError)
	root := flags.String("root", ".", "project root containing maafw and resource")
	if err := flags.Parse(args); err != nil {
		return err
	}

	paths, err := runtimepath.Resolve(*root)
	if err != nil {
		return fmt.Errorf("resolve runtime path: %w", err)
	}

	cfg, err := loadConfig(paths.Root)
	if err != nil {
		return fmt.Errorf("读取模拟器配置: %w", err)
	}
	var opts muMuOptions
	if remaining := flags.Args(); len(remaining) > 0 {
		if err := json.Unmarshal([]byte(remaining[len(remaining)-1]), &opts); err != nil {
			return fmt.Errorf("读取预任务选项: %w", err)
		}
	}
	resource, login, err := mxuSelection(filepath.Dir(paths.Resource), cfg.Controller)
	if err != nil {
		return err
	}
	explicit := cmp.Or(opts.Server, os.Getenv("PI_RESOURCE"))
	if explicit != "" && (appResource(explicit) == "" || resource != "" && resource != appResource(explicit)) {
		return errors.New("指定区服与 MXU 活动资源不一致或无法识别")
	}
	if resource == "" {
		if opts.MuMuConfig != nil && explicit == "" {
			return errors.New("缺少 MXU 活动队列，无法确认当前区服")
		}
		resource = appResource(cmp.Or(explicit, cfg.Resource, "官服"))
		if resource == "" {
			return errors.New("无法确认当前区服")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), vmTimeout)
	defer cancel()
	cli, err := resolveMuMuCLI(ctx, paths.Root, true, opts.path(), cfg.Option.path(), cfg.ADB.Path)
	if err != nil {
		return err
	}
	adb := resolveADBPath(paths.Lib, cli, cfg.ADB.Path)
	if adb == "" {
		return errors.New("未找到可用的 adb.exe，请检查环境")
	}
	addr := cmp.Or(cfg.ADB.Address, defaultADBAddress)
	if err := ensureEmulatorRunning(ctx, cli, adb, addr, cfg.ADB.Config.Extras.MuMu.Index); err != nil {
		return fmt.Errorf("启动/连接模拟器失败: %w", err)
	}

	// MXU 不提交预任务的 entry。只有已核实的紧随登陆才可接手拉起。
	if opts.MuMuConfig != nil && login {
		return nil
	}
	return launchWithoutLogin(ctx, paths.Resource, adb, addr, resource)
}

type muMuOptions struct {
	Path       string `json:"mumu_path"`
	MuMuConfig *struct {
		Path string `json:"mumu_path"`
	} `json:"MuMuConfig"`
	Server string `json:"ServerOption"`
}

func (o muMuOptions) path() string {
	if o.MuMuConfig != nil {
		return strings.TrimSpace(cmp.Or(o.Path, o.MuMuConfig.Path))
	}
	return strings.TrimSpace(o.Path)
}

func appResource(name string) string {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "官服", "国服", "CN":
		return "官服"
	case "台服", "TW", "TW_GP":
		return "台服"
	default:
		return ""
	}
}

// 路径只定位管理程序，实例身份另由官方列表核对。只有启动允许选择并回填路径。
func resolveMuMuCLI(ctx context.Context, root string, allowDialog bool, hints ...string) (string, error) {
	for _, path := range hints {
		if cli := findMuMuCli(path); cli != "" {
			return cli, nil
		}
	}
	path := findPathFromRunningProcess(ctx)
	if path == "" {
		path = findPathFromRegistry(ctx)
	}
	if path == "" {
		path = findPathFromDefaultProgramFiles()
	}
	cli := findMuMuCli(path)
	if cli == "" && allowDialog {
		var err error
		path, err = openFileDialog(ctx)
		if err != nil {
			return "", err
		}
		cli = findMuMuCli(path)
	}
	if cli == "" {
		return "", errors.New("未找到 MuMu CLI，无法确认目标实例")
	}
	if allowDialog {
		if err := savePathToConfig(root, path); err != nil {
			fmt.Printf("[Emulator] 警告: 写回配置文件失败: %v\n", err)
		}
	}
	return cli, nil
}

// findPathFromRunningProcess 查询系统中正在运行的 MuMu 进程路径
func findPathFromRunningProcess(ctx context.Context) string {
	psCmd := `Get-Process | Where-Object { $_.ProcessName -match '^(MuMuNxMain|MuMuPlayer|MuMuManager|NemuPlayer)$' } | Select-Object -ExpandProperty Path -First 1`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", psCmd)
	if out, err := cmd.Output(); err == nil {
		p := strings.TrimSpace(string(out))
		if p != "" && fileExists(p) {
			return p
		}
	}
	return ""
}

// findPathFromRegistry 查询 Windows 注册表中的关联指令与安装目录
func findPathFromRegistry(ctx context.Context) string {
	assocKeys := []string{
		`HKLM\SOFTWARE\Classes\MuMuPlayer.apk\shell\open\command`,
		`HKCU\Software\Classes\MuMuPlayer.apk\shell\open\command`,
		`HKLM\SOFTWARE\Classes\Applications\Nemux.exe\shell\open\command`,
		`HKCU\Software\Classes\Applications\Nemux.exe\shell\open\command`,
	}
	for _, key := range assocKeys {
		if out, err := exec.CommandContext(ctx, "reg", "query", key, "/ve").Output(); err == nil {
			if exe := extractExeFromCmd(string(out)); exe != "" {
				return exe
			}
		}
	}

	regKeys := []string{
		`HKLM\SOFTWARE\NetEase\MuMuPlayer-12.0`,
		`HKCU\Software\NetEase\MuMuPlayer-12.0`,
		`HKLM\SOFTWARE\NetEase\MuMuPlayer`,
		`HKCU\Software\NetEase\MuMuPlayer`,
	}
	for _, key := range regKeys {
		for _, v := range []string{"InstallDir", "AppPath"} {
			if out, err := exec.CommandContext(ctx, "reg", "query", key, "/v", v).Output(); err == nil {
				val := parseRegValue(string(out))
				if fileExists(val) {
					return val
				}
				if exe := searchKnownExeInDir(val); exe != "" {
					return exe
				}
			}
		}
	}
	return ""
}

// extractExeFromCmd 从注册表命令串（如 "C:\path\app.exe" -i "%1"）提取有效 exe
func extractExeFromCmd(output string) string {
	val := parseRegValue(output)
	if val == "" {
		return ""
	}
	val = strings.Trim(val, `"`)
	lower := strings.ToLower(val)
	if idx := strings.Index(lower, ".exe"); idx != -1 {
		candidate := strings.Trim(val[:idx+4], `"`)
		if fileExists(candidate) {
			return candidate
		}
	}
	return ""
}

func parseRegValue(output string) string {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && (fields[1] == "REG_SZ" || fields[1] == "REG_EXPAND_SZ") {
			return strings.Join(fields[2:], " ")
		}
	}
	return ""
}

// findPathFromDefaultProgramFiles 检查标准 ProgramFiles 路径
func findPathFromDefaultProgramFiles() string {
	progRoots := []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramW6432")}
	subDirs := []string{`Netease\MuMuPlayer-12.0`, `Netease\MuMu Player 12`, `Netease\MuMuPlayer`, `MuMu\emulator\nemu9`}
	for _, root := range progRoots {
		if root == "" {
			continue
		}
		for _, sub := range subDirs {
			if exe := searchKnownExeInDir(filepath.Join(root, sub)); exe != "" {
				return exe
			}
		}
	}
	return ""
}

// searchFileInDirs 在 baseDir 及其各级子目录/相对路径中探测目标文件
func searchFileInDirs(baseDir, fileName string, relativeDirs ...string) string {
	for _, rel := range append([]string{""}, relativeDirs...) {
		p := filepath.Clean(filepath.Join(baseDir, rel, fileName))
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func searchKnownExeInDir(dir string) string {
	for _, name := range knownExecutables {
		if p := searchFileInDirs(dir, name, "nx_main", "shell", "EmulatorShell"); p != "" {
			return p
		}
	}
	return ""
}

func findMuMuCli(mumuPath string) string {
	if mumuPath == "" {
		return ""
	}
	if !fileExists(mumuPath) {
		mumuPath = searchKnownExeInDir(mumuPath)
		if mumuPath == "" {
			return ""
		}
	}
	return searchFileInDirs(filepath.Dir(mumuPath), "mumu-cli.exe", "..", "nx_main", "../nx_main", "../../nx_main")
}

func resolveADBPath(libDir, mumuPath, cfgADBPath string) string {
	if cfgADBPath != "" && fileExists(cfgADBPath) {
		return cfgADBPath
	}
	if p := searchFileInDirs(filepath.Dir(mumuPath), "adb.exe", "nx_main", "shell", "../nx_main", "../shell"); p != "" {
		return p
	}
	if p := filepath.Join(libDir, "adb.exe"); fileExists(p) {
		return p
	}
	if p, err := exec.LookPath("adb.exe"); err == nil {
		return p
	}
	return ""
}

// openFileDialog 借助轻量 PowerShell WinForms 呼出原生置顶文件选择框（TopMost=true）
func openFileDialog(ctx context.Context) (string, error) {
	psCmd := `Add-Type -AssemblyName System.Windows.Forms; $f = New-Object System.Windows.Forms.OpenFileDialog; $f.Title = '请选择 MuMu 模拟器主程序 (如 MuMuNxMain.exe 或 MuMuPlayer.exe)'; $f.Filter = 'MuMu可执行程序 (*.exe)|MuMu*.exe;Nemu*.exe;*.exe|所有文件 (*.*)|*.*'; $t = New-Object System.Windows.Forms.Form; $t.TopMost = $true; if ($f.ShowDialog($t) -eq [System.Windows.Forms.DialogResult]::OK) { Write-Output $f.FileName }`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	res := strings.TrimSpace(string(out))
	if res == "" {
		return "", errors.New("用户取消选择模拟器路径")
	}
	return res, nil
}

// 停机时官方列表没有端口，只能按已核实的编号开机；设备上线后再核对映射。
func ensureEmulatorRunning(ctx context.Context, cli, adb, addr string, declared *int) error {
	port, err := localADBPort(addr)
	if err != nil {
		return err
	}
	infos, err := queryVMList(ctx, cli)
	if err != nil {
		return err
	}
	index, err := instanceIndex(infos, declared, port, true)
	if err != nil {
		return err
	}
	cold := infos[index].ADBPort == nil
	if cold {
		if err := verifyStoppedPort(cli, index, port); err != nil {
			return err
		}
		fmt.Printf("[Emulator] 启动实例 %d (%s)\n", index, addr)
		if _, err := runMuMuCommand(ctx, cli, "control", "-v", strconv.Itoa(index), "launch"); err != nil {
			return err
		}
	}
	for {
		_, _ = runMuMuCommand(ctx, adb, "connect", addr)
		if cold {
			state, err := runMuMuCommand(ctx, adb, "-s", addr, "get-state")
			if err == nil && strings.TrimSpace(string(state)) == "device" {
				infos, err = queryVMList(ctx, cli)
				if err != nil {
					return err
				}
				if _, err := instanceIndex(infos, &index, port, false); err != nil {
					return err
				}
				cold = false
			}
		}
		if !cold {
			out, err := runMuMuCommand(ctx, adb, "-s", addr, "shell", "getprop", "sys.boot_completed")
			if err == nil && strings.TrimSpace(string(out)) == "1" {
				fmt.Printf("[Emulator] 确认实例 %d (%s) 系统已就绪\n", index, addr)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

// 停机 CLI 不返回地址；只读目标配置验证端口，不能把启动后超时当身份探测。
func verifyStoppedPort(cli string, index, port int) error {
	path := filepath.Join(muMuInstallDir(cli), "vms", fmt.Sprintf("MuMuPlayer-12.0-%d", index), "configs", "vm_config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("无法确认停止的 MuMu 实例 %d 的 ADB 端口: %w", index, err)
	}
	var cfg struct {
		VM struct {
			NAT struct {
				PortForward struct {
					ADB struct {
						HostPort any `json:"host_port"`
					} `json:"adb"`
				} `json:"port_forward"`
			}
		}
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("无法读取 MuMu 实例 %d 的 ADB 端口: %w", index, err)
	}
	if fmt.Sprint(cfg.VM.NAT.PortForward.ADB.HostPort) != strconv.Itoa(port) {
		return fmt.Errorf("MuMu 实例 %d 的 ADB 端口与配置地址不匹配（请求 %d）", index, port)
	}
	return nil
}

// 单选启动时还没有 Maa Controller。沿用同一对 Pipeline 动作，不再探测/重试游戏进程。
func launchWithoutLogin(ctx context.Context, resource, adb, addr, server string) error {
	data, err := os.ReadFile(filepath.Join(resource, "pipeline", "登陆游戏.json"))
	if err != nil {
		return err
	}
	var nodes map[string]struct {
		Action struct{ Param struct{ Package, Cmd string } }
	}
	if err := json.Unmarshal(data, &nodes); err != nil {
		return err
	}
	name := "公共：唤起官服"
	if server == "台服" {
		name = "公共：唤起台服"
	}
	param := nodes[name].Action.Param
	cmd := param.Cmd
	if param.Package != "" {
		cmd = "am start -n " + param.Package
	}
	if cmd == "" {
		return fmt.Errorf("缺少 %s 动作", name)
	}
	fmt.Printf("[Emulator] 单独启动：%s\n", name)
	_, err = runMuMuCommand(ctx, adb, "-s", addr, "shell", cmd)
	return err
}

// resolveConfigPath 统一管理配置文件优先级探测与目标目录创建
func resolveConfigPath(projectRoot string, ensureDir bool) string {
	candidates := []string{
		filepath.Join(projectRoot, "config", "maa_pi_config.json"),
		filepath.Join(projectRoot, "assets", "config", "maa_pi_config.json"),
	}
	for _, p := range candidates {
		if fileExists(p) {
			return p
		}
	}
	target := candidates[0]
	if ensureDir {
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
	}
	return target
}

// 在开机之前读同一份 MXU 快照；maa_pi_config.resource 是工具旧配置，不覆盖 MXU 当前资源。
func mxuSelection(project, controller string) (string, bool, error) {
	data, err := os.ReadFile(filepath.Join(project, "config", "mxu-MaNikki4.json"))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var cfg struct {
		Instances []struct {
			ID, ResourceName, ControllerName string
			Tasks                            []struct {
				TaskName            string
				Enabled             *bool
				EnabledByController map[string]bool
			}
		}
		LastActiveInstanceID  string
		InterfaceTaskSnapshot []string
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", false, err
	}
	found := false
	var resource, first string
	var pretask, consistent bool
	for _, inst := range cfg.Instances {
		if cfg.LastActiveInstanceID == "" || inst.ID != cfg.LastActiveInstanceID {
			continue
		}
		if found || inst.ControllerName == "" || (controller != "" && controller != inst.ControllerName) {
			return "", false, errors.New("MXU 活动实例或控制器冲突")
		}
		found, consistent = true, true
		resource, controller = inst.ResourceName, inst.ControllerName
		for _, task := range inst.Tasks {
			enabled, ok := task.EnabledByController[controller]
			if task.TaskName == "" || !ok || task.Enabled == nil || enabled != *task.Enabled {
				consistent = false
				break
			}
			if !enabled {
				continue
			}
			if task.TaskName == pretaskName {
				pretask = true
			} else if first == "" {
				first = task.TaskName
			}
		}
	}
	if !found || (resource != "官服" && resource != "台服") {
		return "", false, errors.New("无法确认 MXU 活动实例的区服")
	}
	var pi struct {
		Controller []struct{ Name, Type string }
		Task       []struct{ Name, Entry string }
	}
	data, err = os.ReadFile(filepath.Join(project, "interface.json"))
	if err != nil {
		return "", false, err
	}
	if err := json.Unmarshal(data, &pi); err != nil {
		return "", false, err
	}
	if !slices.ContainsFunc(pi.Controller, func(c struct{ Name, Type string }) bool { return c.Name == controller && c.Type == "Adb" }) {
		return "", false, errors.New("MXU 活动控制器不是当前项目的 ADB 控制器")
	}
	if !pretask || !consistent || first != loginEntry || len(pi.Task) != len(cfg.InterfaceTaskSnapshot) {
		return resource, false, nil
	}
	login := false
	for i, task := range pi.Task {
		if task.Name != cfg.InterfaceTaskSnapshot[i] {
			return resource, false, nil
		}
		if task.Name == first {
			login = task.Entry == loginEntry
		}
	}
	return resource, login, nil
}

type emulatorConfig struct {
	Resource, Controller string
	ADB                  struct {
		Address string
		Path    string `json:"adb_path"`
		Config  struct {
			Extras struct {
				MuMu struct {
					Index *int
				}
			}
		}
	}
	Option muMuOptions
}

func loadConfig(root string) (emulatorConfig, error) {
	var cfg emulatorConfig
	data, err := os.ReadFile(resolveConfigPath(root, false))
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err == nil {
		err = json.Unmarshal(stripJSONComments(data), &cfg)
	}
	return cfg, err
}

// savePathToConfig 写入或更新配置至 maa_pi_config.json
func savePathToConfig(projectRoot, mumuPath string) error {
	targetPath := resolveConfigPath(projectRoot, true)
	root := make(map[string]any)
	if fileExists(targetPath) {
		if data, err := os.ReadFile(targetPath); err == nil {
			_ = json.Unmarshal(stripJSONComments(data), &root)
		}
	}

	optMap, ok := root["option"].(map[string]any)
	if !ok {
		optMap = make(map[string]any)
		root["option"] = optMap
	}
	cfgSub, ok := optMap["MuMuConfig"].(map[string]any)
	if !ok {
		cfgSub = make(map[string]any)
		optMap["MuMuConfig"] = cfgSub
	}
	cfgSub["mumu_path"] = filepath.ToSlash(mumuPath)

	newBytes, err := json.MarshalIndent(root, "", "    ")
	if err != nil {
		return err
	}
	return os.WriteFile(targetPath, newBytes, 0o644)
}

// ShutdownEmulator 仅关闭当前 Controller 所属实例。
func ShutdownEmulator(root, controllerInfo string, closeLauncher bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), vmTimeout)
	defer cancel()
	var c struct {
		Type   string `json:"type"`
		ADB    string `json:"adb_path"`
		Serial string `json:"adb_serial"`
		Config struct {
			Extras struct {
				MuMu struct {
					Path  string `json:"path"`
					Index *int   `json:"index"`
				} `json:"mumu"`
			} `json:"extras"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(controllerInfo), &c); err != nil {
		return err
	}
	port, err := localADBPort(c.Serial)
	if c.Type != "adb" || !filepath.IsAbs(c.ADB) || !fileExists(c.ADB) || err != nil {
		return errors.New("当前 Controller 不是有效的本地 MuMu ADB 连接")
	}
	meta := c.Config.Extras.MuMu
	cfg, _ := loadConfig(root)
	cli, err := resolveMuMuCLI(ctx, root, false, meta.Path, cfg.Option.path(), c.ADB)
	if err != nil {
		return err
	}
	infos, err := queryVMList(ctx, cli)
	if err != nil {
		return err
	}
	index, err := instanceIndex(infos, meta.Index, port, false)
	if err != nil {
		return err
	}
	fmt.Printf("[Emulator] 关闭实例 %d (%s)\n", index, c.Serial)
	_, cliErr := runMuMuCommand(ctx, cli, "control", "-v", strconv.Itoa(index), "shutdown")
	other, err := waitStopped(ctx, index)
	if err != nil {
		return errors.Join(cliErr, err)
	}
	if _, err := runMuMuCommand(ctx, c.ADB, "disconnect", c.Serial); err != nil {
		fmt.Printf("[Emulator] 断开 ADB 失败: %v\n", err)
	}
	if closeLauncher && !other {
		if err := closeMuMuLauncher(ctx, cli); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Println("[Emulator] 已确认目标实例退出")
	return nil
}

type mumuVMInfo struct {
	Running   *bool  `json:"is_process_started"`
	ErrorCode int    `json:"error_code"`
	Index     any    `json:"index"`
	ADBHostIP string `json:"adb_host_ip"`
	ADBPort   any    `json:"adb_port"`
}

func parseVMList(out []byte) (map[int]mumuVMInfo, error) {
	var list map[int]mumuVMInfo
	if err := json.Unmarshal(out, &list); err == nil {
		return list, nil
	}
	var vm mumuVMInfo
	if err := json.Unmarshal(out, &vm); err != nil {
		return nil, err
	}
	index, err := strconv.Atoi(fmt.Sprint(vm.Index))
	if err != nil {
		return nil, err
	}
	return map[int]mumuVMInfo{index: vm}, nil
}

func queryVMList(ctx context.Context, cli string) (map[int]mumuVMInfo, error) {
	out, err := runMuMuCommand(ctx, cli, "info", "-v", "all")
	if err != nil {
		return nil, err
	}
	return parseVMList(out)
}

func localADBPort(address string) (int, error) {
	raw, local := strings.CutPrefix(address, "127.0.0.1:")
	port, err := strconv.Atoi(raw)
	if !local || err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != raw {
		return 0, fmt.Errorf("无效的本地 ADB 地址: %s", address)
	}
	return port, nil
}

// 活动实例必须有唯一匹配的官方地址；显式编号只能交叉核对，不能替代地址关机。
func instanceIndex(infos map[int]mumuVMInfo, declared *int, port int, allowStopped bool) (int, error) {
	index := -1
	for i, vm := range infos {
		if fmt.Sprint(vm.ADBPort) != strconv.Itoa(port) {
			continue
		}
		if i < 0 || fmt.Sprint(vm.Index) != strconv.Itoa(i) || vm.ErrorCode != 0 ||
			(vm.ADBHostIP != "127.0.0.1" && vm.ADBHostIP != "0.0.0.0") ||
			(vm.Running != nil && !*vm.Running) || index >= 0 || (declared != nil && *declared != i) {
			return -1, errors.New("MuMu 官方实例映射冲突")
		}
		index = i
	}
	if index >= 0 {
		return index, nil
	}
	if allowStopped && declared == nil && len(infos) == 1 {
		for i := range infos {
			declared = &i
		}
	}
	if allowStopped && declared != nil && *declared >= 0 {
		vm := infos[*declared]
		if fmt.Sprint(vm.Index) == strconv.Itoa(*declared) && vm.ErrorCode == 0 &&
			vm.Running != nil && !*vm.Running && vm.ADBPort == nil && vm.ADBHostIP == "" {
			return *declared, nil
		}
	}
	return -1, errors.New("无法确认目标 MuMu 实例")
}

// 无 Headless 时无需 CIM；仍有进程时按实例识别并等待目标 PID 退出，避免重复重型轮询。
func waitStopped(ctx context.Context, index int) (bool, error) {
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'
$checks=0; $cim=0
while ($true) {
    $checks++
    $procs=@(Get-Process | Where-Object ProcessName -eq 'MuMuVMMHeadless')
    if (!$procs.Count) { "stopped $checks $cim"; break }
    $cim++
    $vms=@(Get-CimInstance Win32_Process -Filter "Name='MuMuVMMHeadless.exe'")
    $target=@()
    foreach ($p in $procs) {
        $vm=$vms | Where-Object ProcessId -eq $p.Id
        if ($p.HasExited) { continue }
        if (!$vm -and $p.WaitForExit(200)) { continue }
        if ($vm.CommandLine -notmatch '--comment\s+"?MuMuPlayer-12\.0-(\d+)"?(?:\s|$)') { throw 'Unknown Headless instance' }
        if ([int]$Matches[1] -eq %d) { $target+=$p }
    }
    if (!$target.Count) {
        if (@($procs | Where-Object {!$_.HasExited}).Count) { "peers $checks $cim"; break }
        continue
    }
    foreach ($p in $target) { $p.WaitForExit() }
}`, index)
	out, err := runMuMuCommand(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state, counts, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	fmt.Printf("[Emulator] Headless 查询 (Get-Process/CIM): %s\n", counts)
	switch state {
	case "stopped":
		return false, nil
	case "peers":
		return true, nil
	default:
		return false, errors.New("无法确认 Headless 退出")
	}
}

func muMuInstallDir(cli string) string {
	dir := filepath.Dir(cli)
	switch strings.ToLower(filepath.Base(dir)) {
	case "nx_main", "shell", "emulatorshell":
		return filepath.Dir(dir)
	default:
		return dir
	}
}

func closeMuMuLauncher(ctx context.Context, cli string) error {
	root := muMuInstallDir(cli)
	script := `$ErrorActionPreference='Stop'; $root='` + strings.ReplaceAll(root, "'", "''") + `'; $names=@('` + strings.Join(knownExecutables, "','") + `');
$dirs=@($root,(Join-Path $root 'nx_main'),(Join-Path $root 'shell'),(Join-Path $root 'EmulatorShell'))
$processes=@(Get-Process)
if ($processes | Where-Object ProcessName -eq 'MuMuVMMHeadless') {return}
foreach ($p in @($processes | Where-Object {$names -contains ($_.ProcessName+'.exe')})) {
    if ($p.HasExited) {continue}
    $null=$p.Handle
    if ($dirs -notcontains [IO.Path]::GetDirectoryName($p.Path)) {continue}
    if ($p.CloseMainWindow() -and $p.WaitForExit(2000)) {continue}
    if (!$p.HasExited) {
        if (Get-Process | Where-Object ProcessName -eq 'MuMuVMMHeadless') {return}
        $p.Kill()
        if (!$p.WaitForExit(1000)) {throw 'Launcher exit timeout'}
        Write-Output ('[Emulator] Closed launcher PID '+$p.Id)
    }
}`
	out, err := runMuMuCommand(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	fmt.Print(string(out))
	return err
}

func muMuCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	if filepath.IsAbs(exe) {
		cmd.Dir = filepath.Dir(exe)
	}
	return cmd
}

func runMuMuCommand(ctx context.Context, exe string, args ...string) ([]byte, error) {
	cmd := muMuCommand(ctx, exe, args...)
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w (%s)", filepath.Base(exe), errors.Join(ctx.Err(), err), strings.TrimSpace(string(out)))
	}
	return out, nil
}

// stripJSONComments 轻量剥离 JSONC 中的 // 注释，仅做基础双引号包裹判断以防误伤 URL
func stripJSONComments(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		clean := strings.TrimRight(line, "\r")
		for idx := strings.Index(clean, "//"); idx != -1; {
			if strings.Count(clean[:idx], `"`)%2 == 0 {
				clean = clean[:idx]
				break
			}
			next := strings.Index(clean[idx+2:], "//")
			if next == -1 {
				break
			}
			idx += 2 + next
		}
		lines[i] = clean
	}
	return []byte(strings.Join(lines, "\n"))
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
