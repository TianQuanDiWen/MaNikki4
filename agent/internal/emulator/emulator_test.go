package emulator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStripJSONComments(t *testing.T) {
	input := `{
		// 这是整行单行注释
		"url": "https://example.com/api/v1//test",
		"path": "C:\\Program Files//test\\app.exe", // 行尾注释
		"normal": 123
	}`

	stripped := stripJSONComments([]byte(input))

	var data struct {
		URL    string `json:"url"`
		Path   string `json:"path"`
		Normal int    `json:"normal"`
	}

	if err := json.Unmarshal(stripped, &data); err != nil {
		t.Fatalf("json.Unmarshal failed: %v\nStripped content:\n%s", err, string(stripped))
	}

	if data.URL != "https://example.com/api/v1//test" {
		t.Errorf("expected URL to be preserved, got %q", data.URL)
	}
	if data.Path != "C:\\Program Files//test\\app.exe" {
		t.Errorf("expected Path to be preserved, got %q", data.Path)
	}
	if data.Normal != 123 {
		t.Errorf("expected Normal to be 123, got %d", data.Normal)
	}
}

func TestMXUSelection(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "config")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "mxu-MaNikki4.json")
	if r, login, err := mxuSelection(root, "MuMu"); err != nil || r != "" || login {
		t.Fatalf("missing snapshot: %q %v %v", r, login, err)
	}
	pi := `{"controller":[{"name":"MuMu","type":"Adb"}],
		"task":[{"name":"` + pretaskName + `","entry":"登陆游戏"},{"name":"登陆游戏","entry":"登陆游戏"}]}`
	profile := `{"lastActiveInstanceId":"b","interfaceTaskSnapshot":["` + pretaskName + `","登陆游戏"],
		"instances":[{"id":"a","resourceName":"官服","controllerName":"MuMu"},
		{"id":"b","resourceName":"台服","controllerName":"MuMu","tasks":[
			{"taskName":"` + pretaskName + `","enabled":true,"enabledByController":{"MuMu":true}},
			{"taskName":"登陆游戏","enabled":true,"enabledByController":{"MuMu":true}}
		]}]}`
	for _, tc := range []struct {
		name, old, next string
		login, fails    bool
	}{
		{"active combination", "", "", true, false},
		{"pretask only", `"登陆游戏","enabled":true,"enabledByController":{"MuMu":true}`, `"登陆游戏","enabled":false,"enabledByController":{"MuMu":false}`, false, false},
		{"pretask not enabled", pretaskName + `","enabled":true`, pretaskName + `","enabled":false`, false, false},
		{"controller projection conflict", `"登陆游戏","enabled":true`, `"登陆游戏","enabled":false`, false, false},
		{"old snapshot", `","登陆游戏"],`, `","旧登陆"],`, false, false},
		{"another task first", `{"taskName":"登陆游戏"`, `{"taskName":"分享","enabled":true,"enabledByController":{"MuMu":true}},{"taskName":"登陆游戏"`, false, false},
		{"unknown profile", `"lastActiveInstanceId":"b"`, `"lastActiveInstanceId":"missing"`, false, true},
		{"wrong controller", `"resourceName":"台服","controllerName":"MuMu"`, `"resourceName":"台服","controllerName":"other"`, false, true},
		{"missing resource", `"resourceName":"台服"`, `"resourceName":""`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(root, "interface.json"), []byte(pi), 0o644); err != nil {
				t.Fatal(err)
			}
			data := profile
			if tc.old != "" {
				if !strings.Contains(data, tc.old) {
					t.Fatal("fixture replacement missing")
				}
				data = strings.Replace(data, tc.old, tc.next, 1)
			}
			if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			r, login, err := mxuSelection(root, "MuMu")
			if (err != nil) != tc.fails || (!tc.fails && (r != "台服" || login != tc.login)) {
				t.Fatalf("resource=%q login=%v err=%v", r, login, err)
			}
		})
	}
	badEntry := strings.ReplaceAll(pi, `"entry":"登陆游戏"`, `"entry":"另一个入口"`)
	if err := os.WriteFile(filepath.Join(root, "interface.json"), []byte(badEntry), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, login, err := mxuSelection(root, "MuMu"); r != "台服" || login || err != nil {
		t.Fatalf("changed login entry: %q %v %v", r, login, err)
	}
}

func TestConfiguredIndex(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config", "maa_pi_config.json")
	if err := os.Mkdir(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field string
		want  int
	}{
		{`{}`, -1},
		{`{"index":null}`, -1},
		{`{"index":0}`, 0},
		{`{"index":2}`, 2},
	} {
		data := `{"adb":{"config":{"extras":{"mumu":` + tc.field + `}}}}`
		if err := os.WriteFile(cfg, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := loadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		index := c.ADB.Config.Extras.MuMu.Index
		if index == nil && tc.want != -1 || index != nil && *index != tc.want {
			t.Fatalf("index=%v want %d", index, tc.want)
		}
	}
}

func TestVerifyStoppedPort(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "nx_main", "mumu-cli.exe")
	cfg := filepath.Join(root, "vms", "MuMuPlayer-12.0-0", "configs", "vm_config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyStoppedPort(cli, 0, 16384); err == nil {
		t.Fatal("missing port accepted")
	}
	if err := os.WriteFile(cfg, []byte(`{"vm":{"nat":{"port_forward":{"adb":{"host_port":"16384"}}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyStoppedPort(cli, 0, 16384); err != nil {
		t.Fatal(err)
	}
	if err := verifyStoppedPort(cli, 0, 16420); err == nil {
		t.Fatal("wrong port accepted")
	}
}

func TestInstanceIndex(t *testing.T) {
	infos, err := parseVMList([]byte(`{"0":{"index":"0","is_process_started":false},"2":{"index":"2","adb_host_ip":"127.0.0.1","adb_port":16420}}`))
	if err != nil {
		t.Fatal(err)
	}
	zero, two := 0, 2
	for _, tc := range []struct {
		index *int
		port  int
		start bool
		want  int
	}{
		{nil, 16420, false, 2}, // 第三方 ADB，Controller config 为空
		{nil, 16420, true, 2},  // 未指定编号时，热机按地址
		{nil, 16384, true, -1}, // 多实例下不猜冷启动目标
		{&two, 16420, true, 2},
		{&zero, 16384, true, 0}, // 停机无端口，仅允许按编号启动
		{&zero, 16384, false, -1},
		{&zero, 16420, true, -1},
		{&zero, 16420, false, -1},
		{&two, 16440, true, -1},
		{nil, 16440, false, -1},
	} {
		if got, err := instanceIndex(infos, tc.index, tc.port, tc.start); got != tc.want || (err == nil) != (tc.want >= 0) {
			t.Fatalf("%+v: %d %v", tc, got, err)
		}
	}
	if i, err := instanceIndex(map[int]mumuVMInfo{0: infos[0]}, nil, 16384, true); i != 0 || err != nil {
		t.Fatalf("single stopped instance: %d %v", i, err)
	}
	infos[0] = mumuVMInfo{Index: 0, ADBHostIP: "127.0.0.1", ADBPort: "16420"}
	if _, err := instanceIndex(infos, nil, 16420, false); err == nil {
		t.Fatal("duplicate port accepted")
	}
	for _, address := range []string{"phone", "192.168.1.1:5555", "127.0.0.1:65536", "127.0.0.1:0"} {
		if _, err := localADBPort(address); err == nil {
			t.Fatalf("non-local or invalid address accepted: %s", address)
		}
	}
}

func TestThirdPartyADB(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "nx_main", "mumu-cli.exe")
	path := filepath.Join(filepath.Dir(cli), "MuMuNxMain.exe")
	if err := os.Mkdir(filepath.Dir(cli), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cli, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := savePathToConfig(root, path); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := resolveMuMuCLI(t.Context(), root, false, "", cfg.Option.path(), filepath.Join(t.TempDir(), "adb.exe")); err != nil || got != cli {
		t.Fatalf("third-party adb: %s %v", got, err)
	}
}

func TestShutdownTimeout(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := waitStopped(ctx, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout not reported: %v", err)
	}
}
