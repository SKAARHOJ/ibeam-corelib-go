package ibeamcorelib

import (
	"context"
	"sync"
	"testing"
	"time"

	pb "github.com/SKAARHOJ/ibeam-corelib-go/ibeam-core"
	b "github.com/SKAARHOJ/ibeam-corelib-go/paramhelpers"
)

type unregisterHarness struct {
	m        *IBeamParameterManager
	r        *IBeamParameterRegistry
	pid      uint32
	toClient chan *pb.Parameter
}

func newUnregisterHarness(t *testing.T, devices ...uint32) *unregisterHarness {
	t.Helper()
	manager, registry, _, _ := CreateServer(&pb.CoreInfo{Name: "unregistertest", Description: "test"})
	pid := registry.RegisterParameter(&pb.ParameterDetail{
		Name: "level", Label: "level", ShortLabel: "level", Description: "level", ValueType: pb.ValueType_Integer,
		ControlStyle: pb.ControlStyle_Normal, FeedbackStyle: pb.FeedbackStyle_NormalFeedback,
		RetryCount: 1, ControlDelayMs: 20,
		Minimum: 0, Maximum: 100, DefaultValue: b.Int(0),
	})
	for _, did := range devices {
		if _, err := registry.RegisterDevice(did, 0); err != nil {
			t.Fatal(err)
		}
	}
	toClient := make(chan *pb.Parameter, 1000)
	manager.serverClientsStream = toClient
	registry.serverClientsStream = toClient
	return &unregisterHarness{m: manager, r: registry, pid: pid, toClient: toClient}
}

func (h *unregisterHarness) deviceIDs(t *testing.T) map[uint32]bool {
	t.Helper()
	infos, err := h.m.server.GetDeviceInfo(context.Background(), &pb.DeviceIDs{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[uint32]bool{}
	for _, info := range infos.DeviceInfos {
		ids[info.DeviceID] = true
	}
	return ids
}

func TestUnregisterDevice(t *testing.T) {
	h := newUnregisterHarness(t, 1, 2)

	if err := h.r.UnregisterDevice(1); err != nil {
		t.Fatal(err)
	}
	if ids := h.deviceIDs(t); ids[1] || !ids[2] {
		t.Errorf("devices after unregistering 1: %v, want only 2", ids)
	}
	if _, err := h.r.GetParameterValue(h.pid, 1); err == nil {
		t.Error("value of an unregistered device is still readable")
	}
	if err := h.r.UnregisterDevice(1); err == nil {
		t.Error("unregistering a device twice did not fail")
	}

	// Late values and sets for the removed device are dropped instead of stopping the core
	h.m.ingestCurrentParameter(b.Param(h.pid, 1, b.Int(5)))
	h.m.ingestTargetParameter(b.Param(h.pid, 1, b.Int(5)))
	h.m.processParameter(paramDimensionAddress{parameter: h.pid, device: 1})
	if errParam := h.m.checkValidParameter(b.Param(h.pid, 1, b.Int(5))); errParam == nil || errParam.Error != pb.ParameterError_UnknownID {
		t.Errorf("checkValidParameter for a removed device returned %v, want UnknownID", errParam)
	}

	// The remaining device still works
	h.m.ingestCurrentParameter(b.Param(h.pid, 2, b.Int(7)))
	if v, err := h.r.GetParameterCurrentValue(h.pid, 2); err != nil || v.GetInteger() != 7 {
		t.Errorf("device 2 value is %v (%v), want 7", v, err)
	}
}

func TestUnregisterDeviceResolvesStatuses(t *testing.T) {
	h := newUnregisterHarness(t, 1, 2)
	handleStatusParam(b.DeviceError(1, "conn", "connection lost"), h.toClient)
	handleStatusParam(b.DeviceError(2, "conn", "connection lost"), h.toClient)
	for len(h.toClient) > 0 {
		<-h.toClient
	}

	if err := h.r.UnregisterDevice(1); err != nil {
		t.Fatal(err)
	}

	resolved := 0
	for len(h.toClient) > 0 {
		p := <-h.toClient
		if p.Id.Device != 1 || p.Value[0].GetError().GetErrortype() != pb.CustomErrorType_Resolve || p.Value[0].GetError().GetID() != "conn" {
			t.Errorf("unexpected message to clients: %v", p)
			continue
		}
		resolved++
	}
	if resolved != 1 {
		t.Errorf("%d resolves sent for device 1, want 1", resolved)
	}

	active := getActiveStatuses()
	if len(active) != 1 || active[0].Id.Device != 2 {
		t.Errorf("active statuses after unregister: %v, want only the one of device 2", active)
	}
	resolveDeviceStatuses(2) // leave the global cache clean for other tests
}

func TestReRegisterDevice(t *testing.T) {
	h := newUnregisterHarness(t, 1)
	h.m.ingestCurrentParameter(b.Param(h.pid, 1, b.Int(42)))

	if err := h.r.ReRegisterDevice(1, 0); err != nil {
		t.Fatal(err)
	}
	if v, err := h.r.GetParameterCurrentValue(h.pid, 1); err != nil || v.GetInteger() != 0 {
		t.Errorf("value after re-register is %v (%v), want the default 0", v, err)
	}

	if err := h.r.ReRegisterDevice(5, 0); err != nil {
		t.Errorf("re-registering an unknown device should register it: %v", err)
	}
	if !h.deviceIDs(t)[5] {
		t.Error("device 5 was not registered")
	}

	if err := h.r.ReRegisterDevice(1, 99); err == nil {
		t.Error("re-registering for an unknown model did not fail")
	}
	if !h.deviceIDs(t)[1] {
		t.Error("a failed re-register removed the device")
	}
}

func TestAutoDeviceIDSkipsUsedIDs(t *testing.T) {
	h := newUnregisterHarness(t, 1, 2, 3)
	if err := h.r.UnregisterDevice(1); err != nil {
		t.Fatal(err)
	}
	// len(devices)+1 would be 3, which is taken
	id, err := h.r.RegisterDevice(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if id != 1 {
		t.Errorf("auto assigned device id %d, want the free id 1", id)
	}
}

func TestUnregisterStopsReevaluation(t *testing.T) {
	h := newUnregisterHarness(t, 1)
	h.m.ingestCurrentParameter(b.Param(h.pid, 1, b.Int(10)))
	h.m.ingestTargetParameter(b.Param(h.pid, 1, b.Int(20)))
	for len(h.m.parameterEvent) > 0 {
		h.m.processParameter(<-h.m.parameterEvent) // sends to the device and schedules the retry
	}

	if err := h.r.UnregisterDevice(1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond) // longer than the control delay
	for len(h.m.parameterEvent) > 0 {
		h.m.processParameter(<-h.m.parameterEvent) // must not stop the core
	}
}

// Run with -race: workers ingesting for a device while the core removes and adds it again
func TestUnregisterWhileIngesting(t *testing.T) {
	h := newUnregisterHarness(t, 1, 2)
	go func() {
		for range h.m.out {
		}
	}()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, did := range []uint32{1, 2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				h.m.ingestCurrentParameter(b.Param(h.pid, did, b.Int(i%100)))
				h.m.ingestTargetParameter(b.Param(h.pid, did, b.Int((i+50)%100)))
				h.m.processParameter(paramDimensionAddress{parameter: h.pid, device: did})
			}
		}()
	}
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-h.toClient:
			case <-h.m.parameterEvent:
			}
		}
	}()

	for range 200 {
		if err := h.r.UnregisterDevice(1); err != nil {
			t.Fatal(err)
		}
		if _, err := h.r.RegisterDevice(1, 0); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}
