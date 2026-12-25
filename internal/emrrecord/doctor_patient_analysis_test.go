package emrrecord

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

func TestDoctorPatientResultComplete(t *testing.T) {
	complete := map[string]any{
		"doctor_patient_view": map[string]any{
			"with_patient": map[string]any{
				"patient_column": map[string]any{"title": "他心里在想什么"},
			},
		},
		"quality_review": map[string]any{
			"items": []any{map[string]any{"code": "G1-1", "result": "Y"}},
		},
	}
	if !doctorPatientResultComplete(complete) {
		t.Fatal("legacy complete result should be recognized")
	}
	if doctorPatientResultComplete(map[string]any{}) {
		t.Fatal("empty result must not be complete")
	}
	coreOnly := cloneMapForDoctorPatientTest(complete)
	coreOnly["doctor_patient_analysis"] = map[string]any{"status": "core_only"}
	if doctorPatientResultComplete(coreOnly) {
		t.Fatal("core_only marker must keep the job retryable")
	}
	productComplete := cloneMapForDoctorPatientTest(complete)
	productComplete["doctor_patient_analysis"] = map[string]any{"status": "completed"}
	if !doctorPatientResultComplete(productComplete) {
		t.Fatal("product completed marker should be complete")
	}
}

func TestApplyDoctorPatientSegueProjection(t *testing.T) {
	items := make([]map[string]any, 0, 32)
	for _, span := range []struct {
		group string
		from  int
		to    int
	}{{"G1", 1, 5}, {"G2", 6, 15}, {"G3", 16, 19}, {"G4", 20, 23}, {"G5", 24, 25}, {"G6", 26, 32}} {
		for n := span.from; n <= span.to; n++ {
			code := span.group + "-" + itoaForDoctorPatientTest(n)
			result := "Y"
			if code == "G3-17" || code == "G6-27" {
				result = "N"
			}
			items = append(items, map[string]any{
				"code": code, "group": span.group, "label": code, "result": result,
				"note": "测试", "evidence": "原话", "impact_on_communication": "影响",
			})
		}
	}
	itemsAny := make([]any, 0, len(items))
	for _, item := range items {
		itemsAny = append(itemsAny, item)
	}
	aggregate := map[string]any{
		"quality_review": map[string]any{"items": itemsAny},
	}
	applyDoctorPatientSegueProjection(aggregate)
	if aggregate["segue_percent"] == nil {
		t.Fatal("segue_percent is missing")
	}
	segue := doctorPatientMap(aggregate["segue"])
	if len(doctorPatientAnySlice(segue["items"])) != 32 {
		t.Fatalf("segue items = %d, want 32", len(doctorPatientAnySlice(segue["items"])))
	}
	if !doctorPatientBool(aggregate["critical_gap"]) {
		t.Fatal("critical N must set critical_gap")
	}
	scores := doctorPatientMap(aggregate["segue_scores"])
	if scores["overall"] == nil || scores["G1"] == nil {
		t.Fatalf("segue_scores incomplete: %#v", scores)
	}
	if len(doctorPatientMap(aggregate["segue_detail"])) == 0 {
		t.Fatal("segue_detail compatibility projection missing")
	}
}

func TestDoctorPatientParseJSONFenced(t *testing.T) {
	parsed, err := doctorPatientParseJSON("```json\n{\"doctor_patient_view\":{\"with_patient\":{}},\"x\":1,}\n```")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, ok := parsed["doctor_patient_view"]; !ok {
		t.Fatalf("parsed = %#v", parsed)
	}
	if parsed["x"] == nil {
		t.Fatalf("parsed = %#v", parsed)
	}
}

func TestDoctorPatientGateBlocksNotOpenedAndExpired(t *testing.T) {
	for _, reason := range []billing.GateRejectReason{billing.GateReasonNotOpened, billing.GateReasonExpired, billing.GateReasonInsufficient} {
		fake := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateRejected, Reason: reason}}
		h := &InternalHandler{billing: fake}
		err := h.checkDoctorPatientGate(context.Background(), 7, 42)
		if err == nil {
			t.Fatalf("gate reason %s should block", reason)
		}
		var gateErr *doctorPatientGateError
		_ = errors.As(err, &gateErr)
		if !errors.As(err, &gateErr) {
			t.Fatalf("gate error = %v, want doctorPatientGateError", err)
		}
		if fake.gateReq.ActionCode != billingGateActionVisit {
			t.Fatalf("action = %s, want emr.visit", fake.gateReq.ActionCode)
		}
		if len(fake.deductions) != 0 {
			t.Fatalf("gate rejection must not deduct: %#v", fake.deductions)
		}
	}
}

func TestDoctorPatientGateUsesFreeCheckWhenVisitPaid(t *testing.T) {
	fake := &fakeBilling{
		gateResp:     billing.GateDecision{State: billing.GateOpened, Allow: true},
		deductedKeys: map[string]struct{}{"emr:record:rec-1:draft": {}},
	}
	h := handlerForPaidGateTest(fake)
	if err := h.checkDoctorPatientGate(context.Background(), 7, 42); err != nil {
		t.Fatalf("paid visit gate: %v", err)
	}
	if fake.gateReq.ActionCode != billingGateActionQuality {
		t.Fatalf("paid visit should use free %s gate, got %s", billingGateActionQuality, fake.gateReq.ActionCode)
	}
	if len(fake.deductions) != 0 {
		t.Fatalf("doctor patient analysis must never deduct: %#v", fake.deductions)
	}
}

func TestDoctorPatientMergeKeepsCoreAndSupportingShape(t *testing.T) {
	core := map[string]any{
		"doctor_patient_view": map[string]any{
			"with_patient": map[string]any{
				"patient_column": map[string]any{"title": "他其实没底"},
			},
		},
		"quality_review": map[string]any{
			"summary": "一句话复盘",
			"cards": []any{
				map[string]any{"tone": "positive", "text": "做得好"},
				map[string]any{"tone": "improve", "text": "还能更好"},
			},
			"dimensions":       []any{map[string]any{"code": "G1", "items": []any{map[string]any{"item_code": "G1-1", "result": "Y"}}}},
			"executed_prompts": []any{doctorPatientCorePromptCode},
		},
	}
	supporting := map[string]any{
		"quality_review": map[string]any{"items": []any{map[string]any{"code": "G1-1", "result": "Y", "note": "好"}}},
		"work_record":    map[string]any{"fields": []any{map[string]any{"key": "chief_complaint", "value": "近视"}}},
	}
	mergeDoctorPatientAggregate(core, supporting)
	normalizeDoctorPatientQualityReview(core)
	quality := doctorPatientMap(core["quality_review"])
	if !strings.Contains(doctorPatientString(quality["summary"]), "一句话") {
		t.Fatalf("summary lost: %#v", quality)
	}
	if len(doctorPatientAnySlice(quality["items"])) != 1 {
		t.Fatalf("supporting items not merged: %#v", quality)
	}
	if len(doctorPatientMapSlice(quality["cards"])) != 2 {
		t.Fatalf("core cards lost: %#v", quality)
	}
	if len(doctorPatientMapSlice(doctorPatientMap(core["work_record"])["fields"])) != 1 {
		t.Fatalf("supporting work_record not merged: %#v", core["work_record"])
	}
}

func cloneMapForDoctorPatientTest(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func itoaForDoctorPatientTest(v int) string {
	if v < 10 {
		return string(rune('0' + v))
	}
	return string(rune('0'+v/10)) + string(rune('0'+v%10))
}

// handlerForPaidGateTest 用真实 emr_records 查询不便在纯单测里铺表；这里只验证
// “已扣过”的判定分支：直接让 visit 已付为 true，覆盖免费 gate 的路由。
func handlerForPaidGateTest(fake *fakeBilling) *InternalHandler {
	h := &InternalHandler{billing: fake}
	h.doctorPatientVisitPaidLookup = func(context.Context, int64, int64) bool { return true }
	return h
}

func TestDoctorPatientContentSeedGateDropsUnsafe(t *testing.T) {
	aggregate := map[string]any{
		"content_seeds": []any{
			map[string]any{
				"topic": "安全主题", "summary": "安全内容", "content_angle": "科普",
				"headline_options": []any{"标题一"}, "outline": []any{"一", "二", "三"},
			},
			map[string]any{
				"topic": "免费活动价", "summary": "不安全", "content_angle": "促销",
				"headline_options": []any{"标题一"}, "outline": []any{"一", "二", "三"},
			},
		},
	}
	if err := applyDoctorPatientContentSeedQualityGate(aggregate); err != nil {
		t.Fatal(err)
	}
	if got := len(doctorPatientAnySlice(aggregate["content_seeds"])); got != 1 {
		t.Fatalf("content_seeds = %d, want 1", got)
	}
	gate := doctorPatientMap(aggregate["content_seed_quality_gate"])
	if doctorPatientString(gate["dropped_count"]) != "1" && gate["dropped_count"] != 1 {
		t.Fatalf("gate = %#v", gate)
	}
}
