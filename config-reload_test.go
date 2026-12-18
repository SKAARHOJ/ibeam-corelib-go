package ibeamcorelib

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	pb "github.com/SKAARHOJ/ibeam-corelib-go/ibeam-core"
	skconfig "github.com/SKAARHOJ/ibeam-lib-config"
)

type reloadTestDevice struct {
	skconfig.BaseDeviceConfig
	IP string
}

type reloadTestConfig struct {
	Name    string
	Devices []reloadTestDevice `ibDispatch:"devices"`
}

const reloadTestCore = "core-reloadtest"

// newReloadServer starts a server whose config lives in a temp dir. With onDisk, that config is stored before the
// core starts, otherwise the core starts from its defaults.
func newReloadServer(t *testing.T, defaults reloadTestConfig, onDisk ...reloadTestConfig) (*IBeamParameterManager, *reloadTestConfig, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("IBEAM_CONFIG_DIR", dir)
	forceConfig.Store(false)
	t.Cleanup(func() { forceConfig.Store(false) })
	if len(onDisk) > 0 {
		skconfig.SetCoreName(reloadTestCore)
		writeConfig(t, onDisk[0])
	}

	config := defaults
	manager, _, _, _ := CreateServerWithConfig(&pb.CoreInfo{Name: reloadTestCore, Description: "test"}, &config)
	return manager, &config, dir
}

// writeConfig stores a config on disk, as SetCoreConfig or the system manager would
func writeConfig(t *testing.T, config reloadTestConfig) {
	t.Helper()
	if err := skconfig.Save(&config); err != nil {
		t.Fatal(err)
	}
}

func testDefaults() reloadTestConfig {
	return reloadTestConfig{
		Name: "default",
		Devices: []reloadTestDevice{
			{BaseDeviceConfig: skconfig.BaseDeviceConfig{DeviceID: 1, Active: true}, IP: "10.0.0.1"},
		},
	}
}

func TestReloadWithoutHandler(t *testing.T) {
	manager, _, _ := newReloadServer(t, testDefaults())

	info, _ := manager.server.GetCoreInfo(context.Background(), &pb.Empty{})
	if info.CanReloadConfig {
		t.Error("CanReloadConfig is set without a reload handler")
	}
	if err := manager.server.reloadConfig(); !errors.Is(err, errNoReloadHandler) {
		t.Errorf("reload without handler returned %v, want errNoReloadHandler", err)
	}
}

func TestReloadAppliesConfig(t *testing.T) {
	running := testDefaults()
	running.Name = "running"
	manager, config, dir := newReloadServer(t, testDefaults(), running)
	if config.Name != "running" {
		t.Fatalf("core started with %q, want the config on disk", config.Name)
	}

	var configMu sync.RWMutex
	var gotOld, gotNew *reloadTestConfig
	manager.SetConfigReloadHandler(&configMu, func(oldConfig, newConfig any) error {
		gotOld = oldConfig.(*reloadTestConfig)
		gotNew = newConfig.(*reloadTestConfig)
		return nil
	})

	info, _ := manager.server.GetCoreInfo(context.Background(), &pb.Empty{})
	if !info.CanReloadConfig {
		t.Error("CanReloadConfig is not set with a reload handler")
	}

	changed := testDefaults()
	changed.Name = "changed"
	changed.Devices[0].IP = "10.0.0.2"
	changed.Devices = append(changed.Devices, reloadTestDevice{BaseDeviceConfig: skconfig.BaseDeviceConfig{DeviceID: 2, Active: true}, IP: "10.0.0.3"})
	writeConfig(t, changed)
	if err := os.WriteFile(filepath.Join(dir, ".forceconfig"), []byte("1"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := manager.server.reloadConfig(); err != nil {
		t.Fatal(err)
	}

	if gotOld == nil || gotNew == nil {
		t.Fatal("handler was not called")
	}
	if gotOld.Name != "running" || gotOld.Devices[0].IP != "10.0.0.1" {
		t.Errorf("old config is %+v, want the config from before the reload", gotOld)
	}
	if gotNew.Name != "changed" || len(gotNew.Devices) != 2 || gotNew.Devices[0].IP != "10.0.0.2" {
		t.Errorf("new config is %+v, want the config from disk", gotNew)
	}
	if config.Name != "changed" || len(config.Devices) != 2 {
		t.Errorf("core config struct is %+v, want the new config swapped in", config)
	}

	served, err := manager.server.GetCoreConfig(context.Background(), &pb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	var servedConfig reloadTestConfig
	if err := json.Unmarshal(served.Data, &servedConfig); err != nil {
		t.Fatal(err)
	}
	if servedConfig.Name != "changed" {
		t.Errorf("GetCoreConfig serves %q, want the reloaded config", servedConfig.Name)
	}

	if _, err := os.Stat(filepath.Join(dir, ".forceconfig")); !os.IsNotExist(err) {
		t.Error(".forceconfig was not consumed by the reload")
	}
	if !forceConfig.Load() {
		t.Error("clients are not asked to save the config after a reload with .forceconfig")
	}

	// The defaults file must still hold the defaults, not the config of the reload
	defaultsFile, err := os.ReadFile(filepath.Join(dir, reloadTestCore+".default.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(defaultsFile), "running") || strings.Contains(string(defaultsFile), "changed") || !strings.Contains(string(defaultsFile), "default") {
		t.Errorf("default config file was overwritten by the reload:\n%s", defaultsFile)
	}
}

func TestReloadHandlerErrorAsksForRestart(t *testing.T) {
	manager, _, _ := newReloadServer(t, testDefaults())
	manager.SetConfigReloadHandler(nil, func(_, _ any) error {
		return errors.New("device model changed")
	})

	if err := manager.server.reloadConfig(); err == nil || !strings.Contains(err.Error(), "device model changed") {
		t.Errorf("reload returned %v, want the handler's error so the core restarts", err)
	}
}
