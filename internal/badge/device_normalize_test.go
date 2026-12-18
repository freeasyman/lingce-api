package badge

import (
	"testing"
	"time"
)

func TestNormalizeBatteryUnknownIsNil(t *testing.T) {
	for _, v := range []int{-1, 101, 200} {
		item := &BadgeDeviceV2{BatteryLevel: intPtr(v)}
		normalizeBadgeDeviceV2Fields(item)
		if item.Battery != nil {
			t.Errorf("battery %d should normalize to nil, got %d", v, *item.Battery)
		}
	}
	for _, v := range []int{0, 20, 100} {
		item := &BadgeDeviceV2{BatteryLevel: intPtr(v)}
		normalizeBadgeDeviceV2Fields(item)
		if item.Battery == nil || *item.Battery != v {
			t.Errorf("battery %d should stay %d", v, v)
		}
	}
}

func TestNormalizeOnlineUses15MinWindow(t *testing.T) {
	recent := time.Now().Add(-5 * time.Minute)
	old := time.Now().Add(-20 * time.Minute)
	a := &BadgeDeviceV2{LastOnlineAt: &recent}
	normalizeBadgeDeviceV2Fields(a)
	if !a.Online {
		t.Fatal("heartbeat 5 minutes ago should be online")
	}
	b := &BadgeDeviceV2{LastOnlineAt: &old}
	normalizeBadgeDeviceV2Fields(b)
	if b.Online {
		t.Fatal("heartbeat 20 minutes ago should be offline")
	}
}

func TestHealthMappingWatchPass(t *testing.T) {
	item := &BadgeDeviceV2{DeviceType: "watch", HealthCheckResult: JSONObject{
		"pass": true,
		"checks": map[string]interface{}{
			"online": true, "battery_ok": true, "battery": 100.0,
			"firmware_ok": true, "firmware_version": "v1",
			"recording_test_ok": true, "recording_test_status": "acked",
		},
	}}
	normalizeBadgeDeviceV2Fields(item)
	h := item.Health
	if h == nil || h.Source != "watch" || h.State != "healthy" {
		t.Fatalf("unexpected health: %+v", h)
	}
	if len(h.Checks) != 4 {
		t.Fatalf("want 4 checks, got %d", len(h.Checks))
	}
}

func TestHealthMappingWatchPending(t *testing.T) {
	item := &BadgeDeviceV2{DeviceType: "watch", HealthCheckResult: JSONObject{"pending": true}}
	normalizeBadgeDeviceV2Fields(item)
	if item.Health.State != "checking" || item.Check.State != "pending" {
		t.Fatalf("pending check not reflected: health=%+v check=%+v", item.Health, item.Check)
	}
}

func TestHealthMappingVendorResult(t *testing.T) {
	item := &BadgeDeviceV2{
		DeviceType: "badge", HealthLevel: "error",
		HealthCheckResult: JSONObject{
			"device_exists": false, "online": false,
			"recording_test":        map[string]interface{}{"start": false, "stop": false, "callback": false},
			"start_recording_error": "unsupported vendor: lingce",
		},
	}
	normalizeBadgeDeviceV2Fields(item)
	h := item.Health
	if h.Source != "vendor" || h.State != "error" {
		t.Fatalf("unexpected vendor health: %+v", h)
	}
	var sawDevice, sawRecording bool
	for _, c := range h.Checks {
		if c.Key == "device_exists" && c.OK != nil && *c.OK == false {
			sawDevice = true
		}
		if c.Key == "recording_test" && c.Detail != "" {
			sawRecording = true
		}
	}
	if !sawDevice || !sawRecording {
		t.Fatalf("vendor checks not mapped: %+v", h.Checks)
	}
}

func TestBindingBound(t *testing.T) {
	tenant, emp := int64(1), int64(751)
	item := &BadgeDeviceV2{CurrentTenantID: &tenant, CurrentEmployeeID: &emp}
	normalizeBadgeDeviceV2Fields(item)
	if item.Binding == nil || !item.Binding.Bound {
		t.Fatalf("binding should be bound: %+v", item.Binding)
	}
	none := &BadgeDeviceV2{}
	normalizeBadgeDeviceV2Fields(none)
	if none.Binding == nil || none.Binding.Bound {
		t.Fatalf("binding should not be bound: %+v", none.Binding)
	}
}
