package emulator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func TestDetectServer(t *testing.T) {
	// 1. 命令行入参测试
	if res := detectServer(`{"ServerOption":"TW"}`, "官服"); res != "TW" {
		t.Errorf("expected TW from CLI rawJSON, got %s", res)
	}
	if res := detectServer(`{"ServerOption_TW":"Yes"}`, "官服"); res != "TW" {
		t.Errorf("expected TW from ServerOption_TW, got %s", res)
	}

	// 2. 环境变量 PI_RESOURCE 测试
	t.Setenv("PI_RESOURCE", "台服")
	if res := detectServer("", "官服"); res != "TW" {
		t.Errorf("expected TW from PI_RESOURCE env var, got %s", res)
	}
	t.Setenv("PI_RESOURCE", "")

	// 3. 配置 resource 测试
	if res := detectServer("", "台服"); res != "TW" {
		t.Errorf("expected TW from cfgResource, got %s", res)
	}
	if res := detectServer("", "官服"); res != "CN" {
		t.Errorf("expected CN from cfgResource, got %s", res)
	}
}

func TestResolveMXUResource(t *testing.T) {
	tempDir := t.TempDir()
	cfgDir := filepath.Join(tempDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mxuContent := `{
		"instances": [
			{
				"id": "inst_1",
				"resourceName": "台服"
			}
		],
		"lastActiveInstanceId": "inst_1"
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "mxu-MaNikki4.json"), []byte(mxuContent), 0o644); err != nil {
		t.Fatal(err)
	}

	if res := resolveMXUResource(tempDir); res != "台服" {
		t.Errorf("expected 台服 from mxu-MaNikki4.json, got %s", res)
	}
}

func TestShutdownTarget(t *testing.T) {
	infos, err := parseVMList([]byte(`{"0":{"index":"0","is_process_started":true},"2":{"index":"2","is_process_started":false,"adb_host_ip":"127.0.0.1","adb_port":16420}}`))
	if err != nil {
		t.Fatal(err)
	}
	if index, official, err := shutdownIndex(infos, nil, 16420); err != nil || index != 2 || !official {
		t.Fatalf("official target: %d %v", index, err)
	}
	index := 2
	if _, _, err := shutdownIndex(infos, &index, 16440); err == nil {
		t.Fatal("conflicting official port accepted")
	}
	if _, _, err := shutdownIndex(infos, nil, 16440); err == nil {
		t.Fatal("unknown target accepted")
	}
	stopped, err := parseVMList([]byte(`{"index":"2","is_process_started":false,"error_code":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if i, official, err := shutdownIndex(stopped, &index, 16420); err != nil || i != 2 || official {
		t.Fatalf("Controller fallback: %d %v", i, err)
	}
	if _, err := confirmStopped(2, map[int]uint32{2: 20}, stopped); err == nil {
		t.Fatal("CLI false stop accepted")
	}
	if other, err := confirmStopped(2, map[int]uint32{0: 10}, infos); err != nil || !other {
		t.Fatalf("peer not protected: %v %v", other, err)
	}
	if other, err := confirmStopped(2, nil, stopped); err != nil || other {
		t.Fatalf("stopped target: %v %v", other, err)
	}
}

func TestShutdownTimeout(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := waitStopped(ctx, "unused", 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout not reported: %v", err)
	}
}
