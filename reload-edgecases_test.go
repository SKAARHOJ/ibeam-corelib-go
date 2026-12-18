package ibeamcorelib

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	b "github.com/SKAARHOJ/ibeam-corelib-go/paramhelpers"
)

// stubRestart replaces the restart fallback for one test and reports each call on the returned channel.
func stubRestart(t *testing.T) <-chan struct{} {
	t.Helper()
	restarted := make(chan struct{}, 10)
	orig := restartForReload
	restartForReload = func() error {
		restarted <- struct{}{}
		return nil
	}
	t.Cleanup(func() { restartForReload = orig })
	return restarted
}

func setReloadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := reloadTimeout
	reloadTimeout = d
	t.Cleanup(func() { reloadTimeout = orig })
}

// A handler that never returns must not leave the core half reconfigured: the core restarts instead.
func TestReloadHandlerHangingRestartsCore(t *testing.T) {
	restarted := stubRestart(t)
	setReloadTimeout(t, 50*time.Millisecond)

	manager, _, _ := newReloadServer(t, testDefaults())
	release := make(chan struct{})
	defer close(release)
	manager.SetConfigReloadHandler(nil, func(_, _ any) error {
		<-release
		return nil
	})

	go manager.server.reloadOrRestart()
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("a hanging reload handler did not lead to a restart")
	}
}

func TestReloadHandlerErrorRestartsCore(t *testing.T) {
	restarted := stubRestart(t)
	manager, _, _ := newReloadServer(t, testDefaults())
	manager.SetConfigReloadHandler(nil, func(_, _ any) error { return fmt.Errorf("can not apply") })

	manager.server.reloadOrRestart()
	select {
	case <-restarted:
	default:
		t.Fatal("a failing reload handler did not lead to a restart")
	}
}

func TestReloadSuccessDoesNotRestart(t *testing.T) {
	restarted := stubRestart(t)
	manager, _, _ := newReloadServer(t, testDefaults())
	manager.SetConfigReloadHandler(nil, func(_, _ any) error { return nil })

	manager.server.reloadOrRestart()
	select {
	case <-restarted:
		t.Fatal("a successful reload restarted the core")
	default:
	}
}

// Reload requests that arrive together must not run the handler concurrently: the handler of a core starts and
// stops device connections and is not written to run twice at once.
func TestConcurrentReloadsAreSerialized(t *testing.T) {
	stubRestart(t)
	manager, _, _ := newReloadServer(t, testDefaults())

	var running, maxRunning, calls atomic.Int32
	manager.SetConfigReloadHandler(nil, func(_, _ any) error {
		n := running.Add(1)
		for {
			m := maxRunning.Load()
			if n <= m || maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		calls.Add(1)
		return nil
	})

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			manager.server.reloadOrRestart()
		}()
	}
	wg.Wait()

	if calls.Load() != 10 {
		t.Errorf("handler ran %d times, want 10", calls.Load())
	}
	if maxRunning.Load() != 1 {
		t.Errorf("up to %d handlers ran at once, want 1", maxRunning.Load())
	}
}

// goroutinesSettle waits for the goroutine count to drop back to at most want.
func goroutinesSettle(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		got := runtime.NumGoroutine()
		if got <= want {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("%d goroutines, want at most %d\n%s", got, want, buf[:n])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func TestReloadsDoNotLeak(t *testing.T) {
	stubRestart(t)
	manager, _, _ := newReloadServer(t, testDefaults())
	manager.SetConfigReloadHandler(nil, func(_, _ any) error { return nil })

	reload := func(n int) {
		for range n {
			if err := manager.server.reloadConfig(); err != nil {
				t.Fatal(err)
			}
		}
	}

	reload(50)
	goroutines := runtime.NumGoroutine()
	heap := heapInUse()

	reload(500)
	goroutinesSettle(t, goroutines)
	if grown := int64(heapInUse()) - int64(heap); grown > 1<<20 {
		t.Errorf("heap grew by %d bytes over 500 reloads", grown)
	}
}

// deviceStatusKeys counts the cached statuses of a device
func deviceStatusKeys(deviceID uint32) int {
	activeStatusMessagesMu.RLock()
	defer activeStatusMessagesMu.RUnlock()
	n := 0
	for key := range activeStatusMessages {
		if strings.HasPrefix(key, fmt.Sprintf("device:%d:", deviceID)) {
			n++
		}
	}
	return n
}

// A device that is removed and added again, as a config reload does, must leave no state behind: no values,
// statuses, pending reevaluations or goroutines.
func TestUnregisterCyclesLeaveNothingBehind(t *testing.T) {
	h := newUnregisterHarness(t, 2)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-h.toClient:
			case <-h.m.parameterEvent:
			case <-h.m.out:
			}
		}
	}()

	cycle := func() {
		if _, err := h.r.RegisterDevice(1, 0); err != nil {
			t.Fatal(err)
		}
		h.m.ingestCurrentParameter(b.DeviceWarn(1, "link", "camera link is down"))
		h.m.ingestCurrentParameter(b.Param(h.pid, 1, b.Int(10)))
		h.m.ingestTargetParameter(b.Param(h.pid, 1, b.Int(20)))
		h.m.processParameter(paramDimensionAddress{parameter: h.pid, device: 1}) // schedules a reevaluation
		if err := h.r.UnregisterDevice(1); err != nil {
			t.Fatal(err)
		}
	}

	for range 50 {
		cycle()
	}
	goroutines := runtime.NumGoroutine()
	heap := heapInUse()

	for range 1000 {
		cycle()
	}

	if h.r.loadDeviceState(1) != nil {
		t.Error("device state is still stored")
	}
	h.r.muInfo.RLock()
	_, hasInfo := h.r.deviceInfos[1]
	h.r.muInfo.RUnlock()
	if hasInfo {
		t.Error("device info is still stored")
	}
	if h.r.deviceLastEvent.Has(1) {
		t.Error("last event time is still stored")
	}
	if n := deviceStatusKeys(1); n != 0 {
		t.Errorf("%d statuses are still cached", n)
	}

	time.Sleep(60 * time.Millisecond) // longer than the control delay, so a leftover reevaluation would fire
	goroutinesSettle(t, goroutines)
	if grown := int64(heapInUse()) - int64(heap); grown > 1<<20 {
		t.Errorf("heap grew by %d bytes over 1000 register/unregister cycles", grown)
	}
}
