package content

import (
	"errors"
	"strings"
	"testing"
)

// 回归：2026-10 生产洞察断流。配置 content_analysis_tenant_id 缺失时，
// 信号自带的 tenant_id 必须优先生效，不能被「配置必须 >0」的守卫挡回去。
func TestPickTenantID_SignalTenantWinsEvenWithoutConfig(t *testing.T) {
	got, err := pickTenantID(0, 41, 9605, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 41 {
		t.Fatalf("tenant = %d, want 41 (signal tenant must win without config)", got)
	}
}

func TestPickTenantID_SignalTenantOverridesConfigured(t *testing.T) {
	got, err := pickTenantID(4, 9041, 9605, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 9041 {
		t.Fatalf("tenant = %d, want 9041 (signal tenant wins over config fallback)", got)
	}
}

func TestPickTenantID_LookupRecordingWhenSignalHasNoTenant(t *testing.T) {
	lookup := func(recordingID int64) (int64, error) {
		if recordingID != 9605 {
			t.Fatalf("lookup called with %d, want 9605", recordingID)
		}
		return 9041, nil
	}
	got, err := pickTenantID(0, 0, 9605, lookup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 9041 {
		t.Fatalf("tenant = %d, want 9041 (recording lookup)", got)
	}
}

func TestPickTenantID_FallsBackToConfig(t *testing.T) {
	lookup := func(int64) (int64, error) { return 0, errors.New("not found") }
	got, err := pickTenantID(4, 0, 9605, lookup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 4 {
		t.Fatalf("tenant = %d, want 4 (config fallback)", got)
	}
}

// 三条来源全失效时才允许失败，且错误信息要能让值班同学一眼看懂该怎么修。
func TestPickTenantID_AllSourcesMissing(t *testing.T) {
	lookup := func(int64) (int64, error) { return 0, errors.New("not found") }
	_, err := pickTenantID(0, 0, 9605, lookup)
	if err == nil {
		t.Fatal("expected error when no tenant source is available")
	}
	if !strings.Contains(err.Error(), "content_analysis_tenant_id is not configured") {
		t.Fatalf("error should mention the missing config key, got: %v", err)
	}
}
