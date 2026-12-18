package ibeamcorelib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	pb "github.com/SKAARHOJ/ibeam-corelib-go/ibeam-core"
	skconfig "github.com/SKAARHOJ/ibeam-lib-config"
)

// ConfigReloadHandler applies a reloaded configuration to the running core.
//
// oldConfig and newConfig are pointers to the config type passed to CreateServerWithConfig. When the handler
// runs, the core's own config struct already holds the new values; oldConfig is a copy of what it held before,
// so the handler can tell what changed. Treat both as read only.
//
// Apply only what differs: reconnect a device whose connection settings changed, and use the registry's
// RegisterDevice, UnregisterDevice and ReRegisterDevice for devices that were added, removed or changed model.
//
// Returning an error makes corelib fall back to a full restart of the core. Return one for any change the core
// can not apply while running.
type ConfigReloadHandler func(oldConfig, newConfig any) error

var errNoReloadHandler = errors.New("no config reload handler registered")

// SetConfigReloadHandler lets clients apply a new config without restarting the core.
//
// Once a handler is set, CoreInfo reports CanReloadConfig, and a RestartCore request with ReloadOnly reads the
// config from disk, swaps it into the core's config struct and calls the handler. If that fails, or no handler is
// set, the core restarts as before.
//
// configMu is the mutex the core guards its config struct with. Corelib holds it for writing while it swaps in
// the new values, and for reading while it serves GetCoreConfig. Pass nil if the core does not lock its config.
func (m *IBeamParameterManager) SetConfigReloadHandler(configMu *sync.RWMutex, handler ConfigReloadHandler) {
	s := m.server
	s.muReload.Lock()
	defer s.muReload.Unlock()
	if configMu != nil {
		s.configMu = configMu
	}
	s.reloadHandler = handler
}

func (s *IBeamServer) reloadSettings() (ConfigReloadHandler, *sync.RWMutex) {
	s.muReload.RLock()
	defer s.muReload.RUnlock()
	return s.reloadHandler, s.configMu
}

func (s *IBeamServer) canReloadConfig() bool {
	handler, _ := s.reloadSettings()
	return handler != nil
}

// reloadConfig reads the config from disk, swaps it into the core's config struct and lets the core apply it.
// An error means the config could not be applied while running and the core needs a restart.
func (s *IBeamServer) reloadConfig() error {
	s.reloadRunMu.Lock() // one reload at a time
	defer s.reloadRunMu.Unlock()

	handler, configMu := s.reloadSettings()
	if handler == nil {
		return errNoReloadHandler
	}
	if PreLoadedConfig != nil || s.configDefaults == nil {
		return errors.New("the config was not loaded by corelib, it can only be applied by a restart")
	}
	if reflect.TypeOf(s.configPtr) != reflect.TypeOf(s.configDefaults) {
		return errors.New("the config pointer was replaced with a different type, it can only be applied by a restart")
	}

	// skconfig.Load also rewrites the .default file and the schema from the struct it is given, so load into a
	// copy of the defaults the core started with, the same as on startup
	newConfig := reflect.New(reflect.TypeOf(s.configPtr).Elem())
	newConfig.Elem().Set(reflect.ValueOf(s.configDefaults).Elem())
	if err := skconfig.Load(newConfig.Interface()); err != nil {
		return fmt.Errorf("on loading config: %w", err)
	}

	oldConfig := reflect.New(newConfig.Elem().Type())
	configMu.Lock()
	current := reflect.ValueOf(s.configPtr).Elem()
	oldConfig.Elem().Set(current)
	current.Set(newConfig.Elem())
	configMu.Unlock()

	if err := handler(oldConfig.Interface(), newConfig.Interface()); err != nil {
		return fmt.Errorf("config reload handler: %w", err)
	}

	s.consumeForceConfig()
	return nil
}

// reloadTimeout is how long a reload may take before the core restarts instead. A handler that hangs, for example
// on a device connection that does not stop, would otherwise leave the core half reconfigured and block every
// later reload.
var reloadTimeout = 30 * time.Second

// restartForReload restarts the core when a reload can not be applied. Tests replace it.
var restartForReload = func() error {
	time.Sleep(time.Millisecond * 300)
	return execReload()
}

// reloadOrRestart applies a reload request, restarting the core if the config can not be applied while running
func (s *IBeamServer) reloadOrRestart() {
	s.log.Info("Config reload requested via core protocol")

	done := make(chan error, 1)
	go func() { done <- s.reloadConfig() }()

	timeout := time.NewTimer(reloadTimeout)
	defer timeout.Stop()

	var err error
	select {
	case err = <-done:
	case <-timeout.C:
		err = fmt.Errorf("config reload did not finish within %s", reloadTimeout)
	}
	if err == nil {
		s.log.Info("Config reloaded")
		return
	}
	if !errors.Is(err, errNoReloadHandler) {
		s.log.Warnf("Config reload failed, restarting core instead: %v", err)
	}
	s.log.Should(restartForReload())
}

// consumeForceConfig does what a restart does with a .forceconfig file left by SetCoreConfig: it removes the
// file and asks clients to save the config the core now runs with
func (s *IBeamServer) consumeForceConfig() {
	forceConfigPath := filepath.Join(skconfig.GetConfigPath(), ".forceconfig")
	if _, err := os.Stat(forceConfigPath); err != nil {
		return
	}
	s.log.Should(os.Remove(forceConfigPath))
	forceConfig.Store(true) // also tell clients that subscribe later, as after a restart
	s.serverClientsStream <- saveConfigurationMessage()
}

// copyConfig returns a pointer to a copy of the struct config points to, or nil if config is no struct pointer.
// The copy is shallow, which is enough for skconfig.Load: it replaces the whole value before decoding into it.
func copyConfig(config any) any {
	v := reflect.ValueOf(config)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return nil
	}
	c := reflect.New(v.Elem().Type())
	c.Elem().Set(v.Elem())
	return c.Interface()
}

func saveConfigurationMessage() *pb.Parameter {
	return &pb.Parameter{
		Id: &pb.DeviceParameterID{Device: 1, Parameter: 0},
		Value: []*pb.ParameterValue{
			{
				Value: &pb.ParameterValue_System{
					System: &pb.SystemMessage{
						Messagetype: pb.SystemMessageType_SaveDeviceConfiguration,
					},
				},
			},
		},
	}
}
